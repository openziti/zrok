// Package proxyscenario holds the end-to-end proxy and telemetry scenario that the Linux integration job runs against
// its kept instance, through dangerous.linux.bash. From the candidate's installed zrok2, for a synthetic account in a
// disposable environment, it runs public Caddyfile shares and checks:
//
//   - HTTP/1.1 and HTTP/2 forwarding, trailers and streaming, through a TLS-enabled 'zrok2 access dynamicProxy' of
//     its own beside the instance's frontend, to a synthetic service on loopback;
//   - traces and Caddy's request metrics exported over verified TLS to a test OTLP/HTTP collector on loopback;
//   - delivery of a final queued trace when a 'share public --force-local' share stops, and when the agent releases a
//     'share public --force-agent' share;
//   - what happens to a final trace when the agent releases a share while the collector refuses it, past the agent's
//     graceful-stop allowance, and that a new share of the same agent exports normally once it accepts again.
//
// the scenario skips without its configuration, so 'go test ./...' passes without an instance; the workflow step
// fails on a skip. the package's other tests check, without an instance, that the checks detect what they are for:
// a silent fall back to HTTP/1.1, lost trailers, a buffered stream, a missing or early export, and a worker or share
// left behind.
package proxyscenario
