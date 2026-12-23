//go:build linux

package listingscenario

// what the live scenario and the local rehearsal share: running every check against a site as a subtest of its
// own, recording which passed and the evidence of each, and the fault controls, which run a check through a front
// that tampers with what the share sends, and require that check to fail for that fault alone.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openziti/zrok/v2/tests/browser"
)

type harness struct {
	browser   *browser.Browser
	authority *browser.Authority
	red       *redactor
	report    string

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

// logf records a step, redacted, in the test log and, when there is one, the report, which the workflow step shows
// passed or failed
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

// check runs fn as the subtest name, which must report no problems, and records whether it passed
func (h *harness) check(t *testing.T, name string, fn func() (problems, string)) {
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
}

// site runs every view and every interaction against s
func (h *harness) site(t *testing.T, s *site) {
	t.Run(s.backend, func(t *testing.T) {
		for _, v := range views {
			h.check(t, v.name(), func() (problems, string) { return checkView(h.browser, s, v) })
		}
		for _, vp := range []viewport{desktop, narrow} {
			for _, which := range interactions {
				h.check(t, vp.name+" "+which, func() (problems, string) { return checkInteraction(h.browser, s, vp, which) })
			}
		}
	})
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

// fault is a deliberate break of what a share sends, and the check that must catch it
type fault struct {
	name   string
	check  string
	tamper func(s *site) browser.Tamper
	run    func(b *browser.Browser, s *site) (problems, string)
	// caught reports whether a problem is the one the fault must cause
	caught func(s *site, problem string) bool
}

// brokenPreview is the picture whose preview the preview fault breaks: one of stage 4d.1's special names
const brokenPreview = "a:b.png"

var faults = []fault{
	{
		name:  "an incorrect payload",
		check: "download",
		tamper: func(s *site) browser.Tamper {
			return func(resp *http.Response) error {
				if resp.Request.URL.Path != "/"+s.content.payload {
					return nil
				}
				return replaceBody(resp, func(b []byte) []byte {
					if len(b) > 0 {
						b[len(b)/2] ^= 0xff
					}
					return b
				})
			}
		},
		run: func(b *browser.Browser, s *site) (problems, string) {
			return checkInteraction(b, s, desktop, "download")
		},
		caught: func(s *site, problem string) bool {
			return strings.Contains(problem, "the download of '"+s.content.payload+"'") && strings.Contains(problem, "differs from the original")
		},
	},
	{
		name:  "missing branding",
		check: views[0].name(),
		tamper: func(*site) browser.Tamper {
			return func(resp *http.Response) error {
				if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
					return nil
				}
				return replaceBody(resp, func(b []byte) []byte {
					start := bytes.Index(b, []byte(`<svg class="zrok-rocket"`))
					if start < 0 {
						return b
					}
					end := bytes.Index(b[start:], []byte("</svg>"))
					if end < 0 {
						return b
					}
					return append(b[:start:start], b[start+end+len("</svg>"):]...)
				})
			}
		},
		run:    func(b *browser.Browser, s *site) (problems, string) { return checkView(b, s, views[0]) },
		caught: func(_ *site, problem string) bool { return strings.Contains(problem, "rocket") },
	},
	{
		name:  "a broken preview",
		check: views[1].name(),
		tamper: func(s *site) browser.Tamper {
			other := s.content.files[rootPictures[0]].data
			return func(resp *http.Response) error {
				if resp.Request.URL.Path != "/"+brokenPreview {
					return nil
				}
				return replaceBody(resp, func([]byte) []byte { return bytes.Clone(other) })
			}
		},
		run:    func(b *browser.Browser, s *site) (problems, string) { return checkView(b, s, views[1]) },
		caught: func(_ *site, problem string) bool { return strings.Contains(problem, "'"+brokenPreview+"'") },
	},
	{
		name:  "a policy violation",
		check: views[3].name(),
		tamper: func(*site) browser.Tamper {
			return func(resp *http.Response) error {
				if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
					return nil
				}
				// an inline style attribute, which the listing's policy admits only from its nonce-bearing styles
				return replaceBody(resp, func(b []byte) []byte {
					return bytes.Replace(b, []byte("<footer>"), []byte(`<footer style="outline: 1px solid red">`), 1)
				})
			}
		},
		run: func(b *browser.Browser, s *site) (problems, string) { return checkView(b, s, views[3]) },
		caught: func(_ *site, problem string) bool {
			return strings.Contains(problem, "content security policy violation")
		},
	},
}

// faults runs each fault against s through a front of its own that reaches upstream, and requires its check to fail,
// with every problem the one the fault causes
func (h *harness) faults(t *testing.T, s *site, upstream string) {
	t.Run("faults", func(t *testing.T) {
		for _, f := range faults {
			h.check(t, f.name, func() (problems, string) {
				var p problems
				front, err := browser.NewFront(h.authority, upstream, f.tamper(s), s.host)
				if err != nil {
					p.add("starting a tampering front: %v", err)
					return p, ""
				}
				defer func() { _ = front.Close() }()
				tampered := *s
				tampered.front = front
				found, _ := f.run(h.browser, &tampered)
				if len(found) == 0 {
					p.add("with '%v', the '%v' check passed", f.name, f.check)
					return p, ""
				}
				for _, problem := range found {
					if !f.caught(s, problem) {
						p.add("with '%v', the '%v' check failed for another reason: %v", f.name, f.check, problem)
					}
				}
				if len(p) > 0 {
					return p, ""
				}
				return nil, fmt.Sprintf("with '%v', the '%v' check failed as it must: %v", f.name, f.check, strings.Join(found, "; "))
			})
		}
	})
}

// replaceBody replaces a response's body with what change makes of it
func replaceBody(resp *http.Response, change func([]byte) []byte) error {
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	data = change(data)
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	return nil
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
