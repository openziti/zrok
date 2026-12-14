// Package proxytest checks that a zrok HTTP proxy handler forwards requests and responses intact, using a local
// backend and loopback frontends.
//
// Serve runs the handler under test twice: over plain HTTP/1.1, as a frontend or backend without TLS, and over TLS
// with HTTP/2 negotiated, as http.ListenAndServeTLS does for a frontend with TLS configured. Forwarding then sends
// ordinary requests through both and checks what the client and the backend see.
package proxytest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"go/version"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// requestTimeout bounds each request the checks send, so a handler that never answers fails the test.
const requestTimeout = 20 * time.Second

// Backend is a local HTTP server standing in for the service behind a share. it records the requests it receives.
//
//   - /hello answers "hello" with an X-Backend header.
//   - /trailers declares X-Checksum and X-Count in its Trailer header, writes its body in two flushed chunks, sets
//     both trailers, and adds X-Late without declaring it.
//   - /events answers text/event-stream with a declared length, writes the first of two events, and holds the
//     response open until the client goes away.
type Backend struct {
	*httptest.Server
	mutex    sync.Mutex
	requests []Request
}

// Request is what the backend saw of one request.
type Request struct {
	Proto  string
	Host   string
	Path   string
	Header http.Header
}

// NewBackend starts a backend over plain HTTP/1.1.
func NewBackend(t *testing.T) *Backend {
	b := &Backend{}
	b.Server = httptest.NewServer(b.handler())
	t.Cleanup(b.Server.Close)
	return b
}

// NewTLSBackend starts a backend over TLS that negotiates HTTP/2, with a certificate no client trusts by default.
func NewTLSBackend(t *testing.T) *Backend {
	b := &Backend{}
	b.Server = httptest.NewUnstartedServer(b.handler())
	b.Server.EnableHTTP2 = true
	b.Server.StartTLS()
	t.Cleanup(b.Server.Close)
	return b
}

// Requests returns the requests the backend has received, in order.
func (b *Backend) Requests() []Request {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return append([]Request(nil), b.requests...)
}

// LastRequest returns the most recent request the backend received.
func (b *Backend) LastRequest(t *testing.T) Request {
	t.Helper()
	requests := b.Requests()
	require.NotEmpty(t, requests, "backend received no request")
	return requests[len(requests)-1]
}

func (b *Backend) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mutex.Lock()
		b.requests = append(b.requests, Request{Proto: r.Proto, Host: r.Host, Path: r.URL.Path, Header: r.Header.Clone()})
		b.mutex.Unlock()

		switch r.URL.Path {
		case "/hello":
			w.Header().Set("X-Backend", "ok")
			_, _ = io.WriteString(w, "hello")

		case "/trailers":
			w.Header().Set("Trailer", "X-Checksum, X-Count")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "first ")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "second")
			w.Header().Set("X-Checksum", "abc123")
			w.Header().Set("X-Count", "2")
			w.Header().Set(http.TrailerPrefix+"X-Late", "undeclared")

		case "/events":
			// with a declared length, only the event-stream content type makes a reverse proxy flush each write.
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Content-Length", strconv.Itoa(len("data: first\n\ndata: last\n\n")))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()

		default:
			http.NotFound(w, r)
		}
	})
}

// Frontend is a handler under test served on loopback, with a client for it.
type Frontend struct {
	Name   string
	Server *httptest.Server
	Client *http.Client
	Proto  string
}

// Serve starts handler over plain HTTP/1.1 and over TLS with HTTP/2.
func Serve(t *testing.T, handler http.Handler) []*Frontend {
	return []*Frontend{ServeHTTP1(t, handler), ServeHTTP2(t, handler)}
}

// ServeHTTP1 starts handler over plain HTTP/1.1.
func ServeHTTP1(t *testing.T, handler http.Handler) *Frontend {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &Frontend{Name: "http1", Server: server, Client: server.Client(), Proto: "HTTP/1.1"}
}

// ServeHTTP2 starts handler over TLS with HTTP/2 enabled, as http.ListenAndServeTLS does.
func ServeHTTP2(t *testing.T, handler http.Handler) *Frontend {
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return &Frontend{Name: "http2", Server: server, Client: server.Client(), Proto: "HTTP/2.0"}
}

// Get sends a GET for path to the frontend with the given Host.
// the request, including reading its body, is abandoned after requestTimeout.
func (f *Frontend) Get(t *testing.T, host, path string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.Server.URL+path, nil)
	require.NoError(t, err)
	req.Host = host
	resp, err := f.Client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, f.Proto, resp.Proto)
	return resp
}

