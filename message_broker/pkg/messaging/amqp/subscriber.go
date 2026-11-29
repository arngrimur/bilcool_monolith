package amqp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/rs/zerolog/log"

	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/messaging"
	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/postgres"
)

const (
	// maxBatch is the largest batch RetrieveMessages returns, as with SQS.
	maxBatch = 10
	// prefetch bounds how many unacknowledged messages the broker hands this consumer.
	prefetch = 50
	// maxDeliveries matches the SQS redrive policy (maxReceiveCount 5): after that the message goes to the DLQ.
	maxDeliveries = 5
)

// Subscriber consumes one service's queue. It declares the queue, its dead-letter queue and the bindings to the
// topics it consumes, so each service owns its own queue setup.
//
// AMQP has no SQS visibility timeout: an unacknowledged message stays with this consumer until the channel closes.
// The subscriber emulates it: a retrieved message that is not deleted within VisibilityTimeout is returned to the
// queue, and the queue's delivery limit sends it to the DLQ after maxDeliveries attempts.
type Subscriber struct {
	conn       *connection
	queue      string
	topics     []string
	visibility time.Duration
	wait       time.Duration

	mu         sync.Mutex
	ch         *amqp091.Channel
	deliveries <-chan amqp091.Delivery
	pending    map[uint64]*time.Timer
}

var _ messaging.Subscriber = (*Subscriber)(nil)

