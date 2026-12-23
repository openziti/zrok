package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/stretchr/testify/require"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// otlpCollector is a local OTLP receiver standing in for a share owner's telemetry collector.
// it records every export the share process sends to it, over OTLP/HTTP or OTLP/gRPC.
type otlpCollector struct {
	url          string
	mu           sync.Mutex
	requests     []string
	resources    []map[string]string
	spans        []*tracepb.Span
	metrics      []string
	metricPoints []int
	headers      map[string][]http.Header
	attempts     map[string]int
	// fault, when set, decides how the collector fails the given attempt (from 1) at a request.
	fault func(request string, attempt int) collectorFault
}

// collectorFault is a way for the collector to fail an export before recording it.
type collectorFault int

const (
	noFault collectorFault = iota
	// faultUnavailable refuses the export with a retryable status.
	faultUnavailable
	// faultDisconnect closes an OTLP/HTTP connection without answering.
	faultDisconnect
	// faultEndlessDelay refuses the export and asks for the longest retry delay there is.
	faultEndlessDelay
	// faultHang never answers.
	faultHang
)

// received records the headers of a request and returns the fault to answer it with.
func (c *otlpCollector) received(request string, header http.Header) collectorFault {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headers == nil {
		c.headers, c.attempts = make(map[string][]http.Header), make(map[string]int)
	}
	c.headers[request] = append(c.headers[request], header)
	c.attempts[request]++
	if c.fault == nil {
		return noFault
	}
	return c.fault(request, c.attempts[request])
}

// headersFor returns the headers of every attempt at request.
func (c *otlpCollector) headersFor(request string) []http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header(nil), c.headers[request]...)
}

// otlpRequests names what the collector records for a traces and a metrics export.
func otlpRequests(protocol string) (traces, metrics string) {
	if protocol == "grpc" {
		return "grpc:traces", "grpc:metrics"
	}
	return "/v1/traces", "/v1/metrics"
}

// newOtlpCollector starts an OTLP/HTTP collector; its url is the base endpoint.
func newOtlpCollector(t *testing.T) *otlpCollector {
	t.Helper()
	c := &otlpCollector{}
	srv := httptest.NewServer(http.HandlerFunc(c.serveHTTP))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

// newOtlpGrpcCollector starts an OTLP/gRPC collector; its url is 'http://' and the listener
// address, which the exporters read as a plaintext gRPC target.
func newOtlpGrpcCollector(t *testing.T) *otlpCollector {
	t.Helper()
	c := &otlpCollector{}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	c.serveGrpc(t, l)
	c.url = "http://" + l.Addr().String()
	return c
}

func (c *otlpCollector) serveGrpc(t *testing.T, l net.Listener) {
	t.Helper()
	srv := grpc.NewServer()
	collectortrace.RegisterTraceServiceServer(srv, grpcTraceService{c: c})
	collectormetrics.RegisterMetricsServiceServer(srv, grpcMetricsService{c: c})
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
}

// newCollectorFor starts a collector for an OTEL_EXPORTER_OTLP_PROTOCOL value.
func newCollectorFor(t *testing.T, protocol string) *otlpCollector {
	t.Helper()
	if protocol == "grpc" {
		return newOtlpGrpcCollector(t)
	}
	return newOtlpCollector(t)
}

// sniffingListener accepts TLS and plaintext connections on one address, and records which of
// the two each client opened with. a collector behind it receives telemetry either way, so a
// test can tell how an exporter connected rather than only that it failed.
type sniffingListener struct {
	net.Listener
	config     *tls.Config
	conns      chan net.Conn
	done       chan struct{}
	closeOnce  sync.Once
	mu         sync.Mutex
	transports map[string]int
}

// newSniffingCollector starts a collector behind a sniffingListener, and returns it with the
// file holding the certificate it presents. the collector's url has no scheme.
func newSniffingCollector(t *testing.T, protocol string) (*otlpCollector, *sniffingListener, string) {
	t.Helper()
	// httptest's own certificate names 127.0.0.1 and is in no trust store.
	certs := httptest.NewTLSServer(nil)
	certs.Close()
	certPath := filepath.Join(t.TempDir(), "collector.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate().Raw}), 0600))

	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := &sniffingListener{
		Listener:   inner,
		config:     &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{"http/1.1"}},
		conns:      make(chan net.Conn),
		done:       make(chan struct{}),
		transports: make(map[string]int),
	}
	if protocol == "grpc" {
		l.config.NextProtos = []string{"h2"}
	}
	go l.sniff()

	c := &otlpCollector{url: inner.Addr().String()}
	if protocol == "grpc" {
		c.serveGrpc(t, l)
	} else {
		srv := &http.Server{Handler: http.HandlerFunc(c.serveHTTP), ErrorLog: log.New(io.Discard, "", 0)}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
	return c, l, certPath
}

func (l *sniffingListener) sniff() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return
		}
		go func() {
			r := bufio.NewReader(conn)
			first, err := r.Peek(1)
			if err != nil {
				_ = conn.Close()
				return
			}
			var sniffed net.Conn = sniffedConn{Conn: conn, r: r}
			transport := "plaintext"
			// a TLS connection opens with a handshake record, type 22.
			if first[0] == 22 {
				transport = "tls"
				sniffed = tls.Server(sniffed, l.config)
			}
			l.mu.Lock()
			l.transports[transport]++
			l.mu.Unlock()
			select {
			case l.conns <- sniffed:
			case <-l.done:
				_ = conn.Close()
			}
		}()
	}
}

func (l *sniffingListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *sniffingListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// seen lists the transports clients have used.
func (l *sniffingListener) seen() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for transport := range l.transports {
		out = append(out, transport)
	}
	slices.Sort(out)
	return out
}

type sniffedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c sniffedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// grpcFault records a gRPC request, and returns the error for the fault it should meet.
func (c *otlpCollector) grpcFault(ctx context.Context, request string) error {
	header := make(http.Header)
	md, _ := metadata.FromIncomingContext(ctx)
	for k, vs := range md {
		header[http.CanonicalHeaderKey(k)] = vs
	}
	switch fault := c.received(request, header); fault {
	case noFault:
		return nil
	case faultUnavailable:
		return status.Error(codes.Unavailable, "collector unavailable")
	case faultEndlessDelay:
		st, err := status.New(codes.Unavailable, "collector throttled").
			WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(math.MaxInt64)})
		if err != nil {
			return err
		}
		return st.Err()
	case faultHang:
		<-ctx.Done()
		return ctx.Err()
	default:
		return status.Errorf(codes.Internal, "no gRPC form of fault %d", fault)
	}
}

