//go:build linux

package proxyscenario

// the forwarding checks, after internal/proxytest's: an ordinary response, response trailers and an event stream, each
// sent to the share's own host over TLS with one protocol and checked at the client and at the synthetic service. the
// client verifies the frontend's certificate against the scenario's authority alone, and dials the frontend on
// loopback whatever the URL's host, so the host it asks for and the name it verifies are the share's.
//
// the protocol is the client's half of the check: the HTTP/1.1 client offers only 'http/1.1', and the HTTP/2 client
// offers 'h2' and 'http/1.1', as a browser does, so a frontend that does not negotiate HTTP/2 is answered over HTTP/1.1
// rather than refused. each check requires the protocol it asked for, in ALPN and in the response, so a silent fall
// back fails it. only the client's hop is held to the protocol; the hops behind the frontend are not.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openziti/zrok/v2/internal/proxytest"
)

// markerHeader carries a value unique to each request the scenario sends, so the service's record and the exported
// spans can be matched to it
const markerHeader = "X-Zrok-Scenario"

type protocol struct {
	name  string   // the subtest's
	alpn  []string // what TLS may negotiate
	proto string   // what the response must say
}

var (
	http1     = protocol{name: "http1", alpn: []string{"http/1.1", ""}, proto: "HTTP/1.1"}
	http2     = protocol{name: "http2", alpn: []string{"h2"}, proto: "HTTP/2.0"}
	protocols = []protocol{http1, http2}
)

// tlsClient returns a client for p that dials address for every request, verifies the server against roots, and
// uses no proxy the environment names
func tlsClient(p protocol, address string, roots *x509.CertPool) *http.Client {
	var protos http.Protocols
	protos.SetHTTP1(true)
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if p.name == http2.name {
		protos.SetHTTP2(true)
	} else {
		// without HTTP/2 the transport offers nothing in ALPN; offering 'http/1.1' shows what the server chose
		cfg.NextProtos = []string{"http/1.1"}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		},
		TLSClientConfig:   cfg,
		Protocols:         &protos,
		ForceAttemptHTTP2: p.name == http2.name,
	}}
}

// forwarding is one protocol's checks against one share
type forwarding struct {
	client  *http.Client
	base    string // https://<share host>:<frontend port>
	service *proxytest.Backend
	proto   protocol
	marker  string        // the run's marker; each request adds its own suffix
	wait    time.Duration // the bound on each request, and on the stream's first event
}

// get sends a GET for path with a marker of its own, and returns the response, the marker and a cancel that abandons
// the request
func (f *forwarding) get(path, suffix string) (*http.Response, string, context.CancelFunc, error) {
	marker := f.marker + "-" + f.proto.name + "-" + suffix
	ctx, cancel := context.WithTimeout(context.Background(), f.wait)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+path, nil)
	if err != nil {
		cancel()
		return nil, "", nil, err
	}
	req.Header.Set(markerHeader, marker)
	resp, err := f.client.Do(req)
	if err != nil {
		cancel()
		return nil, "", nil, err
	}
	return resp, marker, cancel, nil
}

// negotiated adds a problem unless resp came over the protocol the check is for
func (f *forwarding) negotiated(p *problems, resp *http.Response) string {
	alpn := ""
	if resp.TLS != nil {
		alpn = resp.TLS.NegotiatedProtocol
	} else {
		p.add("the response did not come over TLS")
	}
	if !slices.Contains(f.proto.alpn, alpn) || resp.Proto != f.proto.proto {
		p.add("negotiated '%v' and answered '%v', not '%v' and '%v'", alpn, resp.Proto, f.proto.alpn[0], f.proto.proto)
	}
	return fmt.Sprintf("'%v' over '%v'", resp.Proto, alpn)
}

// fallbackCaught reports whether a problem is the one an HTTP/2 check finds when the server speaks HTTP/1.1
func fallbackCaught(problem string) bool {
	return strings.HasPrefix(problem, "negotiated '") && strings.HasSuffix(problem, "' and answered 'HTTP/1.1', not 'h2' and 'HTTP/2.0'")
}

// received adds a problem unless the service saw a request for path carrying marker
func (f *forwarding) received(p *problems, path, marker string) {
	for _, r := range f.service.Requests() {
		if r.Path == path && r.Header.Get(markerHeader) == marker {
			return
		}
	}
	p.add("the service received no request for '%v' marked '%v'", path, marker)
}

