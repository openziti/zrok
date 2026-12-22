//go:build linux

package oidcscenario

// the end-to-end frontend OIDC scenario, run against a live instance by dangerous.linux.bash, which gives it the
// instance's admin secret and copies of its frontend's configuration and Ziti identity. it starts the local provider,
// creates a synthetic account with an environment, and then, for each frontend implementation in turn, runs that
// frontend from the candidate's binary, shares a unique payload publicly through a real OpenZiti listener with that
// frontend's provider named for OAuth, and goes through three scenarios as a browser would:
//
//   - sign-in: the share sends the browser through the frontend's sign-in to the provider, the user approves, the
//     callback returns it to the share, and the payload arrives with the provider and the address the provider gave
//     in zrok-auth-provider and zrok-auth-email; a second request is served without another sign-in;
//   - rejected callback: a second browser's user declines; the callback ends in an error, no session is set, the
//     backend is never reached, and the next request is sent to sign in;
//   - sign-out: the first browser signs out through the frontend's logout; the provider receives the client's
//     revocation of that session's access token, the session is cleared, and the next request is sent to sign in.
//
// nothing the scenario prints may carry a credential, a cookie, a code, a state or a callback URL. failures go
// through fail, and its record through logf, both of which redact (see redactor); the admin secret is also redacted
// by the step that runs it.

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/openziti/zrok/v2/environment/env_core"
	"github.com/openziti/zrok/v2/environment/env_v0_4"
	"github.com/openziti/zrok/v2/rest_client_zrok"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/openziti/zrok/v2/tests/oidcprovider"
)

const (
	// the CLI's default for 'zrok2 share public --oauth-refresh-interval'. a share created through the SDK without one
	// asks the frontend to check its session on every request.
	oauthRefreshInterval = 3 * time.Hour

	// the bound on a frontend's routing a new share: its service list refresh, and for the dynamicProxy, the mapping
	// it receives over AMQP or reads from the controller
	routingWait = 90 * time.Second

	payloadBytes = 64 << 10
	sharePath    = "/protected"
	userDomain   = "oidc-scenario.invalid"
	logLines     = 40
)

var (
	kinds     = []string{"publicProxy", "dynamicProxy"}
	scenarios = []string{"sign-in", "rejected callback", "sign-out"}
)

// settings is what dangerous.linux.bash gives the scenario
type settings struct {
	apiEndpoint    string
	adminToken     string
	binary         string
	frontendConfig string
	frontendHome   string
	namespace      string
}

func loadSettings(t *testing.T) *settings {
	t.Helper()
	if os.Getenv("ZROK2_OIDC_FRONTEND_CONFIG") == "" {
		t.Skip("ZROK2_OIDC_FRONTEND_CONFIG not set; the frontend OIDC scenario runs only through dangerous.linux.bash")
	}
	var missing []string
	get := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	s := &settings{
		apiEndpoint:    strings.TrimSuffix(get("ZROK2_API_ENDPOINT"), "/"),
		adminToken:     get("ZROK2_ADMIN_TOKEN"),
		binary:         get("ZROK2_OIDC_BINARY"),
		frontendConfig: get("ZROK2_OIDC_FRONTEND_CONFIG"),
		frontendHome:   get("ZROK2_OIDC_FRONTEND_HOME"),
		namespace:      get("ZROK2_OIDC_NAMESPACE"),
	}
	if len(missing) > 0 {
		t.Fatalf("the scenario's configuration is incomplete: '%v' not set", strings.Join(missing, "', '"))
	}
	if info, err := os.Stat(s.binary); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("ZROK2_OIDC_BINARY '%v' is not an executable file", s.binary)
	}
	return s
}

// scenario is one run's state
type scenario struct {
	*settings
	red      *redactor
	zrok     *rest_client_zrok.Zrok
	deployed *deployedFrontend
	provider *oidcprovider.Provider
	caFile   string
	root     env_core.Root
	users    map[string]oidcprovider.Identity
}