type grpcTraceService struct {
	collectortrace.UnimplementedTraceServiceServer
	c *otlpCollector
}

func (s grpcTraceService) Export(ctx context.Context, req *collectortrace.ExportTraceServiceRequest) (*collectortrace.ExportTraceServiceResponse, error) {
	if err := s.c.grpcFault(ctx, "grpc:traces"); err != nil {
		return nil, err
	}
	s.c.recordTraces("grpc:traces", req)
	return &collectortrace.ExportTraceServiceResponse{}, nil
}

type grpcMetricsService struct {
	collectormetrics.UnimplementedMetricsServiceServer
	c *otlpCollector
}

func (s grpcMetricsService) Export(ctx context.Context, req *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
	if err := s.c.grpcFault(ctx, "grpc:metrics"); err != nil {
		return nil, err
	}
	s.c.recordMetrics("grpc:metrics", req)
	return &collectormetrics.ExportMetricsServiceResponse{}, nil
}

func (c *otlpCollector) recordTraces(request string, req *collectortrace.ExportTraceServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, request)
	for _, rs := range req.ResourceSpans {
		c.resources = append(c.resources, stringAttributes(rs.GetResource().GetAttributes()))
		for _, ss := range rs.ScopeSpans {
			c.spans = append(c.spans, ss.Spans...)
		}
	}
}

func (c *otlpCollector) recordMetrics(request string, req *collectormetrics.ExportMetricsServiceRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, request)
	points := 0
	for _, rm := range req.ResourceMetrics {
		c.resources = append(c.resources, stringAttributes(rm.GetResource().GetAttributes()))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				c.metrics = append(c.metrics, m.Name)
				points += len(m.GetSum().GetDataPoints()) + len(m.GetGauge().GetDataPoints()) +
					len(m.GetHistogram().GetDataPoints()) + len(m.GetExponentialHistogram().GetDataPoints()) +
					len(m.GetSummary().GetDataPoints())
			}
		}
	}
	c.metricPoints = append(c.metricPoints, points)
}

func (c *otlpCollector) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = zr
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch c.received(r.URL.Path, r.Header.Clone()) {
	case noFault:
	case faultUnavailable:
		http.Error(w, "collector unavailable", http.StatusServiceUnavailable)
		return
	case faultDisconnect:
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	case faultEndlessDelay:
		// the most seconds a time.Duration can hold, plus one.
		w.Header().Set("Retry-After", fmt.Sprint(math.MaxInt64/int64(time.Second)+1))
		http.Error(w, "collector throttled", http.StatusServiceUnavailable)
		return
	case faultHang:
		<-r.Context().Done()
		return
	}

	var resp proto.Message
	switch r.URL.Path {
	case "/v1/traces":
		req := &collectortrace.ExportTraceServiceRequest{}
		if err := proto.Unmarshal(raw, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.recordTraces(r.URL.Path, req)
		resp = &collectortrace.ExportTraceServiceResponse{}
	case "/v1/metrics":
		req := &collectormetrics.ExportMetricsServiceRequest{}
		if err := proto.Unmarshal(raw, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.recordMetrics(r.URL.Path, req)
		resp = &collectormetrics.ExportMetricsServiceResponse{}
	default:
		c.mu.Lock()
		c.requests = append(c.requests, r.URL.Path)
		c.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	out, err := proto.Marshal(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(out)
}

func (c *otlpCollector) pointsPerRequest() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.metricPoints...)
}

func (c *otlpCollector) snapshot() (requests []string, spans []*tracepb.Span, metrics []string, resources []map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...), append([]*tracepb.Span(nil), c.spans...),
		append([]string(nil), c.metrics...), append([]map[string]string(nil), c.resources...)
}

// spanFor returns the exported server span belonging to traceID.
func (c *otlpCollector) spanFor(t *testing.T, traceID string) *tracepb.Span {
	t.Helper()
	_, spans, _, _ := c.snapshot()
	for _, s := range spans {
		if hex.EncodeToString(s.TraceId) == traceID {
			return s
		}
	}
	t.Fatalf("no exported span for trace '%s' among %d spans", traceID, len(spans))
	return nil
}

func stringAttributes(kvs []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		if sv, ok := kv.GetValue().GetValue().(*commonpb.AnyValue_StringValue); ok {
			out[kv.Key] = sv.StringValue
		}
	}
	return out
}

// isolateTelemetryEnv clears every OTEL_ variable inherited from the developer or CI
// environment, then points the share process's exporters at the local collector. caddy's
// 'tracing' directive and 'metrics { otlp }' option configure their exporters only from the
// environment. the batch delay and export interval are long so that telemetry reaches the
// collector only when the backend stops and flushes its providers.
func isolateTelemetryEnv(t *testing.T, collectorURL string, settings map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "")
			require.NoError(t, os.Unsetenv(k))
		}
	}
	base := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": collectorURL,
		"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf",
		"OTEL_EXPORTER_OTLP_TIMEOUT":  "5000",
		"OTEL_TRACES_EXPORTER":        "otlp",
		"OTEL_METRICS_EXPORTER":       "otlp",
		"OTEL_LOGS_EXPORTER":          "none",
		"OTEL_PROPAGATORS":            "tracecontext,baggage",
		"OTEL_BSP_SCHEDULE_DELAY":     "60000",
		"OTEL_METRIC_EXPORT_INTERVAL": "60000",
	}
	for k, v := range settings {
		base[k] = v
	}
	for k, v := range base {
		t.Setenv(k, v)
	}
}

// stopFlushing stops the backend, which shuts down caddy's tracer and meter providers and
// delivers whatever they still hold. it fails rather than hangs if delivery stalls.
func stopFlushing(t *testing.T, backend *CaddyfileBackend) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- backend.Stop() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("backend did not stop within 30s")
	}
}