// response checks an ordinary response: status, body and header, and that the service received the request
func (f *forwarding) response() (problems, string) {
	var p problems
	resp, marker, cancel, err := f.get("/hello", "response")
	if err != nil {
		p.add("requesting '/hello': %v", err)
		return p, ""
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	how := f.negotiated(&p, resp)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		p.add("reading the response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "hello" || resp.Header.Get("X-Backend") != "ok" {
		p.add("answered %d, '%v', with 'X-Backend' '%v', not 200, 'hello', 'ok'", resp.StatusCode, oneLine(string(body), 80), resp.Header.Get("X-Backend"))
	}
	f.received(&p, "/hello", marker)
	return p, fmt.Sprintf("%v: 200 'hello' with 'X-Backend: ok', and the service received the request marked '%v'", how, marker)
}

// trailers checks that the declared trailers and the undeclared one arrive after the body
func (f *forwarding) trailers() (problems, string) {
	var p problems
	resp, marker, cancel, err := f.get("/trailers", "trailers")
	if err != nil {
		p.add("requesting '/trailers': %v", err)
		return p, ""
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	how := f.negotiated(&p, resp)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		p.add("reading the response: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "first second" {
		p.add("answered %d, '%v', not 200, 'first second'", resp.StatusCode, oneLine(string(body), 80))
	}
	for name, want := range map[string]string{"X-Checksum": "abc123", "X-Count": "2", "X-Late": "undeclared"} {
		if got := resp.Trailer.Get(name); got != want {
			p.add("the trailer '%v' is '%v', not '%v'", name, got, want)
		}
	}
	f.received(&p, "/trailers", marker)
	return p, fmt.Sprintf("%v: the body, then the trailers 'X-Checksum', 'X-Count' and the undeclared 'X-Late', as the service set them", how)
}

// streaming checks that the stream's first event, complete with the blank line that ends it, reaches the client while
// the service holds the response open: the service writes one event of a longer declared length and waits until the
// client goes away
func (f *forwarding) streaming() (problems, string) {
	var p problems
	start := time.Now()
	resp, marker, cancel, err := f.get("/events", "streaming")
	if errors.Is(err, context.DeadlineExceeded) {
		p.add("the first event did not arrive within %v while the service held the response open: not even the response's header did", f.wait)
		return p, ""
	}
	if err != nil {
		p.add("requesting '/events': %v", err)
		return p, ""
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	how := f.negotiated(&p, resp)
	if resp.StatusCode != http.StatusOK {
		p.add("answered %d, not 200", resp.StatusCode)
	}
	// an event ends with a blank line; the first is complete when that line arrives, without waiting for the stream to end
	var read lockedBuffer
	first := make(chan string, 1)
	go func() {
		r := bufio.NewReader(resp.Body)
		for {
			line, err := r.ReadString('\n')
			_, _ = read.Write([]byte(line))
			if line == "\n" || err != nil {
				break
			}
		}
		first <- read.String()
	}()
	var after time.Duration
	select {
	case event := <-first:
		after = time.Since(start)
		if event != firstEvent {
			p.add("the first event is '%v', not '%v'", escaped(event), escaped(firstEvent))
		}
	case <-time.After(time.Until(start.Add(f.wait))):
		p.add("the first event did not arrive complete within %v while the service held the response open; received '%v'", f.wait, escaped(read.String()))
	}
	f.received(&p, "/events", marker)
	return p, fmt.Sprintf("%v: the first event arrived complete after %v, while the service still held the response open", how, after.Round(time.Millisecond))
}

// firstEvent is the service's first server-sent event, its blank line included
const firstEvent = "data: first\n\n"

// escaped shows s on one line, its line breaks written as '\n'
func escaped(s string) string {
	return oneLine(strings.ReplaceAll(s, "\n", `\n`), 80)
}

// checks returns the three checks by name
func (f *forwarding) checks() []namedCheck {
	return []namedCheck{{"response", f.response}, {"trailers", f.trailers}, {"streaming", f.streaming}}
}

type namedCheck struct {
	name string
	run  func() (problems, string)
}

// oneLine shortens s to one line of at most n bytes, for messages
func oneLine(s string, n int) string {
	out := []rune{}
	for _, r := range s {
		if r == '\n' || r == '\r' {
			r = ' '
		}
		out = append(out, r)
	}
	if len(out) > n {
		return string(out[:n]) + "..."
	}
	return string(out)
}
