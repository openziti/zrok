//go:build linux

package proxyscenario

// what the telemetry scenarios share: the OpenTelemetry settings a share process is given, the Caddyfiles, requests
// carrying a W3C trace context and a marker, and the judgements made on what the collector received. the judgements
// are functions of the collector's record, so the package's local tests hold them to their faults.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	spanName = "zrok-scenario"
	// the histogram of Caddy's that carries the method and status of every request it served
	requestMetric = "caddy_http_request_duration_seconds"
	// the method of the healthy scenario's traffic, which no other request to that share uses, so the metric's count
	// for it is exactly that traffic
	meteredMethod = http.MethodPut

	// a share's telemetry settings, healthy: exported as it happens
	liveDelay = 200 * time.Millisecond
	liveEvery = time.Second
	// queued: held until the share process stops, whatever the scenario's pace
	queuedDelay = 10 * time.Minute
)

// telemetryEnv is the OpenTelemetry part of a share process's environment: traces and metrics over OTLP/HTTP
// protobuf to the collector over TLS, trusting the scenario's authority alone. nothing sets the export timeout, so
// the exporters keep their default.
func telemetryEnv(c *collector, delay, every time.Duration) []string {
	return []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT=" + c.URL,
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"OTEL_EXPORTER_OTLP_CERTIFICATE=" + c.CAFile,
		"OTEL_TRACES_EXPORTER=otlp",
		"OTEL_METRICS_EXPORTER=otlp",
		"OTEL_LOGS_EXPORTER=none",
		"OTEL_PROPAGATORS=tracecontext,baggage",
		fmt.Sprintf("OTEL_BSP_SCHEDULE_DELAY=%d", delay.Milliseconds()),
		fmt.Sprintf("OTEL_METRIC_EXPORT_INTERVAL=%d", every.Milliseconds()),
	}
}

// caddyfile is a share's Caddyfile: a reverse proxy to the service, traced and metered as asked
func caddyfile(service string, traced, metered bool) string {
	var b strings.Builder
	b.WriteString("{\n\tadmin off\n")
	if metered {
		b.WriteString("\tmetrics {\n\t\totlp\n\t}\n")
	}
	b.WriteString("}\n\nhttp:// {\n\tbind {{ .ZrokBindAddress }}\n")
	if traced {
		fmt.Fprintf(&b, "\ttracing {\n\t\tspan %s\n\t\tspan_attributes {\n\t\t\tmarker {http.request.header.%s}\n\t\t}\n\t}\n", spanName, markerHeader)
	}
	fmt.Fprintf(&b, "\treverse_proxy %s\n}\n", service)
	return b.String()
}

// traced is a request's trace context and marker
type traced struct {
	traceID, parentID, marker string
}

func newTraced(marker string) traced {
	return traced{traceID: randomHex(16), parentID: randomHex(8), marker: marker}
}

func (tr traced) traceparent() string { return fmt.Sprintf("00-%s-%s-01", tr.traceID, tr.parentID) }

// send sends the traced request to the share's host through the frontend at frontend, which must answer 200 'hello'
func (tr traced) send(client *http.Client, frontend, host, method string) error {
	req, err := http.NewRequest(method, "http://"+frontend+"/hello", nil)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("traceparent", tr.traceparent())
	req.Header.Set(markerHeader, tr.marker)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || string(body) != "hello" {
		return fmt.Errorf("the share answered %d, '%v', not 200, 'hello'", resp.StatusCode, oneLine(string(body), 80))
	}
	return nil
}

// checkSpans requires an accepted span for each sent request, with its incoming context as parent and its marker, and
// the service to have received the span as its own parent; every export must have come over TLS
func checkSpans(exports []export, sent []traced, serviceTraceparent func(marker string) string) (problems, string) {
	var p problems
	versions := tlsVersions(&p, exports, "/v1/traces")
	for _, tr := range sent {
		_, accepted, s := traceSeen(exports, tr.traceID)
		if accepted == 0 {
			p.add("no span of the trace '%v' (marked '%v') was accepted", tr.traceID, tr.marker)
			continue
		}
		if s.Name != spanName || s.ParentID != tr.parentID || s.Attributes["marker"] != tr.marker {
			p.add("the span of the trace '%v' is '%v' with the parent '%v' and the marker '%v', not '%v', '%v', '%v'",
				tr.traceID, s.Name, s.ParentID, s.Attributes["marker"], spanName, tr.parentID, tr.marker)
		}
		if want, got := fmt.Sprintf("00-%s-%s-01", tr.traceID, s.SpanID), serviceTraceparent(tr.marker); got != want {
			p.add("the service received the request marked '%v' with the trace context '%v', not '%v'", tr.marker, got, want)
		}
	}
	return p, fmt.Sprintf("%d spans, each the share's '%v' span of a request sent, with that request's trace context as its parent and its marker, and the service saw each as its parent; the traces came over '%v'",
		len(sent), spanName, strings.Join(versions, "', '"))
}

