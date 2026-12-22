//go:build linux

package portalscenario

// the end-to-end authentication portal scenario, run against a live instance by dangerous.linux.bash, which gives it
// the instance's admin secret, the address of the instance's frontend, the candidate's installed zrok2, the zrok2 of
// the v2.0.12 release with its published digest, and the browser and certutil to use.
//
// it takes a share owner through the upgrade. as the owner did before it, the v2.0.12 release's zrok2 enables an
// environment for a synthetic account in a disposable home, creates a reserved name, and shares
// testdata/v2.0.12.Caddyfile on that name: an authentication portal from caddy-security that signs visitors in with a
// password from its local user store, through an OpenID Connect provider and through a SAML identity provider, before
// they reach a protected web service. a visitor signs in by each method. the owner stops the share, which must exit
// cleanly and leave the name reserved and free, and starts the candidate's zrok2 on the same name: first with the
// unchanged file, which must not work, then with testdata/migrated.Caddyfile, the file after the upgrade steps in
// etc/caddy/README.md, with the same variables and the same user store. against the migrated portal a visitor signs
// in by each method, reaches the page asked for, keeps the session, is refused without the permission and signs out.
//
// a headless Chromium with a fresh profile reaches the share by its host name, over HTTPS on a port that is not 443,
// through the test's front: a TLS reverse proxy on loopback whose certificates come from an authority the browser
// trusts in its disposable home, and which forwards every request to the instance's frontend. the frontend routes
// each request over the OpenZiti network to the share's Caddy. the identity providers run in the test, on loopback,
// with certificates from the same authority, and the share reaches them with that authority as its only trust
// anchor. the checks are in checks_test.go; how each is recorded is in harness_test.go.
//
// the share workers are stopped with SIGINT and must exit cleanly. once the last has stopped the controller must list
// no share in the environment; the name is then deleted with the candidate's zrok2 and the environment disabled with
// it, and the controller must list neither. the account is retained, as the inventory's 'scenario' class.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/rest_client_zrok"
	"github.com/openziti/zrok/v2/rest_client_zrok/admin"
	"github.com/openziti/zrok/v2/rest_client_zrok/metadata"
	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/tests/browser"
	"github.com/openziti/zrok/v2/tests/oidcprovider"
)

const (
	// formerVersion is what the v2.0.12 release's zrok2 reports
	formerVersion = "v2.0.12 [dee52cf5]"
	namespace     = "public"

	shareWait   = 60 * time.Second
	routingWait = 90 * time.Second
	stopWait    = 30 * time.Second
	logLines    = 40
)

var (
	endpointPattern = regexp.MustCompile(`following endpoints:(?:\\n|\s)+([a-z0-9][a-z0-9.-]*)`)
	versionPattern  = regexp.MustCompile(`v\d+\.\d+\.\d+\S* \[[0-9a-f]+\]`)
)

// settings is what dangerous.linux.bash gives the scenario
type settings struct {
	apiEndpoint  string
	adminToken   string
	binary       string
	former       string
	formerDigest string
	frontend     string
	browser      string
	certutil     string
}

func loadSettings(t *testing.T) *settings {
	t.Helper()
	if os.Getenv("ZROK2_PORTAL_BINARY") == "" {
		t.Skip("ZROK2_PORTAL_BINARY not set; the authentication portal scenario runs only through dangerous.linux.bash")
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
		apiEndpoint:  strings.TrimSuffix(get("ZROK2_API_ENDPOINT"), "/"),
		adminToken:   get("ZROK2_ADMIN_TOKEN"),
		binary:       get("ZROK2_PORTAL_BINARY"),
		former:       get("ZROK2_PORTAL_FORMER_BINARY"),
		formerDigest: get("ZROK2_PORTAL_FORMER_SHA256"),
		frontend:     get("ZROK2_PORTAL_FRONTEND"),
		browser:      get("ZROK2_PORTAL_BROWSER"),
		certutil:     get("ZROK2_PORTAL_CERTUTIL"),
	}
	if len(missing) > 0 {
		t.Fatalf("the scenario's configuration is incomplete: '%v' not set", strings.Join(missing, "', '"))
	}
	for _, f := range []string{s.binary, s.former, s.browser, s.certutil} {
		if info, err := os.Stat(f); err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("'%v' is not an executable file", f)
		}
	}
	return s
}

