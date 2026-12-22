//go:build linux

package portalscenario

// the browser checks. each drives a real headless Chromium, with a browser context of its own, through the portal as a
// visitor would: it asks for a protected page, signs in on the page it is sent to by typing and clicking, and follows
// wherever the portal and the identity providers send it. every check also requires that every request the browser
// made went over HTTPS, and that every form it was shown posts to an HTTPS address. what the protected service
// received is read from the service itself.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/tests/browser"
)

const (
	settleQuiet   = 1500 * time.Millisecond
	settleTimeout = 45 * time.Second
)

// method is a way to sign in to the portal, with a user it admits and one it does not
type method struct {
	name, label       string
	permitted, denied string
	// signIn signs the user in from the portal's sign-in page, as far as the browser's last click
	signIn func(sc *scenario, p *browser.Page, login string) error
	// answered, for a method with an identity provider, counts the sign-ins the provider has answered
	answered func(sc *scenario) int
}

var methods = []method{
	{name: "password", label: "a password", permitted: "owner", denied: "guest", signIn: (*scenario).signInByPassword},
	{name: "oidc", label: "OpenID Connect", permitted: "permitted", denied: "denied", signIn: (*scenario).signInThroughOIDC,
		answered: func(sc *scenario) int { return len(sc.oidc.ActivityOf(sc.oidcClient.ID).Tokens) }},
	{name: "saml", label: "SAML", permitted: "permitted", denied: "denied", signIn: (*scenario).signInThroughSAML,
		answered: func(sc *scenario) int {
			// the v2.0.12 portal starts sign-in at the provider; the candidate's must start it at the share
			_, solicited, unsolicited, _ := sc.saml.counts()
			if sc.requireSolicitedSAML {
				return solicited
			}
			return unsolicited
		}},
}

// pageState is where a page is and what it shows: its address, its load state, the text of its 'content' element
// and the action of each of its forms. the page script's keys are the fields' names as dd binds them.
type pageState struct {
	Href    string
	Ready   string
	Content string
	Forms   []string
}

const stateScript = `({href: location.href, ready: document.readyState,
	content: (document.getElementById('content') || {}).textContent || '',
	forms: Array.from(document.forms).map(f => f.action)})`

func state(p *browser.Page) (pageState, error) {
	var s pageState
	var raw map[string]any
	if err := p.Evaluate(stateScript, &raw); err != nil {
		return s, err
	}
	err := dd.Bind(&s, raw)
	return s, err
}