// checkMetrics requires the last accepted export of the request metric to count exactly the sent requests for their
// method, all answered 200, and every metrics export to have come over TLS
func checkMetrics(exports []export, sent int) (problems, string) {
	var p problems
	versions := tlsVersions(&p, exports, "/v1/metrics")
	var last *export
	for i := range exports {
		if exports[i].Accepted && exports[i].Path == "/v1/metrics" {
			for _, pt := range exports[i].Points {
				if pt.Metric == requestMetric {
					last = &exports[i]
					break
				}
			}
		}
	}
	if last == nil {
		p.add("no accepted metrics export carried '%v'", requestMetric)
		return p, ""
	}
	var ok, other float64
	for _, pt := range last.Points {
		if pt.Metric != requestMetric || pt.Attributes["method"] != meteredMethod {
			continue
		}
		if pt.Attributes["code"] == "200" {
			ok += pt.Value
		} else {
			other += pt.Value
		}
	}
	if ok != float64(sent) || other != 0 {
		p.add("the last export of '%v' counts %v '%v' requests answered 200 and %v otherwise, not %d and 0", requestMetric, ok, meteredMethod, other, sent)
	}
	return p, fmt.Sprintf("the last export of '%v' counts the %d '%v' requests sent, each answered 200; the metrics came over '%v'",
		requestMetric, sent, meteredMethod, strings.Join(versions, "', '"))
}

// tlsVersions returns the TLS versions of the exports to path, and adds a problem for any without TLS or when there are
// none
func tlsVersions(p *problems, exports []export, path string) []string {
	seen := map[string]bool{}
	var versions []string
	for _, e := range exports {
		if e.Path != path {
			continue
		}
		if e.TLS == "" {
			p.add("an export to '%v' did not come over TLS", path)
			continue
		}
		if !seen[e.TLS] {
			seen[e.TLS] = true
			versions = append(versions, e.TLS)
		}
	}
	if len(versions) == 0 {
		p.add("nothing was exported to '%v' over TLS", path)
	}
	return versions
}

// checkQueued requires that no export, refused or accepted, has carried the trace yet
func checkQueued(exports []export, tr traced) problems {
	var p problems
	if refused, accepted, _ := traceSeen(exports, tr.traceID); refused+accepted > 0 {
		p.add("the final trace '%v' reached the collector before the share was stopped (%d refused, %d accepted)", tr.traceID, refused, accepted)
	}
	return p
}

// checkDelivered requires the trace's span to have been accepted, with its marker
func checkDelivered(exports []export, tr traced) problems {
	var p problems
	_, accepted, s := traceSeen(exports, tr.traceID)
	switch {
	case accepted == 0:
		p.add("the final trace '%v' was not delivered when the share stopped", tr.traceID)
	case s.Attributes["marker"] != tr.marker || s.ParentID != tr.parentID:
		p.add("the final trace's span has the marker '%v' and the parent '%v', not '%v' and '%v'", s.Attributes["marker"], s.ParentID, tr.marker, tr.parentID)
	}
	return p
}

// retryOutcome is what the agent's release of a share did while the collector refused its final trace
type retryOutcome struct {
	released     error         // what 'zrok2 agent release share' returned
	elapsed      time.Duration // how long it took
	worker       process
	seen         observation   // what was seen of the worker, from the release's start
	shareListed  bool          // whether the controller still lists the share
	refused      int           // exports carrying the final trace that the collector refused
	accepted     int           // exports of it the collector accepted
	firstAttempt time.Duration // the first refused export, from the release's start; negative if none or earlier
	refusedFor   time.Duration // how long the collector refused, from the release's start
}

// evaluate fails the outcome only for what must not happen: a release that failed, a worker not confirmed gone, a
// share still allocated, or a retry the scenario did not exercise: no refused export carrying the final trace within
// a refusal window of at least refuseAtLeast. the loss of the final batch is the expected limitation when the agent
// forces the worker to exit, and is recorded, not failed; so is its delivery after the window.
func (o retryOutcome) evaluate() (problems, string) {
	var p problems
	if o.released != nil {
		p.add("'zrok2 agent release share' failed after %v: %v", o.elapsed.Round(time.Millisecond), o.released)
	}
	if o.seen.after < 0 {
		p.add("%v", notGone(o.worker, o.seen))
	}
	if o.shareListed {
		p.add("the controller still lists the share after the release")
	}
	switch {
	case o.refused == 0:
		p.add("the collector refused no export carrying the final trace, so the release did not meet a retry")
	case o.firstAttempt < 0 || o.firstAttempt > o.refusedFor:
		p.add("the first refused export of the final trace came %v from the release's start, outside the refusal window of %v",
			o.firstAttempt.Round(time.Millisecond), o.refusedFor.Round(time.Millisecond))
	}
	if o.refusedFor < refuseAtLeast {
		p.add("the collector refused for %v, not at least %v", o.refusedFor.Round(time.Millisecond), refuseAtLeast)
	}
	batch := "lost: the collector accepted no export of it"
	if o.accepted > 0 {
		batch = fmt.Sprintf("delivered: the collector accepted %d exports of it", o.accepted)
	}
	return p, fmt.Sprintf("the release took %v; the worker was confirmed gone %v after it began (the agent allows a worker 5s to stop); "+
		"the collector refused %d exports carrying the final trace, the first %v after the release began, and refused everything for %v; the final batch was %v; the controller no longer lists the share",
		o.elapsed.Round(time.Millisecond), o.seen.after.Round(10*time.Millisecond), o.refused, o.firstAttempt.Round(time.Millisecond),
		o.refusedFor.Round(time.Millisecond), batch)
}

// attempts returns, from the record, the refused and accepted exports carrying the trace, and the first refused
// export's time from since; negative if there was none
func attempts(exports []export, traceID string, since time.Time) (refused, accepted int, first time.Duration) {
	first = -1
	for _, e := range exports {
		for _, s := range e.Spans {
			if s.TraceID != traceID {
				continue
			}
			if e.Accepted {
				accepted++
			} else {
				refused++
				if first < 0 {
					first = e.At.Sub(since)
				}
			}
			break
		}
	}
	return refused, accepted, first
}

// randomHex returns n random bytes, hex-encoded. crypto/rand.Read does not return an error; it ends the program if it
// cannot read.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
