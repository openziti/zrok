//go:build linux

package oidcscenario

// the scenario's parts, checked without an instance: the provider against the OIDC library both frontends use, as
// they configure it; the configurations the scenario derives from the bootstrap's frontend configuration; how a
// frontend process is run and stopped; where the browser goes; and what the redactor withholds.

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/endpoints/publicProxy"
	"github.com/openziti/zrok/v2/tests/oidcprovider"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test source")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// callbackRecorder stands in for a frontend's callback, so that a browser can be returned to it
func callbackRecorder(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("callback")) }))
	t.Cleanup(s.Close)
	return s
}

// relyingParty configures the library as the frontends do, trusting the provider's authority
func relyingParty(t *testing.T, p *oidcprovider.Provider, c *oidcprovider.Client, secret string) rp.RelyingParty {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.Roots()}}}
	r, err := rp.NewRelyingPartyOIDC(t.Context(), p.Issuer(), c.ID, secret, c.RedirectURI, []string{"openid", "email"},
		rp.WithHTTPClient(client), rp.WithVerifierOpts(rp.WithIssuedAtOffset(5*time.Second)))
	if err != nil {
		t.Fatalf("discovering the provider: %v", err)
	}
	return r
}

// authorizeThrough has the user decide on the provider's sign-in page and returns the callback's query
func authorizeThrough(t *testing.T, b *browser, r rp.RelyingParty, state, login, decision string) url.Values {
	t.Helper()
	params := []rp.URLParamOpt{rp.WithPromptURLParam("login"), rp.WithResponseModeURLParam("query"), rp.WithURLParam("access_type", "offline")}
	var opts []rp.AuthURLOpt
	for _, param := range params {
		opts = append(opts, rp.AuthURLOpt(param))
	}
	p, err := b.visit(rp.AuthURL(state, r, opts...))
	if err != nil {
		t.Fatal(err)
	}
	if p.status != http.StatusOK || p.contentType != "text/html" {
		t.Fatalf("the provider answered HTTP %d '%v', not its sign-in page", p.status, p.contentType)
	}
	p, err = b.submit(p, map[string]string{"login": login, "decision": decision})
	if err != nil {
		t.Fatal(err)
	}
	if p.url.Path != "/callback" {
		t.Fatalf("the decision ended at '%v', not the callback", describe(p.url))
	}
	return p.url.Query()
}