// tracedGet sends a request carrying a W3C trace context and returns the response body.
func tracedGet(t *testing.T, client *http.Client, url, traceID, parentID string, header http.Header) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	for k, vs := range header {
		req.Header[k] = vs
	}
	req.Header.Set("traceparent", fmt.Sprintf("00-%s-%s-01", traceID, parentID))
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	return string(body)
}

func spanAttribute(s *tracepb.Span, key string) (string, bool) {
	v, ok := stringAttributes(s.Attributes)[key]
	return v, ok
}

func spanAttributeValue(s *tracepb.Span, key string) *commonpb.AnyValue {
	for _, kv := range s.Attributes {
		if kv.Key == key {
			return kv.Value
		}
	}
	return nil
}

// TestCaddyfileBackendExportsTraces covers caddy's 'tracing' directive in a share owner's
// Caddyfile. the directive builds a go.opentelemetry.io/otel/sdk tracer provider whose span
// exporter, propagators and limits come from the OTEL_ environment of the share process. the
// span records attributes taken from the request, so their values come from remote clients.
func TestCaddyfileBackendExportsTraces(t *testing.T) {
	var upstreamMu sync.Mutex
	var upstreamTraceparents []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamMu.Lock()
		upstreamTraceparents = append(upstreamTraceparents, r.Header.Get("traceparent"))
		upstreamMu.Unlock()
		_, _ = io.WriteString(w, "upstream")
	}))
	t.Cleanup(upstream.Close)

	site := fmt.Sprintf(`	tracing {
		span zrok-share
		span_attributes {
			probe {http.request.header.X-Probe}
		}
	}
	reverse_proxy %s
`, strings.TrimPrefix(upstream.URL, "http://"))
	client := &http.Client{Timeout: 10 * time.Second}

	t.Run("export and propagation", func(t *testing.T) {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, nil)
		upstreamMu.Lock()
		upstreamTraceparents = nil
		upstreamMu.Unlock()
		base, backend := startCaddyfileBackend(t, "", site)

		probes := []struct{ traceID, value string }{
			{randomHex(16), "plain ascii probe"},
			{randomHex(16), "zrok ✓ ünïcödé 共有"},
		}
		parentID := randomHex(8)
		for _, p := range probes {
			require.Equal(t, "upstream", tracedGet(t, client, base+"/path", p.traceID, parentID, http.Header{"X-Probe": {p.value}}))
		}

		// spans wait in the batch processor until the provider shuts down.
		requests, _, _, _ := collector.snapshot()
		require.Empty(t, requests, "nothing is exported before the batch delay or shutdown")
		stopFlushing(t, backend)

		_, spans, _, resources := collector.snapshot()
		require.Len(t, spans, len(probes))
		require.NotEmpty(t, resources)
		require.Equal(t, "Caddy", resources[0]["webengine.name"])

		upstreamMu.Lock()
		forwarded := append([]string(nil), upstreamTraceparents...)
		upstreamMu.Unlock()
		require.Len(t, forwarded, len(probes))
		for i, p := range probes {
			s := collector.spanFor(t, p.traceID)
			require.Equal(t, "zrok-share", s.Name)
			require.Equal(t, tracepb.Span_SPAN_KIND_SERVER, s.Kind)
			require.Equal(t, parentID, hex.EncodeToString(s.ParentSpanId), "the incoming trace context is the span's parent")
			v, ok := spanAttribute(s, "probe")
			require.True(t, ok)
			require.Equal(t, p.value, v)
			// the upstream sees the share's span as its parent.
			require.Equal(t, fmt.Sprintf("00-%s-%s-01", p.traceID, hex.EncodeToString(s.SpanId)), forwarded[i])
		}
	})

	t.Run("attribute value length limit", func(t *testing.T) {
		const limit = 8
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT": fmt.Sprint(limit)})
		base, backend := startCaddyfileBackend(t, "", site)

		replacement := strings.Repeat("�", 1000)
		cases := []struct {
			name, value, want string
		}{
			{"ascii", strings.Repeat("B", 20), strings.Repeat("B", limit)},
			{"unicode", "ünïcödé-şhårę", "ünïcödé-"},
			{"within limit", "short", "short"},
			// GHSA-q7gw-24fr-5p69: valid U+FFFD runes were not counted, so these values were
			// kept whole whatever the configured limit.
			{"replacement characters", replacement, strings.Repeat("�", limit)},
			{"replacement characters then ascii", strings.Repeat("�", 100) + "AAAAAA", strings.Repeat("�", limit)},
		}
		traceIDs := make([]string, len(cases))
		for i, tc := range cases {
			traceIDs[i] = randomHex(16)
			tracedGet(t, client, base+"/limit", traceIDs[i], randomHex(8), http.Header{"X-Probe": {tc.value}})
		}
		// otelhttp records the user agent the client sent.
		uaTrace := randomHex(16)
		tracedGet(t, client, base+"/limit", uaTrace, randomHex(8), http.Header{"User-Agent": {replacement}, "X-Probe": {"ua"}})
		stopFlushing(t, backend)

		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				v, ok := spanAttribute(collector.spanFor(t, traceIDs[i]), "probe")
				require.True(t, ok)
				require.True(t, utf8.ValidString(v))
				require.LessOrEqual(t, utf8.RuneCountInString(v), limit)
				require.Equal(t, tc.want, v, "stored %d runes / %d bytes", utf8.RuneCountInString(v), len(v))
			})
		}
		t.Run("user agent", func(t *testing.T) {
			v, ok := spanAttribute(collector.spanFor(t, uaTrace), "user_agent.original")
			require.True(t, ok)
			require.LessOrEqual(t, utf8.RuneCountInString(v), limit)
			require.Equal(t, strings.Repeat("�", limit), v, "stored %d runes / %d bytes", utf8.RuneCountInString(v), len(v))
		})
	})

	// before OpenTelemetry v1.47.0 an empty sampler setting was reported as an unsupported
	// sampler; it now counts as unset. either way the default sampler applies.
	t.Run("empty sampler settings", func(t *testing.T) {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_TRACES_SAMPLER": "", "OTEL_TRACES_SAMPLER_ARG": ""})
		base, backend := startCaddyfileBackend(t, "", site)
		traceID := randomHex(16)
		require.Equal(t, "upstream", tracedGet(t, client, base+"/sampled", traceID, randomHex(8), http.Header{"X-Probe": {"sampled"}}))
		stopFlushing(t, backend)
		v, ok := spanAttribute(collector.spanFor(t, traceID), "probe")
		require.True(t, ok)
		require.Equal(t, "sampled", v)
	})

	// OpenTelemetry v1.48.0 falls back to the default for a batch span processor size that is
	// not positive. before, a negative queue size stopped the share when it built the processor.
	t.Run("non-positive batch sizes", func(t *testing.T) {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_BSP_MAX_QUEUE_SIZE": "-1", "OTEL_BSP_MAX_EXPORT_BATCH_SIZE": "0"})
		base, backend := startCaddyfileBackend(t, "", site)
		traceID := randomHex(16)
		require.Equal(t, "upstream", tracedGet(t, client, base+"/queued", traceID, randomHex(8), http.Header{"X-Probe": {"queued"}}))
		stopFlushing(t, backend)
		v, ok := spanAttribute(collector.spanFor(t, traceID), "probe")
		require.True(t, ok)
		require.Equal(t, "queued", v)
	})

	t.Run("exporter disabled", func(t *testing.T) {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_TRACES_EXPORTER": "none"})
		base, backend := startCaddyfileBackend(t, "", site)
		require.Equal(t, "upstream", tracedGet(t, client, base+"/off", randomHex(16), randomHex(8), http.Header{"X-Probe": {"off"}}))
		stopFlushing(t, backend)
		requests, _, _, _ := collector.snapshot()
		require.Empty(t, requests)
	})
}