// scenario is one run's state
type scenario struct {
	*settings
	h       *harness
	zrok    *rest_client_zrok.Zrok
	run     string
	digests map[string]string // binary -> SHA-256

	accountToken string
	home         string
	envZId       string
	name         string
	host         string // the share's host name
	visitorHost  string // the share's host as visitors reach it: the host and the front's port

	authority            *browser.Authority
	front                *browser.Front
	browser              *browser.Browser
	service              *service
	oidc                 *oidcprovider.Provider
	oidcClient           *oidcprovider.Client
	saml                 *samlProvider
	passwords            map[string]string
	store                string   // the portal's local user store
	portalEnv            []string // the variables the Caddyfiles read
	caddyfiles           string   // where the rendered Caddyfiles are written
	marker               string
	requireSolicitedSAML bool // SAML sign-in must answer the share's request, as the candidate's must
}

func TestAuthenticationPortalScenario(t *testing.T) {
	s := loadSettings(t)
	sc := &scenario{settings: s, h: newHarness(os.Getenv("ZROK2_PORTAL_REPORT")), digests: map[string]string{}}
	sc.h.red.add(s.adminToken)
	api, err := url.Parse(s.apiEndpoint)
	if err != nil || api.Host == "" {
		t.Fatalf("ZROK2_API_ENDPOINT '%v' is not a URL", s.apiEndpoint)
	}
	transport := httptransport.New(api.Host, "/api/v2", []string{api.Scheme})
	transport.Producers["application/zrok.v1+json"] = runtime.JSONProducer()
	transport.Consumers["application/zrok.v1+json"] = runtime.JSONConsumer()
	sc.zrok = rest_client_zrok.New(transport, nil)
	now := fmt.Sprint(time.Now().UnixNano())
	sc.run = now
	sc.name = "portal" + now[len(now)-9:]
	sc.marker = "portal scenario " + randomHex(8)

	sc.verifyBinaries(t)
	sc.enable(t)
	sc.createName(t)
	sc.prepare(t)

	former := sc.baseline(t)
	sc.unmigrated(t, former)
	sc.migrated(t)
	sc.h.requireAll(t, len(methods)+1+len(methods)*5+1+3)
}

// verifyBinaries requires the release's zrok2 to have the published digest and report the release's version, and
// records the candidate's digest and version
func (sc *scenario) verifyBinaries(t *testing.T) {
	t.Helper()
	for _, binary := range []string{sc.former, sc.binary} {
		digest, err := fileDigest(binary)
		if err != nil {
			sc.h.fail(t, "reading '%v': %v", binary, err)
		}
		sc.digests[binary] = digest
	}
	if sc.digests[sc.former] != strings.ToLower(sc.formerDigest) {
		sc.h.fail(t, "the release's zrok2 '%v' has the SHA-256 '%v', not the published '%v'", sc.former, sc.digests[sc.former], sc.formerDigest)
	}
	if v := sc.version(t, sc.former); v != formerVersion {
		sc.h.fail(t, "the release's zrok2 '%v' reports '%v', not '%v'", sc.former, v, formerVersion)
	}
	sc.h.logf(t, "the v2.0.12 share worker is '%v', SHA-256 '%v' as published, reporting '%v'", sc.former, sc.digests[sc.former], formerVersion)
	sc.h.logf(t, "the candidate's share worker is '%v', SHA-256 '%v', reporting '%v'", sc.binary, sc.digests[sc.binary], sc.version(t, sc.binary))
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// version reports what a zrok2 says it is
func (sc *scenario) version(t *testing.T, binary string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "version")
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	if v := versionPattern.FindString(string(out)); v != "" {
		return v
	}
	return "unknown"
}

// env is the environment of every zrok2 the scenario runs: its disposable home and the instance's endpoint, and
// nothing of the step's own, the admin secret included
func (sc *scenario) env() []string {
	return []string{"HOME=" + sc.home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "ZROK2_API_ENDPOINT=" + sc.apiEndpoint}
}