// Forwarding sends ordinary requests for host through each frontend and checks the responses and what backend saw.
// expectHost is the Host the backend should see; forwarded is called with each request the backend saw, for checks
// particular to the handler under test.
func Forwarding(t *testing.T, frontends []*Frontend, backend *Backend, host, expectHost string, forwarded func(*testing.T, Request)) {
	for _, f := range frontends {
		t.Run(f.Name, func(t *testing.T) {
			t.Run("response", func(t *testing.T) {
				resp := f.Get(t, host, "/hello")
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, "hello", string(body))
				require.Equal(t, "ok", resp.Header.Get("X-Backend"))

				seen := backend.LastRequest(t)
				require.Equal(t, "/hello", seen.Path)
				require.Equal(t, expectHost, seen.Host)
				if forwarded != nil {
					forwarded(t, seen)
				}
			})

			t.Run("trailers", func(t *testing.T) {
				resp := f.Get(t, host, "/trailers")
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, "first second", string(body))
				require.Equal(t, "abc123", resp.Trailer.Get("X-Checksum"))
				require.Equal(t, "2", resp.Trailer.Get("X-Count"))
				require.Equal(t, "undeclared", resp.Trailer.Get("X-Late"))
			})

			t.Run("event_stream", func(t *testing.T) {
				resp := f.Get(t, host, "/events")
				require.Equal(t, http.StatusOK, resp.StatusCode)
				first := make(chan string, 1)
				go func() {
					line, _ := bufio.NewReader(resp.Body).ReadString('\n')
					first <- line
				}()
				select {
				case line := <-first:
					require.Equal(t, "data: first\n", line)
				case <-time.After(requestTimeout):
					t.Fatal("first event was not flushed while the backend held the response open")
				}
				require.NoError(t, resp.Body.Close())
			})
		})
	}
}

// H2Get sends a GET for path over HTTP/2 to the TLS server at addr, with authority sent exactly as given in the
// :authority pseudo-header. a Go client would convert a Unicode host name to ASCII before sending it; other clients
// may not. it returns the response status.
func H2Get(t *testing.T, addr, authority, path string) int {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{http2.NextProtoTLS}})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(requestTimeout)))
	require.Equal(t, http2.NextProtoTLS, conn.ConnectionState().NegotiatedProtocol)

	_, err = io.WriteString(conn, http2.ClientPreface)
	require.NoError(t, err)
	framer := http2.NewFramer(conn, conn)
	require.NoError(t, framer.WriteSettings())

	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	for _, field := range []hpack.HeaderField{
		{Name: ":method", Value: http.MethodGet},
		{Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: authority},
		{Name: ":path", Value: path},
	} {
		require.NoError(t, encoder.WriteField(field))
	}
	require.NoError(t, framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndStream: true, EndHeaders: true}))

	status := ""
	decoder := hpack.NewDecoder(4096, func(field hpack.HeaderField) {
		if field.Name == ":status" {
			status = field.Value
		}
	})
	for status == "" {
		frame, err := framer.ReadFrame()
		require.NoError(t, err)
		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if !frame.IsAck() {
				require.NoError(t, framer.WriteSettingsAck())
			}
		case *http2.HeadersFrame:
			require.Equal(t, uint32(1), frame.StreamID)
			_, err := decoder.Write(frame.HeaderBlockFragment())
			require.NoError(t, err)
		case *http2.RSTStreamFrame:
			t.Fatalf("stream reset: %v", frame.ErrCode)
		case *http2.GoAwayFrame:
			t.Fatalf("connection closed: %v", frame.ErrCode)
		}
	}
	code, err := strconv.Atoi(status)
	require.NoError(t, err, "status '%v'", status)
	return code
}

// Addr returns the loopback address the frontend listens on.
func (f *Frontend) Addr() string {
	return f.Server.Listener.Addr().(*net.TCPAddr).String()
}

// UnicodeLabel returns a label of n distinct non-ASCII characters.
func UnicodeLabel(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteRune(rune(0x4e00 + i))
	}
	return b.String()
}

// RequireIDNALabelLimit skips the test unless the running toolchain refuses non-ASCII labels longer than 256
// characters when it converts a host name to ASCII. Go 1.26.12 and 1.27.5 added the limit (GO-2026-7051); earlier
// releases convert such a label in time quadratic in its length. the CI build workflow runs the Go tests with the
// toolchain pinned in .go-version, so the test runs there. the release workflows compile with that same pinned
// toolchain but do not run the Go tests.
func RequireIDNALabelLimit(t *testing.T) {
	t.Helper()
	v, _, _ := strings.Cut(runtime.Version(), " ")
	if !version.IsValid(v) {
		return // a development toolchain
	}
	fixed := "go1.27.5"
	if version.Compare(version.Lang(v), "go1.26") <= 0 {
		fixed = "go1.26.12"
	}
	if version.Compare(v, fixed) < 0 {
		t.Skipf("toolchain '%v' predates the IDNA label limit in '%v' (GO-2026-7051)", v, fixed)
	}
}
