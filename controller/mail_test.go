package controller

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-openapi/runtime/middleware"
	controllerConfig "github.com/openziti/zrok/v2/controller/config"
	"github.com/openziti/zrok/v2/controller/emailUi"
	"github.com/openziti/zrok/v2/controller/store"
	"github.com/openziti/zrok/v2/internal/smtptest"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/account"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	smtptest.Main(m)
}

const (
	mailUsername = "mailer@example.com"
	mailPassword = "mail-secret"
	mailFrom     = "ziggy@zrok.example.com"
)

var (
	registerLink = regexp.MustCompile(`https://zrok\.example\.com/register/([A-Za-z0-9]+)`)
	resetLink    = regexp.MustCompile(`https://zrok\.example\.com/resetPassword/([A-Za-z0-9]+)`)
)

// setupMailFixture points the controller at a local SMTP server with the configuration every sender reads.
func setupMailFixture(t *testing.T, opts smtptest.Options, password string) *smtptest.Server {
	t.Helper()

	prevStore, prevCfg := str, cfg
	t.Cleanup(func() { str, cfg = prevStore, prevCfg })

	srv := smtptest.Start(t, opts)
	cfg = controllerConfig.DefaultConfig()
	cfg.Email = &emailUi.Config{
		Host:     srv.Host,
		Port:     srv.Port,
		Username: mailUsername,
		Password: password,
		From:     "zrok <" + mailFrom + ">",
	}
	cfg.Invites = &controllerConfig.InvitesConfig{InvitesOpen: true}
	cfg.Registration = &controllerConfig.RegistrationConfig{RegistrationUrlTemplate: "https://zrok.example.com/register"}
	cfg.ResetPassword = &controllerConfig.ResetPasswordConfig{ResetUrlTemplate: "https://zrok.example.com/resetPassword"}

	var err error
	str, err = store.Open(&store.Config{Path: ":memory:", Type: "sqlite3"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, str.Close()) })
	return srv
}

func protectedMailOptions() smtptest.Options {
	return smtptest.Options{StartTLS: true, Username: mailUsername, Password: mailPassword}
}

func createMailAccount(t *testing.T, email string) int {
	t.Helper()
	trx, err := str.Begin()
	require.NoError(t, err)
	id, err := str.CreateAccount(&store.Account{Email: email, Salt: "salt", Password: "password", Token: "acct-" + email}, trx)
	require.NoError(t, err)
	require.NoError(t, trx.Commit())
	return id
}

func invite(email string) middleware.Responder {
	return newInviteHandler(cfg).Handle(account.InviteParams{
		HTTPRequest: httptest.NewRequest("POST", "/api/v2/invite", nil),
		Body:        account.InviteBody{Email: email},
	})
}

func requestPasswordReset(email string) middleware.Responder {
	return newResetPasswordRequestHandler().Handle(account.ResetPasswordRequestParams{
		HTTPRequest: httptest.NewRequest("POST", "/api/v2/resetPasswordRequest", nil),
		Body:        account.ResetPasswordRequestBody{EmailAddress: email},
	})
}

// requireDeliveredMail checks the envelope, the protection of the session, and the headers every sender sets,
// and returns the parsed message.
func requireDeliveredMail(t *testing.T, srv *smtptest.Server, recipient, subject string) *smtptest.Message {
	t.Helper()
	t.Logf("session:\n%s", srv.Transcript())

	srv.RequireTLSBeforeCredentials(t)
	d := srv.OnlyDelivery(t)
	t.Logf("envelope: MAIL %v; RCPT %v", d.MailFrom, d.RcptTo)
	t.Logf("data:\n%s", d.Data)

	assert.True(t, d.TLS)
	assert.Equal(t, mailUsername, d.AuthUser)
	from, _ := smtptest.Path(d.MailFrom)
	assert.Equal(t, mailFrom, from)
	require.Len(t, d.RcptTo, 1)
	to, _ := smtptest.Path(d.RcptTo[0])
	assert.Equal(t, recipient, to)

	msg := smtptest.ParseMessage(t, d.Data)
	fromHeader, err := msg.Header.AddressList("From")
	require.NoError(t, err)
	require.Len(t, fromHeader, 1)
	assert.Equal(t, "zrok", fromHeader[0].Name)
	assert.Equal(t, mailFrom, fromHeader[0].Address)
	toHeader, err := msg.Header.AddressList("To")
	require.NoError(t, err)
	require.Len(t, toHeader, 1)
	assert.Equal(t, recipient, toHeader[0].Address)
	assert.Equal(t, subject, msg.Header.Get("Subject"))
	assert.NotEmpty(t, msg.Header.Get("Date"))
	assert.NotEmpty(t, msg.Header.Get("Message-ID"))
	assert.Equal(t, "bulk", msg.Header.Get("Precedence"))
	assert.Equal(t, "All", msg.Header.Get("X-Auto-Response-Suppress"))
	assert.True(t, strings.EqualFold("high", msg.Header.Get("Importance")), "importance '%v'", msg.Header.Get("Importance"))
	t.Logf("parts: %v", msg.ContentTypes())
	return msg
}