// command runs a zrok2 to completion
func (sc *scenario) command(binary string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = sc.env()
	cmd.Dir = sc.home
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// enable creates the synthetic account, which is retained, and enables an environment for it with the release's CLI
// in a disposable home, as the owner did; the candidate's CLI disables it when the test ends
func (sc *scenario) enable(t *testing.T) {
	t.Helper()
	email := fmt.Sprintf("scenario-%s-portal@zrok.internal", sc.run)
	password := randomHex(16) + "Aa1!"
	sc.h.red.add(password)
	req := admin.NewCreateAccountParams()
	req.Body = admin.CreateAccountBody{Email: email, Password: password}
	created, err := sc.zrok.Admin.CreateAccount(req, httptransport.APIKeyAuth("X-TOKEN", "header", sc.adminToken))
	if err != nil {
		sc.h.fail(t, "creating the synthetic account: %v", err)
	}
	if created.Payload == nil || created.Payload.AccountToken == "" {
		sc.h.fail(t, "creating the synthetic account returned no account token")
	}
	sc.accountToken = created.Payload.AccountToken
	sc.h.red.add(sc.accountToken)
	sc.h.logf(t, "synthetic account '%v', retained", email)

	sc.home = t.TempDir()
	if out, err := sc.command(sc.former, 2*time.Minute, "enable", sc.accountToken, "--headless", "--description", "portal scenario"); err != nil {
		sc.h.fail(t, "the release's 'zrok2 enable' failed: %v; its output, redacted:\n%s", err, sc.h.red.redact(lastLines(out, logLines)))
	}
	// from here an environment may exist, whatever follows
	t.Cleanup(func() { sc.disable(t) })
	// only the identity is read; the file's token is never bound
	var env struct {
		ZitiIdentity string `dd:"ziti_identity"`
	}
	if err := dd.BindFromJSON(&env, filepath.Join(sc.home, ".zrok2", "environment.json")); err != nil || env.ZitiIdentity == "" {
		sc.h.fail(t, "'zrok2 enable' left no environment in its home (%v)", err)
	}
	sc.envZId = env.ZitiIdentity
	if e := sc.environment(t); e == nil {
		sc.h.fail(t, "the controller lists no environment '%v' for the account", sc.envZId)
	}
	sc.h.logf(t, "the release's 'zrok2 enable' enabled the environment '%v' in a disposable home", sc.envZId)
}

// disable disables the environment with the candidate's CLI and requires the controller to list none for the account
func (sc *scenario) disable(t *testing.T) {
	if out, err := sc.command(sc.binary, 2*time.Minute, "disable"); err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("the candidate's 'zrok2 disable' failed: %v; its output:\n%s", err, lastLines(out, logLines))))
		return
	}
	overview, err := sc.overview()
	if err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("reading the account's overview: %v", err)))
		return
	}
	if n := len(overview.Environments); n != 0 {
		t.Errorf("after 'zrok2 disable' the controller lists %d environments for the account", n)
		return
	}
	sc.h.logf(t, "the candidate's 'zrok2 disable' succeeded; the controller lists no environment for the account")
}

// createName creates the reserved name with the release's CLI, as the owner did; the candidate's CLI deletes it when
// the test ends, after the shares have stopped and before the environment is disabled
func (sc *scenario) createName(t *testing.T) {
	t.Helper()
	out, err := sc.command(sc.former, time.Minute, "create", "name", sc.name, "-n", namespace)
	// from here the name may exist, whatever follows
	t.Cleanup(func() { sc.deleteName(t) })
	if err != nil {
		sc.h.fail(t, "the release's 'zrok2 create name' failed: %v; its output, redacted:\n%s", err, sc.h.red.redact(lastLines(out, logLines)))
	}
	overview, err := sc.overview()
	if err != nil {
		sc.h.fail(t, "reading the account's overview: %v", err)
	}
	n := findName(overview, sc.name)
	if n == nil || !n.Reserved || n.ShareToken != "" {
		sc.h.fail(t, "the controller does not list '%v' as a reserved, unused name in '%v'", sc.name, namespace)
	}
	for _, ns := range overview.Namespaces {
		if ns.NamespaceToken == namespace {
			sc.host = sc.name + "." + ns.Name
		}
	}
	if sc.host == "" {
		sc.h.fail(t, "the account has no namespace '%v'", namespace)
	}
	sc.h.logf(t, "the release's 'zrok2 create name' reserved '%v' in '%v', whose host is '%v'", sc.name, namespace, sc.host)
}