// fail reports a failure, redacted, and ends the test
func (sc *scenario) fail(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Fatal(sc.red.redact(fmt.Sprintf(format, args...)))
}

// logf records a step of the scenario, redacted, in the test log and, when ZROK2_OIDC_REPORT names a file, there too,
// so that the step shows the evidence of a passing run, which check-results.py does not print
func (sc *scenario) logf(t *testing.T, format string, args ...any) {
	t.Helper()
	line := sc.red.redact(fmt.Sprintf(format, args...))
	t.Log(line)
	if report := os.Getenv("ZROK2_OIDC_REPORT"); report != "" {
		f, err := os.OpenFile(report, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("recording the scenario's report: %v", err)
		}
		defer func() { _ = f.Close() }()
		if _, err := fmt.Fprintf(f, "%s: %s\n", t.Name(), line); err != nil {
			t.Fatalf("recording the scenario's report: %v", err)
		}
	}
}

func TestFrontendOIDCScenario(t *testing.T) {
	s := loadSettings(t)
	sc := &scenario{settings: s, red: &redactor{}, users: map[string]oidcprovider.Identity{}}
	sc.red.add(s.adminToken)
	api, err := url.Parse(s.apiEndpoint)
	if err != nil || api.Host == "" {
		t.Fatalf("ZROK2_API_ENDPOINT '%v' is not a URL", s.apiEndpoint)
	}
	transport := httptransport.New(api.Host, "/api/v2", []string{api.Scheme})
	transport.Producers["application/zrok.v1+json"] = runtime.JSONProducer()
	transport.Consumers["application/zrok.v1+json"] = runtime.JSONConsumer()
	sc.zrok = rest_client_zrok.New(transport, nil)

	if sc.deployed, err = loadDeployedFrontend(s.frontendConfig); err != nil {
		sc.fail(t, "%v", err)
	}
	sc.red.add(sc.deployed.amqpPassword())
	if _, err := os.Stat(identityPath(s.frontendHome, sc.deployed.Identity)); err != nil {
		sc.fail(t, "the frontends' home holds no identity '%v'", sc.deployed.Identity)
	}

	var users []oidcprovider.Identity
	for _, kind := range kinds {
		name := strings.ToLower(kind)
		u := oidcprovider.Identity{Login: name + "-user", Subject: randomHex(8), Email: name + "-user@" + userDomain}
		sc.users[kind] = u
		users = append(users, u)
	}
	sc.provider = oidcprovider.New(t, users...)
	sc.red.from(sc.provider.Secrets)
	sc.caFile = filepath.Join(t.TempDir(), "provider-authority.pem")
	if err := os.WriteFile(sc.caFile, sc.provider.CAPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	sc.logf(t, "the frontends run '%v', which reports '%v'; the provider is at '%v'", s.binary,
		binaryVersion(s.binary, s.frontendHome, sc.caFile), sc.provider.Issuer())
	sc.root = sc.enable(t)

	// each frontend runs whether or not the other passed, and each scenario must have run and passed
	passed := map[string]bool{}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) { sc.frontend(t, kind, passed) })
	}
	for _, kind := range kinds {
		for _, name := range scenarios {
			if !passed[kind+"/"+name] {
				t.Errorf("'%v' through '%v' did not pass", name, kind)
			}
		}
	}
}

