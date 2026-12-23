package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/internal/amqptest"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func metricsQueue(t *testing.T, brokerURL string) (*amqp.Channel, string) {
	t.Helper()
	ch, err := amqptest.Connect(t, brokerURL).Channel()
	require.NoError(t, err)
	name := amqptest.Name()
	_, err = ch.QueueDeclare(name, true, false, false, false, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := ch.QueueDelete(name, false, false, false)
		require.NoError(t, err)
	})
	return ch, name
}

func startMetricsSource(t *testing.T, brokerURL, queue string, prefetch int) (*amqpSource, <-chan ZitiEventMsg) {
	t.Helper()
	source, err := newAmqpSource(&AmqpSourceConfig{Url: brokerURL, QueueName: queue, Prefetch: prefetch})
	require.NoError(t, err)
	events := make(chan ZitiEventMsg)
	_, err = source.Start(events)
	require.NoError(t, err)
	t.Cleanup(source.Stop)
	return source, events
}

func metricsSink(t *testing.T, brokerURL, queue string) *amqpSink {
	t.Helper()
	sink := &amqpSink{cfg: &AmqpSinkConfig{Url: brokerURL, QueueName: queue}}
	t.Cleanup(func() {
		if sink.conn != nil {
			_ = sink.conn.Close()
		}
	})
	return sink
}

func requireEmptyMetricsQueue(t *testing.T, observer *amqp.Channel, queue string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		state, err := observer.QueueInspect(queue)
		if assert.NoError(c, err) {
			assert.Zero(c, state.Consumers)
			assert.Zero(c, state.Messages)
		}
	}, amqptest.Timeout, 10*time.Millisecond)
}

func TestRabbitMQMetricsDelivery(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	observer, queue := metricsQueue(t, brokerURL)
	source, events := startMetricsSource(t, brokerURL, queue, 1)
	sink := metricsSink(t, brokerURL, queue)

	require.NoError(t, sink.Handle(validUsage))
	require.NoError(t, sink.conn.Close())
	require.Error(t, sink.Handle("not-json"))
	require.NoError(t, sink.Handle("not-json"))

	first := amqptest.Receive(t, events).(*ZitiEventAMQP)
	require.Equal(t, validUsage, first.Data())
	require.Equal(t, "application/json", first.msg.ContentType)
	require.False(t, first.msg.Redelivered)
	select {
	case <-events:
		t.Fatal("broker delivered a second event before acknowledgement with prefetch 1")
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, first.Ack())

	second := amqptest.Receive(t, events).(*ZitiEventAMQP)
	require.Equal(t, ZitiEventJson("not-json"), second.Data())
	require.NoError(t, second.Nack(false))
	ch := second.msg.Acknowledger.(*amqp.Channel)
	_, err := ch.QueueInspect(queue)
	require.NoError(t, err)
	source.Stop()
	requireEmptyMetricsQueue(t, observer, queue)
}

func TestRabbitMQMetricsReconnect(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	observer, queue := metricsQueue(t, brokerURL)
	proxy := amqptest.NewProxy(t, brokerURL)
	source, events := startMetricsSource(t, proxy.URL, queue, 64)
	disconnect := proxy.Forward(t)
	require.NoError(t, metricsSink(t, brokerURL, queue).Handle(validUsage))
	first := amqptest.Receive(t, events).(*ZitiEventAMQP)
	require.False(t, first.msg.Redelivered)
	disconnect()

	proxy.Forward(t)
	second := amqptest.Receive(t, events).(*ZitiEventAMQP)
	require.Equal(t, first.Data(), second.Data())
	require.True(t, second.msg.Redelivered)
	require.NoError(t, second.Ack())
	_, err := second.msg.Acknowledger.(*amqp.Channel).QueueInspect(queue)
	require.NoError(t, err)
	source.Stop()
	requireEmptyMetricsQueue(t, observer, queue)
}

type interruptedUsageSink struct {
	started chan int64
}

func (s *interruptedUsageSink) Handle(*Usage) error {
	return errors.New("expected a cancellable write")
}

func (s *interruptedUsageSink) HandleContext(ctx context.Context, usage *Usage) error {
	interval := usage.IntervalStart.Unix()
	s.started <- interval
	if interval == 1 {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestRabbitMQMetricsShutdownRedelivery(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	observer, queue := metricsQueue(t, brokerURL)
	source, err := newAmqpSource(&AmqpSourceConfig{Url: brokerURL, QueueName: queue, Prefetch: 1})
	require.NoError(t, err)
	str, err := store.Open(&store.Config{Type: "sqlite3", Path: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = str.Close() })
	agent, err := NewAgent(&AgentConfig{Source: source}, str, &InfluxConfig{Url: "http://127.0.0.1:1"})
	require.NoError(t, err)
	agent.durable.(*influxWriter).idb.Close()
	durable := &interruptedUsageSink{started: make(chan int64, 3)}
	agent.durable = durable
	require.NoError(t, agent.Start())
	t.Cleanup(agent.Stop)
	sink := metricsSink(t, brokerURL, queue)
	interrupted := ZitiEventJson(`{"namespace":"fabric.usage","interval_start_utc":2,"tags":{"serviceId":"unrelated"},"usage":{}}`)
	require.NoError(t, sink.Handle(validUsage))
	require.NoError(t, sink.Handle("not-json"))
	require.NoError(t, sink.Handle(interrupted))

	// with one credit, reaching the last write requires settling both preceding deliveries.
	require.EqualValues(t, 1, amqptest.Receive(t, durable.started))
	require.EqualValues(t, 2, amqptest.Receive(t, durable.started))
	agent.Stop()

	recovery, events := startMetricsSource(t, brokerURL, queue, 1)
	redelivery := amqptest.Receive(t, events).(*ZitiEventAMQP)
	require.Equal(t, interrupted, redelivery.Data())
	require.True(t, redelivery.msg.Redelivered)
	require.NoError(t, redelivery.Ack())
	_, err = redelivery.msg.Acknowledger.(*amqp.Channel).QueueInspect(queue)
	require.NoError(t, err)
	recovery.Stop()
	requireEmptyMetricsQueue(t, observer, queue)
}

func TestRabbitMQMetricsPrefetchMax(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	_, queue := metricsQueue(t, brokerURL)
	_, events := startMetricsSource(t, brokerURL, queue, 65535)
	require.NoError(t, metricsSink(t, brokerURL, queue).Handle(validUsage))

	delivery := amqptest.Receive(t, events)
	require.Equal(t, validUsage, delivery.Data())
	require.NoError(t, delivery.Ack())
}
