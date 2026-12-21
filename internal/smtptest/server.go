// Package smtptest provides a local SMTP server that records what a client delivers to it.
//
// the server offers STARTTLS with a certificate issued by a test certificate authority. the senders under test
// build their own TLS configuration and verify against the system roots, so Main points SSL_CERT_FILE at that
// authority before any test runs. platforms whose verifier ignores SSL_CERT_FILE skip the tests that need it. a
// sender in another process, such as a running controller, cannot be given that authority; Options.Certificate
// presents one issued by an authority the sender was given instead.
package smtptest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Options selects what the server offers and accepts.
type Options struct {
	// StartTLS advertises and accepts STARTTLS.
	StartTLS bool

	// UntrustedCertificate presents a certificate the trusted test authority did not issue.
	UntrustedCertificate bool

	// Username and Password are the only credentials AUTH PLAIN accepts. MAIL is refused before a successful AUTH.
	Username string
	Password string

	// Address is where the server listens; empty is a free port on the loopback interface.
	Address string

	// Certificate, when set, is presented instead of one the test authority issues, so that a client running
	// outside the test process can be given the authority it trusts. Main is then not required.
	Certificate *tls.Certificate
}

// Command is one command line the server received.
type Command struct {
	Verb string
	Line string
	TLS  bool
}

// Delivery is one message the server accepted.
type Delivery struct {
	TLS      bool
	AuthUser string
	MailFrom string
	RcptTo   []string
	Data     []byte
}

type Server struct {
	Host string
	Port int

	opts     Options
	tlsCfg   *tls.Config
	listener net.Listener

	mu         sync.Mutex
	commands   []Command
	deliveries []Delivery
	open       map[net.Conn]struct{}
	wg         sync.WaitGroup
}

var trusted *authority

// Main issues the test authority, trusts it through SSL_CERT_FILE, and runs the tests. call it from TestMain.
func Main(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smtptest: %v\n", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	ca, err := newAuthority("zrok smtptest trusted authority")
	if err != nil {
		return 0, err
	}
	dir, err := os.MkdirTemp("", "smtptest-")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, ca.certPEM, 0o600); err != nil {
		return 0, err
	}
	if err := os.Setenv("SSL_CERT_FILE", caFile); err != nil {
		return 0, err
	}
	_ = os.Unsetenv("SSL_CERT_DIR")
	trusted = ca
	return m.Run(), nil
}