// TestCaddyfileBackendExportsInvalidUTF8 covers a span attribute holding invalid UTF-8, which
// a client controls through request headers on a traced share. protobuf strings must be valid
// UTF-8, so the exporter has to carry such a value without failing the batch it shares with
// ordinary spans (GHSA-49pp-h3pg-v763).
func TestCaddyfileBackendExportsInvalidUTF8(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, nil)
		exportsInvalidUTF8(t, collector)
	})
	t.Run("grpc", func(t *testing.T) {
		collector := newOtlpGrpcCollector(t)
		isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"})
		exportsInvalidUTF8(t, collector)
	})
}

func exportsInvalidUTF8(t *testing.T, collector *otlpCollector) {
	base, backend := startCaddyfileBackend(t, "", `	tracing {
		span_attributes {
			probe {http.request.header.X-Probe}
		}
	}
	respond "traced" 200
`)
	client := &http.Client{Timeout: 10 * time.Second}

	malformed := "ok\xffbad\xfe"
	before, bad, after := randomHex(16), randomHex(16), randomHex(16)
	tracedGet(t, client, base+"/", before, randomHex(8), http.Header{"X-Probe": {"before"}})
	tracedGet(t, client, base+"/", bad, randomHex(8), http.Header{"X-Probe": {malformed}, "User-Agent": {"agent\xfe"}})
	tracedGet(t, client, base+"/", after, randomHex(8), http.Header{"X-Probe": {"after"}})
	// all three spans wait in one batch until the backend stops.
	stopFlushing(t, backend)

	requests, spans, _, _ := collector.snapshot()
	require.NotEmpty(t, requests, "the batch reached the collector")
	require.Len(t, spans, 3)
	for id, want := range map[string]string{before: "before", after: "after"} {
		v, ok := spanAttribute(collector.spanFor(t, id), "probe")
		require.True(t, ok)
		require.Equal(t, want, v)
	}
	s := collector.spanFor(t, bad)
	for key, want := range map[string]string{"probe": malformed, "user_agent.original": "agent\xfe"} {
		v := spanAttributeValue(s, key)
		require.NotNil(t, v, key)
		// the value arrives unchanged, as bytes rather than a string.
		require.Equal(t, []byte(want), v.GetBytesValue(), fmt.Sprintf("%s: %v", key, v))
	}
}

// TestCaddyfileBackendWithoutTelemetry checks that a Caddyfile with no 'tracing' directive and
// no 'metrics' option sends nothing, even when the share process has an OTLP endpoint in its
// environment.
func TestCaddyfileBackendWithoutTelemetry(t *testing.T) {
	collector := newOtlpCollector(t)
	isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_BSP_SCHEDULE_DELAY": "10", "OTEL_METRIC_EXPORT_INTERVAL": "10"})
	base, backend := startCaddyfileBackend(t, "", "\trespond \"plain\" 200\n")
	client := &http.Client{Timeout: 10 * time.Second}
	for i := 0; i < 3; i++ {
		require.Equal(t, "plain", tracedGet(t, client, base+"/", randomHex(16), randomHex(8), nil))
	}
	time.Sleep(200 * time.Millisecond)
	stopFlushing(t, backend)
	requests, _, _, _ := collector.snapshot()
	require.Empty(t, requests)
}

// TestCaddyfileBackendExportsOtlpMetrics covers the 'metrics { otlp }' global option. caddy
// bridges its prometheus registry into a go.opentelemetry.io/otel/sdk/metric meter provider and
// pushes it to the collector, and still serves the same registry to a scrape.
func TestCaddyfileBackendExportsOtlpMetrics(t *testing.T) {
	collector := newOtlpCollector(t)
	isolateTelemetryEnv(t, collector.url, nil)
	base, backend := startCaddyfileBackend(t, "\tmetrics {\n\t\totlp\n\t}\n", `	handle /metrics {
		metrics
	}
	handle {
		respond "metered" 200
	}
`)
	client := &http.Client{Timeout: 10 * time.Second}
	for i := 0; i < 3; i++ {
		resp, err := client.Get(base + "/")
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	resp, err := client.Get(base + "/metrics")
	require.NoError(t, err)
	scrape, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(scrape), "caddy_http_requests_total")

	requests, _, _, _ := collector.snapshot()
	require.Empty(t, requests, "nothing is pushed before the export interval or shutdown")
	stopFlushing(t, backend)

	requests, _, metrics, resources := collector.snapshot()
	require.Contains(t, requests, "/v1/metrics")
	require.NotContains(t, requests, "/v1/traces")
	require.NotEmpty(t, resources)
	require.Equal(t, "Caddy", resources[0]["webengine.name"])
	found := false
	for _, m := range metrics {
		if strings.HasPrefix(m, "caddy_http_requests") {
			found = true
		}
	}
	require.True(t, found, "pushed metrics include caddy's request counter: %v", metrics)
	require.True(t, bytes.Contains(scrape, []byte("# TYPE")))
}

