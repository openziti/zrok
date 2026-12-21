//go:build linux

package oidcscenario

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// redactor replaces what the scenario must never print. it knows each credential it is given or can ask for, and it
// also replaces anything shaped like a JWT and every URL's query, so that a line the scenario did not write, from a
// frontend's own output, cannot carry a state, a code or a token the scenario did not see.
type redactor struct {
	mu      sync.Mutex
	known   []string
	sources []func() []string
}

var (
	jwtShape   = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	urlQueries = regexp.MustCompile(`(https?://[^\s'"?#]+)\?[^\s'"]*`)
)

// add records credentials to replace
func (r *redactor) add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if v != "" {
			r.known = append(r.known, v)
		}
	}
}

// from adds a source of credentials, asked each time the redactor runs
func (r *redactor) from(source func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources = append(r.sources, source)
}

func (r *redactor) redact(s string) string {
	r.mu.Lock()
	values := slices.Clone(r.known)
	sources := slices.Clone(r.sources)
	r.mu.Unlock()
	for _, source := range sources {
		values = append(values, source()...)
	}
	// the longest first, so that a credential holding another is replaced whole
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	s = jwtShape.ReplaceAllString(s, "[redacted jwt]")
	return urlQueries.ReplaceAllString(s, "$1?[query withheld]")
}
