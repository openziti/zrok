//go:build linux

package proxyscenario

// the scenario's OTLP/HTTP collector: protobuf over TLS only, on loopback, with a certificate from the scenario's
// authority, which the share processes are told to trust through OTEL_EXPORTER_OTLP_CERTIFICATE and nothing else. it
// decodes every export it receives, refused or not, so an attempt can be told from an export the collector accepted.
// while it is refusing, it answers 503, a status the exporters retry.

import (
	"compress/gzip"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/openziti/zrok/v2/tests/browser"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

type collector struct {
	URL    string // https://127.0.0.1:<port>
	CAFile string // the authority, for OTEL_EXPORTER_OTLP_CERTIFICATE
	server *httptest.Server

	mu       sync.Mutex
	refusing bool
	exports  []export
}

// export is one request the collector received
type export struct {
	At       time.Time
	Path     string
	TLS      string // the version, or empty for none
	Accepted bool
	Spans    []span
	Points   []point
}

type span struct {
	TraceID, SpanID, ParentID, Name string
	Attributes                      map[string]string
}

// point is one data point of a metric: a histogram's count, or a sum's or gauge's value
type point struct {
	Metric     string
	Attributes map[string]string
	Value      float64
}

// newCollector starts a collector whose certificate the authority issues for 127.0.0.1, and writes the authority's
// certificate in dir
func newCollector(authority *browser.Authority, dir string) (*collector, error) {
	cert, err := authority.Certificate("127.0.0.1")
	if err != nil {
		return nil, err
	}
	c := &collector{CAFile: filepath.Join(dir, "collector-ca.pem")}
	if err := os.WriteFile(c.CAFile, authority.PEM(), 0o600); err != nil {
		return nil, err
	}
	c.server = httptest.NewUnstartedServer(http.HandlerFunc(c.serve))
	c.server.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
	c.server.StartTLS()
	c.URL = c.server.URL
	return c, nil
}

func (c *collector) Close() { c.server.Close() }

// setRefusing sets whether the collector refuses every export from now on
func (c *collector) setRefusing(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusing = on
}

func (c *collector) snapshot() []export {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]export(nil), c.exports...)
}

func (c *collector) serve(w http.ResponseWriter, r *http.Request) {
	e := export{At: time.Now(), Path: r.URL.Path}
	if r.TLS != nil {
		e.TLS = tls.VersionName(r.TLS.Version)
	}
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
		e.Spans = decodeSpans(req)
		resp = &collectortrace.ExportTraceServiceResponse{}
	case "/v1/metrics":
		req := &collectormetrics.ExportMetricsServiceRequest{}
		if err := proto.Unmarshal(raw, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		e.Points = decodePoints(req)
		resp = &collectormetrics.ExportMetricsServiceResponse{}
	default:
		http.NotFound(w, r)
		return
	}
	c.mu.Lock()
	e.Accepted = !c.refusing
	c.exports = append(c.exports, e)
	c.mu.Unlock()
	if !e.Accepted {
		http.Error(w, "the scenario's collector is unavailable", http.StatusServiceUnavailable)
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

func decodeSpans(req *collectortrace.ExportTraceServiceRequest) []span {
	var out []span
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				out = append(out, span{TraceID: hex.EncodeToString(s.TraceId), SpanID: hex.EncodeToString(s.SpanId),
					ParentID: hex.EncodeToString(s.ParentSpanId), Name: s.Name, Attributes: stringAttributes(s.Attributes)})
			}
		}
	}
	return out
}

func decodePoints(req *collectormetrics.ExportMetricsServiceRequest) []point {
	var out []point
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				for _, dp := range m.GetHistogram().GetDataPoints() {
					out = append(out, point{Metric: m.Name, Attributes: stringAttributes(dp.Attributes), Value: float64(dp.GetCount())})
				}
				for _, dp := range append(m.GetSum().GetDataPoints(), m.GetGauge().GetDataPoints()...) {
					var v float64
					switch n := dp.Value.(type) {
					case *metricspb.NumberDataPoint_AsInt:
						v = float64(n.AsInt)
					case *metricspb.NumberDataPoint_AsDouble:
						v = n.AsDouble
					}
					out = append(out, point{Metric: m.Name, Attributes: stringAttributes(dp.Attributes), Value: v})
				}
			}
		}
	}
	return out
}

func stringAttributes(kvs []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		switch v := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_StringValue:
			out[kv.Key] = v.StringValue
		case *commonpb.AnyValue_IntValue:
			out[kv.Key] = fmt.Sprint(v.IntValue)
		}
	}
	return out
}

// traceSeen counts the exports that carried a span of the trace, refused and accepted, and returns the span of the
// last accepted one
func traceSeen(exports []export, traceID string) (refused, accepted int, found *span) {
	for _, e := range exports {
		for i := range e.Spans {
			if e.Spans[i].TraceID != traceID {
				continue
			}
			if e.Accepted {
				accepted++
				found = &e.Spans[i]
			} else {
				refused++
			}
			break
		}
	}
	return refused, accepted, found
}