// Start runs a server, on the loopback interface unless Options.Address says otherwise, until the test ends.
func Start(t *testing.T, opts Options) *Server {
	t.Helper()
	var cert tls.Certificate
	if opts.Certificate != nil {
		cert = *opts.Certificate
	} else {
		switch runtime.GOOS {
		case "darwin", "ios", "windows":
			t.Skipf("the certificate verifier on '%v' ignores SSL_CERT_FILE", runtime.GOOS)
		}
		if trusted == nil {
			t.Fatal("smtptest.Main must run from the package's TestMain")
		}
		issuer := trusted
		if opts.UntrustedCertificate {
			var err error
			if issuer, err = newAuthority("zrok smtptest untrusted authority"); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		if cert, err = issuer.issue(net.IPv4(127, 0, 0, 1)); err != nil {
			t.Fatal(err)
		}
	}

	address := opts.Address
	if address == "" {
		address = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	s := &Server{
		Host:     addr.IP.String(),
		Port:     addr.Port,
		opts:     opts,
		tlsCfg:   &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		listener: listener,
		open:     make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.accept()
	t.Cleanup(func() {
		_ = listener.Close()
		s.mu.Lock()
		for conn := range s.open {
			_ = conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

// WaitIdle reports whether every session ended, by QUIT or by the client closing its connection, within the timeout.
func (s *Server) WaitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		n := len(s.open)
		s.mu.Unlock()
		if n == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Commands returns the command lines received so far, across sessions.
func (s *Server) Commands() []Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Command(nil), s.commands...)
}

// Deliveries returns the messages accepted so far.
func (s *Server) Deliveries() []Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Delivery(nil), s.deliveries...)
}

// Verbs returns the verbs of the commands received so far, in order.
func (s *Server) Verbs() []string {
	var verbs []string
	for _, c := range s.Commands() {
		verbs = append(verbs, c.Verb)
	}
	return verbs
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.open[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				_ = conn.Close()
				s.mu.Lock()
				delete(s.open, conn)
				s.mu.Unlock()
			}()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			s.serve(conn)
		}()
	}
}

type session struct {
	conn     net.Conn
	text     *textproto.Conn
	tls      bool
	authUser string
	mailFrom string
	rcptTo   []string
}

func (s *Server) serve(conn net.Conn) {
	ss := &session{conn: conn, text: textproto.NewConn(conn)}
	if err := ss.reply(220, "smtptest ESMTP"); err != nil {
		return
	}
	for {
		line, err := ss.text.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		s.record(Command{Verb: verb, Line: line, TLS: ss.tls})

		switch verb {
		case "EHLO", "HELO":
			ss.mailFrom, ss.rcptTo = "", nil
			lines := []string{"smtptest", "8BITMIME", "SMTPUTF8"}
			if s.opts.StartTLS && !ss.tls {
				lines = append(lines, "STARTTLS")
			}
			lines = append(lines, "AUTH PLAIN")
			err = ss.replyLines(250, lines)

		case "STARTTLS":
			if !s.opts.StartTLS || ss.tls {
				err = ss.reply(502, "STARTTLS not available")
				break
			}
			if err = ss.reply(220, "ready to start TLS"); err != nil {
				return
			}
			tlsConn := tls.Server(conn, s.tlsCfg)
			if err = tlsConn.Handshake(); err != nil {
				return
			}
			ss.conn, ss.text, ss.tls = tlsConn, textproto.NewConn(tlsConn), true
			ss.authUser, ss.mailFrom, ss.rcptTo = "", "", nil

		case "AUTH":
			err = s.auth(ss, arg)

		case "MAIL":
			if s.opts.Username != "" && ss.authUser == "" {
				err = ss.reply(530, "authentication required")
				break
			}
			ss.mailFrom, ss.rcptTo = arg, nil
			err = ss.reply(250, "ok")

		case "RCPT":
			if ss.mailFrom == "" {
				err = ss.reply(503, "MAIL first")
				break
			}
			ss.rcptTo = append(ss.rcptTo, arg)
			err = ss.reply(250, "ok")

		case "DATA":
			if len(ss.rcptTo) == 0 {
				err = ss.reply(503, "RCPT first")
				break
			}
			if err = ss.reply(354, "end data with <CR><LF>.<CR><LF>"); err != nil {
				return
			}
			var data []byte
			if data, err = ss.text.ReadDotBytes(); err != nil {
				return
			}
			s.mu.Lock()
			s.deliveries = append(s.deliveries, Delivery{
				TLS:      ss.tls,
				AuthUser: ss.authUser,
				MailFrom: ss.mailFrom,
				RcptTo:   ss.rcptTo,
				Data:     data,
			})
			s.mu.Unlock()
			ss.mailFrom, ss.rcptTo = "", nil
			err = ss.reply(250, "queued")

		case "RSET":
			ss.mailFrom, ss.rcptTo = "", nil
			err = ss.reply(250, "ok")

		case "NOOP":
			err = ss.reply(250, "ok")

		case "QUIT":
			_ = ss.reply(221, "bye")
			return

		default:
			err = ss.reply(502, "command not implemented")
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) auth(ss *session, arg string) error {
	mechanism, initial, _ := strings.Cut(arg, " ")
	if !strings.EqualFold(mechanism, "PLAIN") {
		return ss.reply(504, "mechanism not supported")
	}
	if initial == "" {
		if err := ss.reply(334, ""); err != nil {
			return err
		}
		line, err := ss.text.ReadLine()
		if err != nil {
			return err
		}
		initial = line
	}
	decoded, err := base64.StdEncoding.DecodeString(initial)
	if err != nil {
		return ss.reply(501, "malformed credentials")
	}
	fields := bytes.Split(decoded, []byte{0})
	if len(fields) != 3 {
		return ss.reply(501, "malformed credentials")
	}
	user, pass := string(fields[1]), string(fields[2])
	if user != s.opts.Username || pass != s.opts.Password {
		return ss.reply(535, "authentication failed")
	}
	ss.authUser = user
	return ss.reply(235, "authenticated")
}

func (s *Server) record(c Command) {
	if c.Verb == "AUTH" {
		_, arg, _ := strings.Cut(c.Line, " ")
		if mechanism, _, ok := strings.Cut(arg, " "); ok {
			c.Line = "AUTH " + mechanism + " <credentials>"
		}
	}
	s.mu.Lock()
	s.commands = append(s.commands, c)
	s.mu.Unlock()
}

func (ss *session) reply(code int, msg string) error {
	return ss.text.PrintfLine("%d %s", code, msg)
}

func (ss *session) replyLines(code int, lines []string) error {
	w := ss.text.W
	for i, l := range lines {
		sep := "-"
		if i == len(lines)-1 {
			sep = " "
		}
		if _, err := fmt.Fprintf(w, "%d%s%s\r\n", code, sep, l); err != nil {
			return err
		}
	}
	return w.Flush()
}

type authority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

func newAuthority(name string) (*authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &authority{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}, nil
}

func (a *authority) issue(ip net.IP) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: ip.String()},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{ip},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// Transcript renders the commands received so far, one per line, marking those carried over TLS.
func (s *Server) Transcript() string {
	var b strings.Builder
	for _, c := range s.Commands() {
		mark := "plain"
		if c.TLS {
			mark = "tls  "
		}
		fmt.Fprintf(&b, "%s C: %s\n", mark, c.Line)
	}
	return b.String()
}

// RequireTLSBeforeCredentials fails the test unless STARTTLS was negotiated and every AUTH, MAIL, RCPT and DATA
// command arrived over TLS.
func (s *Server) RequireTLSBeforeCredentials(t *testing.T) {
	t.Helper()
	commands := s.Commands()
	startTLS := false
	for _, c := range commands {
		switch c.Verb {
		case "STARTTLS":
			startTLS = true
		case "AUTH", "MAIL", "RCPT", "DATA":
			if !c.TLS {
				t.Fatalf("'%v' arrived without TLS:\n%s", c.Line, s.Transcript())
			}
		}
	}
	if !startTLS {
		t.Fatalf("client did not negotiate STARTTLS:\n%s", s.Transcript())
	}
}

// RequireNothingSent fails the test if the client authenticated, opened a transaction, or delivered a message.
func (s *Server) RequireNothingSent(t *testing.T) {
	t.Helper()
	for _, c := range s.Commands() {
		switch c.Verb {
		case "AUTH", "MAIL", "RCPT", "DATA":
			t.Fatalf("client sent '%v':\n%s", c.Line, s.Transcript())
		}
	}
	if n := len(s.Deliveries()); n != 0 {
		t.Fatalf("server accepted %d messages", n)
	}
}

// OnlyDelivery returns the one message the server accepted, failing the test for any other count.
func (s *Server) OnlyDelivery(t *testing.T) Delivery {
	t.Helper()
	deliveries := s.Deliveries()
	if len(deliveries) != 1 {
		t.Fatalf("server accepted %d messages, expected 1:\n%s", len(deliveries), s.Transcript())
	}
	return deliveries[0]
}

// Path splits a MAIL or RCPT argument such as 'FROM:<a@example.com> BODY=8BITMIME' into its address and
// parameters.
func Path(arg string) (string, []string) {
	fields := strings.Fields(arg)
	if len(fields) == 0 {
		return "", nil
	}
	_, path, _ := strings.Cut(fields[0], ":")
	return strings.TrimSuffix(strings.TrimPrefix(path, "<"), ">"), fields[1:]
}