// enable creates the synthetic account, which is retained, and enables an environment for it in a root of its own,
// released when the test ends
func (sc *scenario) enable(t *testing.T) env_core.Root {
	t.Helper()
	email := fmt.Sprintf("scenario-%d-oidc@zrok.internal", time.Now().UnixNano())
	password := randomHex(12) + "Aa1!"
	sc.red.add(password)
	req := admin.NewCreateAccountParams()
	req.Body = admin.CreateAccountBody{Email: email, Password: password}
	created, err := sc.zrok.Admin.CreateAccount(req, httptransport.APIKeyAuth("X-TOKEN", "header", sc.adminToken))
	if err != nil {
		sc.fail(t, "creating the synthetic account: %v", err)
	}
	if created.Payload == nil || created.Payload.AccountToken == "" {
		sc.fail(t, "creating the synthetic account returned no account token")
	}
	accountToken := created.Payload.AccountToken
	sc.red.add(accountToken)
	sc.logf(t, "synthetic account '%v', retained", email)

	env_v0_4.SetRootDirName(t.TempDir())
	root, err := env_v0_4.Default()
	if err != nil {
		t.Fatal(err)
	}
	if err := root.SetConfig(&env_core.Config{ApiEndpoint: sc.apiEndpoint}); err != nil {
		t.Fatal(err)
	}
	if err := root.SetEnvironment(&env_core.Environment{AccountToken: accountToken, ApiEndpoint: sc.apiEndpoint}); err != nil {
		sc.fail(t, "storing the account: %v", err)
	}
	env, err := sdk.EnableEnvironment(root, &sdk.EnableRequest{Description: "oidc scenario", Host: "oidc-scenario"})
	if err != nil {
		sc.fail(t, "enabling an environment for the account: %v", err)
	}
	t.Cleanup(func() {
		if err := sdk.DisableEnvironment(env, root); err != nil {
			t.Error(sc.red.redact(fmt.Sprintf("releasing the environment '%v': %v", env.ZitiIdentity, err)))
		}
	})
	if err := root.SetEnvironment(&env_core.Environment{AccountToken: accountToken, ZitiIdentity: env.ZitiIdentity, ApiEndpoint: sc.apiEndpoint}); err != nil {
		sc.fail(t, "storing the environment: %v", err)
	}
	if err := root.SaveZitiIdentityNamed(root.EnvironmentIdentityName(), env.ZitiConfig); err != nil {
		sc.fail(t, "storing the environment's identity: %v", err)
	}
	return root
}

// frontend runs one frontend implementation and its three scenarios, recording in passed which passed
func (sc *scenario) frontend(t *testing.T, kind string, passed map[string]bool) {
	fe := newFrontendSpec(t, kind, sc.deployed.HostMatch)
	fe.client = sc.provider.Register("zrok-"+strings.ToLower(kind), fe.redirectURI())
	sc.red.add(fe.signingKey, fe.encryptionKey)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, kind+".yml")
	cfg := fe.configuration(sc.deployed, identityPath(sc.frontendHome, sc.deployed.Identity), sc.provider.Issuer())
	if err := writeConfiguration(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	command := map[string]string{"publicProxy": "public", "dynamicProxy": "dynamicProxy"}[kind]
	proc := startFrontend(t, kind, sc.binary, sc.frontendHome, sc.caFile, dir, filepath.Join(dir, kind+".log"), "access", command, cfgPath)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the '%v' frontend's output, its last %d lines, redacted:\n%s", kind, logLines, sc.red.redact(proc.tail(logLines)))
		}
		sc.logf(t, "stopped the '%v' frontend: '%v'", kind, proc.stop())
	})
	if err := proc.awaitListening(fe.listen, fe.oauthListen); err != nil {
		sc.fail(t, "%v", err)
	}
	sc.logf(t, "the '%v' frontend listens at '%v', its sign-in at '%v'", kind, fe.listen, fe.endpoint)

	shr := sc.share(t, fe, proc)

	var s *session
	passed[kind+"/sign-in"] = t.Run("sign-in", func(t *testing.T) { s = sc.signIn(t, fe, shr) })
	passed[kind+"/rejected callback"] = t.Run("rejected callback", func(t *testing.T) { sc.rejected(t, fe, shr) })
	passed[kind+"/sign-out"] = t.Run("sign-out", func(t *testing.T) { sc.signOut(t, fe, shr, s) })
}

// backend serves the share's payload and records what the frontend told it about each request
type backend struct {
	payload  []byte
	mu       sync.Mutex
	requests []backendRequest
}