// deleteName deletes the name with the candidate's CLI and requires the controller to list it no longer
func (sc *scenario) deleteName(t *testing.T) {
	if out, err := sc.command(sc.binary, time.Minute, "delete", "name", sc.name, "-n", namespace); err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("the candidate's 'zrok2 delete name' failed: %v; its output:\n%s", err, lastLines(out, logLines))))
		return
	}
	overview, err := sc.overview()
	if err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("reading the account's overview: %v", err)))
		return
	}
	if findName(overview, sc.name) != nil {
		t.Errorf("after 'zrok2 delete name' the controller still lists '%v'", sc.name)
		return
	}
	sc.h.logf(t, "the candidate's 'zrok2 delete name' released '%v'", sc.name)
}

func findName(overview *rest_model_zrok.Overview, name string) *rest_model_zrok.OverviewNamesItems0 {
	for _, n := range overview.Names {
		if n != nil && n.Name == name && n.NamespaceToken == namespace {
			return n
		}
	}
	return nil
}

func (sc *scenario) overview() (*rest_model_zrok.Overview, error) {
	ok, err := sc.zrok.Metadata.Overview(metadata.NewOverviewParams(), httptransport.APIKeyAuth("X-TOKEN", "header", sc.accountToken))
	if err != nil {
		return nil, err
	}
	return ok.Payload, nil
}

// environment returns the controller's view of the scenario's environment, or nil
func (sc *scenario) environment(t *testing.T) *rest_model_zrok.EnvironmentAndResources {
	t.Helper()
	overview, err := sc.overview()
	if err != nil {
		sc.h.fail(t, "reading the account's overview: %v", err)
	}
	for _, e := range overview.Environments {
		if e.Environment != nil && e.Environment.ZID == sc.envZId {
			return e
		}
	}
	return nil
}