// tracedMeteredSite is a Caddyfile site with both a 'tracing' directive and a metrics endpoint;
// startCaddyfileBackend's global options turn on 'metrics { otlp }' alongside it.
const tracedMeteredSite = `	tracing {
		span_attributes {
			probe {http.request.header.X-Probe}
		}
	}
	handle /metrics {
		metrics
	}
	handle {
		respond "traced" 200
	}
`

// TestCaddyfileBackendOtlpGrpcEndpoints covers OTLP/gRPC export configured from the
// environment. since OpenTelemetry v1.47.0 the gRPC exporters take only the host and port of
// an http:// or https:// endpoint, from the shared OTEL_EXPORTER_OTLP_ENDPOINT or from the
// signal-specific variables; before, the path was appended to the gRPC target and no
// telemetry was delivered.
func TestCaddyfileBackendOtlpGrpcEndpoints(t *testing.T) {
	client := &http.Client{Timeout: 10 * time.Second}
	for _, tc := range []struct {
		name     string
		settings func(url string) map[string]string
	}{
		{"shared endpoint", func(url string) map[string]string {
			return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": url + "/collector/otlp"}
		}},
		{"signal endpoints", func(url string) map[string]string {
			return map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":         "http://127.0.0.1:1",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  url + "/collector/traces",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": url + "/collector/metrics",
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := newOtlpGrpcCollector(t)
			settings := tc.settings(collector.url)
			settings["OTEL_EXPORTER_OTLP_PROTOCOL"] = "grpc"
			isolateTelemetryEnv(t, collector.url, settings)
			base, backend := startCaddyfileBackend(t, "\tmetrics {\n\t\totlp\n\t}\n", tracedMeteredSite)
			traceID := randomHex(16)
			require.Equal(t, "traced", tracedGet(t, client, base+"/", traceID, randomHex(8), http.Header{"X-Probe": {"over grpc"}}))
			stopFlushing(t, backend)

			requests, _, metrics, _ := collector.snapshot()
			require.Contains(t, requests, "grpc:traces")
			require.Contains(t, requests, "grpc:metrics")
			require.NotEmpty(t, metrics)
			v, ok := spanAttribute(collector.spanFor(t, traceID), "probe")
			require.True(t, ok)
			require.Equal(t, "over grpc", v)
		})
	}
}

// TestCaddyfileBackendMetricExportBatchSize covers the settings that split a metrics push into
// requests. the experimental OTEL_GO_X_METRIC_EXPORT_BATCH_SIZE was removed in OpenTelemetry
// v1.47.0, so every push is sent whole; OTEL_METRIC_EXPORT_MAX_BATCH_SIZE, read by the v1.48.0
// periodic reader, splits it into requests of at most that many data points.
func TestCaddyfileBackendMetricExportBatchSize(t *testing.T) {
	pushPoints := func(t *testing.T, settings map[string]string) []int {
		collector := newOtlpCollector(t)
		isolateTelemetryEnv(t, collector.url, settings)
		base, backend := startCaddyfileBackend(t, "\tmetrics {\n\t\totlp\n\t}\n", tracedMeteredSite)
		client := &http.Client{Timeout: 10 * time.Second}
		for i := 0; i < 3; i++ {
			tracedGet(t, client, base+"/", randomHex(16), randomHex(8), nil)
		}
		stopFlushing(t, backend)
		points := collector.pointsPerRequest()
		require.NotEmpty(t, points)
		return points
	}

	t.Run("experimental setting ignored", func(t *testing.T) {
		points := pushPoints(t, map[string]string{"OTEL_GO_X_METRIC_EXPORT_BATCH_SIZE": "1"})
		require.Greater(t, slices.Max(points), 1, "data points per metrics request: %v", points)
	})

	t.Run("maximum batch size", func(t *testing.T) {
		points := pushPoints(t, map[string]string{"OTEL_METRIC_EXPORT_MAX_BATCH_SIZE": "1"})
		require.Greater(t, len(points), 1, "data points per metrics request: %v", points)
		require.Equal(t, 1, slices.Max(points), "data points per metrics request: %v", points)
	})
}

const otlpMetricsOption = "\tmetrics {\n\t\totlp\n\t}\n"

// telemetryShareEnv marks the copy of the test binary that runs a share for telemetryShare.
const telemetryShareEnv = "ZROK_TEST_TELEMETRY_SHARE"

// telemetryShare runs a traced and metered Caddyfile share in a process of its own, with this
// process's environment, and returns everything it wrote: standard output, standard error and
// caddy's log. OpenTelemetry holds on to the standard error it found when it was initialized,
// so what it reports as a share starts can be captured only from outside. the calling test has
// to start with runTelemetryShare.
func telemetryShare(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()[:strings.IndexAny(t.Name()+"/", "/")]+"$", "-test.v")
	cmd.Env = append(os.Environ(), telemetryShareEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "telemetry share served", "the share process ran a share")
	return string(out)
}

// runTelemetryShare runs the share when the process is the one telemetryShare started, and
// reports whether it was.
func runTelemetryShare(t *testing.T) bool {
	t.Helper()
	if os.Getenv(telemetryShareEnv) == "" {
		return false
	}
	base, backend := startCaddyfileBackend(t, otlpMetricsOption, tracedMeteredSite)
	client := &http.Client{Timeout: 10 * time.Second}
	require.Equal(t, "traced", tracedGet(t, client, base+"/", randomHex(16), randomHex(8), http.Header{"X-Probe": {"own process"}}))
	stopFlushing(t, backend)
	caddyLog, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "caddy.log"))
	require.NoError(t, err)
	fmt.Printf("telemetry share served\n%s\n", caddyLog)
	return true
}

