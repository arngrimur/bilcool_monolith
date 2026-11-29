// Package amqp implements messaging.Publisher and messaging.Subscriber on AMQP 0-9-1 (LavinMQ, RabbitMQ).
//
// It maps the SNS/SQS shape onto AMQP: a topic is a durable fanout exchange, and a service's queue is a durable
// queue bound to the topics it consumes, with a dead-letter queue "<queue>_dlq". Each service declares its own
// exchanges and queues; the declarations are idempotent.
package amqp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp091 "github.com/rabbitmq/amqp091-go"
)

// reconnectDelay is how long a broken connection waits before it is dialled again, so a broker outage does not
// turn the inbox worker's retry loop into a busy loop.
const reconnectDelay = time.Second

// connection dials lazily and redials after the broker closed the connection.
type connection struct {
	url string

	mu        sync.Mutex
	conn      *amqp091.Connection
	lastFail  time.Time
	dialFunc  func(string) (*amqp091.Connection, error)
	sleepFunc func(context.Context, time.Duration) error
}

func newConnection(url string) (*connection, error) {
	if url == "" {
		return nil, errors.New("amqp: connection URL is empty")
	}
	// ParseURI's error can quote the whole URL, password included, so it is replaced by a generic message.
	// Dial parses the same way, so a URL that passes here cannot leak through a dial error either.
	if _, err := amqp091.ParseURI(url); err != nil {
		return nil, errors.New("amqp: invalid connection URL (expected amqp:// or amqps://, with reserved characters percent-encoded)")
	}
	return &connection{url: url, dialFunc: amqp091.Dial, sleepFunc: sleep}, nil
}

// channel opens a new channel, dialling first when there is no open connection.
func (c *connection) channel(ctx context.Context) (*amqp091.Channel, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.conn.IsClosed() {
		if !c.lastFail.IsZero() {
			if err := c.sleepFunc(ctx, reconnectDelay); err != nil {
				return nil, err
			}
		}
		conn, err := c.dialFunc(c.url)
		if err != nil {
			c.lastFail = time.Now()
			return nil, fmt.Errorf("amqp: connecting to broker: %w", err)
		}
		c.conn, c.lastFail = conn, time.Time{}
	}
	ch, err := c.conn.Channel()
	if err != nil {
		c.lastFail = time.Now()
		return nil, fmt.Errorf("amqp: opening channel: %w", err)
	}
	return ch, nil
}

// Close closes the connection.
func (c *connection) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.conn.IsClosed() {
		return nil
	}
	return c.conn.Close()
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