// prepare starts what the portal and the visitor need, all on loopback: the authority, the front, the identity
// providers, the protected service and the browser, and sets the variables the Caddyfiles read
func (sc *scenario) prepare(t *testing.T) {
	t.Helper()
	var err error
	if sc.authority, err = browser.NewAuthority("zrok portal scenario authority"); err != nil {
		t.Fatal(err)
	}
	if sc.front, err = browser.NewFront(sc.authority, sc.frontend, nil, sc.host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sc.front.Close()
		sc.h.logf(t, "the front received %d requests for '%v'", sc.front.Requests(sc.host), sc.host)
	})
	sc.visitorHost = net.JoinHostPort(sc.host, sc.front.Port())

	dir := t.TempDir()
	sc.caddyfiles = t.TempDir()
	sc.oidc = oidcprovider.NewWithAuthority(t, sc.authority,
		oidcprovider.Identity{Login: "permitted", Subject: randomHex(8), Email: "permitted@oidc.portal-scenario.invalid"},
		oidcprovider.Identity{Login: "denied", Subject: randomHex(8), Email: "denied@oidc.portal-scenario.invalid"})
	sc.oidcClient = sc.oidc.Register("portal-"+randomHex(8), "https://"+sc.visitorHost+"/auth/oauth2/oidc/authorization-code-callback",
		oidcprovider.WithEmailInIDToken())
	sc.h.red.add(sc.oidcClient.Secret)
	sc.h.red.from(sc.oidc.Secrets)
	sc.saml = newSAMLProvider(t, sc.authority, "https://"+sc.visitorHost+"/auth/saml/corporate", dir, map[string]string{
		"permitted": "permitted@saml.portal-scenario.invalid", "denied": "denied@saml.portal-scenario.invalid"})
	sc.h.red.from(sc.saml.secrets)
	sc.service = newService(t, sc.marker)

	anchor := filepath.Join(dir, "authority.pem")
	if err := os.WriteFile(anchor, sc.authority.PEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	sc.store = filepath.Join(dir, "users.json")
	sc.passwords = map[string]string{"owner": randomHex(12) + "Aa1!", "guest": randomHex(12) + "Aa1!"}
	key := randomHex(32)
	sc.h.red.add(sc.passwords["owner"], sc.passwords["guest"], key)
	values := map[string]string{
		"ZROK_PORTAL_KEY":                key,
		"ZROK_PORTAL_USERS":              sc.store,
		"ZROK_PORTAL_PASSWORD":           sc.passwords["owner"],
		"ZROK_PORTAL_GUEST_PASSWORD":     sc.passwords["guest"],
		"ZROK_PORTAL_OIDC_ISSUER":        sc.oidc.Issuer(),
		"ZROK_PORTAL_OIDC_CLIENT_ID":     sc.oidcClient.ID,
		"ZROK_PORTAL_OIDC_CLIENT_SECRET": sc.oidcClient.Secret,
		"ZROK_PORTAL_OIDC_PERMITTED":     "permitted@oidc.portal-scenario.invalid",
		"ZROK_PORTAL_SAML_METADATA":      sc.saml.metadata,
		"ZROK_PORTAL_SAML_CERT":          sc.saml.cert,
		"ZROK_PORTAL_SAML_LOGIN_URL":     sc.saml.loginURL(),
		"ZROK_PORTAL_SAML_PERMITTED":     "permitted@saml.portal-scenario.invalid",
	}
	// the share reaches the identity providers over TLS with the scenario's authority as its one trust anchor
	sc.portalEnv = []string{"SSL_CERT_FILE=" + anchor}
	for _, name := range portalVariables {
		if values[name] == "" {
			t.Fatalf("the scenario sets no '%v'", name)
		}
		sc.portalEnv = append(sc.portalEnv, name+"="+values[name])
	}
	t.Cleanup(func() {
		a := sc.oidc.ActivityOf(sc.oidcClient.ID)
		pages, solicited, unsolicited, failure := sc.saml.counts()
		sc.h.logf(t, "the OpenID Connect provider served %d sign-in pages and issued %d codes and %d tokens; the SAML provider served %d sign-in pages and returned %d signed responses to the share's requests and %d to none",
			a.SignInPages, a.Codes, len(a.Tokens), pages, solicited, unsolicited)
		if failure != nil {
			t.Errorf("the SAML provider failed to sign: %v", failure)
		}
	})

	sc.browser, err = browser.Launch(browser.Options{Executable: sc.settings.browser, Certutil: sc.certutil, Authority: sc.authority,
		Hosts: []string{sc.host}, Dir: t.TempDir()})
	if err != nil {
		sc.h.fail(t, "launching the browser '%v': %v", sc.settings.browser, err)
	}
	t.Cleanup(func() {
		pid := sc.browser.PID()
		how, err := sc.browser.Close()
		if err != nil {
			t.Error(err)
			if out := sc.browser.Output(); out != "" {
				t.Logf("the browser's output, its end:\n%s", lastLines(out, logLines))
			}
			return
		}
		sc.h.logf(t, "the browser (process group '%d') stopped: '%v'; none of its processes remain", pid, how)
	})
	sc.h.logf(t, "the browser is '%v', with a fresh profile; visitors reach the share at '%v', through the front at '%v', forwarding to the frontend at '%v'; the identity providers are at '%v' and '%v'",
		sc.browser.Product(), sc.visitorHost, sc.front.Address, sc.frontend, sc.oidc.Address(), sc.saml.address())

	// once every worker has stopped, the controller must list no share in the environment and the name must be free
	t.Cleanup(func() { sc.released(t) })
}

// baseline runs testdata/v2.0.12.Caddyfile on the release's zrok2, behind a front that sets forwarding headers, as a
// TLS-terminating load balancer does; that is the topology tested, and the release's portal builds its HTTPS
// addresses from those headers. a visitor signs in by each method. the release's portal starts SAML sign-in at the
// provider, without a request, and the provider answers it so. the share is stopped and the name must stay reserved
// and become free. it returns the former file.
//
// the candidate's workers are then given another configured password for 'owner', while the browser keeps signing
// in with the first. neither Caddyfile asks the store to overwrite a password, so the candidate's password sign-in
// passes only if it kept the account the v2.0.12 portal stored, and fails if it made the user again from its
// configuration.
func (sc *scenario) baseline(t *testing.T) string {
	t.Helper()
	former := read(t, formerFile)
	sc.front.SetForwarding(true)
	ch := sc.share(t, sc.former, "v2.0.12", former)
	for _, m := range methods {
		sc.h.check(t, "v2.0.12 "+m.name+" sign-in", func() (problems, string) { return sc.signInFlow(m, "former") })
	}
	sc.stop(t, ch)
	sc.free(t)
	info, err := os.Stat(sc.store)
	if err != nil || info.Size() == 0 {
		sc.h.fail(t, "the v2.0.12 portal left no user store at '%v' (%v)", sc.store, err)
	}
	sc.h.logf(t, "the v2.0.12 portal wrote its user store, %d bytes; the candidate's portal is given the same file", info.Size())
	configured := randomHex(12) + "Aa1!"
	sc.h.red.add(configured)
	replaced := 0
	for i, v := range sc.portalEnv {
		if strings.HasPrefix(v, "ZROK_PORTAL_PASSWORD=") {
			sc.portalEnv[i] = "ZROK_PORTAL_PASSWORD=" + configured
			replaced++
		}
	}
	if replaced != 1 {
		t.Fatalf("the workers' environment has %d 'ZROK_PORTAL_PASSWORD', not 1", replaced)
	}
	sc.h.logf(t, "the candidate's workers are given another 'ZROK_PORTAL_PASSWORD'; 'owner' signs in with the password the v2.0.12 portal stored")
	return former
}