func TestProviderMeetsTheFrontendsLibrary(t *testing.T) {
	user := oidcprovider.Identity{Login: "user", Subject: "subject-1", Email: "user@" + userDomain}
	p := oidcprovider.New(t, user)
	cb := callbackRecorder(t)
	c := p.Register("frontend", cb.URL+"/callback")
	r := relyingParty(t, p, c, c.Secret)
	b := newBrowser(p.Roots(), p.Address(), strings.TrimPrefix(cb.URL, "http://"))
	ctx := t.Context()

	q := authorizeThrough(t, b, r, "state-1", user.Login, "approve")
	if q.Get("state") != "state-1" || q.Get("code") == "" || q.Get("error") != "" {
		t.Fatal("an approved sign-in did not return a code and the client's state")
	}
	tokens, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, q.Get("code"), r)
	if err != nil {
		t.Fatalf("exchanging the code and verifying the ID token: %v", err)
	}
	if tokens.IDTokenClaims.GetSubject() != user.Subject || tokens.IDTokenClaims.Email != "" {
		t.Error("the ID token does not name the user's subject alone")
	}
	info, err := rp.Userinfo[*oidc.UserInfo](ctx, tokens.AccessToken, tokens.TokenType, tokens.IDTokenClaims.GetSubject(), r)
	if err != nil || info.Email != user.Email {
		t.Fatalf("UserInfo did not give the user's address: %v", err)
	}
	if _, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, q.Get("code"), r); err == nil {
		t.Error("a code was exchanged twice")
	}

	// a client that does not hold its secret can neither exchange a code nor revoke a token
	wrong := relyingParty(t, p, c, "not-the-secret")
	q = authorizeThrough(t, b, r, "state-2", user.Login, "approve")
	if _, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, q.Get("code"), wrong); err == nil {
		t.Error("a code was exchanged without the client's secret")
	}
	if err := rp.RevokeToken(ctx, wrong, tokens.AccessToken, "access_token"); err == nil {
		t.Error("a revocation without the client's secret was accepted")
	}
	if _, revoked, _ := p.AccessToken(tokens.AccessToken); revoked {
		t.Error("a revocation without the client's secret revoked the token")
	}

	// the frontends' sign-out revokes the access token, which then answers no UserInfo
	if err := rp.RevokeToken(ctx, r, tokens.AccessToken, "access_token"); err != nil {
		t.Fatalf("revoking the access token: %v", err)
	}
	a := p.ActivityOf(c.ID)
	if len(a.Revocations) != 1 || a.Revocations[0].Token != tokens.AccessToken || !a.Revocations[0].Known || a.Revocations[0].Hint != "access_token" {
		t.Errorf("the provider recorded %d revocations, not the client's one of the access token", len(a.Revocations))
	}
	if _, err := rp.Userinfo[*oidc.UserInfo](ctx, tokens.AccessToken, tokens.TokenType, user.Subject, r); err == nil {
		t.Error("a revoked access token answered UserInfo")
	}

	// a decline returns access_denied and the state, and no code
	q = authorizeThrough(t, b, r, "state-3", user.Login, "decline")
	if q.Get("error") != "access_denied" || q.Get("state") != "state-3" || q.Has("code") {
		t.Errorf("a declined sign-in returned error '%v' and a code: %v", q.Get("error"), q.Has("code"))
	}
	if a := p.ActivityOf(c.ID); a.SignInPages != 3 || a.Declined != 1 || a.Codes != 2 || len(a.Tokens) != 1 {
		t.Errorf("the provider served %d pages, recorded %d declines, issued %d codes and %d tokens", a.SignInPages, a.Declined, a.Codes, len(a.Tokens))
	}

	// a redirect URI other than the client's is refused at the provider, never redirected to
	u, _ := url.Parse(rp.AuthURL("state-4", r))
	v := u.Query()
	v.Set("redirect_uri", "http://elsewhere.invalid/callback")
	u.RawQuery = v.Encode()
	if page, err := b.visitOnce(u.String()); err != nil || page.status != http.StatusBadRequest || page.location != "" {
		t.Errorf("an unregistered redirect URI was not refused: %v", err)
	}

	for _, s := range []string{c.Secret, q.Get("state"), tokens.AccessToken, tokens.IDToken} {
		if !slices.Contains(p.Secrets(), s) {
			t.Error("the provider does not offer a credential it issued or was shown for redaction")
		}
	}
}

// renderBootstrapFrontend renders the frontend configuration zrok2-bootstrap.bash writes, from its own heredoc, with
// synthetic values and no TLS
func renderBootstrapFrontend(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "nfpm", "zrok2-bootstrap.bash"))
	if err != nil {
		t.Fatal(err)
	}
	const open = "cat > \"$FRONTEND_CONFIG\" <<FEEOF\n"
	_, rest, ok := strings.Cut(string(src), open)
	if !ok {
		t.Fatalf("zrok2-bootstrap.bash no longer writes the frontend configuration with '%v'", strings.TrimSpace(open))
	}
	body, _, ok := strings.Cut(rest, "\nFEEOF\n")
	if !ok {
		t.Fatal("zrok2-bootstrap.bash's frontend configuration heredoc has no end")
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-c", "set -o nounset\ncat <<FEEOF\n"+body+"\nFEEOF\n")
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"FRONTEND_TOKEN=qR7xLm2KpZ9w",
		"ZROK2_FRONTEND_BIND=0.0.0.0:8080",
		"ZROK2_AMQP_URL=amqp://guest:synthetic-amqp@127.0.0.1:5672",
		"FRONTEND_HOME=/var/lib/zrok2-frontend",
		"ZROK2_DNS_ZONE=zrok.127.0.0.1.sslip.io",
		"ZROK2_TLS_CERT=",
		"ZROK2_TLS_KEY=",
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rendering the bootstrap's frontend configuration: %v", err)
	}
	return string(out)
}

