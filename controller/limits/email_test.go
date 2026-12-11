package limits

import (
	"strings"
	"testing"
	"time"

	"github.com/openziti/zrok/v2/controller/emailUi"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/internal/smtptest"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	smtptest.Main(m)
}

const (
	warningMailUsername = "mailer@example.com"
	warningMailPassword = "mail-secret"
	warningMailFrom     = "ziggy@zrok.example.com"
	warningRecipient    = "limited.user@example.com"
)

// warnAccount drives the warning action for an account that has received 50 B and sent 75 B against a warning
// class of 100 B each way and 200 B in total per hour.
func warnAccount(t *testing.T, srv *smtptest.Server, password string) error {
	t.Helper()
	action := newWarningAction(&emailUi.Config{
		Host:     srv.Host,
		Port:     srv.Port,
		Username: warningMailUsername,
		Password: password,
		From:     "zrok <" + warningMailFrom + ">",
	}, &store.Store{})
	acct := &store.Account{Model: store.Model{Id: 1}, Email: warningRecipient}
	bwc := &configBandwidthClass{
		periodInMinutes: 60,
		bw:              &Bandwidth{Rx: 100, Tx: 100, Total: 200},
		limitAction:     store.WarningLimitAction,
	}
	ul := &userLimits{scopes: make(map[sdk.BackendMode]*store.LimitClass)}
	return action.HandleAccount(acct, 50, 75, bwc, ul, nil)
}

func warningMailOptions() smtptest.Options {
	return smtptest.Options{StartTLS: true, Username: warningMailUsername, Password: warningMailPassword}
}

func TestWarningActionDeliversLimitWarningEmail(t *testing.T) {
	srv := smtptest.Start(t, warningMailOptions())

	require.NoError(t, warnAccount(t, srv, warningMailPassword))

	t.Logf("session:\n%s", srv.Transcript())
	srv.RequireTLSBeforeCredentials(t)
	d := srv.OnlyDelivery(t)
	t.Logf("envelope: MAIL %v; RCPT %v", d.MailFrom, d.RcptTo)
	t.Logf("data:\n%s", d.Data)

	assert.True(t, d.TLS)
	assert.Equal(t, warningMailUsername, d.AuthUser)
	from, _ := smtptest.Path(d.MailFrom)
	assert.Equal(t, warningMailFrom, from)
	require.Len(t, d.RcptTo, 1)
	to, _ := smtptest.Path(d.RcptTo[0])
	assert.Equal(t, warningRecipient, to)

	msg := smtptest.ParseMessage(t, d.Data)
	fromHeader, err := msg.Header.AddressList("From")
	require.NoError(t, err)
	require.Len(t, fromHeader, 1)
	assert.Equal(t, "zrok", fromHeader[0].Name)
	assert.Equal(t, warningMailFrom, fromHeader[0].Address)
	toHeader, err := msg.Header.AddressList("To")
	require.NoError(t, err)
	require.Len(t, toHeader, 1)
	assert.Equal(t, warningRecipient, toHeader[0].Address)
	assert.Equal(t, "zrok Limit Warning Notification", msg.Header.Get("Subject"))
	assert.NotEmpty(t, msg.Header.Get("Date"))
	assert.NotEmpty(t, msg.Header.Get("Message-ID"))
	assert.Equal(t, "bulk", msg.Header.Get("Precedence"))
	assert.Equal(t, "All", msg.Header.Get("X-Auto-Response-Suppress"))
	assert.True(t, strings.EqualFold("high", msg.Header.Get("Importance")), "importance '%v'", msg.Header.Get("Importance"))
	t.Logf("parts: %v", msg.ContentTypes())

	html, ok := msg.Part("text/html")
	require.True(t, ok, "limit warning email carries no html part")
	assert.Contains(t, html, "Your account is reaching a transfer limit, "+warningRecipient+".")
	assert.Contains(t, html, `<p style="text-align: left;">Your account has received 50 B and sent 75 B (for a total of 125 B), which has triggered a transfer limit warning.</p>`)
	assert.Contains(t, html, `<p style="text-align: left;">This zrok instance only allows an account to receive 100 B, send 100 B, totalling not more than 200 B for each 1h0m0s.</p>`)
	assert.Contains(t, html, `<p style="text-align: left;">If you exceed the transfer limit, access to your shares will be temporarily disabled (until the last 1h0m0s falls below the transfer limit)</p>`)
}

func TestWarningActionRefusesWithoutStartTLS(t *testing.T) {
	srv := smtptest.Start(t, smtptest.Options{Username: warningMailUsername, Password: warningMailPassword})

	err := warnAccount(t, srv, warningMailPassword)

	t.Logf("session:\n%s", srv.Transcript())
	t.Logf("client ended the session: %v", srv.WaitIdle(time.Second))
	require.Error(t, err)
	t.Logf("error: %v", err)
	assert.Contains(t, srv.Verbs(), "EHLO")
	srv.RequireNothingSent(t)
}

func TestWarningActionRefusesUntrustedCertificate(t *testing.T) {
	opts := warningMailOptions()
	opts.UntrustedCertificate = true
	srv := smtptest.Start(t, opts)

	err := warnAccount(t, srv, warningMailPassword)

	t.Logf("session:\n%s", srv.Transcript())
	require.Error(t, err)
	t.Logf("error: %v", err)
	assert.Contains(t, srv.Verbs(), "STARTTLS")
	srv.RequireNothingSent(t)
}

func TestWarningActionReportsRejectedCredentials(t *testing.T) {
	srv := smtptest.Start(t, warningMailOptions())

	err := warnAccount(t, srv, "wrong-secret")

	t.Logf("session:\n%s", srv.Transcript())
	require.Error(t, err)
	t.Logf("error: %v", err)
	srv.RequireTLSBeforeCredentials(t)
	assert.Contains(t, srv.Verbs(), "AUTH")
	assert.NotContains(t, srv.Verbs(), "MAIL")
	assert.Empty(t, srv.Deliveries())
}
