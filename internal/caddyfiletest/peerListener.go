package caddyfiletest

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"github.com/caddyserver/caddy/v2"
)

// peerNetwork is the caddy network of a PeerListener, and peerBind the address a site binds on it.
const (
	peerNetwork = "zrokziti"
	peerBind    = peerNetwork + "/" + ShareToken
)

// PeerListener is a loopback listener whose connections report the peer address a ziti connection reports, with a new
// connection id each time.
type PeerListener struct {
	net.Listener
	Connections atomic.Int64
	mu          sync.Mutex
	open        []net.Conn
}

var lastPeerListener atomic.Pointer[PeerListener]

func init() {
	caddy.RegisterNetwork(peerNetwork, func(context.Context, string, string, string, uint, net.ListenConfig) (any, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		peer := &PeerListener{Listener: l}
		lastPeerListener.Store(peer)
		return peer, nil
	})
}

func (l *PeerListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.open = append(l.open, conn)
	l.mu.Unlock()
	return peerConn{conn, l.Connections.Add(1)}, nil
}

// DropConnections closes every connection, so the frontend has to open another.
func (l *PeerListener) DropConnections() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.open {
		_ = conn.Close()
	}
	l.open = nil
}

type peerConn struct {
	net.Conn
	id int64
}

func (c peerConn) RemoteAddr() net.Addr { return peerAddr(c.id) }

type peerAddr int64

func (a peerAddr) Network() string { return "ziti-edge" }
func (a peerAddr) String() string {
	return fmt.Sprintf("ziti-edge-router connId=%d, logical=ziti-sdk[tls:router.example.com:3022]", int64(a))
}