// TestCaddyfileBackendRedactsTelemetryDiagnostics covers what a share reports about OTLP
// settings it cannot use. a header, an endpoint or a mistyped setting can hold a credential,
// and before OpenTelemetry v1.48.0 the exporters repeated the malformed part on the share's
// standard error (GHSA-g3pw-h497-xqr9). the well-formed entries beside it have to survive.
func TestCaddyfileBackendRedactsTelemetryDiagnostics(t *testing.T) {
	if runTelemetryShare(t) {
		return
	}

	// every malformed part carries one of the sentinels.
	sentinels := []string{"sentinel-no-equals", "sentinel-bad name", "sentinel-escape", "sentinel-password", "sentinel-path", "sentinel-timeout"}
	const headers = "authorization=Basic%20c3ludGhldGljOnZhbHVl%3D%3D" +
		",sentinel-no-equals" +
		",sentinel-bad name=value" +
		",x-escape=sentinel-escape%zz" +
		", x-plain = plain value "
	const badEndpoint = "http://user:sentinel-password@127.0.0.1/sentinel-path%zz"
	const badTimeout = "sentinel-timeout"

	for _, protocol := range []string{"http/protobuf", "grpc"} {
		traces, metrics := otlpRequests(protocol)
		signalEndpoint := func(url, request string) string {
			if protocol == "grpc" {
				return url
			}
			return url + request
		}
		for _, tc := range []struct {
			name      string
			variables []string
			settings  func(url string) map[string]string
		}{
			// the valid endpoints keep the exporters off their default, localhost.
			{"shared settings", []string{"OTEL_EXPORTER_OTLP_"}, func(url string) map[string]string {
				return map[string]string{
					"OTEL_EXPORTER_OTLP_HEADERS":          headers,
					"OTEL_EXPORTER_OTLP_TIMEOUT":          badTimeout,
					"OTEL_EXPORTER_OTLP_ENDPOINT":         badEndpoint,
					"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  signalEndpoint(url, traces),
					"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": signalEndpoint(url, metrics),
				}
			}},
			{"signal settings", []string{"OTEL_EXPORTER_OTLP_TRACES_", "OTEL_EXPORTER_OTLP_METRICS_"}, func(url string) map[string]string {
				return map[string]string{
					"OTEL_EXPORTER_OTLP_HEADERS":          "authorization=overridden",
					"OTEL_EXPORTER_OTLP_TRACES_HEADERS":   headers,
					"OTEL_EXPORTER_OTLP_METRICS_HEADERS":  headers,
					"OTEL_EXPORTER_OTLP_TRACES_TIMEOUT":   badTimeout,
					"OTEL_EXPORTER_OTLP_METRICS_TIMEOUT":  badTimeout,
					"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  badEndpoint,
					"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": badEndpoint,
				}
			}},
		} {
			t.Run(protocol+" "+tc.name, func(t *testing.T) {
				collector := newCollectorFor(t, protocol)
				settings := tc.settings(collector.url)
				settings["OTEL_EXPORTER_OTLP_PROTOCOL"] = protocol
				isolateTelemetryEnv(t, collector.url, settings)
				output := telemetryShare(t)

				for _, request := range []string{traces, metrics} {
					received := collector.headersFor(request)
					require.NotEmpty(t, received, request)
					for _, h := range received {
						require.Equal(t, []string{"Basic c3ludGhldGljOnZhbHVl=="}, h.Values("Authorization"), request)
						require.Equal(t, []string{"plain value"}, h.Values("X-Plain"), request)
						require.Empty(t, h.Values("X-Escape"), request)
					}
				}
				var repeated []string
				for _, sentinel := range sentinels {
					if strings.Contains(output, sentinel) {
						repeated = append(repeated, sentinel)
					}
				}
				require.Empty(t, repeated, "the share repeats part of a malformed setting")
				// the share still says which setting is wrong.
				for _, variable := range tc.variables {
					for _, setting := range []string{"HEADERS", "ENDPOINT", "TIMEOUT"} {
						require.Contains(t, output, variable+setting)
					}
				}
			})
		}
	}
}

// recordedStart keeps the error of a share that does not start, for the test to inspect.
type recordedStart struct {
	*CaddyfileBackend
	err error
}

func (b *recordedStart) Run() error {
	b.err = b.CaddyfileBackend.Run()
	return nil
}