// unmigrated runs the former file on the candidate's zrok2, behind the same front, and requires the sign-in to fail
// for the reason the upgrade steps address: the portal sends the browser over plain HTTP
func (sc *scenario) unmigrated(t *testing.T, former string) {
	t.Helper()
	ch := sc.share(t, sc.binary, "candidate, unmigrated", former)
	sc.h.control(t, "unmigrated sign-in required", "the v2.0.12 file on the candidate", func() (problems, string) {
		v, err := sc.newVisit(methods[0])
		if err != nil {
			return problems{fmt.Sprintf("opening a page: %v", err)}, ""
		}
		defer v.close()
		return v.requireSentToSignIn(sc.protected(methods[0], "unmigrated"))
	}, "over plain HTTP", "was not sent to sign in", "a load failed", "asking for the protected page")
	sc.stop(t, ch)
	sc.free(t)
}

// migrated runs testdata/migrated.Caddyfile on the candidate's zrok2 and runs every check against it: behind a front
// that sets no forwarding headers, as a frontend that terminates TLS itself, each method's checks and the fault
// controls; behind one that does, a password sign-in
func (sc *scenario) migrated(t *testing.T) {
	t.Helper()
	migrated := read(t, migratedFile)
	for _, line := range diffLines(read(t, formerFile), migrated) {
		sc.h.logf(t, "migration: %v", line)
	}
	sc.h.logf(t, "wherever either file names '%v' it becomes '%v', the host and port visitors use", sampleHost, sc.visitorHost)
	sc.share(t, sc.binary, "candidate, migrated", migrated)
	sc.requireSolicitedSAML = true

	sc.front.SetForwarding(false)
	for _, m := range methods {
		sc.candidateChecks(m, func(name string, fn func() (problems, string)) bool { return sc.h.check(t, name, fn) })
	}
	sc.front.SetForwarding(true)
	sc.h.check(t, "forwarded password sign-in", func() (problems, string) { return sc.signInFlow(methods[0], "forwarded") })
	sc.front.SetForwarding(false)
	sc.faults(t)
}

// share renders a Caddyfile for the share and starts a worker with it on the name; it waits until the controller
// lists the share and the frontend routes the host, and returns the worker
func (sc *scenario) share(t *testing.T, binary, label, text string) *child {
	t.Helper()
	path := filepath.Join(sc.caddyfiles, strings.NewReplacer(" ", "-", ",", "").Replace(label)+".Caddyfile")
	if err := os.WriteFile(path, []byte(render(text, sc.visitorHost, sc.service.address())), 0o600); err != nil {
		t.Fatal(err)
	}
	ch := sc.start(t, binary, label, "share", "public", path, "--backend-mode", "caddy", "--name-selection", namespace+":"+sc.name, "--headless", "--force-local")
	host, err := ch.await(endpointPattern, shareWait)
	if err != nil {
		sc.h.fail(t, "the '%v' share: %v; its output, redacted:\n%s", label, err, sc.h.red.redact(ch.tail(logLines)))
	}
	if host != sc.host {
		sc.h.fail(t, "the '%v' share reports the endpoint '%v', not the name's host '%v'", label, host, sc.host)
	}
	e := sc.environment(t)
	var shr *rest_model_zrok.Share
	if e != nil {
		for _, candidate := range e.Shares {
			for _, endpoint := range candidate.FrontendEndpoints {
				if strings.Contains(endpoint, sc.host) {
					shr = candidate
				}
			}
		}
	}
	if shr == nil || shr.BackendMode != "caddy" || shr.ShareMode != "public" {
		sc.h.fail(t, "the controller lists no public caddy share at '%v' in the environment '%v'", sc.host, sc.envZId)
	}
	sc.awaitRoute(t, label, ch)
	sc.h.logf(t, "the '%v' share '%v' runs '%v' on '%v'; the frontend routes it", label, shr.ShareToken, filepath.Base(path), sc.host)
	return ch
}

