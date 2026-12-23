//go:build linux

package portalscenario

// running each check as a subtest of its own, recording which passed and the evidence of each in the report, which the
// workflow step shows; and redaction, which keeps every credential and every URL's query out of what is shown.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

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

// problems are what a check found wrong
type problems []string

func (p *problems) add(format string, args ...any) { *p = append(*p, fmt.Sprintf(format, args...)) }

// check runs fn as the subtest name, which must report no problems, and records whether it passed
func (h *harness) check(t *testing.T, name string, fn func() (problems, string)) bool {
	full := t.Name() + "/" + name
	h.mu.Lock()
	h.required = append(h.required, full)
	h.mu.Unlock()
	ok := t.Run(name, func(t *testing.T) {
		p, line := fn()
		for _, problem := range p {
			t.Error(h.red.redact(problem))
		}
		if len(p) == 0 {
			h.logf(t, "%v", line)
		}
	})
	h.mu.Lock()
	h.passed[full] = ok
	h.mu.Unlock()
	return ok
}

// requireAll fails the test unless every check registered ran and passed, and there were want of them
func (h *harness) requireAll(t *testing.T, want int) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.required) != want {
		t.Errorf("%d checks ran, not %d", len(h.required), want)
	}
	for _, name := range h.required {
		if !h.passed[name] {
			t.Errorf("'%v' did not pass", name)
		}
	}
}

// control runs a check that must fail, and passes only when it fails for the cause it must: at least one problem
// names the cause, and every other problem is a consequence of it
func (h *harness) control(t *testing.T, name, what string, run func() (problems, string), cause string, consequences ...string) {
	h.check(t, name, func() (problems, string) {
		var p problems
		found, _ := run()
		if len(found) == 0 {
			p.add("with %v, the check passed", what)
			return p, ""
		}
		named := false
		for _, problem := range found {
			switch {
			case strings.Contains(problem, cause):
				named = true
			case !slices.ContainsFunc(consequences, func(c string) bool { return strings.Contains(problem, c) }):
				p.add("with %v, the check failed for another reason: %v", what, problem)
			}
		}
		if !named {
			p.add("with %v, the check failed, but not because '%v'", what, cause)
		}
		if len(p) > 0 {
			return p, ""
		}
		return nil, fmt.Sprintf("with %v, the check failed as it must: %v", what, strings.Join(found, "; "))
	})
}

// redactor replaces every credential it knows with '***', anything shaped like a JWT with '<jwt>', and every URL's
// query with '?<query>'. a query can carry a code, a state, a SAML request or a relay state.
type redactor struct {
	mu      sync.Mutex
	values  []string
	sources []func() []string
}

var (
	jwtPattern   = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	queryPattern = regexp.MustCompile(`(https?://[^\s'"<>?]*|/[^\s'"<>?]*)\?[^\s'"<>]+`)
)

func (r *redactor) add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if v != "" {
			r.values = append(r.values, v)
		}
	}
}

// from adds a source of credentials that is read at each redaction, such as a provider's issued values
func (r *redactor) from(source func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources = append(r.sources, source)
}

func (r *redactor) redact(s string) string {
	r.mu.Lock()
	values := append([]string(nil), r.values...)
	sources := append([]func() []string(nil), r.sources...)
	r.mu.Unlock()
	for _, source := range sources {
		values = append(values, source()...)
	}
	for _, v := range values {
		if len(v) >= 6 {
			s = strings.ReplaceAll(s, v, "***")
			s = strings.ReplaceAll(s, url.QueryEscape(v), "***")
		}
	}
	s = jwtPattern.ReplaceAllString(s, "<jwt>")
	return queryPattern.ReplaceAllString(s, "$1?<query>")
}

// randomHex returns n random bytes, hex-encoded. crypto/rand.Read does not return an error; it ends the program if
// it cannot read.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestRedactionWithholdsCredentials(t *testing.T) {
	r := &redactor{}
	r.add("s3cret-value", "short")
	issued := []string{}
	r.from(func() []string { return issued })
	issued = append(issued, "issued-later-code")
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4eXoxMjMifQ.c2lnbmF0dXJlLXZhbHVl"
	in := "password s3cret-value, encoded " + url.QueryEscape("s3cret-value&") + ", short, code issued-later-code, token " + jwt +
		", at 'https://share.example.test:8443/auth/login?redirect_url=https%3A%2F%2Fx' and /auth?code=abc&state=def done"
	once := r.redact(in)
	for _, leaked := range []string{"s3cret-value", "issued-later-code", jwt, "redirect_url", "code=abc"} {
		if strings.Contains(once, leaked) {
			t.Errorf("the redacted text still has '%v': %v", leaked, once)
		}
	}
	for _, kept := range []string{"short", "<jwt>", "https://share.example.test:8443/auth/login?<query>", "/auth?<query> done"} {
		if !strings.Contains(once, kept) {
			t.Errorf("the redacted text lacks '%v': %v", kept, once)
		}
	}
	if twice := r.redact(once); twice != once {
		t.Errorf("redacting again changed the text: %v", twice)
	}
}
