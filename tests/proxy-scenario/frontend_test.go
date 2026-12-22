//go:build linux

package proxyscenario

// the scenario's TLS frontend: the candidate's 'zrok2 access dynamicProxy', run as a child of the test beside the
// instance's frontend, which stays as it is, on a loopback port of its own with TLS configured, as an operator
// configures it to terminate TLS itself. it takes the deployed frontend's token, AMQP subscription and controller
// service, so it maps the same names, and its Ziti identity from a home holding a copy of the deployed frontend's. its
// certificate, for the one share host it is asked for, comes from the scenario's authority; its key is written only
// to the step's private directory. it gets an environment of its own, its home and a PATH, so that nothing of the
// test's environment, the admin secret among it, reaches it.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/zrok/v2/tests/browser"
)

const (
	listenWait   = 60 * time.Second
	frontendStop = 15 * time.Second
)

// deployedFrontend is what the scenario takes from the instance's frontend configuration
type deployedFrontend struct {
	V                      int
	FrontendToken          string
	Identity               string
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

// tlsFrontendConfiguration is the scenario's dynamicProxy configuration, as the frontend binds it; dd unbinds each
// field to its snake_case key
type tlsFrontendConfiguration struct {
	V                      int
	FrontendToken          string
	Identity               string
	BindAddress            string
	MappingRefreshInterval string
	AmqpSubscriber         deployedAmqp
	Controller             controllerConfiguration
	Tls                    tlsConfiguration
}

type controllerConfiguration struct {
	IdentityPath string
	ServiceName  string
}

type tlsConfiguration struct {
	CertPath string
	KeyPath  string
}

func newTLSFrontendConfiguration(d *deployedFrontend, listen, identityPath, certPath, keyPath string) *tlsFrontendConfiguration {
	return &tlsFrontendConfiguration{
		V:                      1,
		FrontendToken:          d.FrontendToken,
		Identity:               d.Identity,
		BindAddress:            listen,
		MappingRefreshInterval: d.MappingRefreshInterval.String(),
		AmqpSubscriber:         *d.AmqpSubscriber,
		Controller:             controllerConfiguration{IdentityPath: identityPath, ServiceName: d.Controller.ServiceName},
		Tls:                    tlsConfiguration{CertPath: certPath, KeyPath: keyPath},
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

// writeServerCertificate writes the authority's certificate for host, with the authority's own after it, and its key,
// both readable only by the test's user
func writeServerCertificate(authority *browser.Authority, host, certPath, keyPath string) error {
	cert, err := authority.Certificate(host)
	if err != nil {
		return err
	}
	var chain []byte
	for _, der := range cert.Certificate {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return err
	}
	if err := os.WriteFile(certPath, chain, 0o600); err != nil {
		return err
	}
	return os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600)
}

// frontendProcess is the frontend the test started
type frontendProcess struct {
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	logPath string
	done    chan struct{}
}

// startFrontend starts 'binary access dynamicProxy config' as a child of the test, in dir, with its output in logPath
func startFrontend(binary, home, dir, config, logPath string) (*frontendProcess, error) {
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, "access", "dynamicProxy", config)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = frontendStop
	if err := cmd.Start(); err != nil {
		cancel()
		_ = log.Close()
		return nil, err
	}
	p := &frontendProcess{cmd: cmd, cancel: cancel, logPath: logPath, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = log.Close()
		close(p.done)
	}()
	return p, nil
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

// awaitTLS waits until the frontend completes a TLS handshake at address for host, verified against roots
func (p *frontendProcess) awaitTLS(address, host string, roots *x509.CertPool) error {
	deadline := time.Now().Add(listenWait)
	var last error
	for {
		if p.exited() {
			return fmt.Errorf("the frontend exited (%v) before it answered TLS at '%v'", p.cmd.ProcessState, address)
		}
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", address, &tls.Config{RootCAs: roots, ServerName: host})
		if err == nil {
			_ = conn.Close()
			return nil
		}
		last = err
		if time.Now().After(deadline) {
			return fmt.Errorf("the frontend did not answer TLS for '%v' at '%v' within %v: %v", host, address, listenWait, last)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// tail returns the last n lines of the frontend's output
func (p *frontendProcess) tail(n int) string {
	data, err := os.ReadFile(p.logPath)
	if err != nil {
		return fmt.Sprintf("(the frontend's output cannot be read: %v)", err)
	}
	return lastLines(string(data), n)
}

// freeAddress returns a loopback address with a port that was free a moment ago
func freeAddress() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

// identityPath is where the frontend's Ziti identity is in its home
func identityPath(home, identity string) string {
	return filepath.Join(home, ".zrok2", "identities", identity+".json")
}