type backendRequest struct {
	provider, email string
}

func (be *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	be.mu.Lock()
	be.requests = append(be.requests, backendRequest{provider: r.Header.Get("zrok-auth-provider"), email: r.Header.Get("zrok-auth-email")})
	be.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(be.payload)
}

func (be *backend) seen() []backendRequest {
	be.mu.Lock()
	defer be.mu.Unlock()
	return slices.Clone(be.requests)
}

// share is the frontend's view of a share: where a browser reaches it, and its backend
type share struct {
	token   string
	address string // host:port
	url     string
	backend *backend
}

// share shares a unique payload publicly in the namespace, with the frontend's provider for OAuth, through an
// OpenZiti listener, and waits for the frontend to route it. the share and listener go when the test ends.
func (sc *scenario) share(t *testing.T, fe *frontendSpec, proc *frontendProcess) *share {
	t.Helper()
	payload := make([]byte, payloadBytes)
	_, _ = rand.Read(payload)
	shr, err := sdk.CreateShare(sc.root, &sdk.ShareRequest{
		BackendMode:               sdk.ProxyBackendMode,
		ShareMode:                 sdk.PublicShareMode,
		Target:                    "oidc-scenario",
		NameSelections:            []sdk.NameSelection{{NamespaceToken: sc.namespace}},
		OauthProvider:             fe.provider,
		OauthEmailAddressPatterns: []string{"*@" + userDomain},
		OauthRefreshInterval:      oauthRefreshInterval,
	})
	if err != nil {
		sc.fail(t, "creating the public share for '%v': %v", fe.kind, err)
	}
	t.Cleanup(func() {
		if err := sdk.DeleteShare(sc.root, shr); err != nil {
			t.Error(sc.red.redact(fmt.Sprintf("releasing the share '%v': %v", shr.Token, err)))
		}
	})
	if len(shr.FrontendEndpoints) != 1 || strings.ContainsAny(shr.FrontendEndpoints[0], ":/") {
		sc.fail(t, "the share '%v' has frontend endpoints '%v', not one host name", shr.Token, strings.Join(shr.FrontendEndpoints, "', '"))
	}
	// the dynamicProxy maps the share's name; publicProxy takes the share's token from the first label
	host := shr.FrontendEndpoints[0]
	if fe.kind == "publicProxy" {
		host = shr.Token + "." + fe.zone
	}
	if !strings.HasSuffix(host, "."+fe.zone) {
		sc.fail(t, "the share's host '%v' is not under '%v', which the session cookie's domain covers", host, fe.zone)
	}

	listener, err := sdk.NewListener(shr.Token, sc.root)
	if err != nil {
		sc.fail(t, "listening for the share '%v': %v", shr.Token, err)
	}
	be := &backend{payload: payload}
	server := &http.Server{Handler: be, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	s := &share{token: shr.Token, address: net.JoinHostPort(host, fe.port()), backend: be}
	s.url = "http://" + s.address + sharePath
	sc.awaitRoute(t, fe, proc, s)
	return s
}

// awaitRoute waits until the frontend routes the share: a request without a session is sent to sign in
func (sc *scenario) awaitRoute(t *testing.T, fe *frontendSpec, proc *frontendProcess, s *share) {
	t.Helper()
	b := sc.browser(fe, s)
	login := fe.endpoint + fe.loginPath() + "?"
	deadline := time.Now().Add(routingWait)
	last := "no answer"
	for {
		if proc.exited() {
			sc.fail(t, "the '%v' frontend exited (%v)", fe.kind, proc.cmd.ProcessState)
		}
		p, err := b.visitOnce(s.url)
		switch {
		case err != nil:
			last = err.Error()
		case p.status == http.StatusFound && strings.HasPrefix(p.location, login):
			if n := len(s.backend.seen()); n != 0 {
				sc.fail(t, "the backend of '%v' was reached %d times without a session", s.url, n)
			}
			sc.logf(t, "'%v' sends a browser without a session to sign in at '%v'", s.url, fe.endpoint+fe.loginPath())
			return
		case bytes.Equal(p.body, s.backend.payload):
			sc.fail(t, "the '%v' frontend served '%v' without sign-in", fe.kind, s.url)
		default:
			last = fmt.Sprintf("HTTP %d", p.status)
			if p.location != "" {
				last += fmt.Sprintf(" to '%v'", describeString(p.location))
			}
		}
		if time.Now().After(deadline) {
			sc.fail(t, "the '%v' frontend did not send '%v' to sign in within %v; last: %v", fe.kind, s.url, routingWait, last)
		}
		time.Sleep(2 * time.Second)
	}
}

// browser returns a new browser that reaches the share, the frontend's sign-in and the provider; its cookies are
// redacted from everything the scenario prints
func (sc *scenario) browser(fe *frontendSpec, s *share) *browser {
	b := newBrowser(sc.provider.Roots(), s.address, fe.endpointAddress(), sc.provider.Address())
	sc.red.from(func() []string { return b.cookieValues(s.url, fe.endpoint+"/") })
	return b
}

// session is a signed-in browser and the access token the provider issued for its sign-in
type session struct {
	browser     *browser
	accessToken string
}

func (sc *scenario) signIn(t *testing.T, fe *frontendSpec, s *share) *session {
	user := sc.users[fe.kind]
	b := sc.browser(fe, s)
	before := sc.provider.ActivityOf(fe.client.ID)
	seen := len(s.backend.seen())

	p := sc.requireSignInPage(t, fe, s, b)
	p, err := b.submit(p, map[string]string{"login": user.Login, "decision": "approve"})
	if err != nil {
		sc.fail(t, "signing in: %v", err)
	}
	// the provider returned the browser to the frontend's callback, which returned it to the share
	if len(p.hops) != 2 || !at(p.hops[0], fe.endpointAddress(), fe.callbackPath()) || p.url.String() != s.url {
		sc.fail(t, "after sign-in the browser went '%v', not through '%v' back to '%v'", hops(p), fe.endpoint+fe.callbackPath(), s.url)
	}
	if p.status != http.StatusOK || !bytes.Equal(p.body, s.backend.payload) {
		sc.fail(t, "after sign-in '%v' answered HTTP %d with %d bytes, not the %d-byte payload", s.url, p.status, len(p.body), payloadBytes)
	}
	after := sc.provider.ActivityOf(fe.client.ID)
	if after.SignInPages != before.SignInPages+1 || after.Codes != before.Codes+1 || len(after.Tokens) != len(before.Tokens)+1 {
		sc.fail(t, "the provider served %d sign-in pages, issued %d codes and %d access tokens for the sign-in, not one of each",
			after.SignInPages-before.SignInPages, after.Codes-before.Codes, len(after.Tokens)-len(before.Tokens))
	}
	accessToken := after.Tokens[len(after.Tokens)-1]
	if userinfo, revoked, _ := sc.provider.AccessToken(accessToken); userinfo < 1 || revoked {
		sc.fail(t, "the frontend asked UserInfo %d times with the sign-in's access token (revoked: %v)", userinfo, revoked)
	}
	if !b.hasCookie(s.url, fe.cookie) {
		sc.fail(t, "after sign-in the browser holds no '%v' cookie for '%v'", fe.cookie, s.url)
	}
	got := s.backend.seen()[seen:]
	sc.requireIdentified(t, fe, user, got, 1)
	sc.logf(t, "signed in as '%v' through '%v' and the provider; '%v' delivered its %d-byte payload exactly, with '%v' and '%v' in zrok-auth-provider and zrok-auth-email",
		user.Email, fe.endpoint+fe.loginPath(), s.url, payloadBytes, got[0].provider, got[0].email)

	// the session serves a second request, without another sign-in
	p, err = b.visit(s.url)
	if err != nil {
		sc.fail(t, "requesting '%v' again: %v", s.url, err)
	}
	if len(p.hops) != 0 || p.status != http.StatusOK || !bytes.Equal(p.body, s.backend.payload) {
		sc.fail(t, "requested again, '%v' answered HTTP %d with %d bytes after the redirects '%v', not the payload directly",
			s.url, p.status, len(p.body), hops(p))
	}
	if now := sc.provider.ActivityOf(fe.client.ID); now.SignInPages != after.SignInPages {
		sc.fail(t, "the second request went to sign in again")
	}
	sc.requireIdentified(t, fe, user, s.backend.seen()[seen:], 2)
	sc.logf(t, "a second request delivered the payload exactly, on the session, without another sign-in")
	return &session{browser: b, accessToken: accessToken}
}

func (sc *scenario) rejected(t *testing.T, fe *frontendSpec, s *share) {
	user := sc.users[fe.kind]
	b := sc.browser(fe, s)
	before := sc.provider.ActivityOf(fe.client.ID)
	seen := len(s.backend.seen())

	p := sc.requireSignInPage(t, fe, s, b)
	p, err := b.submit(p, map[string]string{"login": user.Login, "decision": "decline"})
	if err != nil {
		sc.fail(t, "declining the sign-in: %v", err)
	}
	// the provider returned the decline to the frontend's callback, where it ends
	if len(p.hops) != 1 || !at(p.hops[0], fe.endpointAddress(), fe.callbackPath()) || !at(p.url, fe.endpointAddress(), fe.callbackPath()) {
		sc.fail(t, "after the decline the browser went '%v' and ended at '%v', not at '%v'", hops(p), describe(p.url), fe.endpoint+fe.callbackPath())
	}
	if p.status < 400 || bytes.Contains(p.body, s.backend.payload) {
		sc.fail(t, "the callback answered the decline with HTTP %d and %d bytes", p.status, len(p.body))
	}
	after := sc.provider.ActivityOf(fe.client.ID)
	if after.Declined != before.Declined+1 || after.Codes != before.Codes || len(after.Tokens) != len(before.Tokens) {
		sc.fail(t, "for the decline the provider recorded %d declines, %d codes and %d access tokens, not one decline alone",
			after.Declined-before.Declined, after.Codes-before.Codes, len(after.Tokens)-len(before.Tokens))
	}
	if b.hasCookie(s.url, fe.cookie) {
		sc.fail(t, "after the decline the browser holds a '%v' cookie for '%v'", fe.cookie, s.url)
	}
	if n := len(s.backend.seen()) - seen; n != 0 {
		sc.fail(t, "the backend was reached %d times after the decline", n)
	}
	sc.logf(t, "a declined sign-in ended at the callback with HTTP %d; no session was set and nothing was delivered", p.status)

	// the browser is still not signed in
	sc.requireSignInPage(t, fe, s, b)
	if n := len(s.backend.seen()) - seen; n != 0 {
		sc.fail(t, "the backend was reached %d times after the decline", n)
	}
	sc.logf(t, "the next request was sent to sign in again")
}

func (sc *scenario) signOut(t *testing.T, fe *frontendSpec, s *share, signedIn *session) {
	if signedIn == nil {
		t.Fatal("the sign-in did not complete, so there is no session to sign out")
	}
	b := signedIn.browser
	before := sc.provider.ActivityOf(fe.client.ID)
	seen := len(s.backend.seen())

	logout := fe.endpoint + fe.logoutPath()
	p, err := b.visitOnce(logout)
	if err != nil {
		sc.fail(t, "signing out: %v", err)
	}
	if want := fe.endpoint + fe.loginPath(); p.status != http.StatusFound || p.location != want {
		sc.fail(t, "'%v' answered HTTP %d to '%v', not a redirect to '%v'", logout, p.status, describeString(p.location), want)
	}
	after := sc.provider.ActivityOf(fe.client.ID)
	if len(after.Revocations) != len(before.Revocations)+1 {
		sc.fail(t, "the provider received %d revocations from '%v' for the sign-out, not 1", len(after.Revocations)-len(before.Revocations), fe.client.ID)
	}
	r := after.Revocations[len(after.Revocations)-1]
	if r.Token != signedIn.accessToken || !r.Known || r.Hint != "access_token" {
		sc.fail(t, "the sign-out revoked another token (one the provider issued to the client: %v; hint '%v'), not the session's access token", r.Known, r.Hint)
	}
	if _, revoked, _ := sc.provider.AccessToken(signedIn.accessToken); !revoked {
		sc.fail(t, "the session's access token is not revoked")
	}
	if b.hasCookie(s.url, fe.cookie) || b.hasCookie(logout, fe.cookie) {
		sc.fail(t, "after sign-out the browser still holds a '%v' cookie", fe.cookie)
	}
	sc.logf(t, "'%v' signed out: the provider received a revocation of the session's access token, authenticated as '%v' with the hint '%v', and the session cookie was cleared",
		logout, r.Client, r.Hint)

	// the same browser has to sign in again
	sc.requireSignInPage(t, fe, s, b)
	if n := len(s.backend.seen()) - seen; n != 0 {
		sc.fail(t, "the backend was reached %d times after sign-out", n)
	}
	sc.logf(t, "the same browser's next request was sent to sign in again")
}

// requireSignInPage requests the share and requires the browser to be sent through the frontend's sign-in, asked
// for the share and the share's check interval, to the provider's sign-in page; the backend is not reached
func (sc *scenario) requireSignInPage(t *testing.T, fe *frontendSpec, s *share, b *browser) *page {
	t.Helper()
	seen := len(s.backend.seen())
	p, err := b.visit(s.url)
	if err != nil {
		sc.fail(t, "requesting '%v': %v", s.url, err)
	}
	if len(p.hops) != 2 || !at(p.hops[0], fe.endpointAddress(), fe.loginPath()) || !at(p.hops[1], sc.provider.Address(), "/authorize") {
		sc.fail(t, "'%v' sent the browser '%v', not through '%v' to the provider's sign-in", s.url, hops(p), fe.endpoint+fe.loginPath())
	}
	q := p.hops[0].Query()
	if target, interval := q.Get("targetHost"), q.Get("refreshInterval"); target != s.address+sharePath || interval != oauthRefreshInterval.String() {
		sc.fail(t, "the frontend's sign-in was asked for '%v' every '%v', not '%v' every '%v'", target, interval, s.address+sharePath, oauthRefreshInterval)
	}
	if !at(p.url, sc.provider.Address(), "/authorize") || p.status != http.StatusOK || p.contentType != "text/html" {
		sc.fail(t, "the provider answered HTTP %d '%v' at '%v', not with its sign-in page", p.status, p.contentType, describe(p.url))
	}
	if n := len(s.backend.seen()) - seen; n != 0 {
		sc.fail(t, "the backend was reached %d times by a request without a session", n)
	}
	return p
}

// requireIdentified requires the backend's requests to be n, each with the frontend's provider and the user's address
func (sc *scenario) requireIdentified(t *testing.T, fe *frontendSpec, user oidcprovider.Identity, got []backendRequest, n int) {
	t.Helper()
	if len(got) != n {
		sc.fail(t, "the backend received %d requests, not %d", len(got), n)
	}
	for i, r := range got {
		if r.provider != fe.provider || r.email != user.Email {
			sc.fail(t, "the backend's request %d had zrok-auth-provider '%v' and zrok-auth-email '%v', not '%v' and '%v'",
				i+1, r.provider, r.email, fe.provider, user.Email)
		}
	}
}

// hops describes the redirects a page was reached through
func hops(p *page) string {
	var out []string
	for _, h := range p.hops {
		out = append(out, describe(h))
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, "', '")
}
