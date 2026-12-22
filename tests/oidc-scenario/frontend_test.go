//go:build linux

package oidcscenario

// the scenario's frontends: a 'zrok2 access public' and a 'zrok2 access dynamicProxy', each the candidate's installed
// binary, run as a child of the test beside the instance's own frontend, which stays as it is. each listens on
// loopback ports of its own and has an OIDC provider of its own in its configuration; the dynamicProxy also takes
// the deployed frontend's token, AMQP subscription and controller service, so it maps the same names. both use the
// deployed frontend's Ziti identity, from a home that holds a copy of it, as the instance's frontend does.
//
// a frontend gets an environment of its own: its home, a PATH, and SSL_CERT_FILE naming the provider's authority, so
// that it verifies the provider as it would any other, and so that nothing of the test's environment, the admin
// secret among it, reaches it. it is stopped with SIGINT, killed if it has not exited 15 seconds later, and killed by
// the kernel if the test's process ends first (Pdeathsig). nothing else is ever signalled.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/tests/oidcprovider"
)

const (
	listenWait = 30 * time.Second
	stopWait   = 15 * time.Second
)

// deployedFrontend is what the scenario takes from the instance's frontend configuration
type deployedFrontend struct {
	V                      int
	FrontendToken          string
	Identity               string
	HostMatch              string
	MappingRefreshInterval time.Duration
	AmqpSubscriber         *deployedAmqp
	Controller             *deployedController
}

type deployedAmqp struct {
	Url          string
	ExchangeName string
}

type deployedController struct {
	ServiceName string
}

// loadDeployedFrontend reads the instance's dynamicProxy configuration and checks it has what the scenario reuses
func loadDeployedFrontend(path string) (*deployedFrontend, error) {
	d, err := dd.NewFromYAML[deployedFrontend](path)
	if err != nil {
		return nil, fmt.Errorf("reading the deployed frontend configuration: %v", err)
	}
	if d.Identity == "" {
		d.Identity = "public"
	}
	if d.MappingRefreshInterval <= 0 {
		d.MappingRefreshInterval = time.Minute
	}
	var missing []string
	if d.V != 1 {
		missing = append(missing, "v: 1")
	}
	if d.FrontendToken == "" {
		missing = append(missing, "frontend_token")
	}
	if d.HostMatch == "" {
		missing = append(missing, "host_match")
	}
	if d.AmqpSubscriber == nil || d.AmqpSubscriber.Url == "" || d.AmqpSubscriber.ExchangeName == "" {
		missing = append(missing, "amqp_subscriber")
	}
	if d.Controller == nil || d.Controller.ServiceName == "" {
		missing = append(missing, "controller.service_name")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the deployed frontend configuration has no '%v'", strings.Join(missing, "', '"))
	}
	return d, nil
}

// amqpPassword returns the password in the deployed AMQP URL, if any, which the frontend's own log shows
func (d *deployedFrontend) amqpPassword() string {
	u, err := url.Parse(d.AmqpSubscriber.Url)
	if err != nil || u.User == nil {
		return ""
	}
	p, _ := u.User.Password()
	return p
}

// frontendSpec is one of the scenario's frontends, and its relying party at the provider
type frontendSpec struct {
	kind          string // publicProxy or dynamicProxy
	provider      string // the provider's name in the frontend's configuration and in the share's
	cookie        string
	zone          string
	listen        string // the frontend's address, on loopback
	oauthListen   string // its OAuth endpoint's address, on loopback
	endpoint      string // the OAuth endpoint's URL, as a browser reaches it
	signingKey    string
	encryptionKey string
	client        *oidcprovider.Client
}

// newFrontendSpec names a frontend of the kind under the zone, with ports of its own
func newFrontendSpec(t *testing.T, kind, zone string) *frontendSpec {
	t.Helper()
	name := strings.ToLower(kind)
	oauthListen := freeAddress(t)
	_, oauthPort, _ := net.SplitHostPort(oauthListen)
	return &frontendSpec{
		kind:          kind,
		provider:      "oidc-" + name,
		cookie:        "zrok-oidc-" + name,
		zone:          zone,
		listen:        freeAddress(t),
		oauthListen:   oauthListen,
		endpoint:      "http://" + net.JoinHostPort("oauth-"+name+"."+zone, oauthPort),
		signingKey:    randomHex(32),
		encryptionKey: randomHex(32),
	}
}

func (fe *frontendSpec) port() string {
	_, port, _ := net.SplitHostPort(fe.listen)
	return port
}

// endpointAddress is the OAuth endpoint's host and port, as a browser addresses it
func (fe *frontendSpec) endpointAddress() string {
	u, _ := url.Parse(fe.endpoint)
	return u.Host
}

func (fe *frontendSpec) loginPath() string    { return "/" + fe.provider + "/login" }
func (fe *frontendSpec) callbackPath() string { return "/" + fe.provider + "/auth/callback" }
func (fe *frontendSpec) logoutPath() string   { return "/" + fe.provider + "/logout" }
func (fe *frontendSpec) redirectURI() string  { return fe.endpoint + fe.callbackPath() }

// the scenario's frontend configurations, as each frontend binds them. dd unbinds each field to its snake_case key; the
// publicProxy's is checked through its own loader, and the dynamicProxy's as written.

type publicProxyConfiguration struct {
	V         int
	Identity  string
	Address   string
	HostMatch string
	Oauth     oauthConfiguration
}