func TestScenarioFrontendConfigurations(t *testing.T) {
	requireTools(t, "bash")
	dir := t.TempDir()
	deployedPath := filepath.Join(dir, "frontend.yml")
	if err := os.WriteFile(deployedPath, []byte(renderBootstrapFrontend(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := loadDeployedFrontend(deployedPath)
	if err != nil {
		t.Fatal(err)
	}
	if d.FrontendToken != "qR7xLm2KpZ9w" || d.Identity != "public" || d.HostMatch != "zrok.127.0.0.1.sslip.io" ||
		d.MappingRefreshInterval != time.Minute || d.AmqpSubscriber.Url != "amqp://guest:synthetic-amqp@127.0.0.1:5672" ||
		d.AmqpSubscriber.ExchangeName != "dynamicProxy" || d.Controller.ServiceName != "dynamicProxyController" {
		t.Errorf("the deployed configuration read as %+v", *d)
	}
	if d.amqpPassword() != "synthetic-amqp" {
		t.Error("the AMQP password is not offered for redaction")
	}

	const issuer = "https://127.0.0.1:9443"
	home := filepath.Join(dir, "home")
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			fe := newFrontendSpec(t, kind, d.HostMatch)
			fe.client = &oidcprovider.Client{ID: "zrok-" + strings.ToLower(kind), Secret: "synthetic-client-secret", RedirectURI: fe.redirectURI()}
			if !strings.HasPrefix(fe.endpoint, "http://oauth-"+strings.ToLower(kind)+".zrok.127.0.0.1.sslip.io:") || fe.listen == fe.oauthListen {
				t.Errorf("the frontend's endpoint is '%v' and it listens at '%v' and '%v'", fe.endpoint, fe.listen, fe.oauthListen)
			}
			path := filepath.Join(dir, kind+".yml")
			if err := writeConfiguration(path, fe.configuration(d, identityPath(home, d.Identity), issuer)); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the configuration, which holds the client secret and the keys, is not private: %v", err)
			}
			if kind == "publicProxy" {
				// through the frontend's own loader
				cfg := publicProxy.DefaultConfig()
				if err := cfg.Load(path); err != nil {
					t.Fatalf("publicProxy does not load the configuration: %v", err)
				}
				o := cfg.Oauth
				if cfg.Address != fe.listen || cfg.HostMatch != d.HostMatch || cfg.Identity != "public" || o == nil ||
					o.BindAddress != fe.oauthListen || o.EndpointUrl != fe.endpoint || o.CookieName != fe.cookie ||
					o.CookieDomain != d.HostMatch || o.SessionLifetime != time.Hour || o.IntermediateLifetime != 5*time.Minute ||
					o.SigningKey != fe.signingKey || o.EncryptionKey != fe.encryptionKey || len(o.Providers) != 1 || o.Providers[0].Type() != "oidc" {
					t.Fatal("publicProxy loaded another configuration than the scenario's")
				}
				// the provider's configuration type is the frontend's own; its exported fields are read by reflection
				pv := reflect.ValueOf(o.Providers[0]).Elem()
				if pv.FieldByName("Name").String() != fe.provider || pv.FieldByName("ClientId").String() != fe.client.ID ||
					pv.FieldByName("ClientSecret").String() != fe.client.Secret || pv.FieldByName("Issuer").String() != issuer ||
					!reflect.DeepEqual(pv.FieldByName("Scopes").Interface(), []string{"openid", "email"}) {
					t.Error("publicProxy loaded another OIDC provider than the scenario's")
				}
				return
			}
			// the dynamicProxy keeps the deployed frontend's token, subscription and controller service. its own loader
			// needs a Ziti identity and the provider, so the rehearsal runs it with this configuration; here the file
			// as written is read back, key by key
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("the dynamicProxy configuration is not JSON, and so not YAML: %v", err)
			}
			want := map[string]any{
				"v":                        float64(1),
				"frontend_token":           "qR7xLm2KpZ9w",
				"identity":                 "public",
				"bind_address":             fe.listen,
				"mapping_refresh_interval": "1m0s",
				"amqp_subscriber":          map[string]any{"url": "amqp://guest:synthetic-amqp@127.0.0.1:5672", "exchange_name": "dynamicProxy"},
				"controller": map[string]any{"identity_path": filepath.Join(home, ".zrok2", "identities", "public.json"),
					"service_name": "dynamicProxyController"},
				"oauth": map[string]any{
					"bind_address":          fe.oauthListen,
					"endpoint_url":          fe.endpoint,
					"cookie_name":           fe.cookie,
					"cookie_domain":         "zrok.127.0.0.1.sslip.io",
					"session_lifetime":      "1h",
					"intermediate_lifetime": "5m",
					"signing_key":           fe.signingKey,
					"encryption_key":        fe.encryptionKey,
					"providers": []any{map[string]any{"type": "oidc", "name": fe.provider, "client_id": fe.client.ID,
						"client_secret": "synthetic-client-secret", "scopes": []any{"openid", "email"}, "issuer": issuer}},
				},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the dynamicProxy configuration as written is %v", got)
			}
		})
	}
}