// NewSubscriber connects to the broker at url and declares queue, "<queue>_dlq" and the queue's bindings to topics.
func NewSubscriber(ctx context.Context, url, queue string, topics []string) (*Subscriber, error) {
	conn, err := newConnection(url)
	if err != nil {
		return nil, err
	}
	s := &Subscriber{
		conn:       conn,
		queue:      queue,
		topics:     topics,
		visibility: 30 * time.Second,
		wait:       10 * time.Second,
		pending:    map[uint64]*time.Timer{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setup(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// RetrieveMessages waits up to 10 seconds for a message and returns it together with whatever else is already
// waiting, up to 10 messages. An empty batch is not an error. Each message's ReceiptHandle is its delivery tag.
func (s *Subscriber) RetrieveMessages(ctx context.Context) ([]postgres.Message, error) {
	deliveries, err := s.consumer(ctx)
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(s.wait)
	defer timer.Stop()

	messages := make([]postgres.Message, 0, maxBatch)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return messages, nil
	case d, ok := <-deliveries:
		if !ok {
			s.dropChannel(deliveries)
			return nil, fmt.Errorf("amqp: consumer for queue %q closed", s.queue)
		}
		messages = s.accept(ctx, d, messages)
	}
	for len(messages) < maxBatch {
		select {
		case d, ok := <-deliveries:
			if !ok {
				s.dropChannel(deliveries)
				return messages, nil
			}
			messages = s.accept(ctx, d, messages)
		default:
			return messages, nil
		}
	}
	return messages, nil
}

// DeleteMessages acknowledges processed messages so they are not delivered again. It returns how many were
// acknowledged; a message whose visibility timeout already ran out (it went back to the queue) is not counted.
func (s *Subscriber) DeleteMessages(_ context.Context, messages []postgres.Message) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	var firstErr error
	for _, m := range messages {
		tag, err := strconv.ParseUint(m.ReceiptHandle, 10, 64)
		if err != nil {
			firstErr = firstNonNil(firstErr, fmt.Errorf("amqp: invalid receipt handle %q", m.ReceiptHandle))
			continue
		}
		timer, ok := s.pending[tag]
		if !ok || s.ch == nil {
			continue
		}
		timer.Stop()
		delete(s.pending, tag)
		if err := s.ch.Ack(tag, false); err != nil {
			firstErr = firstNonNil(firstErr, fmt.Errorf("amqp: acknowledging message: %w", err))
			continue
		}
		n++
	}
	return n, firstErr
}

// VisibilityTimeout is how many seconds a consumer has to process and delete a retrieved batch.
func (s *Subscriber) VisibilityTimeout() int {
	return int(s.visibility / time.Second)
}

// Close closes the channel and the connection; unacknowledged messages return to the queue.
func (s *Subscriber) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearPending()
	if s.ch != nil {
		_ = s.ch.Close()
		s.ch, s.deliveries = nil, nil
	}
	return s.conn.Close()
}

// accept converts a delivery and starts its visibility timer. A body that is not an outbox event can never be
// processed, so it goes straight to the dead-letter queue.
func (s *Subscriber) accept(ctx context.Context, d amqp091.Delivery, messages []postgres.Message) []postgres.Message {
	var event postgres.Event
	if err := json.Unmarshal(d.Body, &event); err != nil {
		log.Ctx(ctx).Error().Err(err).Str("queue", s.queue).Str("message_id", d.MessageId).Msg("unreadable message, sent to the dead-letter queue")
		_ = d.Nack(false, false)
		return messages
	}
	tag := d.DeliveryTag
	s.mu.Lock()
	s.pending[tag] = time.AfterFunc(s.visibility, func() { s.expire(tag) })
	s.mu.Unlock()
	return append(messages, postgres.Message{
		ReceiptHandle: strconv.FormatUint(tag, 10),
		MessageBody: postgres.MessageBody{
			Type:      "Notification",
			MessageId: d.MessageId,
			TopicArn:  d.Exchange,
			Message:   event,
			Timestamp: d.Timestamp,
		},
	})
}

// expire returns a message that was not deleted in time to the queue.
func (s *Subscriber) expire(tag uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pending[tag]; !ok || s.ch == nil {
		return
	}
	delete(s.pending, tag)
	_ = s.ch.Nack(tag, false, true)
}

func (s *Subscriber) consumer(ctx context.Context) (<-chan amqp091.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deliveries != nil && s.ch != nil && !s.ch.IsClosed() {
		return s.deliveries, nil
	}
	if err := s.setup(ctx); err != nil {
		return nil, err
	}
	return s.deliveries, nil
}

// dropChannel forgets a closed consumer; the broker has already returned its unacknowledged messages to the queue.
func (s *Subscriber) dropChannel(closed <-chan amqp091.Delivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deliveries != closed {
		return
	}
	s.clearPending()
	if s.ch != nil {
		_ = s.ch.Close()
	}
	s.ch, s.deliveries = nil, nil
}

func (s *Subscriber) clearPending() {
	for tag, timer := range s.pending {
		timer.Stop()
		delete(s.pending, tag)
	}
}

// setup opens a channel, declares the queue topology and starts consuming. The caller holds s.mu.
func (s *Subscriber) setup(ctx context.Context) error {
	ch, err := s.conn.channel(ctx)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = ch.Close()
		return err
	}
	dlq := s.queue + "_dlq"
	if _, err := ch.QueueDeclare(dlq, true, false, false, false, nil); err != nil {
		return fail(fmt.Errorf("amqp: declaring queue %q: %w", dlq, err))
	}
	args := amqp091.Table{
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": dlq,
		// The limit counts redeliveries, not the first delivery, so maxDeliveries-1 gives maxDeliveries attempts.
		"x-delivery-limit": int32(maxDeliveries - 1),
	}
	if _, err := ch.QueueDeclare(s.queue, true, false, false, false, args); err != nil {
		return fail(fmt.Errorf("amqp: declaring queue %q: %w", s.queue, err))
	}
	for _, topic := range s.topics {
		if err := declareTopic(ch, topic); err != nil {
			return fail(err)
		}
		if err := ch.QueueBind(s.queue, "", topic, false, nil); err != nil {
			return fail(fmt.Errorf("amqp: binding queue %q to %q: %w", s.queue, topic, err))
		}
	}
	if err := ch.Qos(prefetch, 0, false); err != nil {
		return fail(fmt.Errorf("amqp: setting prefetch: %w", err))
	}
	deliveries, err := ch.Consume(s.queue, "", false, false, false, false, nil)
	if err != nil {
		return fail(fmt.Errorf("amqp: consuming queue %q: %w", s.queue, err))
	}
	s.clearPending()
	s.ch, s.deliveries = ch, deliveries
	return nil
}

func firstNonNil(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
