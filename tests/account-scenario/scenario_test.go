package accountscenario

// the end-to-end account and mail scenario, run against a live controller by dangerous.linux.bash, which configures
// that controller first: its mail goes to the SMTP sink this test runs, at the address and with the credentials and
// certificate the script gives it; invitations are open; and a small bandwidth warning threshold applies, with no
// hard limit. the scenario registers a fresh synthetic account through the delivered registration link, resets its
// password through the delivered reset link, and sends real traffic through a public share of that account until the
// limits agent, reading the usage the metrics pipeline recorded, mails a warning.
//
// nothing the scenario prints may carry a password, an account token, a registration or reset link, or a message
// body. failures are reported through fail, which replaces every such value the scenario knows; the passwords are
// also redacted by the step that runs it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	httptransport "github.com/go-openapi/runtime/client"
	"github.com/openziti/zrok/v2/environment/env_core"
	"github.com/openziti/zrok/v2/environment/env_v0_4"
	"github.com/openziti/zrok/v2/internal/smtptest"
	"github.com/openziti/zrok/v2/rest_client_zrok"
	"github.com/openziti/zrok/v2/rest_client_zrok/account"
	"github.com/openziti/zrok/v2/rest_client_zrok/metadata"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/openziti/zrok/v2/util"
)

const (
	registrationSubject = "Welcome to zrok!"
	resetSubject        = "Password Reset Request"
	warningSubject      = "zrok Limit Warning Notification"

	// the bounds of each wait. a message the controller sends in a request is in the sink before the request returns;
	// the warning waits on the usage pipeline: the router reports usage at its interval, the bridge and the metrics
	// agent pass it on, and the limits agent may hold a total below the threshold for its usage cache lifetime (one
	// minute) before it reads InfluxDB again. traffic continues while it waits, so later reports keep arriving.
	controllerWait = 90 * time.Second
	requestMail    = 15 * time.Second
	routingWait    = 90 * time.Second
	warningWait    = 5 * time.Minute
	keepAlive      = 10 * time.Second

	payloadBytes = 1 << 20
	burst        = 4
)

// settings is what dangerous.linux.bash configured the controller with, and how to reach it
type settings struct {
	apiEndpoint  string
	frontendPort string
	namespace    string

	smtpAddress  string
	smtpUsername string
	smtpPassword string
	smtpCert     tls.Certificate
	mailFrom     string

	password    string
	newPassword string

	warningBytes  int64
	warningPeriod time.Duration
}

func loadSettings(t *testing.T) *settings {
	t.Helper()
	if os.Getenv("ZROK2_ACCOUNTS_SMTP_ADDRESS") == "" {
		t.Skip("ZROK2_ACCOUNTS_SMTP_ADDRESS not set; the account scenario runs only through dangerous.linux.bash")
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
		frontendPort: get("ZROK2_FRONTEND_PORT"),
		namespace:    get("ZROK2_ACCOUNTS_NAMESPACE"),
		smtpAddress:  get("ZROK2_ACCOUNTS_SMTP_ADDRESS"),
		smtpUsername: get("ZROK2_ACCOUNTS_SMTP_USERNAME"),
		smtpPassword: get("ZROK2_ACCOUNTS_SMTP_PASSWORD"),
		mailFrom:     get("ZROK2_ACCOUNTS_MAIL_FROM"),
		password:     get("ZROK2_ACCOUNTS_PASSWORD"),
		newPassword:  get("ZROK2_ACCOUNTS_NEW_PASSWORD"),
	}
	caFile, certFile, keyFile := get("ZROK2_ACCOUNTS_SMTP_CA"), get("ZROK2_ACCOUNTS_SMTP_CERT"), get("ZROK2_ACCOUNTS_SMTP_KEY")
	warningBytes, warningPeriod := get("ZROK2_ACCOUNTS_WARNING_BYTES"), get("ZROK2_ACCOUNTS_WARNING_PERIOD")
	if len(missing) > 0 {
		t.Fatalf("the scenario's configuration is incomplete: '%v' not set", strings.Join(missing, "', '"))
	}
	if s.password == s.newPassword {
		t.Fatal("the original and replacement passwords are the same")
	}
	var err error
	if s.warningBytes, err = strconv.ParseInt(warningBytes, 10, 64); err != nil || s.warningBytes <= 0 {
		t.Fatalf("ZROK2_ACCOUNTS_WARNING_BYTES '%v' is not a positive byte count", warningBytes)
	}
	if s.warningBytes*2 > payloadBytes*burst {
		t.Fatalf("the warning threshold '%d' is too high for the scenario's %d bytes of traffic", s.warningBytes, payloadBytes*burst)
	}
	if s.warningPeriod, err = time.ParseDuration(warningPeriod); err != nil {
		t.Fatalf("ZROK2_ACCOUNTS_WARNING_PERIOD '%v' is not a duration", warningPeriod)
	}
	if s.smtpCert, err = tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		t.Fatalf("loading the sink's certificate: %v", err)
	}
	if err := verifySinkCertificate(s.smtpCert, caFile); err != nil {
		t.Fatalf("the controller could not trust the sink: %v", err)
	}
	return s
}

