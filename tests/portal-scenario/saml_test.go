//go:build linux

package portalscenario

// the scenario's SAML identity provider: the browser-facing half of one. stage 4d.2's caddyfiletest.SAMLIdP holds
// the signing key and certificate and builds and signs the assertion and response; this serves them to a browser as
// an identity provider does, over TLS with a certificate from the scenario's authority. it takes the share's
// AuthnRequest by the HTTP-Redirect binding, shows a sign-in page on which a user approves or declines, and returns
// an approved user's signed assertion to the share's assertion consumer service by the HTTP-POST binding, in a form
// the page submits itself; an AuthnRequest for another assertion consumer service is refused.
//
// the v2.0.12 portal sends a visitor to the provider's login URL without an AuthnRequest, and accepts a response
// that answers none, which is sign-in started at the provider. the provider answers that as such providers do: the
// same sign-in page, and a response in reply to no request, to the one assertion consumer service it knows. it
// counts the two kinds apart, so that the scenario can tell which kind each portal used.

import (
	"bytes"
	"compress/flate"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/crewjam/saml"
	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	"github.com/openziti/zrok/v2/tests/browser"
)

// samlEntityID is the share's entity ID, which the Caddyfiles name and the provider sends as the audience
const samlEntityID = "urn:zrok:portal-scenario"

type samlSignIn struct {
	request    saml.AuthnRequest
	relayState string
	solicited  bool // the share sent an AuthnRequest
}

type samlProvider struct {
	idp    *caddyfiletest.SAMLIdP
	server *httptest.Server
	acs    string
	users  map[string]string // login -> email
	// metadata and cert are the files the Caddyfile reads: the provider's metadata and its signing certificate
	metadata, cert string

	mu       sync.Mutex
	pending  map[string]*samlSignIn
	signIns  int          // sign-in pages served
	answered map[bool]int // signed responses returned, by whether they answered an AuthnRequest
	issued   []string
	failure  error
}

var samlSignInPage = template.Must(template.New("saml-sign-in").Parse(`<!doctype html>
<html><head><title>sign in</title></head><body>
<form method="post" action="/sso/signin">
<input type="hidden" name="request" value="{{.}}">
<label>login <input name="login"></label>
<button name="decision" value="approve">sign in</button>
<button name="decision" value="decline">decline</button>
</form>
</body></html>
`))

var samlPostPage = template.Must(template.New("saml-post").Parse(`<!doctype html>
<html><head><title>signing in</title></head><body>
<form method="post" action="{{.ACS}}">
<input type="hidden" name="SAMLResponse" value="{{.Response}}">
<input type="hidden" name="RelayState" value="{{.RelayState}}">
<noscript><button type="submit">continue</button></noscript>
</form>
<script>document.forms[0].submit();</script>
</body></html>
`))

