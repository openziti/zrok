package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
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
	srv := grpc.NewServer()
	collectortrace.RegisterTraceServiceServer(srv, grpcTraceService{c: c})
	collectormetrics.RegisterMetricsServiceServer(srv, grpcMetricsService{c: c})
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	c.url = "http://" + l.Addr().String()
	return c
}

type grpcTraceService struct {
	collectortrace.UnimplementedTraceServiceServer
	c *otlpCollector
}

func (s grpcTraceService) Export(_ context.Context, req *collectortrace.ExportTraceServiceRequest) (*collectortrace.ExportTraceServiceResponse, error) {
	s.c.recordTraces("grpc:traces", req)
	return &collectortrace.ExportTraceServiceResponse{}, nil
}

type grpcMetricsService struct {
	collectormetrics.UnimplementedMetricsServiceServer
	c *otlpCollector
}

func (s grpcMetricsService) Export(_ context.Context, req *collectormetrics.ExportMetricsServiceRequest) (*collectormetrics.ExportMetricsServiceResponse, error) {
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