// settle waits until the page has finished loading and stayed where it is for a moment, which outlasts a page that
// submits itself
func settle(p *browser.Page) (pageState, error) {
	deadline := time.Now().Add(settleTimeout)
	var last pageState
	since := time.Now()
	for {
		s, err := state(p)
		if err == nil && s.Ready == "complete" {
			if s.Href != last.Href {
				last, since = s, time.Now()
			} else if time.Since(since) >= settleQuiet {
				return s, nil
			}
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("the page did not settle within %v; last at '%v'", settleTimeout, describe(last.Href))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// awaitHref waits until the page has loaded target
func awaitHref(p *browser.Page, target string) (pageState, error) {
	deadline := time.Now().Add(settleTimeout)
	var last pageState
	for {
		s, err := state(p)
		if err == nil {
			last = s
			if s.Href == target && s.Ready == "complete" {
				return s, nil
			}
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("the browser did not reach the page it asked for within %v; it is at '%v'", settleTimeout, describe(last.Href))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// awaitSelector waits until the first element matching selector is on the page and visible
func awaitSelector(p *browser.Page, selector string) error {
	deadline := time.Now().Add(settleTimeout)
	sel := fmt.Sprintf("%q", selector)
	for {
		var found bool
		expr := "document.readyState === 'complete' && !!document.querySelector(" + sel + ")?.checkVisibility()"
		if err := p.Evaluate(expr, &found); err == nil && found {
			return nil
		}
		if time.Now().After(deadline) {
			s, _ := state(p)
			return fmt.Errorf("no visible '%v' appeared within %v on '%v'", selector, settleTimeout, describe(s.Href))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// describe is a URL without its query, which can carry a code, a state, a SAML request or a relay state
func describe(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "<not a URL>"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// typeInto clicks the element, which focuses it, and types text, a key at a time
func typeInto(p *browser.Page, selector, text string) error {
	if err := awaitSelector(p, selector); err != nil {
		return err
	}
	if err := p.Click(selector); err != nil {
		return err
	}
	return p.Type(text)
}

// the links on the portal's sign-in page, which lists the ways to sign in: the local user store, which opens the
// portal's own form on the page, and each identity provider, relative to /auth/login
const (
	localLink = `a[onclick^="showLoginForm('local'"]`
	oidcLink  = `a[href^="oauth2/oidc"]`
	samlLink  = `a[href^="saml/corporate"]`
)

// signInByPassword chooses the local user store, then gives the portal the user's name and the password, each in the
// portal's own form
func (sc *scenario) signInByPassword(p *browser.Page, login string) error {
	if err := awaitSelector(p, localLink); err != nil {
		return err
	}
	if err := p.Click(localLink); err != nil {
		return err
	}
	if err := typeInto(p, "#username", login); err != nil {
		return err
	}
	if err := p.ClickAndWait("form button[type=submit]"); err != nil {
		return fmt.Errorf("submitting the user name: %v", err)
	}
	if err := typeInto(p, "input[type=password]", sc.passwords[login]); err != nil {
		return err
	}
	if err := p.ClickAndWait("form button[type=submit]"); err != nil {
		return fmt.Errorf("submitting the password: %v", err)
	}
	return nil
}

// signInAtProvider follows the portal's link to the provider and signs the user in on the provider's page
func signInAtProvider(p *browser.Page, link, login string) error {
	if err := awaitSelector(p, link); err != nil {
		return err
	}
	if err := p.ClickAndWait(link); err != nil {
		return fmt.Errorf("following the portal's link '%v': %v", link, err)
	}
	if err := typeInto(p, "input[name=login]", login); err != nil {
		return err
	}
	if err := p.ClickAndWait("button[value=approve]"); err != nil {
		return fmt.Errorf("approving at the provider: %v", err)
	}
	return nil
}

func (sc *scenario) signInThroughOIDC(p *browser.Page, login string) error {
	return signInAtProvider(p, oidcLink, login)
}

func (sc *scenario) signInThroughSAML(p *browser.Page, login string) error {
	return signInAtProvider(p, samlLink, login)
}

// visit is a page with what it has seen since the check began
type visit struct {
	sc     *scenario
	page   *browser.Page
	method method
	mark   int // the service's request count when the check began
}

func (sc *scenario) newVisit(m method) (*visit, error) {
	p, err := sc.browser.NewPage()
	if err != nil {
		return nil, err
	}
	return &visit{sc: sc, page: p, method: m}, nil
}

func (v *visit) close() { _ = v.page.Close() }

// begin forgets what the page recorded and marks the service's request count
func (v *visit) begin() {
	v.page.Reset()
	v.mark = v.sc.service.count()
}

// secure requires every request since begin to have gone over HTTPS, and every form on the page to post to an HTTPS
// address; it returns how many requests there were and the hosts they went to
func (v *visit) secure(p *problems, s pageState) (int, string) {
	hosts := map[string]bool{}
	var order []string
	records := v.page.Records()
	for _, r := range records.Requests {
		u, err := url.Parse(r.URL)
		if err != nil {
			p.add("the browser requested something that is not a URL")
			continue
		}
		switch u.Scheme {
		case "https":
			if !hosts[u.Host] {
				hosts[u.Host] = true
				order = append(order, u.Host)
			}
		case "about", "data":
		default:
			p.add("the browser requested '%v' over plain HTTP, or another scheme than HTTPS", describe(r.URL))
		}
	}
	for _, action := range s.Forms {
		if !strings.HasPrefix(action, "https://") {
			p.add("the page at '%v' has a form that posts to '%v', not over HTTPS", describe(s.Href), describe(action))
		}
	}
	for _, f := range records.Failures {
		if !strings.Contains(f, "/favicon.ico") {
			p.add("a load failed: %v", v.sc.h.red.redact(f))
		}
	}
	return len(records.Requests), strings.Join(order, "', '")
}

// stopped ends a check that cannot go on, adding what the HTTPS requirement finds in what the page did, which can
// be the reason it could not
func (v *visit) stopped(p problems) (problems, string) {
	s, _ := state(v.page)
	v.secure(&p, s)
	return p, ""
}

// documentStatus is the status of the page's last document
func (v *visit) documentStatus() int {
	status := 0
	for _, r := range v.page.Records().Requests {
		if r.Type == "Document" && r.Status != 0 {
			status = r.Status
		}
	}
	return status
}

// requireSentToSignIn asks for target without a session and requires the browser to be sent to the portal's sign-in
// page on the share, with the service not reached
func (v *visit) requireSentToSignIn(target string) (problems, string) {
	var p problems
	v.begin()
	if err := v.page.Navigate(target); err != nil {
		p.add("asking for the protected page: %v", err)
	}
	s, err := settle(v.page)
	if err != nil {
		p.add("%v", err)
	}
	n, hosts := v.secure(&p, s)
	u, _ := url.Parse(s.Href)
	if u == nil || u.Host != v.sc.visitorHost || !strings.HasPrefix(u.Path, "/auth") || len(s.Forms) == 0 {
		p.add("an unauthenticated request was not sent to sign in on the share; the browser is at '%v'", describe(s.Href))
	}
	if strings.Contains(s.Content, v.sc.marker) {
		p.add("the protected content was delivered without sign-in")
	}
	if got := v.sc.service.since(v.mark, v.method.name); len(got) != 0 {
		p.add("the service was reached %d times without sign-in", len(got))
	}
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("an unauthenticated request for %v was sent to sign in at '%v'; %d requests, all over HTTPS, to '%v'",
		pathAndQuery(target), describe(s.Href), n, hosts)
}

// requireSignedIn signs login in from the sign-in page the browser is on and requires it to reach target, query and
// all, with the run's content, which the service delivered once
func (v *visit) requireSignedIn(login, target string) (problems, string) {
	var p problems
	before := 0
	if v.method.answered != nil {
		before = v.method.answered(v.sc)
	}
	if err := v.method.signIn(v.sc, v.page, login); err != nil {
		p.add("signing in by %v as '%v': %v", v.method.label, login, err)
		return p, ""
	}
	s, err := awaitHref(v.page, target)
	if v.method.answered != nil && v.method.answered(v.sc) == before {
		p.add("the %v provider answered no sign-in", v.method.label)
	}
	if err != nil {
		p.add("after signing in by %v as '%v': %v", v.method.label, login, err)
	}
	n, hosts := v.secure(&p, s)
	p = append(p, v.delivered(s, target)...)
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("'%v' signed in by %v and the browser reached %v, which delivered the run's content; since the request, %d requests, all over HTTPS, to '%v'",
		login, v.method.label, pathAndQuery(target), n, hosts)
}

// delivered requires the page at target to show the run's content for it, which the service delivered once since
// the check began
func (v *visit) delivered(s pageState, target string) problems {
	var p problems
	want := v.sc.service.content(target)
	if s.Content != want {
		p.add("the page at %v does not show the run's content for it: it shows %d characters of other content", pathAndQuery(target), len(s.Content))
	}
	if status := v.documentStatus(); status != 200 {
		p.add("the page at %v was answered %d", pathAndQuery(target), status)
	}
	got := v.sc.service.since(v.mark, v.method.name)
	if len(got) != 1 || got[0] != requestURI(target) {
		p.add("the service received %d requests for this method since the check began, not the one for %v", len(got), pathAndQuery(target))
	}
	return p
}

// requireSession asks for another page with the session and requires it to be delivered without another sign-in
func (v *visit) requireSession(target string) (problems, string) {
	var p problems
	v.begin()
	if err := v.page.Navigate(target); err != nil {
		p.add("asking for another protected page: %v", err)
	}
	s, err := settle(v.page)
	if err != nil {
		p.add("%v", err)
	}
	n, _ := v.secure(&p, s)
	if s.Href != target {
		p.add("with a session, the request for %v ended at '%v'", pathAndQuery(target), describe(s.Href))
	}
	for _, r := range v.page.Records().Requests {
		if u, err := url.Parse(r.URL); err == nil && strings.HasPrefix(u.Path, "/auth") {
			p.add("with a session, the request for %v passed through the portal at '%v'", pathAndQuery(target), describe(r.URL))
		}
	}
	p = append(p, v.delivered(s, target)...)
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("with the session, %v was delivered without another sign-in, in %d requests, all over HTTPS", pathAndQuery(target), n)
}

// requireSignedOut signs out at the portal's logout and requires a fresh request to be sent to sign in, with the
// service not reached
func (v *visit) requireSignedOut(target string) (problems, string) {
	var p problems
	v.begin()
	logout := "https://" + v.sc.visitorHost + "/auth/logout"
	if err := v.page.Navigate(logout); err != nil {
		p.add("signing out: %v", err)
		return v.stopped(p)
	}
	if _, err := settle(v.page); err != nil {
		p.add("signing out: %v", err)
	}
	if err := v.page.Navigate(target); err != nil {
		p.add("asking for the protected page after signing out: %v", err)
	}
	s, err := settle(v.page)
	if err != nil {
		p.add("%v", err)
	}
	n, _ := v.secure(&p, s)
	u, _ := url.Parse(s.Href)
	if u == nil || u.Host != v.sc.visitorHost || !strings.HasPrefix(u.Path, "/auth") || len(s.Forms) == 0 || strings.Contains(s.Content, v.sc.marker) {
		p.add("after signing out, the request for %v was not sent to sign in; the browser is at '%v'", pathAndQuery(target), describe(s.Href))
	}
	if got := v.sc.service.since(v.mark, v.method.name); len(got) != 0 {
		p.add("after signing out, the service was reached %d times", len(got))
	}
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("after signing out at '%v', the request for %v was sent to sign in at '%v'; %d requests, all over HTTPS",
		describe(logout), pathAndQuery(target), describe(s.Href), n)
}

// requireDenied signs in a user the portal does not admit and requires the portal to refuse the page asked for, 403,
// with neither the protected content nor the service reached
func (v *visit) requireDenied(target string) (problems, string) {
	var p problems
	v.begin()
	if err := v.page.Navigate(target); err != nil {
		p.add("asking for the protected page: %v", err)
		return v.stopped(p)
	}
	if _, err := settle(v.page); err != nil {
		p.add("%v", err)
		return v.stopped(p)
	}
	if err := v.method.signIn(v.sc, v.page, v.method.denied); err != nil {
		p.add("signing in by %v as '%v': %v", v.method.label, v.method.denied, err)
		return p, ""
	}
	s, err := settle(v.page)
	if err != nil {
		p.add("%v", err)
	}
	n, _ := v.secure(&p, s)
	status := v.documentStatus()
	if strings.Contains(s.Content, v.sc.marker) {
		p.add("'%v', without the permission, received the protected content at '%v'", v.method.denied, describe(s.Href))
	}
	if got := v.sc.service.since(v.mark, v.method.name); len(got) != 0 {
		p.add("'%v', without the permission, reached the service %d times", v.method.denied, len(got))
	}
	if s.Href != target || status != http.StatusForbidden {
		p.add("after signing in '%v', the browser is at '%v', answered %d, not refused at the page it asked for", v.method.denied, describe(s.Href), status)
	}
	if len(p) > 0 {
		return p, ""
	}
	return nil, fmt.Sprintf("'%v' signed in by %v without the permission and was refused: the browser is at '%v', answered %d, and the service was not reached; %d requests, all over HTTPS",
		v.method.denied, v.method.label, describe(s.Href), status, n)
}

// pathAndQuery shows a protected page's path and query, which are the scenario's own, as quoted values
func pathAndQuery(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return "<not a URL>"
	}
	return fmt.Sprintf("path '%v' and query '%v'", u.Path, u.RawQuery)
}

func requestURI(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return ""
	}
	return u.RequestURI()
}

// signInFlow is a fresh visitor's whole sign-in: sent to sign in, signed in, at the page asked for with its content
func (sc *scenario) signInFlow(m method, step string) (problems, string) {
	v, err := sc.newVisit(m)
	if err != nil {
		return problems{fmt.Sprintf("opening a page: %v", err)}, ""
	}
	defer v.close()
	target := sc.protected(m, step)
	p, first := v.requireSentToSignIn(target)
	if len(p) > 0 {
		return p, ""
	}
	p, second := v.requireSignedIn(m.permitted, target)
	if len(p) > 0 {
		return p, ""
	}
	return nil, first + "; " + second
}

// candidateChecks runs every check of a method against the migrated portal: sent to sign in, signed in, the session,
// sign-out, and a user without the permission refused
func (sc *scenario) candidateChecks(m method, check func(name string, fn func() (problems, string)) bool) {
	v, err := sc.newVisit(m)
	if err != nil {
		check(m.name+" sign-in required", func() (problems, string) { return problems{fmt.Sprintf("opening a page: %v", err)}, "" })
		return
	}
	defer v.close()
	first := sc.protected(m, "first")
	required := check(m.name+" sign-in required", func() (problems, string) { return v.requireSentToSignIn(first) })
	signedIn := check(m.name+" sign-in", func() (problems, string) {
		if !required {
			return problems{"the browser was not sent to sign in"}, ""
		}
		return v.requireSignedIn(m.permitted, first)
	})
	check(m.name+" session", func() (problems, string) {
		if !signedIn {
			return problems{"the browser did not sign in"}, ""
		}
		return v.requireSession(sc.protected(m, "again"))
	})
	check(m.name+" sign-out", func() (problems, string) {
		if !signedIn {
			return problems{"the browser did not sign in"}, ""
		}
		return v.requireSignedOut(sc.protected(m, "after"))
	})
	check(m.name+" denied", func() (problems, string) {
		d, err := sc.newVisit(m)
		if err != nil {
			return problems{fmt.Sprintf("opening a page: %v", err)}, ""
		}
		defer d.close()
		return d.requireDenied(sc.protected(m, "denied"))
	})
}

// faults are the controls: each changes what the front passes on, as a broken portal or service would, and requires
// a check to fail for that reason alone. each runs against the migrated portal by password, behind a front that sets
// no forwarding headers.
func (sc *scenario) faults(t *testing.T) {
	defer sc.front.SetTamper(nil)
	pw := methods[0]

	sc.front.SetTamper(func(resp *http.Response) error {
		if !strings.HasPrefix(resp.Request.URL.Path, "/"+pw.name+"/") || resp.StatusCode != http.StatusOK {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		replaceBody(resp, bytes.ReplaceAll(body, []byte(sc.marker), []byte("other content")))
		return nil
	})
	sc.h.control(t, "fault altered content", "the protected page altered on its way", func() (problems, string) {
		return sc.signInFlow(pw, "fault-content")
	}, "does not show the run's content")

	sc.front.SetTamper(func(resp *http.Response) error {
		if resp.StatusCode/100 != 3 {
			return nil
		}
		base, _ := url.Parse("https://" + sc.visitorHost + resp.Request.URL.RequestURI())
		if u, err := base.Parse(resp.Header.Get("Location")); err == nil && u.Host == sc.visitorHost {
			u.Scheme = "http"
			resp.Header.Set("Location", u.String())
		}
		return nil
	})
	sc.h.control(t, "fault plain-HTTP redirect", "the portal's redirects sent over plain HTTP", func() (problems, string) {
		v, err := sc.newVisit(pw)
		if err != nil {
			return problems{fmt.Sprintf("opening a page: %v", err)}, ""
		}
		defer v.close()
		return v.requireSentToSignIn(sc.protected(pw, "fault-http"))
	}, "over plain HTTP", "was not sent to sign in", "a load failed", "asking for the protected page")

	// the first answer for the page sends the visitor to sign in; every later one is the page, as if the portal let
	// a user without the permission through
	var seen atomic.Int32
	sc.front.SetTamper(func(resp *http.Response) error {
		if !strings.HasPrefix(resp.Request.URL.Path, "/"+pw.name+"/fault-denied") || seen.Add(1) == 1 {
			return nil
		}
		resp.StatusCode, resp.Status = http.StatusOK, "200 OK"
		resp.Header.Del("Location")
		resp.Header.Set("Content-Type", "text/html; charset=utf-8")
		page := fmt.Sprintf("<!doctype html>\n<html><body><p id=\"content\">%s</p></body></html>\n", sc.service.contentFor(resp.Request.URL.RequestURI()))
		_ = resp.Body.Close()
		replaceBody(resp, []byte(page))
		return nil
	})
	sc.h.control(t, "fault permission ignored", "a user without the permission let through", func() (problems, string) {
		v, err := sc.newVisit(pw)
		if err != nil {
			return problems{fmt.Sprintf("opening a page: %v", err)}, ""
		}
		defer v.close()
		return v.requireDenied(sc.protected(pw, "fault-denied"))
	}, "received the protected content", "not refused at the page it asked for")
}

func replaceBody(resp *http.Response, body []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
}