func TestInviteDeliversVerificationEmail(t *testing.T) {
	srv := setupMailFixture(t, protectedMailOptions(), mailPassword)
	recipient := "new.user@example.com"

	require.IsType(t, &account.InviteCreated{}, invite(recipient))

	msg := requireDeliveredMail(t, srv, recipient, "Welcome to zrok!")
	assert.Equal(t, "<mailto: invite@zrok.io?subject=unsubscribe>", msg.Header.Get("List-Unsubscribe"))
	html, ok := msg.Part("text/html")
	require.True(t, ok, "verification email carries no html part")
	assert.Contains(t, html, "create your zrok account for "+recipient)

	match := registerLink.FindStringSubmatch(html)
	require.NotNil(t, match, "verification email carries no registration link")
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	ar, err := str.FindAccountRequestWithToken(match[1], trx)
	require.NoError(t, err)
	assert.Equal(t, recipient, ar.Email)
}

func TestResetPasswordRequestDeliversResetEmail(t *testing.T) {
	srv := setupMailFixture(t, protectedMailOptions(), mailPassword)
	recipient := "existing.user@example.com"
	accountID := createMailAccount(t, recipient)

	require.IsType(t, &account.ResetPasswordRequestCreated{}, requestPasswordReset(recipient))

	msg := requireDeliveredMail(t, srv, recipient, "Password Reset Request")
	html, ok := msg.Part("text/html")
	require.True(t, ok, "reset email carries no html part")
	assert.Contains(t, html, "password reset on your behalf, "+recipient)

	match := resetLink.FindStringSubmatch(html)
	require.NotNil(t, match, "reset email carries no reset link")
	trx, err := str.Begin()
	require.NoError(t, err)
	defer func() { _ = trx.Rollback() }()
	prr, err := str.FindPasswordResetRequestWithToken(match[1], trx)
	require.NoError(t, err)
	assert.Equal(t, accountID, prr.AccountId)
}

// mailEntryPoints drive each controller sender through its API handler.
var mailEntryPoints = []struct {
	name    string
	prepare func(t *testing.T, recipient string)
	invoke  func(recipient string) middleware.Responder
}{
	{
		name:    "verification",
		prepare: func(*testing.T, string) {},
		invoke:  invite,
	},
	{
		name:    "reset password",
		prepare: func(t *testing.T, recipient string) { createMailAccount(t, recipient) },
		invoke:  requestPasswordReset,
	},
}

func TestMailSendersRefuseWithoutStartTLS(t *testing.T) {
	for _, ep := range mailEntryPoints {
		t.Run(ep.name, func(t *testing.T) {
			srv := setupMailFixture(t, smtptest.Options{Username: mailUsername, Password: mailPassword}, mailPassword)
			recipient := "user@example.com"
			ep.prepare(t, recipient)

			resp := ep.invoke(recipient)

			t.Logf("session:\n%s", srv.Transcript())
			t.Logf("client ended the session: %v", srv.WaitIdle(time.Second))
			assertMailFailureResponse(t, resp)
			assert.Contains(t, srv.Verbs(), "EHLO")
			srv.RequireNothingSent(t)
		})
	}
}

func TestMailSendersRefuseUntrustedCertificate(t *testing.T) {
	for _, ep := range mailEntryPoints {
		t.Run(ep.name, func(t *testing.T) {
			opts := protectedMailOptions()
			opts.UntrustedCertificate = true
			srv := setupMailFixture(t, opts, mailPassword)
			recipient := "user@example.com"
			ep.prepare(t, recipient)

			resp := ep.invoke(recipient)

			t.Logf("session:\n%s", srv.Transcript())
			assertMailFailureResponse(t, resp)
			assert.Contains(t, srv.Verbs(), "STARTTLS")
			srv.RequireNothingSent(t)
		})
	}
}

func TestMailSendersReportRejectedCredentials(t *testing.T) {
	for _, ep := range mailEntryPoints {
		t.Run(ep.name, func(t *testing.T) {
			srv := setupMailFixture(t, protectedMailOptions(), "wrong-secret")
			recipient := "user@example.com"
			ep.prepare(t, recipient)

			resp := ep.invoke(recipient)

			t.Logf("session:\n%s", srv.Transcript())
			assertMailFailureResponse(t, resp)
			srv.RequireTLSBeforeCredentials(t)
			assert.Contains(t, srv.Verbs(), "AUTH")
			assert.NotContains(t, srv.Verbs(), "MAIL")
			assert.Empty(t, srv.Deliveries())
		})
	}
}

func assertMailFailureResponse(t *testing.T, resp middleware.Responder) {
	t.Helper()
	switch resp.(type) {
	case *account.InviteInternalServerError, *account.ResetPasswordRequestInternalServerError:
	default:
		t.Fatalf("expected an internal server error response, got %T", resp)
	}
}

// the advisory behind the go-mail upgrade needs a quoted local part to reach the SMTP envelope; both entry points
// refuse such an address before any session opens.
func TestMailEntryPointsRefuseQuotedLocalPart(t *testing.T) {
	quoted := `"toni.tester@example.com> ORCPT=admin@admin.com"@example.com`
	srv := setupMailFixture(t, protectedMailOptions(), mailPassword)

	assert.IsType(t, &account.InviteBadRequest{}, invite(quoted))
	assert.IsType(t, &account.ResetPasswordRequestBadRequest{}, requestPasswordReset(quoted))
	assert.Empty(t, srv.Commands())
}