// newSAMLProvider starts the provider on a loopback port for the share's assertion consumer service, and writes its
// metadata and signing certificate into dir; it stops when the test ends
func newSAMLProvider(t *testing.T, authority *browser.Authority, acs, dir string, users map[string]string) *samlProvider {
	t.Helper()
	p := &samlProvider{idp: caddyfiletest.NewSAMLIdP(t), acs: acs, users: users, pending: map[string]*samlSignIn{}, answered: map[bool]int{}}
	p.idp.SPEntityID = samlEntityID
	cert, err := authority.Certificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sso", p.sso)
	mux.HandleFunc("POST /sso/signin", p.signIn)
	p.server = httptest.NewUnstartedServer(mux)
	p.server.TLS = &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}
	p.server.StartTLS()
	t.Cleanup(p.server.Close)

	sso, err := url.Parse(p.server.URL + "/sso")
	if err != nil {
		t.Fatal(err)
	}
	p.idp.IdP.SSOURL = *sso
	metadata, err := xml.Marshal(p.idp.IdP.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	p.metadata = filepath.Join(dir, "saml-metadata.xml")
	p.cert = filepath.Join(dir, "saml-signing.pem")
	if err := os.WriteFile(p.metadata, metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.idp.Cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// loginURL is where the share sends a browser to sign in
func (p *samlProvider) loginURL() string { return p.server.URL + "/sso" }

func (p *samlProvider) address() string { return p.server.Listener.Addr().String() }

// sso takes an AuthnRequest by the HTTP-Redirect binding, or none, and answers with the sign-in page
func (p *samlProvider) sso(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("SAMLRequest") == "" {
		p.page(w, &samlSignIn{})
		return
	}
	deflated, err := base64.StdEncoding.DecodeString(r.URL.Query().Get("SAMLRequest"))
	if err != nil {
		http.Error(w, "the request is not base64", http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(deflated)), 1<<20))
	if err != nil {
		http.Error(w, "the request does not inflate", http.StatusBadRequest)
		return
	}
	var req saml.AuthnRequest
	if err := xml.Unmarshal(raw, &req); err != nil || req.ID == "" {
		http.Error(w, "the request does not parse", http.StatusBadRequest)
		return
	}
	if req.AssertionConsumerServiceURL != "" && req.AssertionConsumerServiceURL != p.acs {
		http.Error(w, "the request names another assertion consumer service", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.issued = append(p.issued, r.URL.Query().Get("RelayState"), r.URL.Query().Get("SAMLRequest"))
	p.mu.Unlock()
	p.page(w, &samlSignIn{request: req, relayState: r.URL.Query().Get("RelayState"), solicited: true})
}

// page shows the sign-in page for a sign-in
func (p *samlProvider) page(w http.ResponseWriter, s *samlSignIn) {
	id := randomHex(16)
	p.mu.Lock()
	p.pending[id] = s
	p.signIns++
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = samlSignInPage.Execute(w, id)
}

// signIn takes the user's decision: an approved, known user's signed assertion goes back to the share in a form
// the page posts; a decline goes nowhere
func (p *samlProvider) signIn(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	s := p.pending[r.PostFormValue("request")]
	delete(p.pending, r.PostFormValue("request"))
	p.mu.Unlock()
	if s == nil {
		http.Error(w, "no such sign-in", http.StatusBadRequest)
		return
	}
	if r.PostFormValue("decision") != "approve" {
		_, _ = io.WriteString(w, "declined")
		return
	}
	email, found := p.users[r.PostFormValue("login")]
	if !found {
		http.Error(w, "unknown user", http.StatusForbidden)
		return
	}
	response, err := p.respond(s, email)
	if err != nil {
		p.mu.Lock()
		p.failure = err
		p.mu.Unlock()
		http.Error(w, "the response could not be made", http.StatusInternalServerError)
		return
	}
	encoded := base64.StdEncoding.EncodeToString(response)
	p.mu.Lock()
	p.answered[s.solicited]++
	p.issued = append(p.issued, encoded)
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = samlPostPage.Execute(w, map[string]string{"ACS": p.acs, "Response": encoded, "RelayState": s.relayState})
}

// respond signs the user's assertion with caddyfiletest's provider and wraps it in a response to the request. that
// provider reports a failure through a test; a failure here is recorded instead and fails the sign-in.
func (p *samlProvider) respond(s *samlSignIn, email string) (out []byte, err error) {
	rec := &recorder{}
	defer func() {
		if r := recover(); r != nil || rec.failed {
			out, err = nil, fmt.Errorf("signing the assertion: %v %v", r, rec.messages)
		}
	}()
	tx := &caddyfiletest.SAMLTransaction{IdP: p.idp, Request: s.request, RelayState: s.relayState, ACS: p.acs}
	return p.idp.Response(rec, tx, p.idp.SignedAssertion(rec, tx, email)), nil
}

// counts returns how many sign-in pages the provider served, how many signed responses it returned in answer to an
// AuthnRequest and to none, and the failure it recorded, if any
func (p *samlProvider) counts() (signIns, solicited, unsolicited int, failure error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.signIns, p.answered[true], p.answered[false], p.failure
}

// secrets returns what the provider issued or was shown, for redaction
func (p *samlProvider) secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.issued...)
}

// recorder is the testing.TB that caddyfiletest's provider reports to when it signs outside a test's goroutine
type recorder struct {
	testing.TB
	failed   bool
	messages []string
}

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.failed = true
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}
func (r *recorder) FailNow() {
	r.failed = true
	panic("signing failed")
}