// awaitRoute waits until the frontend routes the host to the portal, which sends a client without a session to sign
// in
func (sc *scenario) awaitRoute(t *testing.T, label string, ch *child) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	deadline := time.Now().Add(routingWait)
	last := "no answer"
	for {
		if ch.exited() {
			sc.h.fail(t, "the '%v' share exited (%v); its output, redacted:\n%s", label, ch.cmd.ProcessState, sc.h.red.redact(ch.tail(logLines)))
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+sc.frontend+"/", nil)
		req.Host = sc.host
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if resp.StatusCode/100 == 3 && strings.Contains(resp.Header.Get("Location"), "/auth") {
				return
			}
			last = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			sc.h.fail(t, "the frontend at '%v' did not route '%v' to the '%v' portal within %v; last: %v", sc.frontend, sc.host, label, routingWait, last)
		}
		time.Sleep(2 * time.Second)
	}
}

// free requires the controller to list no share in the environment and the name as reserved and unused
func (sc *scenario) free(t *testing.T) {
	t.Helper()
	overview, err := sc.overview()
	if err != nil {
		sc.h.fail(t, "reading the account's overview: %v", err)
	}
	for _, e := range overview.Environments {
		if e.Environment != nil && e.Environment.ZID == sc.envZId && len(e.Shares) != 0 {
			sc.h.fail(t, "after its worker stopped, the controller lists %d shares in the environment '%v'", len(e.Shares), sc.envZId)
		}
	}
	n := findName(overview, sc.name)
	if n == nil || !n.Reserved || n.ShareToken != "" {
		sc.h.fail(t, "after its worker stopped, the controller does not list '%v' as a reserved, unused name", sc.name)
	}
	sc.h.logf(t, "the controller lists no share in the environment, and '%v' reserved and unused", sc.name)
}

// released requires the controller to list no share in the environment, once every worker has stopped
func (sc *scenario) released(t *testing.T) {
	if sc.envZId == "" {
		return
	}
	overview, err := sc.overview()
	if err != nil {
		t.Error(sc.h.red.redact(fmt.Sprintf("reading the account's overview: %v", err)))
		return
	}
	for _, e := range overview.Environments {
		if e.Environment != nil && e.Environment.ZID == sc.envZId && len(e.Shares) != 0 {
			t.Errorf("after its workers stopped, the controller lists %d shares in the environment '%v'", len(e.Shares), sc.envZId)
			return
		}
	}
	sc.h.logf(t, "the controller lists no share in the environment '%v'", sc.envZId)
}

// protected is the URL of a protected page, unique to the method and step, with a query of its own
func (sc *scenario) protected(m method, step string) string {
	return fmt.Sprintf("https://%s/%s/%s?run=%s&step=%s", sc.visitorHost, m.name, step, sc.run, step)
}

// service is the web service the portal protects. it answers each page with the run's marker and the page's path and
// query, and records every request it receives.
type service struct {
	server *httptest.Server
	marker string

	mu       sync.Mutex
	requests []string
}

func newService(t *testing.T, marker string) *service {
	s := &service{marker: marker}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		s.requests = append(s.requests, r.URL.RequestURI())
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = fmt.Fprintf(w, "<!doctype html>\n<html><head><title>protected</title></head><body><p id=\"content\">%s</p></body></html>\n",
			html.EscapeString(s.contentFor(r.URL.RequestURI())))
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *service) address() string { return s.server.Listener.Addr().String() }

func (s *service) contentFor(requestURI string) string { return s.marker + " at " + requestURI }

// content is what the service answers for a protected page
func (s *service) content(target string) string { return s.contentFor(requestURI(target)) }

func (s *service) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// since returns the method's requests the service received after the first mark
func (s *service) since(mark int, method string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.requests[mark:] {
		if strings.HasPrefix(r, "/"+method+"/") {
			out = append(out, r)
		}
	}
	return out
}