// TestCaddyfileBackendOtlpEndpointScheme covers an endpoint whose scheme contradicts the
// INSECURE setting beside it. since OpenTelemetry v1.48.0 the scheme decides: 'https' is sent
// over verified TLS, and 'http' in plaintext. before, the INSECURE setting did.
func TestCaddyfileBackendOtlpEndpointScheme(t *testing.T) {
	const prefix = "OTEL_EXPORTER_OTLP_"
	client := &http.Client{Timeout: 10 * time.Second}
	type schemeCase struct {
		name, scheme, insecure string
		trusted, delivered     bool
		transport              string
	}

	// each signal arrived, and every request for it carried the configured authorization header.
	requireDelivered := func(t *testing.T, collector *otlpCollector, requests ...string) {
		t.Helper()
		received, _, _, _ := collector.snapshot()
		for _, request := range requests {
			require.Contains(t, received, request)
			headers := collector.headersFor(request)
			require.NotEmpty(t, headers)
			for _, h := range headers {
				require.Equal(t, []string{"synthetic"}, h.Values("Authorization"), request)
			}
		}
	}

	for _, protocol := range []string{"http/protobuf", "grpc"} {
		traces, metrics := otlpRequests(protocol)
		cases := []schemeCase{
			{"https over insecure", "https", "true", true, true, "tls"},
			{"https with an untrusted certificate", "https", "true", false, false, "tls"},
			{"http over secure", "http", "false", false, true, "plaintext"},
		}
		if protocol == "grpc" {
			// a certificate selects TLS over gRPC whatever the scheme says. over OTLP/HTTP the same
			// settings stop the share from starting, which is covered below.
			cases = append(cases, schemeCase{"http with a trusted certificate", "http", "false", true, true, "tls"})
		}
		for _, scope := range []struct {
			name string
			// settings gives scheme and insecure to the collector at addr. cert is empty or a CA file.
			settings func(addr, scheme, insecure, cert string) map[string]string
		}{
			{"shared settings", func(addr, scheme, insecure, cert string) map[string]string {
				return map[string]string{
					prefix + "ENDPOINT":    scheme + "://" + addr,
					prefix + "INSECURE":    insecure,
					prefix + "CERTIFICATE": cert,
				}
			}},
			{"shared endpoint and signal insecure", func(addr, scheme, insecure, cert string) map[string]string {
				return map[string]string{
					prefix + "ENDPOINT":            scheme + "://" + addr,
					prefix + "TRACES_INSECURE":     insecure,
					prefix + "METRICS_INSECURE":    insecure,
					prefix + "TRACES_CERTIFICATE":  cert,
					prefix + "METRICS_CERTIFICATE": cert,
				}
			}},
			// the shared endpoint has the other scheme and answers nothing.
			{"signal settings", func(addr, scheme, insecure, cert string) map[string]string {
				other := map[string]string{"http": "https", "https": "http"}[scheme]
				tracesPath, metricsPath := "/v1/traces", "/v1/metrics"
				return map[string]string{
					prefix + "ENDPOINT":            other + "://127.0.0.1:1",
					prefix + "TRACES_ENDPOINT":     scheme + "://" + addr + tracesPath,
					prefix + "METRICS_ENDPOINT":    scheme + "://" + addr + metricsPath,
					prefix + "TRACES_INSECURE":     insecure,
					prefix + "METRICS_INSECURE":    insecure,
					prefix + "TRACES_CERTIFICATE":  cert,
					prefix + "METRICS_CERTIFICATE": cert,
				}
			}},
		} {
			for _, tc := range cases {
				t.Run(protocol+" "+scope.name+"/"+tc.name, func(t *testing.T) {
					collector, listener, cert := newSniffingCollector(t, protocol)
					if !tc.trusted {
						cert = ""
					}
					settings := scope.settings(collector.url, tc.scheme, tc.insecure, cert)
					settings[prefix+"PROTOCOL"] = protocol
					settings[prefix+"HEADERS"] = "authorization=synthetic"
					if !tc.delivered {
						// gRPC keeps trying a connection that fails verification.
						settings[prefix+"TIMEOUT"] = "500"
					}
					isolateTelemetryEnv(t, "", settings)
					base, backend := startCaddyfileBackend(t, otlpMetricsOption, tracedMeteredSite)
					traceID := randomHex(16)
					require.Equal(t, "traced", tracedGet(t, client, base+"/", traceID, randomHex(8), http.Header{"X-Probe": {tc.name}}))
					stopFlushing(t, backend)

					require.Equal(t, []string{tc.transport}, listener.seen())
					requests, _, _, _ := collector.snapshot()
					if !tc.delivered {
						require.Empty(t, requests)
						require.Empty(t, collector.headersFor(traces), "headers stay off an unverified connection")
						require.Empty(t, collector.headersFor(metrics), "headers stay off an unverified connection")
						return
					}
					requireDelivered(t, collector, traces, metrics)
					v, ok := spanAttribute(collector.spanFor(t, traceID), "probe")
					require.True(t, ok)
					require.Equal(t, tc.name, v)
				})
			}
		}
	}

	// a certificate beside a plaintext endpoint is a contradiction over OTLP/HTTP, and the share
	// does not start. before, 'INSECURE=false' made such an endpoint a TLS one.
	for signal, site := range map[string]struct{ options, body string }{
		"traces":  {"", tracedMeteredSite},
		"metrics": {otlpMetricsOption, "\trespond \"metered\" 200\n"},
	} {
		t.Run("http/protobuf with a certificate for a plaintext endpoint/"+signal, func(t *testing.T) {
			collector, listener, cert := newSniffingCollector(t, "http/protobuf")
			isolateTelemetryEnv(t, "", map[string]string{
				prefix + "ENDPOINT":    "http://" + collector.url,
				prefix + "INSECURE":    "false",
				prefix + "CERTIFICATE": cert,
			})
			share := &recordedStart{}
			caddyfiletest.Run(t, func(path string) (caddyfiletest.Backend, error) {
				var err error
				share.CaddyfileBackend, err = newCaddyfileTestBackend(path)
				return share, err
			}, "http://"+freeLoopbackAddr(t), "127.0.0.1", site.options, site.body)
			require.ErrorContains(t, share.err, "insecure HTTP endpoint cannot use TLS client configuration")
			require.Empty(t, listener.seen())
		})
	}

	// a gRPC endpoint without a scheme still follows the INSECURE setting.
	for insecure, transport := range map[string]string{"true": "plaintext", "false": "tls"} {
		t.Run("grpc without a scheme/insecure "+insecure, func(t *testing.T) {
			collector, listener, cert := newSniffingCollector(t, "grpc")
			settings := map[string]string{
				prefix + "PROTOCOL": "grpc",
				prefix + "ENDPOINT": "//" + collector.url,
				prefix + "INSECURE": insecure,
				prefix + "HEADERS":  "authorization=synthetic",
			}
			if insecure == "false" {
				settings[prefix+"CERTIFICATE"] = cert
			}
			isolateTelemetryEnv(t, "", settings)
			base, backend := startCaddyfileBackend(t, otlpMetricsOption, tracedMeteredSite)
			traceID := randomHex(16)
			tracedGet(t, client, base+"/", traceID, randomHex(8), nil)
			stopFlushing(t, backend)
			require.Equal(t, []string{transport}, listener.seen())
			traces, metrics := otlpRequests("grpc")
			requireDelivered(t, collector, traces, metrics)
			collector.spanFor(t, traceID)
		})
	}
}

