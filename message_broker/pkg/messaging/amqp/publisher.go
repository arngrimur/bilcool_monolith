package amqp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	amqp091 "github.com/rabbitmq/amqp091-go"

	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/messaging"
	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/postgres"
)

// Publisher publishes outbox events to fanout exchanges, one per topic, with publisher confirms: an event counts
// as published only after the broker confirmed it.
type Publisher struct {
	conn *connection

	mu       sync.Mutex
	ch       *amqp091.Channel
	declared map[string]bool
}

var _ messaging.Publisher = (*Publisher)(nil)

// NewPublisher returns a publisher for the broker at url. It connects on first use.
func NewPublisher(url string) (*Publisher, error) {
	conn, err := newConnection(url)
	if err != nil {
		return nil, err
	}
	return &Publisher{conn: conn, declared: map[string]bool{}}, nil
}

// PublishBatch publishes the events to the topic's exchange and waits for the broker's confirms. Events the broker
// did not confirm are reported in Failed; the caller publishes them again on its next run. A non-nil error means
// the batch could not be attempted (no connection, exchange declaration failed).
func (p *Publisher) PublishBatch(ctx context.Context, topic string, events []postgres.Event) (messaging.PublishResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	result := messaging.PublishResult{Successful: make([]uuid.UUID, 0, len(events))}
	if len(events) == 0 {
		return result, nil
	}
	ch, err := p.channel(ctx)
	if err != nil {
		return result, err
	}
	if !p.declared[topic] {
		if err := declareTopic(ch, topic); err != nil {
			p.reset()
			return result, err
		}
		p.declared[topic] = true
	}

	type pending struct {
		id      uuid.UUID
		confirm *amqp091.DeferredConfirmation
	}
	sent := make([]pending, 0, len(events))
	for _, e := range events {
		body, err := json.Marshal(e)
		if err != nil {
			result.Failed = append(result.Failed, messaging.PublishFailure{EventId: e.EventId, Reason: err.Error()})
			continue
		}
		confirm, err := ch.PublishWithDeferredConfirmWithContext(ctx, topic, "", false, false, amqp091.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp091.Persistent,
			MessageId:    e.EventId.String(),
			Type:         e.Type,
			Timestamp:    time.Now().UTC(),
			Body:         body,
		})
		if err != nil {
			result.Failed = append(result.Failed, messaging.PublishFailure{EventId: e.EventId, Reason: err.Error()})
			continue
		}
		sent = append(sent, pending{id: e.EventId, confirm: confirm})
	}
	broken := false
	for _, s := range sent {
		ok, err := s.confirm.WaitContext(ctx)
		switch {
		case err != nil:
			broken = true
			result.Failed = append(result.Failed, messaging.PublishFailure{EventId: s.id, Reason: err.Error()})
		case !ok:
			result.Failed = append(result.Failed, messaging.PublishFailure{EventId: s.id, Reason: "not confirmed by the broker"})
		default:
			result.Successful = append(result.Successful, s.id)
		}
	}
	if broken || ch.IsClosed() {
		p.reset()
	}
	return result, nil
}

// Close closes the channel and the connection.
func (p *Publisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reset()
	return p.conn.Close()
}

func (p *Publisher) channel(ctx context.Context) (*amqp091.Channel, error) {
	if p.ch != nil && !p.ch.IsClosed() {
		return p.ch, nil
	}
	ch, err := p.conn.channel(ctx)
	if err != nil {
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("amqp: enabling publisher confirms: %w", err)
	}
	p.ch, p.declared = ch, map[string]bool{}
	return ch, nil
}

func (p *Publisher) reset() {
	if p.ch != nil {
		_ = p.ch.Close()
	}
	p.ch = nil
}

// declareTopic declares the topic's durable fanout exchange.
func declareTopic(ch *amqp091.Channel, topic string) error {
	if err := ch.ExchangeDeclare(topic, amqp091.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("amqp: declaring exchange %q: %w", topic, err)
	}
	return nil
}