type dynamicProxyConfiguration struct {
	V                      int
	FrontendToken          string
	Identity               string
	BindAddress            string
	MappingRefreshInterval string
	AmqpSubscriber         deployedAmqp
	Controller             controllerConfiguration
	Oauth                  oauthConfiguration
}

type controllerConfiguration struct {
	IdentityPath string
	ServiceName  string
}

type oauthConfiguration struct {
	BindAddress          string
	EndpointUrl          string
	CookieName           string
	CookieDomain         string
	SessionLifetime      string
	IntermediateLifetime string
	SigningKey           string
	EncryptionKey        string
	Providers            []oidcProviderConfiguration
}

type oidcProviderConfiguration struct {
	Type         string
	Name         string
	ClientId     string
	ClientSecret string
	Scopes       []string
	Issuer       string
}

func (fe *frontendSpec) oauth(issuer string) oauthConfiguration {
	return oauthConfiguration{
		BindAddress:          fe.oauthListen,
		EndpointUrl:          fe.endpoint,
		CookieName:           fe.cookie,
		CookieDomain:         fe.zone,
		SessionLifetime:      "1h",
		IntermediateLifetime: "5m",
		SigningKey:           fe.signingKey,
		EncryptionKey:        fe.encryptionKey,
		Providers: []oidcProviderConfiguration{{
			Type:         "oidc",
			Name:         fe.provider,
			ClientId:     fe.client.ID,
			ClientSecret: fe.client.Secret,
			Scopes:       []string{"openid", "email"},
			Issuer:       issuer,
		}},
	}
}

// configuration returns the frontend's configuration. publicProxy's resolves a share by the first label of the host
// under the deployed host match; dynamicProxy's takes the deployed frontend's token, subscription and controller
// service, with the controller reached through the identity at identityPath.
func (fe *frontendSpec) configuration(d *deployedFrontend, identityPath, issuer string) any {
	if fe.kind == "publicProxy" {
		return &publicProxyConfiguration{
			V:         4,
			Identity:  d.Identity,
			Address:   fe.listen,
			HostMatch: d.HostMatch,
			Oauth:     fe.oauth(issuer),
		}
	}
	return &dynamicProxyConfiguration{
		V:                      1,
		FrontendToken:          d.FrontendToken,
		Identity:               d.Identity,
		BindAddress:            fe.listen,
		MappingRefreshInterval: d.MappingRefreshInterval.String(),
		AmqpSubscriber:         *d.AmqpSubscriber,
		Controller:             controllerConfiguration{IdentityPath: identityPath, ServiceName: d.Controller.ServiceName},
		Oauth:                  fe.oauth(issuer),
	}
}

// writeConfiguration unbinds the configuration with dd and writes it as YAML (in its JSON form, which YAML includes),
// readable only by the test's user
func writeConfiguration(path string, cfg any) error {
	m, err := dd.Unbind(cfg)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// frontendEnv is all of a frontend's environment
func frontendEnv(home, caFile string) []string {
	return []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SSL_CERT_FILE=" + caFile}
}

// frontendProcess is a frontend the test started
type frontendProcess struct {
	kind    string
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	logPath string
	done    chan struct{}
}

// startFrontend starts binary with args as a child of the test, in dir, with its output in logPath
func startFrontend(t *testing.T, kind, binary, home, caFile, dir, logPath string, args ...string) *frontendProcess {
	t.Helper()
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = dir
	cmd.Env = frontendEnv(home, caFile)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = stopWait
	if err := cmd.Start(); err != nil {
		cancel()
		_ = log.Close()
		t.Fatalf("starting the '%v' frontend: %v", kind, err)
	}
	p := &frontendProcess{kind: kind, cmd: cmd, cancel: cancel, logPath: logPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = log.Close()
		close(p.done)
	}()
	return p
}

func (p *frontendProcess) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop interrupts the frontend, waits for it to end, and returns how it ended
func (p *frontendProcess) stop() string {
	p.cancel()
	<-p.done
	return p.cmd.ProcessState.String()
}

// awaitListening waits for the frontend to accept connections at each address
func (p *frontendProcess) awaitListening(addresses ...string) error {
	deadline := time.Now().Add(listenWait)
	for _, a := range addresses {
		for {
			if p.exited() {
				return fmt.Errorf("the '%v' frontend exited (%v) before it listened at '%v'", p.kind, p.cmd.ProcessState, a)
			}
			conn, err := net.DialTimeout("tcp", a, time.Second)
			if err == nil {
				_ = conn.Close()
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the '%v' frontend did not listen at '%v' within %v", p.kind, a, listenWait)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	return nil
}

// tail returns the last n lines of the frontend's output
func (p *frontendProcess) tail(n int) string {
	data, err := os.ReadFile(p.logPath)
	if err != nil {
		return fmt.Sprintf("(the '%v' frontend's output cannot be read: %v)", p.kind, err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// freeAddress returns a loopback address with a port that was free a moment ago
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

var versionPattern = regexp.MustCompile(`v[0-9][^\s\[]* \[[^\]]*\]`)

// binaryVersion returns the version the binary reports
func binaryVersion(binary, home, caFile string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "version")
	cmd.Env = frontendEnv(home, caFile)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	if v := versionPattern.FindString(string(out)); v != "" {
		return v
	}
	return "unknown"
}

// identityPath is where the frontend's Ziti identity is in its home
func identityPath(home, identity string) string {
	return filepath.Join(home, ".zrok2", "identities", identity+".json")
}

// randomHex returns n random bytes, hex-encoded. crypto/rand.Read does not return an error; it ends the program if
// it cannot read.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
