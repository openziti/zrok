package browser

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Front is a test-only HTTPS front: a TLS reverse proxy on a loopback port that presents the authority's certificate
// for each host it serves and forwards every request to a plain HTTP upstream, keeping the request's Host, port
// included, so that the upstream routes it as it would the host's own traffic.
//
// a client that asks, by SNI, for a host the front does not serve is given the certificate of a host it does serve,
// which does not name the one asked for; a browser verifying certificates refuses it. a request whose Host the front
// does not serve is answered 421 and never forwarded.
//
// by default the front sets 'X-Forwarded-For', 'X-Forwarded-Host' and 'X-Forwarded-Proto', as a TLS-terminating
// load balancer does. SetForwarding(false) makes it forward requests without them, as a frontend that terminates TLS
// itself does; SetTamper replaces the tamper. both apply from the next request on.
type Front struct {
	// Address is the front's host:port on loopback
	Address string

	hosts    []string
	served   map[string]bool
	listener net.Listener
	server   *http.Server
	mu       sync.Mutex
	counts   map[string]int
	done     chan struct{}
	unmarked atomic.Bool // forwarding headers are not set
	tamper   atomic.Pointer[Tamper]
}

// Tamper changes a response before the front passes it on; resp.Request is the request that produced it
type Tamper func(resp *http.Response) error

// NewFront starts a front for hosts, forwarding to upstream ("host:port"). tamper, when not nil, sees every
// response, and the front then asks the upstream for responses without content encoding, so that what tamper sees
// is the content itself.
func NewFront(authority *Authority, upstream string, tamper Tamper, hosts ...string) (*Front, error) {
	if len(hosts) == 0 {
		return nil, errors.New("a front needs at least one host")
	}
	f := &Front{hosts: hosts, served: map[string]bool{}, counts: map[string]int{}, done: make(chan struct{})}
	if tamper != nil {
		f.tamper.Store(&tamper)
	}
	for _, h := range hosts {
		f.served[strings.ToLower(h)] = true
	}
	target := &url.URL{Scheme: "http", Host: upstream}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
			if !f.unmarked.Load() {
				r.SetXForwarded()
			}
			if f.tamper.Load() != nil {
				r.Out.Header.Del("Accept-Encoding")
			}
		},
		// the upstream is reached directly, never through a proxy the environment names, and with a tamper it is not
		// asked for compression on the front's own account either. a tamper set later sees content the transport has
		// decompressed, if the upstream compressed it.
		Transport: &http.Transport{Proxy: nil, DisableCompression: tamper != nil, MaxIdleConnsPerHost: 8},
		ModifyResponse: func(resp *http.Response) error {
			if tp := f.tamper.Load(); tp != nil {
				return (*tp)(resp)
			}
			return nil
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := hostOnly(r.Host)
		if !f.served[host] {
			http.Error(w, "this front does not serve that host", http.StatusMisdirectedRequest)
			return
		}
		f.mu.Lock()
		f.counts[host]++
		f.mu.Unlock()
		proxy.ServeHTTP(w, r)
	})
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(hello.ServerName)
			if !f.served[name] {
				name = strings.ToLower(f.hosts[0])
			}
			return authority.Certificate(name)
		},
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		return nil, err
	}
	f.listener = l
	f.Address = l.Addr().String()
	// a refused handshake, such as the browser's refusal of another host's certificate, is the client's to report
	f.server = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		defer close(f.done)
		_ = f.server.Serve(l)
	}()
	return f, nil
}

// SetForwarding sets whether the front adds forwarding headers to the requests it forwards
func (f *Front) SetForwarding(on bool) { f.unmarked.Store(!on) }

// SetTamper sets the tamper that sees every response from now on; nil removes it
func (f *Front) SetTamper(tamper Tamper) {
	if tamper == nil {
		f.tamper.Store(nil)
		return
	}
	f.tamper.Store(&tamper)
}

// Port returns the port the front listens on
func (f *Front) Port() string {
	_, port, _ := net.SplitHostPort(f.Address)
	return port
}

// URL returns the https URL of path at host, through the front
func (f *Front) URL(host, path string) string {
	return fmt.Sprintf("https://%s%s", net.JoinHostPort(host, f.Port()), path)
}

// Requests returns how many requests for host the front has received
func (f *Front) Requests(host string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[strings.ToLower(host)]
}

// Close stops the front and waits until it has stopped serving
func (f *Front) Close() error {
	err := f.server.Close()
	<-f.done
	return err
}

func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}