func TestFrontendProcessLifecycle(t *testing.T) {
	requireTools(t, "bash")
	dir := t.TempDir()
	t.Setenv("ZROK2_ADMIN_TOKEN", "synthetic-admin-secret")

	// a frontend sees only its own environment, and stops on SIGINT
	fake := filepath.Join(dir, "fake-frontend")
	if err := os.WriteFile(fake, []byte(`#!/bin/bash
trap 'echo interrupted >> "$HOME/record"; exit 0' INT
env > "$HOME/env"
echo "args=$*" >> "$HOME/record"
while :; do sleep 0.1; done
`), 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	p := startFrontend(t, "fake", fake, home, "/synthetic/ca.pem", dir, filepath.Join(dir, "fake.log"), "access", "public", "cfg.yml")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(home, "env")); err == nil {
			break
		}
		if time.Now().After(deadline) || p.exited() {
			t.Fatal("the fake frontend did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if state := p.stop(); state != "exit status 0" {
		t.Errorf("the frontend ended '%v', not on its interrupt handler", state)
	}
	env, _ := os.ReadFile(filepath.Join(home, "env"))
	record, _ := os.ReadFile(filepath.Join(home, "record"))
	if strings.Contains(string(env), "ZROK2_") || !strings.Contains(string(env), "SSL_CERT_FILE=/synthetic/ca.pem\n") ||
		!strings.Contains(string(env), "HOME="+home+"\n") {
		t.Errorf("the frontend's environment was not its own")
	}
	if string(record) != "args=access public cfg.yml\ninterrupted\n" {
		t.Errorf("the frontend recorded '%v'", strings.TrimSpace(string(record)))
	}

	// a frontend that ends before it listens is reported at once, with how it ended
	failing := filepath.Join(dir, "failing-frontend")
	if err := os.WriteFile(failing, []byte("#!/bin/bash\necho 'unable to discover the provider' >&2\nexit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p = startFrontend(t, "failing", failing, home, "/synthetic/ca.pem", dir, filepath.Join(dir, "failing.log"))
	started := time.Now()
	err := p.awaitListening(freeAddress(t))
	if err == nil || !strings.Contains(err.Error(), "exited (exit status 3)") || time.Since(started) > listenWait/2 {
		t.Errorf("a frontend that exited at once was reported as '%v' after %v", err, time.Since(started))
	}
	if !strings.Contains(p.tail(logLines), "unable to discover the provider") {
		t.Error("the frontend's output is not in its log")
	}
	p.stop()
}

func TestBrowserStaysInsideTheScenario(t *testing.T) {
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://elsewhere.invalid:8080/auth/callback?code=synthetic-code&state=synthetic-state", http.StatusFound)
	}))
	t.Cleanup(away.Close)
	b := newBrowser(nil, strings.TrimPrefix(away.URL, "http://"))
	_, err := b.visit(away.URL + "/start?state=synthetic-state")
	if err == nil {
		t.Fatal("the browser followed a redirect outside the scenario")
	}
	if !strings.Contains(err.Error(), "outside the scenario") || !strings.Contains(err.Error(), "http://elsewhere.invalid:8080/auth/callback") {
		t.Errorf("the refusal reads '%v'", err)
	}
	if strings.Contains(err.Error(), "synthetic-") {
		t.Error("the refusal shows a query")
	}
	var refused *url.Error
	if errors.As(err, &refused) {
		t.Error("the refusal is a url.Error, which prints the URL's query")
	}
}

func TestRedactionWithholdsCredentials(t *testing.T) {
	r := &redactor{}
	r.add("synthetic-client-secret", "")
	issued := []string{}
	r.from(func() []string { return issued })
	issued = append(issued, "synthetic-access-token")
	line := "client synthetic-client-secret token synthetic-access-token session " +
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl callback http://oauth.zone:1234/oidc/auth/callback?code=abc&state=def end"
	got := r.redact(line)
	for _, s := range []string{"synthetic-", "eyJ", "code=", "state="} {
		if strings.Contains(got, s) {
			t.Errorf("'%v' is visible in '%v'", s, got)
		}
	}
	if !strings.Contains(got, "http://oauth.zone:1234/oidc/auth/callback?[query withheld] end") || !strings.HasPrefix(got, "client [redacted] token [redacted] session [redacted jwt]") {
		t.Errorf("the redaction reads '%v'", got)
	}
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("'%v' is not installed", tool)
		}
	}
}