// child is a long-running zrok2 of the scenario's
type child struct {
	name string
	cmd  *exec.Cmd
	out  *lockedBuffer
	done chan struct{}

	once     sync.Once
	how      string
	cleanly  bool
	reported atomic.Bool
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// start starts a zrok2 share worker with args and the portal's variables, registers its stop as the test's cleanup
// before anything else can fail, and requires the process to be the binary it was given; it is killed if the test
// process dies
func (sc *scenario) start(t *testing.T, binary, name string, args ...string) *child {
	t.Helper()
	ch := &child{name: name, out: &lockedBuffer{}, done: make(chan struct{})}
	ch.cmd = exec.Command(binary, args...)
	ch.cmd.Env = append(sc.env(), sc.portalEnv...)
	ch.cmd.Dir = sc.home
	ch.cmd.Stdout = ch.out
	ch.cmd.Stderr = ch.out
	ch.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := ch.cmd.Start(); err != nil {
		sc.h.fail(t, "starting the '%v' share: %v", name, err)
	}
	go func() {
		_ = ch.cmd.Wait()
		close(ch.done)
	}()
	t.Cleanup(func() { sc.stop(t, ch) })
	sc.verifyWorker(t, ch, binary)
	return ch
}

// verifyWorker requires the worker's process to be running the binary it was given, with the digest recorded for it
func (sc *scenario) verifyWorker(t *testing.T, ch *child, binary string) {
	t.Helper()
	exe := fmt.Sprintf("/proc/%d/exe", ch.cmd.Process.Pid)
	target, err := os.Readlink(exe)
	if err != nil {
		sc.h.fail(t, "reading the '%v' share's executable: %v", ch.name, err)
	}
	abs, _ := filepath.Abs(binary)
	digest, err := fileDigest(exe)
	if err != nil {
		sc.h.fail(t, "reading the '%v' share's executable: %v", ch.name, err)
	}
	if target != abs || digest != sc.digests[binary] {
		sc.h.fail(t, "the '%v' share runs '%v', SHA-256 '%v', not '%v', SHA-256 '%v'", ch.name, target, digest, abs, sc.digests[binary])
	}
	sc.h.logf(t, "the '%v' share runs '%v', SHA-256 '%v'", ch.name, target, digest)
}

func (ch *child) exited() bool {
	select {
	case <-ch.done:
		return true
	default:
		return false
	}
}

// await waits for the first submatch of pattern in the child's output
func (ch *child) await(pattern *regexp.Regexp, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		if m := pattern.FindStringSubmatch(ch.out.String()); m != nil {
			return m[1], nil
		}
		if ch.exited() {
			return "", fmt.Errorf("it exited (%v) before reporting its endpoint", ch.cmd.ProcessState)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("it reported no endpoint within %v", timeout)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// halt sends the child SIGINT, which it alone receives, and waits for it; it is killed if it does not exit in time.
// it reports how the child stopped, and whether that was cleanly: exit status 0 after SIGINT. only the first call
// acts; a later one reports what the first found.
func (ch *child) halt() (string, bool) {
	ch.once.Do(func() {
		if ch.exited() {
			ch.how = fmt.Sprintf("had already exited (%v)", ch.cmd.ProcessState)
			return
		}
		_ = ch.cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-ch.done:
			ch.how = fmt.Sprintf("exited with status %d after SIGINT", ch.cmd.ProcessState.ExitCode())
			ch.cleanly = ch.cmd.ProcessState.ExitCode() == 0
		case <-time.After(stopWait):
			_ = ch.cmd.Process.Kill()
			<-ch.done
			ch.how = fmt.Sprintf("did not exit within %v of SIGINT and was killed", stopWait)
		}
	})
	return ch.how, ch.cleanly
}

// stop stops a share worker, which must exit cleanly on SIGINT; once stopped, a worker is not reported again
func (sc *scenario) stop(t *testing.T, ch *child) {
	how, clean := ch.halt()
	if ch.reported.Swap(true) {
		return
	}
	if !clean {
		t.Errorf("the '%v' share stopped: '%v'; its output, redacted:\n%s", ch.name, how, sc.h.red.redact(ch.tail(logLines)))
		return
	}
	sc.h.logf(t, "the '%v' share stopped: '%v'", ch.name, how)
}

func (ch *child) tail(n int) string { return lastLines(ch.out.String(), n) }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
