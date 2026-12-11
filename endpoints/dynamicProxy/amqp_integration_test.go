package dynamicProxy

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/dynamicProxyController"
	"github.com/openziti/zrok/v2/internal/amqptest"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

func rabbitSubscriber(t *testing.T, brokerURL, exchange string, prefetch int) *amqpSubscriber {
	t.Helper()
	subscriber, err := newAmqpSubscriber(&config{
		FrontendToken: "frontend",
		AmqpSubscriber: &amqpSubscriberConfig{
			Url: brokerURL, ExchangeName: exchange, QueueDepth: 4, Prefetch: prefetch,
		},
	})
	require.NoError(t, err)
	require.NoError(t, subscriber.Start())
	t.Cleanup(func() { require.NoError(t, subscriber.Stop()) })
	return subscriber
}

func rabbitPublisher(t *testing.T, brokerURL string) (*dynamicProxyController.AmqpPublisher, *amqp.Connection, string) {
	t.Helper()
	exchange := amqptest.Name()
	observer := amqptest.Connect(t, brokerURL)
	ch, err := observer.Channel()
	require.NoError(t, err)
	publisher, err := dynamicProxyController.NewAmqpPublisher(&dynamicProxyController.AmqpPublisherConfig{
		Url: brokerURL, ExchangeName: exchange,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ch.ExchangeDelete(exchange, false, false)) })
	t.Cleanup(func() { _ = publisher.Close() })
	return publisher, observer, exchange
}

// an exclusive queue reports RESOURCE_LOCKED to other connections while it exists.
func waitForSubscriberQueue(t *testing.T, observer *amqp.Connection, name string, wantCode int) {
	t.Helper()
	require.Eventually(t, func() bool {
		ch, err := observer.Channel()
		if err != nil {
			return false
		}
		defer ch.Close()
		_, err = ch.QueueDeclarePassive(name, false, true, true, false, nil)
		var brokerErr *amqp.Error
		return errors.As(err, &brokerErr) && brokerErr.Code == wantCode
	}, amqptest.Timeout, 10*time.Millisecond)
}

// queue declaration precedes binding, so wait for a routed delivery before testing updates.
func waitForSubscriberDelivery(t *testing.T, publisher *dynamicProxyController.AmqpPublisher, subscriber *amqpSubscriber) {
	t.Helper()
	probe := dynamicProxyController.Mapping{Operation: dynamicProxyController.OperationBind, Name: "readiness-probe"}
	deadline := time.After(amqptest.Timeout)
	for {
		require.NoError(t, publisher.Publish(t.Context(), "frontend", probe))
		select {
		case got := <-subscriber.Updates():
			require.Equal(t, probe, *got)
			return
		case <-time.After(25 * time.Millisecond):
		case <-deadline:
			t.Fatal("subscriber did not receive the readiness probe")
		}
	}
}

func receiveMapping(t *testing.T, subscriber *amqpSubscriber) dynamicProxyController.Mapping {
	t.Helper()
	for {
		got := amqptest.Receive(t, subscriber.Updates())
		if got.Name != "readiness-probe" {
			return *got
		}
	}
}

func TestRabbitMQDynamicProxyDelivery(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	for _, prefetch := range []int{1, 65535} {
		t.Run(strconv.Itoa(prefetch), func(t *testing.T) {
			publisher, observer, exchange := rabbitPublisher(t, brokerURL)
			proxy := amqptest.NewProxy(t, brokerURL)
			subscriber := rabbitSubscriber(t, proxy.URL, exchange, prefetch)
			disconnect := proxy.Forward(t)
			waitForSubscriberDelivery(t, publisher, subscriber)

			bind := dynamicProxyController.Mapping{Id: 1, Operation: dynamicProxyController.OperationBind, Name: "name", ShareToken: "share"}
			unbind := dynamicProxyController.Mapping{Id: 1, Operation: dynamicProxyController.OperationUnbind, Name: "name"}
			require.NoError(t, publisher.Publish(t.Context(), "other-frontend", bind))
			require.NoError(t, publisher.Publish(t.Context(), "frontend", dynamicProxyController.Mapping{Operation: "unknown"}))
			require.NoError(t, publisher.Publish(t.Context(), "frontend", bind))
			require.NoError(t, publisher.Publish(t.Context(), "frontend", unbind))
			require.Equal(t, bind, receiveMapping(t, subscriber))
			// with one credit the unbind can only arrive after the bind was settled.
			require.Equal(t, unbind, receiveMapping(t, subscriber))
			disconnect()
			waitForSubscriberQueue(t, observer, subscriber.generateQueueName(), amqp.NotFound)

			proxy.Forward(t)
			waitForSubscriberDelivery(t, publisher, subscriber)
			require.NoError(t, publisher.Publish(t.Context(), "frontend", bind))
			require.Equal(t, bind, receiveMapping(t, subscriber))
		})
	}
}

func TestRabbitMQDynamicProxyReconcilesMissedUpdates(t *testing.T) {
	brokerURL := amqptest.BrokerURL(t)
	publisher, observer, exchange := rabbitPublisher(t, brokerURL)
	proxy := amqptest.NewProxy(t, brokerURL)
	subscriber := rabbitSubscriber(t, proxy.URL, exchange, 64)
	disconnect := proxy.Forward(t)
	waitForSubscriberDelivery(t, publisher, subscriber)

	source := &fakeSource{responses: []fakeResponse{{mappings: []*dynamicProxyController.FrontendMapping{fm(1, "old", "old-share")}}}}
	mappings := newTestMappings(source)
	mappings.updates = subscriber.Updates()
	mappings.cfg.MappingReconcileInterval = 20 * time.Millisecond
	require.NoError(t, mappings.Start())
	t.Cleanup(func() { require.NoError(t, mappings.Stop()) })
	require.Eventually(t, func() bool {
		_, found := mappings.getMapping("old")
		return found
	}, amqptest.Timeout, 10*time.Millisecond)

	disconnect()
	waitForSubscriberQueue(t, observer, subscriber.generateQueueName(), amqp.NotFound)
	require.NoError(t, publisher.Publish(t.Context(), "frontend", dynamicProxyController.Mapping{
		Id: 1, Operation: dynamicProxyController.OperationUnbind, Name: "old",
	}))
	require.NoError(t, publisher.Publish(t.Context(), "frontend", dynamicProxyController.Mapping{
		Id: 2, Operation: dynamicProxyController.OperationBind, Name: "new", ShareToken: "new-share",
	}))
	require.NoError(t, publisher.Close())

	proxy.Forward(t)
	waitForSubscriberQueue(t, observer, subscriber.generateQueueName(), amqp.ResourceLocked)
	requireMapping(t, mappings, "old", "old-share", 1)
	_, found := mappings.getMapping("new")
	require.False(t, found)

	source.mutex.Lock()
	source.responses = []fakeResponse{{mappings: []*dynamicProxyController.FrontendMapping{fm(2, "new", "new-share")}}}
	source.mutex.Unlock()
	require.Eventually(t, func() bool {
		_, old := mappings.getMapping("old")
		_, newMapping := mappings.getMapping("new")
		return !old && newMapping
	}, amqptest.Timeout, 10*time.Millisecond)
	requireMapping(t, mappings, "new", "new-share", 2)
}
