//go:build linux

package proxyscenario

// what every part of the scenario shares: each check runs as a subtest of its own and returns its problems, a passing
// check records one line of evidence in the report, which the workflow step shows passed or failed, and everything
// written is redacted of the credentials the scenario knows.

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// problems is what a check found wrong; none is a pass
type problems []string

func (p *problems) add(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

type harness struct {
	red    *redactor
	report string

	mu       sync.Mutex
	passed   map[string]bool
	required []string
}

func newHarness(report string) *harness {
	return &harness{red: &redactor{}, report: report, passed: map[string]bool{}}
}

// fail reports a failure, redacted, and ends the test
func (h *harness) fail(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Fatal(h.red.redact(fmt.Sprintf(format, args...)))
}

// errorf reports a failure, redacted, and lets the test go on
func (h *harness) errorf(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Error(h.red.redact(fmt.Sprintf(format, args...)))
}

// logf records a step, redacted, in the test log and, when there is one, the report
func (h *harness) logf(t *testing.T, format string, args ...any) {
	t.Helper()
	line := h.red.redact(fmt.Sprintf(format, args...))
	t.Log(line)
	if h.report == "" {
		return
	}
	f, err := os.OpenFile(h.report, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("recording the scenario's report: %v", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := fmt.Fprintf(f, "%s: %s\n", t.Name(), line); err != nil {
		t.Fatalf("recording the scenario's report: %v", err)
	}
}

// check runs fn as the subtest name, which must report no problems, and records whether it passed. a passing check's
// line goes to the report. fn may also fail its subtest with t.Error or t.Fatal, which fails the check alone.
func (h *harness) check(t *testing.T, name string, fn func(t *testing.T) (problems, string)) bool {
	full := t.Name() + "/" + name
	h.mu.Lock()
	h.required = append(h.required, full)
	h.mu.Unlock()
	ok := t.Run(name, func(t *testing.T) {
		p, line := fn(t)
		for _, problem := range p {
			h.errorf(t, "%v", problem)
		}
		// a check whose fn failed its subtest by other means does not report a pass
		if len(p) == 0 && line != "" && !t.Failed() {
			h.logf(t, "%v", line)
		}
	})
	h.mu.Lock()
	h.passed[full] = ok
	h.mu.Unlock()
	return ok
}

// control runs fn, a check given a deliberate fault, as the subtest name: it passes only when the check fails, and
// every problem is one that caught says the fault causes
func (h *harness) control(t *testing.T, name, fault string, fn func() (problems, string), caught func(string) bool) bool {
	return h.check(t, name, func(*testing.T) (problems, string) { return expectFault(fault, fn, caught) })
}

// expectFault turns the outcome of a check run with fault into a control's outcome
func expectFault(fault string, fn func() (problems, string), caught func(string) bool) (problems, string) {
	var p problems
	found, _ := fn()
	if len(found) == 0 {
		p.add("with '%v', the check passed", fault)
		return p, ""
	}
	for _, problem := range found {
		if !caught(problem) {
			p.add("with '%v', the check failed for another reason: %v", fault, problem)
		}
	}
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("with '%v', the check failed as it must: %v", fault, strings.Join(found, "; "))
}

// requireAll fails the test unless every check registered ran and passed, and there were at least want of them
func (h *harness) requireAll(t *testing.T, want int) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.required) < want {
		t.Errorf("only %d checks ran, not %d", len(h.required), want)
	}
	for _, name := range h.required {
		if !h.passed[name] {
			t.Errorf("'%v' did not pass", name)
		}
	}
}

// redactor replaces every credential it knows with '***'
type redactor struct {
	mu     sync.Mutex
	values []string
}

func (r *redactor) add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if v != "" {
			r.values = append(r.values, v)
		}
	}
}

func (r *redactor) redact(s string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, "***")
	}
	return s
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
