package smtptest

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/smtp"
	"strconv"
	"testing"
)

// a server given its certificate and address serves both, without Main, to a client that trusts only the
// authority that issued the certificate
func TestStartWithGivenCertificateAndAddress(t *testing.T) {
	ca, err := newAuthority("smtptest given authority")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.issue(net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}

	srv := Start(t, Options{StartTLS: true, Username: "user", Password: "pass", Address: address, Certificate: &cert})
	if got := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port)); got != address {
		t.Fatalf("server listens at '%v', not '%v'", got, address)
	}

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	c, err := smtp.Dial(address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.StartTLS(&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}); err != nil {
		t.Fatalf("STARTTLS with the given authority: %v", err)
	}
	if err := c.Auth(smtp.PlainAuth("", "user", "pass", "127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	if err := c.Mail("from@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rcpt("to@example.com"); err != nil {
		t.Fatal(err)
	}
	w, err := c.Data()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("Subject: given\r\nContent-Type: text/plain\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Quit(); err != nil {
		t.Fatal(err)
	}

	srv.RequireTLSBeforeCredentials(t)
	d := srv.OnlyDelivery(t)
	if d.AuthUser != "user" {
		t.Fatalf("delivered as '%v'", d.AuthUser)
	}
	if got := ParseMessage(t, d.Data).Header.Get("Subject"); got != "given" {
		t.Fatalf("subject '%v'", got)
	}
}