// verifySinkCertificate checks, before anything depends on it, that the authority the controller was told to trust
// issued the sink's certificate for the address the controller connects to. a failure here is the harness's.
func verifySinkCertificate(cert tls.Certificate, caFile string) error {
	data, err := os.ReadFile(caFile)
	if err != nil {
		return err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return fmt.Errorf("'%v' holds no certificate", caFile)
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

// scenario is one run's state. secrets holds every value the scenario knows that must not be printed.
type scenario struct {
	*settings
	email   string
	zrok    *rest_client_zrok.Zrok
	sink    *smtptest.Server
	secrets []string

	accountToken string
}

func (sc *scenario) secret(values ...string) {
	for _, v := range values {
		if v != "" {
			sc.secrets = append(sc.secrets, v)
		}
	}
}

func (sc *scenario) redact(s string) string {
	for _, v := range sc.secrets {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

// fail reports a failure with every secret the scenario knows replaced, and ends the test
func (sc *scenario) fail(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Fatal(sc.redact(fmt.Sprintf(format, args...)))
}

// logf records a step of the scenario in the test log and, when ZROK2_ACCOUNTS_REPORT names a file, there too, so
// that the step shows the evidence of a passing run, which check-results.py does not print
func (sc *scenario) logf(t *testing.T, format string, args ...any) {
	t.Helper()
	line := sc.redact(fmt.Sprintf(format, args...))
	t.Log(line)
	if report := os.Getenv("ZROK2_ACCOUNTS_REPORT"); report != "" {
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

func TestAccountScenario(t *testing.T) {
	s := loadSettings(t)
	api, err := url.Parse(s.apiEndpoint)
	if err != nil || api.Host == "" {
		t.Fatalf("ZROK2_API_ENDPOINT '%v' is not a URL", s.apiEndpoint)
	}
	transport := httptransport.New(api.Host, "/api/v2", []string{api.Scheme})
	transport.Producers["application/zrok.v1+json"] = runtime.JSONProducer()
	transport.Consumers["application/zrok.v1+json"] = runtime.JSONConsumer()

	sc := &scenario{
		settings: s,
		email:    fmt.Sprintf("scenario-%d-mail@zrok.internal", time.Now().UnixNano()),
		zrok:     rest_client_zrok.New(transport, nil),
	}
	sc.secret(s.smtpPassword, s.password, s.newPassword)
	sc.sink = smtptest.Start(t, smtptest.Options{
		StartTLS:    true,
		Username:    s.smtpUsername,
		Password:    s.smtpPassword,
		Address:     s.smtpAddress,
		Certificate: &s.smtpCert,
	})
	sc.awaitController(t)
	sc.logf(t, "synthetic account '%v'", sc.email)

	if !t.Run("registration", sc.registration) {
		return
	}
	if !t.Run("password reset", sc.passwordReset) {
		return
	}
	if !t.Run("bandwidth warning", sc.bandwidthWarning) {
		return
	}

	// the account received exactly the three messages, in order, and the sink nothing it did not accept
	var subjects []string
	for _, m := range sc.messages(t) {
		subjects = append(subjects, m.subject)
	}
	want := []string{registrationSubject, resetSubject, warningSubject}
	if strings.Join(subjects, "|") != strings.Join(want, "|") {
		sc.fail(t, "the account received '%v', not '%v'", strings.Join(subjects, "', '"), strings.Join(want, "', '"))
	}
	if others := len(sc.sink.Deliveries()) - len(subjects); others > 0 {
		sc.logf(t, "the sink also accepted %d messages for other accounts", others)
	}
}

// awaitController waits for the restarted controller to answer
func (sc *scenario) awaitController(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(controllerWait)
	for {
		_, err := sc.zrok.Metadata.Version(metadata.NewVersionParams())
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			sc.fail(t, "the controller at '%v' did not answer within %v: %v", sc.apiEndpoint, controllerWait, err)
		}
		time.Sleep(2 * time.Second)
	}
}

func (sc *scenario) registration(t *testing.T) {
	if _, err := sc.zrok.Account.Invite(&account.InviteParams{Body: account.InviteBody{Email: sc.email}}); err != nil {
		sc.fail(t, "requesting registration: %v", err)
	}
	html := sc.awaitMessage(t, registrationSubject, nil)
	if !strings.Contains(html, "create your zrok account for "+sc.email+".") {
		sc.fail(t, "the registration email does not name the account's address")
	}
	token := sc.useLink(t, html, "/register/", "registration")

	verified, err := sc.zrok.Account.Verify(&account.VerifyParams{Body: account.VerifyBody{RegisterToken: token}})
	if err != nil {
		sc.fail(t, "verifying the delivered registration link: %v", err)
	}
	if verified.Payload == nil || verified.Payload.Email != sc.email {
		sc.fail(t, "the delivered registration link is not the account's")
	}
	registered, err := sc.zrok.Account.Register(&account.RegisterParams{Body: account.RegisterBody{RegisterToken: token, Password: sc.password}})
	if err != nil {
		sc.fail(t, "registering through the delivered registration link: %v", err)
	}
	if registered.Payload == nil || registered.Payload.AccountToken == "" {
		sc.fail(t, "registration returned no account token")
	}
	sc.accountToken = registered.Payload.AccountToken
	sc.secret(sc.accountToken)

	if _, err := sc.zrok.Account.Verify(&account.VerifyParams{Body: account.VerifyBody{RegisterToken: token}}); !isType[*account.VerifyNotFound](err) {
		sc.fail(t, "the registration link still verifies after registration: %v", err)
	}
	sc.requireLogin(t, sc.password, "the chosen password")
	sc.logf(t, "registered through the delivered link, and logged in with the chosen password")
}

func (sc *scenario) passwordReset(t *testing.T) {
	if _, err := sc.zrok.Account.ResetPasswordRequest(&account.ResetPasswordRequestParams{
		Body: account.ResetPasswordRequestBody{EmailAddress: sc.email},
	}); err != nil {
		sc.fail(t, "requesting a password reset: %v", err)
	}
	html := sc.awaitMessage(t, resetSubject, nil)
	if !strings.Contains(html, "password reset on your behalf, "+sc.email+".") {
		sc.fail(t, "the reset email does not name the account's address")
	}
	token := sc.useLink(t, html, "/resetPassword/", "reset")

	if _, err := sc.zrok.Account.ResetPassword(&account.ResetPasswordParams{
		Body: account.ResetPasswordBody{ResetToken: token, Password: sc.newPassword},
	}); err != nil {
		sc.fail(t, "resetting the password through the delivered reset link: %v", err)
	}
	if _, err := sc.zrok.Account.ResetPassword(&account.ResetPasswordParams{
		Body: account.ResetPasswordBody{ResetToken: token, Password: sc.password},
	}); !isType[*account.ResetPasswordNotFound](err) {
		sc.fail(t, "the reset link resets the password again: %v", err)
	}

	if _, err := sc.login(sc.password); !isType[*account.LoginUnauthorized](err) {
		sc.fail(t, "a fresh login with the original password was not refused as unauthorized: %v", err)
	}
	sc.requireLogin(t, sc.newPassword, "the replacement password")
	sc.logf(t, "reset through the delivered link; a fresh login refuses the original password and accepts the replacement")
}

func (sc *scenario) bandwidthWarning(t *testing.T) {
	root := sc.enable(t)
	shr, err := sdk.CreateShare(root, &sdk.ShareRequest{
		BackendMode:    sdk.ProxyBackendMode,
		ShareMode:      sdk.PublicShareMode,
		Target:         "account-scenario",
		NameSelections: []sdk.NameSelection{{NamespaceToken: sc.namespace}},
	})
	if err != nil {
		sc.fail(t, "creating the account's public share: %v", err)
	}
	t.Cleanup(func() {
		if err := sdk.DeleteShare(root, shr); err != nil {
			t.Error(sc.redact(fmt.Sprintf("releasing the share '%v': %v", shr.Token, err)))
		}
	})
	if len(shr.FrontendEndpoints) != 1 || strings.ContainsAny(shr.FrontendEndpoints[0], ":/") {
		sc.fail(t, "the share '%v' has frontend endpoints '%v', not one host name", shr.Token, strings.Join(shr.FrontendEndpoints, "', '"))
	}
	host := shr.FrontendEndpoints[0]

	payload := make([]byte, payloadBytes)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	listener, err := sdk.NewListener(shr.Token, root)
	if err != nil {
		sc.fail(t, "listening for the share '%v': %v", shr.Token, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/payload", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	fe := newFrontend(sc.frontendPort, host, payload)
	deadline := time.Now().Add(routingWait)
	for {
		err := fe.fetch()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			sc.fail(t, "the frontend did not serve the share '%v' at '%v' within %v: %v", shr.Token, fe.url, routingWait, err)
		}
		time.Sleep(2 * time.Second)
	}
	for i := 0; i < burst; i++ {
		if err := fe.fetch(); err != nil {
			sc.fail(t, "fetching '%v': %v", fe.url, err)
		}
	}
	sc.logf(t, "'%v' delivered its %d-byte payload exactly, %d times", fe.url, payloadBytes, fe.delivered)

	started := time.Now()
	lastFetch := started
	html := sc.awaitMessage(t, warningSubject, func() {
		if time.Since(lastFetch) < keepAlive {
			return
		}
		lastFetch = time.Now()
		if err := fe.fetch(); err != nil {
			sc.fail(t, "the share stopped serving while the warning was awaited: %v", err)
		}
	})
	sc.logf(t, "the warning arrived %v after the burst", time.Since(started).Round(time.Second))

	if !strings.Contains(html, "Your account is reaching a transfer limit, "+sc.email+".") {
		sc.fail(t, "the warning does not name the account's address")
	}
	w, err := parseWarning(html)
	if err != nil {
		sc.fail(t, "%v", err)
	}
	if want := util.BytesToSize(sc.warningBytes); w.threshold != want {
		sc.fail(t, "the warning names the threshold '%v', not the configured '%v'", w.threshold, want)
	}
	if w.period != sc.warningPeriod {
		sc.fail(t, "the warning names the period '%v', not the configured '%v'", w.period, sc.warningPeriod)
	}
	if !w.reachesThreshold() {
		sc.fail(t, "the warning reports a total of '%v', below its threshold '%v'", w.totalText, w.threshold)
	}
	if limit := 2 * fe.delivered * payloadBytes; w.total > limit {
		sc.fail(t, "the warning reports a total of '%v', more than twice the %d bytes delivered", w.totalText, fe.delivered*payloadBytes)
	}
	sc.logf(t, "the warning reports received '%v', sent '%v', total '%v', against '%v' for each '%v'",
		w.receivedText, w.sentText, w.totalText, w.threshold, w.period)

	for i := 0; i < 2; i++ {
		if err := fe.fetch(); err != nil {
			sc.fail(t, "the share stopped serving after the warning: %v", err)
		}
	}
	if n := sc.count(t, warningSubject); n != 1 {
		sc.fail(t, "the account received %d warnings, not 1", n)
	}
	sc.logf(t, "after the warning, '%v' still delivered its payload exactly", fe.url)
}

// enable enables an environment for the account in a root of its own, released when the test ends
func (sc *scenario) enable(t *testing.T) env_core.Root {
	t.Helper()
	env_v0_4.SetRootDirName(t.TempDir())
	root, err := env_v0_4.Default()
	if err != nil {
		t.Fatal(err)
	}
	if err := root.SetConfig(&env_core.Config{ApiEndpoint: sc.apiEndpoint}); err != nil {
		t.Fatal(err)
	}
	if err := root.SetEnvironment(&env_core.Environment{AccountToken: sc.accountToken, ApiEndpoint: sc.apiEndpoint}); err != nil {
		sc.fail(t, "storing the account: %v", err)
	}
	env, err := sdk.EnableEnvironment(root, &sdk.EnableRequest{Description: "account scenario", Host: "account-scenario"})
	if err != nil {
		sc.fail(t, "enabling an environment for the account: %v", err)
	}
	t.Cleanup(func() {
		if err := sdk.DisableEnvironment(env, root); err != nil {
			t.Error(sc.redact(fmt.Sprintf("releasing the environment '%v': %v", env.ZitiIdentity, err)))
		}
	})
	if err := root.SetEnvironment(&env_core.Environment{AccountToken: sc.accountToken, ZitiIdentity: env.ZitiIdentity, ApiEndpoint: sc.apiEndpoint}); err != nil {
		sc.fail(t, "storing the environment: %v", err)
	}
	if err := root.SaveZitiIdentityNamed(root.EnvironmentIdentityName(), env.ZitiConfig); err != nil {
		sc.fail(t, "storing the environment's identity: %v", err)
	}
	return root
}

func (sc *scenario) login(password string) (string, error) {
	resp, err := sc.zrok.Account.Login(&account.LoginParams{Body: account.LoginBody{Email: sc.email, Password: password}})
	if err != nil {
		return "", err
	}
	return resp.Payload, nil
}

func (sc *scenario) requireLogin(t *testing.T, password, which string) {
	t.Helper()
	token, err := sc.login(password)
	if err != nil {
		sc.fail(t, "a fresh login with %v failed: %v", which, err)
	}
	if token != sc.accountToken {
		sc.fail(t, "a fresh login with %v returned another account's token", which)
	}
}

// useLink follows the link the email delivers, its one anchor under the controller's endpoint, as a browser
// would, and returns the link's token
func (sc *scenario) useLink(t *testing.T, html, path, which string) string {
	t.Helper()
	link, token, err := deliveredLink(html, sc.apiEndpoint, path)
	if err != nil {
		sc.fail(t, "the %v email: %v", which, err)
	}
	sc.secret(link, token)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(link)
	if err != nil {
		sc.fail(t, "requesting the delivered %v link: %v", which, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode/100 != 2 || mediaType != "text/html" {
		sc.fail(t, "the delivered %v link answered %d '%v', not the web console's page", which, resp.StatusCode, mediaType)
	}
	return token
}

type message struct {
	subject string
	html    string
}

// messages returns what the sink accepted for the account, in order, after checking how each was delivered: over
// TLS, authenticated as the configured user, from the configured sender to the account alone
func (sc *scenario) messages(t *testing.T) []message {
	t.Helper()
	var out []message
	for _, d := range sc.sink.Deliveries() {
		if len(d.RcptTo) == 0 {
			continue
		}
		var recipients []string
		for _, r := range d.RcptTo {
			addr, _ := smtptest.Path(r)
			recipients = append(recipients, addr)
		}
		mine := false
		for _, r := range recipients {
			mine = mine || strings.EqualFold(r, sc.email)
		}
		if !mine {
			continue
		}
		if len(recipients) != 1 {
			sc.fail(t, "a message to the account was also addressed to '%v'", strings.Join(recipients, "', '"))
		}
		if !d.TLS {
			sc.fail(t, "a message to the account was delivered without TLS")
		}
		if d.AuthUser != sc.smtpUsername {
			sc.fail(t, "a message to the account was delivered as '%v', not '%v'", d.AuthUser, sc.smtpUsername)
		}
		if from, _ := smtptest.Path(d.MailFrom); from != sc.mailFrom {
			sc.fail(t, "a message to the account came from '%v', not '%v'", from, sc.mailFrom)
		}
		msg := smtptest.ParseMessage(t, d.Data)
		subject := msg.Header.Get("Subject")
		to, err := msg.Header.AddressList("To")
		if err != nil || len(to) != 1 || !strings.EqualFold(to[0].Address, sc.email) {
			sc.fail(t, "the '%v' message is not addressed to the account in its header", subject)
		}
		from, err := msg.Header.AddressList("From")
		if err != nil || len(from) != 1 || from[0].Address != sc.mailFrom || from[0].Name != "zrok" {
			sc.fail(t, "the '%v' message's From header is not 'zrok <%v>'", subject, sc.mailFrom)
		}
		html, ok := msg.Part("text/html")
		if !ok {
			sc.fail(t, "the '%v' message has no html part (parts '%v')", subject, strings.Join(msg.ContentTypes(), "', '"))
		}
		out = append(out, message{subject: subject, html: html})
	}
	return out
}

func (sc *scenario) count(t *testing.T, subject string) int {
	t.Helper()
	n := 0
	for _, m := range sc.messages(t) {
		if m.subject == subject {
			n++
		}
	}
	return n
}

// awaitMessage waits for the first message to the account with the subject and returns its html. a request's
// message is in the sink before the request returns, so it gets a short bound; the warning's is warningWait. between
// runs while it waits.
func (sc *scenario) awaitMessage(t *testing.T, subject string, between func()) string {
	t.Helper()
	bound := requestMail
	if subject == warningSubject {
		bound = warningWait
	}
	deadline := time.Now().Add(bound)
	for {
		for _, m := range sc.messages(t) {
			if m.subject == subject {
				sc.sink.RequireTLSBeforeCredentials(t)
				return m.html
			}
		}
		if time.Now().After(deadline) {
			sc.fail(t, "no '%v' message reached the account within %v; the sink accepted %d messages in all", subject, bound, len(sc.sink.Deliveries()))
		}
		if between != nil {
			between()
		}
		time.Sleep(time.Second)
	}
}

// frontend fetches the share's payload through the public frontend on this host, as a client of its host name would
type frontend struct {
	url       string
	client    *http.Client
	payload   []byte
	delivered int64
}

func newFrontend(port, host string, payload []byte) *frontend {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &frontend{
		url: "http://" + net.JoinHostPort(host, port) + "/payload",
		client: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
				},
				DisableKeepAlives: true,
			},
		},
		payload: payload,
	}
}

// fetch requests the payload once, and counts it as delivered only when it arrives whole and unchanged
func (fe *frontend) fetch() error {
	resp, err := fe.client.Get(fe.url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if !bytes.Equal(body, fe.payload) {
		got, want := sha256.Sum256(body), sha256.Sum256(fe.payload)
		return fmt.Errorf("received %d bytes with SHA-256 '%x', not the %d-byte payload '%x'", len(body), got, len(fe.payload), want)
	}
	fe.delivered++
	return nil
}

func isType[T error](err error) bool {
	var target T
	return err != nil && errors.As(err, &target)
}
