// Package provider selects the concrete messaging implementation from the environment.
package provider

import (
	"context"
	"fmt"
	"os"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/inbox/sqs"
	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/messaging"
	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/messaging/amqp"
	"github.com/arngrimur/bilcool_monolith/message_broker/pkg/outbox/sns"
)

const (
	// EnvVar names the environment variable that selects the implementation.
	EnvVar = "MESSAGING_PROVIDER"

	// SnsSqs publishes to AWS SNS topics and consumes from AWS SQS queues. It is the default.
	SnsSqs = "sns-sqs"

	// AMQP publishes to fanout exchanges and consumes from queues on an AMQP 0-9-1 broker (LavinMQ). It needs
	// WithAMQPURL.
	AMQP = "amqp"
)

// DefaultTopics are the topics a subscriber consumes when WithTopics is not given. Every service queue receives
// both topics, as in the SNS subscriptions in production Terraform and LocalStack's init script.
var DefaultTopics = []string{sns.TopicUsers, sns.TopicBookings}

// Option configures NewPublisher and NewSubscriber. Options an implementation does not use are ignored.
type Option func(*options)

type options struct {
	amqpURL string
	topics  []string
}

// WithAMQPURL sets the broker URL for the amqp implementation. The URL holds the password: pass a value read from
// the secrets provider, never log it.
func WithAMQPURL(url string) Option {
	return func(o *options) { o.amqpURL = url }
}

// WithTopics sets the topics a subscriber's queue is bound to (amqp; with SNS/SQS the subscriptions live in
// Terraform).
func WithTopics(topics ...string) Option {
	return func(o *options) { o.topics = topics }
}

func applyOptions(opts []Option) options {
	o := options{topics: DefaultTopics}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Name returns the selected implementation: the value of MESSAGING_PROVIDER, or SnsSqs when it is unset or empty.
func Name() (string, error) {
	switch name := os.Getenv(EnvVar); name {
	case "", SnsSqs:
		return SnsSqs, nil
	case AMQP:
		return AMQP, nil
	default:
		return "", fmt.Errorf("%s=%q is not supported (supported: %q, %q)", EnvVar, name, SnsSqs, AMQP)
	}
}

// NewPublisher creates the Publisher of the selected implementation. Each implementation reads its own
// connection settings from the environment (for sns-sqs: the AWS SDK default configuration).
// NewSubscriber does the same.
func NewPublisher(ctx context.Context, opts ...Option) (messaging.Publisher, error) {
	o := applyOptions(opts)
	name, err := Name()
	if err != nil {
		return nil, err
	}
	switch name {
	case SnsSqs:
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading AWS config: %w", err)
		}
		return sns.NewPublisher(ctx, cfg)
	case AMQP:
		return amqp.NewPublisher(o.amqpURL)
	default:
		return nil, fmt.Errorf("no publisher for %s=%q", EnvVar, name)
	}
}

// NewSubscriber creates the Subscriber of the selected implementation for the named queue.
func NewSubscriber(ctx context.Context, queue string, opts ...Option) (messaging.Subscriber, error) {
	o := applyOptions(opts)
	name, err := Name()
	if err != nil {
		return nil, err
	}
	switch name {
	case SnsSqs:
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading AWS config: %w", err)
		}
		return sqs.NewSubscriber(ctx, cfg, queue)
	case AMQP:
		return amqp.NewSubscriber(ctx, o.amqpURL, queue, o.topics)
	default:
		return nil, fmt.Errorf("no subscriber for %s=%q", EnvVar, name)
	}
}
