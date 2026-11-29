//go:build integration

package amqp

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/postgres"
)

// lavinMQImage is the broker Frostmoln runs as its managed messaging service.
const lavinMQImage = "cloudamqp/lavinmq:2.11.2"

func startLavinMQ(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.Run(ctx, lavinMQImage,
		testcontainers.WithExposedPorts("5672/tcp"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("5672/tcp").WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)
	host, err := c.Host(ctx)
	require.NoError(t, err)
	port, err := c.MappedPort(ctx, "5672/tcp")
	require.NoError(t, err)
	url := fmt.Sprintf("amqp://guest:guest@%s:%s/", host, port.Port())
	require.Eventually(t, func() bool {
		conn, err := amqp091.Dial(url)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, time.Minute, 500*time.Millisecond, "LavinMQ did not accept AMQP connections")
	return url
}

func events(n int, eventType string) []postgres.Event {
	out := make([]postgres.Event, n)
	for i := range out {
		now := time.Now().UTC()
		out[i] = postgres.Event{
			EventId: uuid.New(), Type: eventType, CorrelationId: uuid.New(), Producer: "test",
			EmittedAt: &now, Payload: json.RawMessage(`{"n":` + fmt.Sprint(i) + `}`),
		}
	}
	return out
}

func newSubscriber(t *testing.T, url, queue string, topics ...string) *Subscriber {
	t.Helper()
	s, err := NewSubscriber(t.Context(), url, queue, topics)
	require.NoError(t, err)
	s.wait = 2 * time.Second
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// receive collects messages until want have arrived or the deadline passes.
func receive(t *testing.T, s *Subscriber, want int) []postgres.Message {
	t.Helper()
	var got []postgres.Message
	deadline := time.Now().Add(20 * time.Second)
	for len(got) < want && time.Now().Before(deadline) {
		batch, err := s.RetrieveMessages(t.Context())
		require.NoError(t, err)
		got = append(got, batch...)
	}
	return got
}

func ids(messages []postgres.Message) []uuid.UUID {
	out := make([]uuid.UUID, len(messages))
	for i, m := range messages {
		out[i] = m.Message.EventId
	}
	return out
}

func eventIds(evs []postgres.Event) []uuid.UUID {
	out := make([]uuid.UUID, len(evs))
	for i, e := range evs {
		out[i] = e.EventId
	}
	return out
}

func TestPublishFansOutToEveryBoundQueue(t *testing.T) {
	url := startLavinMQ(t)
	bookingsQ := newSubscriber(t, url, "bookings", "bilcool_users", "bilcool_bookings")
	journalQ := newSubscriber(t, url, "journal", "bilcool_users")

	p, err := NewPublisher(url)
	require.NoError(t, err)
	defer p.Close()

	users := events(12, "user.created")
	result, err := p.PublishBatch(t.Context(), "bilcool_users", users)
	require.NoError(t, err)
	require.Empty(t, result.Failed)
	require.ElementsMatch(t, eventIds(users), result.Successful)

	bookings := events(2, "bilcool_booking_ended")
	result, err = p.PublishBatch(t.Context(), "bilcool_bookings", bookings)
	require.NoError(t, err)
	require.Len(t, result.Successful, 2)

	got := receive(t, bookingsQ, 14)
	require.ElementsMatch(t, append(eventIds(users), eventIds(bookings)...), ids(got))
	require.Equal(t, "bilcool_users", got[0].TopicArn, "the topic is reported where SNS puts the topic ARN")
	require.Equal(t, users[0].Payload, got[0].Message.Payload)

	gotJournal := receive(t, journalQ, 12)
	require.ElementsMatch(t, eventIds(users), ids(gotJournal), "journal is bound to users only")

	n, err := bookingsQ.DeleteMessages(t.Context(), got)
	require.NoError(t, err)
	require.Equal(t, 14, n)
	again, err := bookingsQ.RetrieveMessages(t.Context())
	require.NoError(t, err)
	require.Empty(t, again, "acknowledged messages are not delivered again")
}

func TestUndeletedMessagesComeBackThenGoToTheDeadLetterQueue(t *testing.T) {
	url := startLavinMQ(t)
	q := newSubscriber(t, url, "event_ledger", "bilcool_users")
	q.visibility = 300 * time.Millisecond

	p, err := NewPublisher(url)
	require.NoError(t, err)
	defer p.Close()
	ev := events(1, "user.created")
	_, err = p.PublishBatch(t.Context(), "bilcool_users", ev)
	require.NoError(t, err)

	deliveries := 0
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		batch, err := q.RetrieveMessages(t.Context())
		require.NoError(t, err)
		deliveries += len(batch) // never deleted: each delivery expires and is returned to the queue
		if len(batch) == 0 && deliveries > 0 {
			break
		}
	}
	require.Equal(t, maxDeliveries, deliveries, "a message is delivered maxDeliveries times, like SQS maxReceiveCount")

	body := getOne(t, url, "event_ledger_dlq")
	var dead postgres.Event
	require.NoError(t, json.Unmarshal(body, &dead))
	require.Equal(t, ev[0].EventId, dead.EventId, "after the delivery limit the message is in the dead-letter queue")
}

// getOne reads one message from a queue directly, without declaring it, and fails if none arrives.
func getOne(t *testing.T, url, queue string) []byte {
	t.Helper()
	conn, err := amqp091.Dial(url)
	require.NoError(t, err)
	defer conn.Close()
	ch, err := conn.Channel()
	require.NoError(t, err)
	var body []byte
	require.Eventually(t, func() bool {
		d, ok, err := ch.Get(queue, true)
		require.NoError(t, err)
		body = d.Body
		return ok
	}, 10*time.Second, 100*time.Millisecond, "no message in %s", queue)
	return body
}

func TestUnreadableMessagesGoStraightToTheDeadLetterQueue(t *testing.T) {
	url := startLavinMQ(t)
	q := newSubscriber(t, url, "journal", "bilcool_users")

	conn, err := amqp091.Dial(url)
	require.NoError(t, err)
	defer conn.Close()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.PublishWithContext(t.Context(), "bilcool_users", "", false, false, amqp091.Publishing{Body: []byte("not json")}))

	got, err := q.RetrieveMessages(t.Context())
	require.NoError(t, err)
	require.Empty(t, got, "a body that is not an outbox event is never handed to the consumer")
	require.Equal(t, []byte("not json"), getOne(t, url, "journal_dlq"))
}

func TestPublisherReconnectsAfterTheConnectionDrops(t *testing.T) {
	url := startLavinMQ(t)
	q := newSubscriber(t, url, "bookings", "bilcool_users")
	p, err := NewPublisher(url)
	require.NoError(t, err)
	defer p.Close()

	_, err = p.PublishBatch(t.Context(), "bilcool_users", events(1, "user.created"))
	require.NoError(t, err)
	require.NoError(t, p.conn.conn.Close(), "simulate a dropped connection")

	ev := events(1, "user.created")
	result, err := p.PublishBatch(t.Context(), "bilcool_users", ev)
	require.NoError(t, err)
	require.Equal(t, eventIds(ev), result.Successful)
	require.Len(t, receive(t, q, 2), 2)
}
