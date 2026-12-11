// Package amqptest provides fixtures for tests against a local RabbitMQ broker.
package amqptest

import (
	"io"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

const Timeout = 5 * time.Second

func BrokerURL(t *testing.T) string {
	t.Helper()
	brokerURL := os.Getenv("ZROK2_TEST_AMQP_URL")
	if brokerURL == "" {
		t.Skip("set ZROK2_TEST_AMQP_URL to a local RabbitMQ broker")
	}
	return brokerURL
}

func Name() string {
	return "zrok-test-" + uuid.NewString()
}

func Connect(t *testing.T, brokerURL string) *amqp.Connection {
	t.Helper()
	conn, err := amqp.DialConfig(brokerURL, amqp.Config{Dial: amqp.DefaultDial(Timeout)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func Receive[T any](t *testing.T, messages <-chan T) T {
	t.Helper()
	select {
	case message, ok := <-messages:
		require.True(t, ok, "delivery channel closed")
		return message
	case <-time.After(Timeout):
		t.Fatal("timed out waiting for delivery")
		var zero T
		return zero
	}
}

// Proxy lets a test sever one client's transport and decide when its next dial reaches the broker.
type Proxy struct {
	URL      string
	listener *net.TCPListener
	upstream string
}

func NewProxy(t *testing.T, brokerURL string) *Proxy {
	t.Helper()
	proxyURL, err := url.Parse(brokerURL)
	require.NoError(t, err)
	upstream := proxyURL.Host
	if proxyURL.Port() == "" {
		port := "5672"
		if proxyURL.Scheme == "amqps" {
			port = "5671"
		}
		upstream = net.JoinHostPort(proxyURL.Hostname(), port)
	}
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	proxyURL.Host = listener.Addr().String()
	return &Proxy{URL: proxyURL.String(), listener: listener, upstream: upstream}
}

func (p *Proxy) Forward(t *testing.T) (disconnect func()) {
	t.Helper()
	require.NoError(t, p.listener.SetDeadline(time.Now().Add(Timeout)))
	client, err := p.listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	broker, err := net.DialTimeout("tcp", p.upstream, Timeout)
	require.NoError(t, err)
	closeBoth := func() {
		_ = client.Close()
		_ = broker.Close()
	}
	t.Cleanup(closeBoth)
	copyStream := func(dst, src net.Conn) {
		defer closeBoth()
		_, _ = io.Copy(dst, src)
	}
	go copyStream(broker, client)
	go copyStream(client, broker)
	return closeBoth
}