// TestCaddyfileBackendRetriesTelemetry covers a collector that fails the first export of each
// signal and then recovers. the exporters wait between 2.5 and 7.5 seconds before they retry,
// and nothing in the environment shortens that, so each run covers two exporters at once.
func TestCaddyfileBackendRetriesTelemetry(t *testing.T) {
	for _, tc := range []struct {
		tracesProtocol, metricsProtocol string
		tracesFault                     collectorFault
	}{
		// before OpenTelemetry v1.48.0 a dropped connection lost the batch.
		{"http/protobuf", "grpc", faultDisconnect},
		{"grpc", "http/protobuf", faultUnavailable},
	} {
		t.Run("traces over "+tc.tracesProtocol+" and metrics over "+tc.metricsProtocol, func(t *testing.T) {
			traceCollector, metricCollector := newCollectorFor(t, tc.tracesProtocol), newCollectorFor(t, tc.metricsProtocol)
			failFirst := func(fault collectorFault) func(string, int) collectorFault {
				return func(_ string, attempt int) collectorFault {
					if attempt == 1 {
						return fault
					}
					return noFault
				}
			}
			traceCollector.fault, metricCollector.fault = failFirst(tc.tracesFault), failFirst(faultUnavailable)
			traces, _ := otlpRequests(tc.tracesProtocol)
			_, metrics := otlpRequests(tc.metricsProtocol)
			tracesEndpoint, metricsEndpoint := traceCollector.url, metricCollector.url
			if tc.tracesProtocol == "http/protobuf" {
				tracesEndpoint += traces
			} else {
				metricsEndpoint += metrics
			}
			isolateTelemetryEnv(t, "http://127.0.0.1:1", map[string]string{
				"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL":  tc.tracesProtocol,
				"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL": tc.metricsProtocol,
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  tracesEndpoint,
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": metricsEndpoint,
				"OTEL_EXPORTER_OTLP_TIMEOUT":          "20000",
				"OTEL_BSP_SCHEDULE_DELAY":             "10",
				"OTEL_METRIC_EXPORT_INTERVAL":         "100",
			})
			base, backend := startCaddyfileBackend(t, otlpMetricsOption, tracedMeteredSite)
			traceID := randomHex(16)
			client := &http.Client{Timeout: 10 * time.Second}
			tracedGet(t, client, base+"/", traceID, randomHex(8), http.Header{"X-Probe": {"retried"}})
			// the share keeps serving while its exporters wait.
			require.Eventually(t, func() bool { return len(traceCollector.headersFor(traces)) > 0 }, 5*time.Second, 5*time.Millisecond)
			tracedGet(t, client, base+"/", randomHex(16), randomHex(8), nil)

			require.Eventually(t, func() bool {
				tracesDelivered, _, _, _ := traceCollector.snapshot()
				metricsDelivered, _, _, _ := metricCollector.snapshot()
				return len(tracesDelivered) > 0 && len(metricsDelivered) > 0
			}, 20*time.Second, 20*time.Millisecond, "both signals arrive once the collector recovers")
			stopFlushing(t, backend)
			v, ok := spanAttribute(traceCollector.spanFor(t, traceID), "probe")
			require.True(t, ok)
			require.Equal(t, "retried", v)
		})
	}
}

// TestCaddyfileBackendStopsWithFailingCollector covers stopping a share whose collector holds
// on to an export. the share has to give up on the last batch instead of waiting for it.
func TestCaddyfileBackendStopsWithFailingCollector(t *testing.T) {
	for _, protocol := range []string{"http/protobuf", "grpc"} {
		for _, tc := range []struct {
			name     string
			fault    collectorFault
			settings map[string]string
			within   time.Duration
		}{
			// a delay this long overflowed the retry budget before OpenTelemetry v1.48.0, so the
			// exporter began the wait and only an export timeout ended it (GHSA-fjhj-hvgg-j937).
			{"endless retry delay", faultEndlessDelay, map[string]string{
				"OTEL_EXPORTER_OTLP_TIMEOUT": "8000",
				"OTEL_BSP_EXPORT_TIMEOUT":    "8000",
				"OTEL_METRIC_EXPORT_TIMEOUT": "8000",
			}, 4 * time.Second},
			// before OpenTelemetry v1.48.0 the OTLP/HTTP timeout applied to each attempt, and
			// retries went on until the 30 second timeout of the batch.
			{"collector that never answers", faultHang, map[string]string{
				"OTEL_EXPORTER_OTLP_TIMEOUT": "500",
			}, 10 * time.Second},
		} {
			t.Run(protocol+" "+tc.name, func(t *testing.T) {
				collector := newCollectorFor(t, protocol)
				collector.fault = func(string, int) collectorFault { return tc.fault }
				settings := map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": protocol}
				for k, v := range tc.settings {
					settings[k] = v
				}
				isolateTelemetryEnv(t, collector.url, settings)
				base, backend := startCaddyfileBackend(t, otlpMetricsOption, tracedMeteredSite)
				client := &http.Client{Timeout: 10 * time.Second}
				tracedGet(t, client, base+"/", randomHex(16), randomHex(8), nil)

				started := time.Now()
				stopFlushing(t, backend)
				require.Less(t, time.Since(started), tc.within)
				traces, metrics := otlpRequests(protocol)
				require.Len(t, collector.headersFor(traces), 1, "the batch was tried once")
				require.NotEmpty(t, collector.headersFor(metrics))
			})
		}

		// caddy's grace period cancels a metrics export that is under way. it does not apply to
		// traces, which only their timeout ends.
		t.Run(protocol+" grace period", func(t *testing.T) {
			collector := newCollectorFor(t, protocol)
			collector.fault = func(string, int) collectorFault { return faultHang }
			isolateTelemetryEnv(t, collector.url, map[string]string{
				"OTEL_EXPORTER_OTLP_PROTOCOL": protocol,
				"OTEL_EXPORTER_OTLP_TIMEOUT":  "8000",
				"OTEL_TRACES_EXPORTER":        "none",
			})
			base, backend := startCaddyfileBackend(t, "\tgrace_period 300ms\n"+otlpMetricsOption, tracedMeteredSite)
			client := &http.Client{Timeout: 10 * time.Second}
			tracedGet(t, client, base+"/", randomHex(16), randomHex(8), nil)

			started := time.Now()
			stopFlushing(t, backend)
			require.Less(t, time.Since(started), 4*time.Second)
			_, metrics := otlpRequests(protocol)
			require.NotEmpty(t, collector.headersFor(metrics))
		})
	}
}

// TestCaddyfileBackendExportsToConsole covers OTEL_TRACES_EXPORTER and OTEL_METRICS_EXPORTER
// set to 'console', which writes telemetry to the share's standard output instead of sending
// it. OpenTelemetry does not promise a stable format, so this checks only what is written.
func TestCaddyfileBackendExportsToConsole(t *testing.T) {
	if runTelemetryShare(t) {
		return
	}
	collector := newOtlpCollector(t)
	isolateTelemetryEnv(t, collector.url, map[string]string{"OTEL_TRACES_EXPORTER": "console", "OTEL_METRICS_EXPORTER": "console"})
	output := telemetryShare(t)
	require.Contains(t, output, "own process", "the span's probe attribute")
	require.Contains(t, output, "caddy_http_requests_total")
	requests, _, _, _ := collector.snapshot()
	require.Empty(t, requests)
}
