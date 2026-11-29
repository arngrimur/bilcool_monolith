# message_broker

Shared library implementing the transactional outbox/inbox pattern. It is not a running service. Its own migration table is `outbox_schema_migrations`; `CreateTable` runs it on cold start of the bookings and authentication HTTP Lambdas.

## Outbox flow

1. **Write**: A command handler writes domain data and an outbox record atomically in one DB transaction.
2. **Relay** (`OUTBOX_MODE`):
   - `polling` (production Lambda, Helm default): a scheduled job reads unsent rows (`emitted_at IS NULL`) from the `outbox` table. In production this runs every 10 minutes, so an event can take up to 10 minutes to arrive.
   - `replication` (the default when `OUTBOX_MODE` is unset in bookings and authentication; `--set config.outboxMode=replication` tries it in dev): tails the outbox table with PostgreSQL logical replication (`pgoutput`) through a replication slot. This needs `wal_level=logical`; the Frostmoln provider cannot apply parameter groups, so production uses `polling`. Polling vs replication is not decided yet; both stay supported.
3. **Publish**: the relay publishes the event through a `messaging.Publisher` (`pkg/messaging`). `pkg/messaging/provider` picks the implementation from `MESSAGING_PROVIDER`; the default when the variable is unset is `sns-sqs` (an SNS topic: LocalStack locally, AWS in production); `amqp` publishes to a LavinMQ fanout exchange per topic and needs `provider.WithAMQPURL` (the URL holds a password, so read it from the secrets provider). New brokers implement the interface; relay code must not import a broker SDK.
4. **Consume**: bookings, journal and event_ledger consume their queue through a `messaging.Subscriber`, also created by `pkg/messaging/provider` (`sns-sqs`: SQS queues subscribed to the topics). The Lambda SQS entrypoints are handed their messages by AWS and do not use it.
5. **Names**: each process publishes to one topic and consumes from one queue. `provider.Topic(default)` and `provider.Queue(default)` return `MESSAGING_TOPIC` / `MESSAGING_QUEUE` when set, else the default constants in `pkg/outbox/sns/topics.go` and `pkg/inbox/sqs/queues.go`. Production Terraform names its queues `bilcool-production-*`, which differ from those defaults. Consumers are idempotent (an `inbox` table, `ON CONFLICT DO NOTHING`).

```
bookings / authentication
  -> [outbox table]
  -> poller (Lambda, scheduled) or pg logical replication -> SNS topic
                                                  |
                                            SQS queue(s)
                                                  |
                                  bookings (users) / journal / event_ledger consumers
```

Tests: testify + testcontainers. CI builds and tests this module before the services.

## AMQP implementation (`pkg/messaging/amqp`)

- A topic is a durable fanout exchange; a service's queue is a durable queue bound to its topics (`provider.WithTopics`, default both topics) with a dead-letter queue `<queue>_dlq`. Each service declares its own exchanges and queues on start-up.
- AMQP has no visibility timeout: the subscriber returns a message to the queue when it is not deleted within `VisibilityTimeout()` (30 s). `x-delivery-limit` counts redeliveries, so it is set to 4 to give 5 attempts, like the SQS `maxReceiveCount`.
- The connection URL is validated before dialling because the client library's parse error quotes the URL, password included.
- Integration tests run against `cloudamqp/lavinmq:2.11.2` (the broker Frostmoln runs).
