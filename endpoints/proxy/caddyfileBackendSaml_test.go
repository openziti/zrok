package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	"github.com/openziti/zrok/v2/internal/caddyfiletest"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/russellhaering/goxmldsig/etreeutils"
	"github.com/stretchr/testify/require"
)

// TestCaddyfileBackendSamlLogin covers SAML sign-in through the caddy-security authentication
// portal in a share owner's Caddyfile, behind an https-facing zrok frontend. sign-in is
// service-provider-initiated: the visitor starts at the portal, which sends an AuthnRequest and
// a RelayState to the identity provider and keeps the visitor's half of the transaction in a
// cookie. the portal verifies the identity provider's XML signature with
// github.com/russellhaering/goxmldsig over github.com/beevik/etree documents.
//
// the portal spends the transaction before it reads the response, so every case here starts its
// own and the refusals assert the reason: a missing cookie or RelayState refuses everything, and
// would make a signature case pass without a signature being checked.
func TestCaddyfileBackendSamlLogin(t *testing.T) {
	idp, rotated := caddyfiletest.NewSAMLIdP(t), caddyfiletest.NewSAMLIdP(t)
	rotated.SPEntityID = idp.SPEntityID
	idp.Unpinned = rotated.Cert
	share := idp.Start(t, caddyfileShare, caddyfiletest.TLSProxy, "generic", "", caddyfiletest.HTTPS)

	t.Run("signed assertion", func(t *testing.T) {
		tx := idp.Begin(t, share)
		require.Equal(t, caddyfiletest.SAMLACS("generic"), tx.Request.AssertionConsumerServiceURL)
		require.Equal(t, caddyfiletest.SAMLSSOURL, tx.Request.Destination)
		require.Equal(t, saml.HTTPPostBinding, tx.Request.ProtocolBinding)
		require.Equal(t, idp.SPEntityID, tx.Request.Issuer.Value)

		// the identity provider answers with a cross-site post, which carries only cookies
		// marked 'SameSite=None', and browsers accept those only over https.
		require.True(t, tx.Cookie.Secure)
		require.True(t, tx.Cookie.HttpOnly)
		require.Equal(t, http.SameSiteNoneMode, tx.Cookie.SameSite)
		require.Equal(t, 300, tx.Cookie.MaxAge)

		require.Empty(t, tx.Browser.SignedInAs(t))
		resp := tx.Answer(t, idp.SignedAssertion(t, tx, "owner@example.com"))
		token := caddyfiletest.FindCookie(resp.Cookies(), "AUTHP_ACCESS_TOKEN")
		require.NotNil(t, token)
		require.True(t, token.Secure)
		require.True(t, token.HttpOnly)
		require.Nil(t, caddyfiletest.FindCookie(resp.Cookies(), "access_token"))

		landing, hops := tx.Browser.Follow(t, resp)
		require.Equal(t, http.StatusOK, landing.StatusCode)
		for _, hop := range hops {
			require.True(t, strings.HasPrefix(hop, caddyfiletest.Base+"/"), hop)
		}
		require.Equal(t, "owner@example.com", tx.Browser.SignedInAs(t))
		require.Empty(t, share.Visitor(t).SignedInAs(t), "another visitor is signed in")
	})

	t.Run("changed after signing", func(t *testing.T) {
		tx := idp.Begin(t, share)
		el := idp.SignedAssertion(t, tx, "owner@example.com")
		for _, v := range el.FindElements("//AttributeValue") {
			v.SetText("intruder@example.com")
		}
		refusedResponse(t, tx, idp.Response(t, tx, el), "Signature could not be verified")
	})

	t.Run("unsigned", func(t *testing.T) {
		tx := idp.Begin(t, share)
		refusedResponse(t, tx, idp.Response(t, tx, idp.Assertion(tx, "intruder@example.com").Element()), "signature element not present")
	})

	// the identity provider signs two references; the first names the assertion. the control
	// verifies, and is refused only afterwards because a SAML signature holds one reference. the
	// forgery replaces the assertion with the content the second reference digests
	// (GHSA-479m-364c-43vc), and is refused because that content is not what the first one signs.
	t.Run("two references control", func(t *testing.T) {
		tx := idp.Begin(t, share)
		legit, _ := twoReferenceAssertions(t, idp, tx, "owner@example.com", "intruder@example.com")
		require.NoError(t, verifySignature(idp, legit))
		refusedResponse(t, tx, idp.Response(t, tx, legit), "signature must contain exactly one Reference, not 2")
	})

	t.Run("two references forged", func(t *testing.T) {
		tx := idp.Begin(t, share)
		_, forged := twoReferenceAssertions(t, idp, tx, "owner@example.com", "intruder@example.com")
		require.ErrorContains(t, verifySignature(idp, forged), "Signature could not be verified")
		refusedResponse(t, tx, idp.Response(t, tx, forged), "Signature could not be verified")
	})

	// elements under SignedInfo are refused, not dropped. crewjam/saml refuses a document nested
	// over 64 deep before it looks for a signature; goxmldsig refuses a signature over 1000
	// elements, and a service provider that ignores that error dereferences nil
	// (GHSA-qhrp-hfff-vphr).
	for _, tc := range []struct {
		name, filler, reason string
	}{
		{"signature nested 55 deep", strings.Repeat("<a>", 55) + strings.Repeat("</a>", 55), "crypto/rsa: verification error"},
		{"signature nested 1000 deep", strings.Repeat("<a>", 1000) + strings.Repeat("</a>", 1000), "nested more than 64 deep"},
		{"signature nested 1020 deep", strings.Repeat("<a>", 1020) + strings.Repeat("</a>", 1020), "nested more than 64 deep"},
		{"signature of 1100 elements", strings.Repeat("<a/>", 1100), "traversal limit reached"},
		{"signature of 1100 elements nested 55 deep", strings.Repeat(strings.Repeat("<a>", 55)+strings.Repeat("</a>", 55), 20), "traversal limit reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := idp.Begin(t, share)
			refusedResponse(t, tx, paddedSignatureResponse(idp, tx, tc.filler), tc.reason)
		})
	}

	t.Run("relay state", func(t *testing.T) {
		const unbound = "SAML RelayState browser binding is invalid or expired"
		signed := func(tx *caddyfiletest.SAMLTransaction) []byte {
			return idp.Response(t, tx, idp.SignedAssertion(t, tx, "owner@example.com"))
		}

		t.Run("missing", func(t *testing.T) {
			tx := idp.Begin(t, share)
			refused(t, tx, url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(signed(tx))}}, "request form must have exactly one RelayState field")
		})
		t.Run("unknown", func(t *testing.T) {
			tx := idp.Begin(t, share)
			refused(t, tx, caddyfiletest.SAMLForm(signed(tx), base64.RawURLEncoding.EncodeToString(make([]byte, 32))), unbound)
		})
		t.Run("of another visitor", func(t *testing.T) {
			tx, other := idp.Begin(t, share), idp.Begin(t, share)
			refused(t, tx, caddyfiletest.SAMLForm(signed(tx), other.RelayState), unbound)
			other.Answer(t, idp.SignedAssertion(t, other, "owner@example.com"))
			require.Equal(t, "owner@example.com", other.Browser.SignedInAs(t), "another visitor's attempt spent the transaction")
		})
		// the browser holds both transactions, so the refusal comes from the AuthnRequest the
		// assertion answers.
		t.Run("of the same visitor's other request", func(t *testing.T) {
			tx := idp.Begin(t, share)
			second := idp.BeginWith(t, share, tx.Browser, tx.ACS)
			refusedResponse(t, second, signed(tx), "InResponseTo")
		})
		t.Run("replayed", func(t *testing.T) {
			tx := idp.Begin(t, share)
			form := caddyfiletest.SAMLForm(signed(tx), tx.RelayState)
			require.Less(t, tx.Browser.Submit(t, tx.ACS, form).StatusCode, 400)
			require.Equal(t, "owner@example.com", tx.Browser.SignedInAs(t))

			// the same browser with the spent transaction's cookie, signed out.
			replay := &caddyfiletest.SAMLTransaction{Share: share, Browser: share.Visitor(t), ACS: tx.ACS}
			replay.SetCookie(tx.Cookie)
			refused(t, replay, form, unbound)
		})
		t.Run("spent by a refused response", func(t *testing.T) {
			tx := idp.Begin(t, share)
			refusedResponse(t, tx, idp.Response(t, tx, idp.Assertion(tx, "owner@example.com").Element()), "signature element not present")
			tx.SetCookie(tx.Cookie)
			refused(t, tx, caddyfiletest.SAMLForm(signed(tx), tx.RelayState), unbound)
		})
	})

	t.Run("session cookie", func(t *testing.T) {
		const unbound = "SAML RelayState browser binding is invalid or expired"
		t.Run("missing", func(t *testing.T) {
			tx := idp.Begin(t, share)
			form := caddyfiletest.SAMLForm(idp.Response(t, tx, idp.SignedAssertion(t, tx, "owner@example.com")), tx.RelayState)
			stranger := &caddyfiletest.SAMLTransaction{Share: share, Browser: share.Visitor(t), ACS: tx.ACS}
			refused(t, stranger, form, unbound)
			// the refusal did not spend the transaction of the visitor who holds the cookie.
			require.Less(t, tx.Browser.Submit(t, tx.ACS, form).StatusCode, 400)
			require.Equal(t, "owner@example.com", tx.Browser.SignedInAs(t))
		})
		t.Run("mismatched", func(t *testing.T) {
			tx, other := idp.Begin(t, share), idp.Begin(t, share)
			wrong := *tx.Cookie
			wrong.Value = other.Cookie.Value
			tx.SetCookie(&wrong)
			refused(t, tx, caddyfiletest.SAMLForm(idp.Response(t, tx, idp.SignedAssertion(t, tx, "owner@example.com")), tx.RelayState), unbound)
		})
	})

	// an identity provider's application launcher posts a response no AuthnRequest asked for.
	t.Run("identity provider initiated", func(t *testing.T) {
		launch := &caddyfiletest.SAMLTransaction{Share: share, Browser: share.Visitor(t), ACS: caddyfiletest.SAMLACS("generic"), IdP: idp}
		response := idp.Response(t, launch, idp.SignedAssertion(t, launch, "owner@example.com"))
		refused(t, launch, url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(response)}}, "request form must have exactly one RelayState field")

		// with a transaction to carry it, it is still refused for answering no request.
		tx := idp.Begin(t, share)
		unsolicited := &caddyfiletest.SAMLTransaction{ACS: tx.ACS, IdP: idp}
		refusedResponse(t, tx, idp.Response(t, tx, idp.SignedAssertion(t, unsolicited, "owner@example.com")), "assertion SubjectConfirmation one of the possible request IDs")
	})

	t.Run("transient subject", func(t *testing.T) {
		tx := idp.Begin(t, share)
		assertion := idp.Assertion(tx, "owner@example.com")
		assertion.Subject.NameID.Format = "urn:oasis:names:tc:SAML:2.0:nameid-format:transient"
		refused(t, tx, caddyfiletest.SAMLForm(idp.Response(t, tx, idp.Sign(t, tx, assertion)), tx.RelayState), "transient SAML subjects cannot identify a local account")
	})

	for name, audiences := range map[string][]saml.AudienceRestriction{
		"another audience": {{Audience: saml.Audience{Value: "urn:zrok:test:another"}}},
		"no audience":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			tx := idp.Begin(t, share)
			assertion := idp.Assertion(tx, "owner@example.com")
			assertion.Conditions.AudienceRestrictions = audiences
			refusedResponse(t, tx, idp.Response(t, tx, idp.Sign(t, tx, assertion)), "AudienceRestriction")
		})
	}

	// the certificate in 'idp_sign_cert_location' is the only one trusted, whatever else the
	// identity provider's metadata lists.
	t.Run("signing key only in metadata", func(t *testing.T) {
		tx := idp.Begin(t, share)
		refusedResponse(t, tx, idp.Response(t, tx, rotated.SignedAssertion(t, tx, "owner@example.com")), "Could not verify certificate against trusted certs")
	})
}

// TestCaddyfileBackendSamlNeedsHttps covers what a share owner gets without
// caddyfiletest.HTTPS: the portal takes the share for plain http, does not recognize its own
// https assertion consumer service, and refuses to start sign-in.
func TestCaddyfileBackendSamlNeedsHttps(t *testing.T) {
	idp := caddyfiletest.NewSAMLIdP(t)
	share := idp.Start(t, caddyfileShare, caddyfiletest.TLSProxy, "generic", "", "")
	mark := share.LogSize(t)
	share.RedirectHTTP(t)
	resp := share.Visitor(t).Open(t, caddyfiletest.SAMLACS("generic"))
	require.GreaterOrEqual(t, resp.StatusCode, 400)
	require.Contains(t, share.LoggedSince(t, mark), "unsupported ACS URL http://"+caddyfiletest.Host+"/auth/saml/generic")
}

// TestCaddyfileBackendSamlAzure covers the 'azure' driver against a local stand-in for the tenant, not against
// Microsoft. the driver signs in through the tenant's application launcher address and accepts a
// response only from Microsoft's origins.
func TestCaddyfileBackendSamlAzure(t *testing.T) {
	idp := caddyfiletest.NewSAMLIdP(t)
	share := idp.Start(t, caddyfileShare, caddyfiletest.TLSProxy, "azure", `			tenant_id 11111111-2222-3333-4444-555555555555
			application_id 66666666-7777-8888-9999-000000000000
			application_name "zrok test"
`, caddyfiletest.HTTPS)

	answer := func(t *testing.T, tx *caddyfiletest.SAMLTransaction, origin string) *caddyfiletest.Response {
		t.Helper()
		form := caddyfiletest.SAMLForm(idp.Response(t, tx, idp.SignedAssertion(t, tx, "owner@example.com")), tx.RelayState)
		req, err := http.NewRequest(http.MethodPost, tx.ACS, strings.NewReader(form.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		return tx.Browser.Send(t, req)
	}

	t.Run("signs in", func(t *testing.T) {
		tx := idp.Begin(t, share)
		require.Equal(t, "account.activedirectory.windowsazure.com", tx.Login.Host)
		require.Equal(t, "/applications/signin/zrok test/66666666-7777-8888-9999-000000000000", tx.Login.Path)
		require.Equal(t, "11111111-2222-3333-4444-555555555555", tx.Login.Query().Get("tenantId"))
		require.Equal(t, caddyfiletest.SAMLACS("azure"), tx.Request.AssertionConsumerServiceURL)

		resp := answer(t, tx, "https://login.microsoftonline.com")
		require.Less(t, resp.StatusCode, 400)
		require.Equal(t, "owner@example.com", tx.Browser.SignedInAs(t))
	})

	t.Run("another origin", func(t *testing.T) {
		tx := idp.Begin(t, share)
		mark := share.LogSize(t)
		resp := answer(t, tx, "https://idp.zrok.test")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		require.Contains(t, share.LoggedSince(t, mark), "origin does not contain login.microsoftonline.com")
		require.Empty(t, tx.Browser.SignedInAs(t))
	})
}

// refused posts the form and requires that nobody is signed in, for the reason the portal logs.
func refused(t *testing.T, tx *caddyfiletest.SAMLTransaction, form url.Values, reason string) {
	t.Helper()
	mark := tx.Share.LogSize(t)
	resp := tx.Browser.Submit(t, tx.ACS, form)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Contains(t, tx.Share.LoggedSince(t, mark), reason)
	for _, c := range resp.Cookies() {
		require.False(t, strings.Contains(strings.ToLower(c.Name), "access_token") && c.MaxAge >= 0 && c.Value != "delete", "access token issued")
	}
	require.Empty(t, tx.Browser.SignedInAs(t))
}

// refusedResponse posts the response in this transaction and requires that the SAML library
// refuses it. the portal logs no more than 'Authentication failed', so the library's reason is
// read from a service provider configured as the portal configures its own.
func refusedResponse(t *testing.T, tx *caddyfiletest.SAMLTransaction, response []byte, reason string) {
	t.Helper()
	refused(t, tx, caddyfiletest.SAMLForm(response, tx.RelayState), "failed to ParseXMLResponse: Authentication failed")

	acsURL, err := url.Parse(tx.ACS)
	require.NoError(t, err)
	sp := &saml.ServiceProvider{EntityID: tx.IdP.SPEntityID, AcsURL: *acsURL, IDPMetadata: tx.IdP.IdP.Metadata()}
	_, err = sp.ParseXMLResponse(response, []string{tx.Request.ID}, *acsURL)
	var invalid *saml.InvalidResponseError
	require.True(t, errors.As(err, &invalid), "%v", err)
	require.ErrorContains(t, invalid.PrivateErr, reason)
}

// twoReferenceAssertions signs one SignedInfo with two references: the first to the legitimate
// assertion by its ID, the second, under another URI, to the digest of a forged assertion that
// carries the same ID. it returns the legitimate and the forged assertion, each carrying that
// signature.
func twoReferenceAssertions(t *testing.T, f *caddyfiletest.SAMLIdP, tx *caddyfiletest.SAMLTransaction, email, forgedEmail string) (*etree.Element, *etree.Element) {
	t.Helper()
	legit := f.Assertion(tx, email)
	forged := f.Assertion(tx, forgedEmail)
	forged.ID = legit.ID
	forged.IssueInstant = legit.IssueInstant

	ctx := dsig.NewDefaultSigningContext(dsig.TLSCertKeyStore(tls.Certificate{Certificate: [][]byte{f.Cert.Raw}, PrivateKey: f.Key, Leaf: f.Cert}))
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	require.NoError(t, ctx.SetSignatureMethod(dsig.RSASHA256SignatureMethod))

	legitEl := legit.Element()
	sig, err := ctx.ConstructSignature(legitEl, true)
	require.NoError(t, err)
	forgedSig, err := ctx.ConstructSignature(forged.Element(), true)
	require.NoError(t, err)

	signedInfo := sig.FindElement("./SignedInfo")
	decoy := forgedSig.FindElement("./SignedInfo/Reference").Copy()
	decoy.RemoveAttr("URI")
	decoy.CreateAttr("URI", "#decoy")
	signedInfo.InsertChildAt(signedInfo.FindElement("./Reference").Index()+1, decoy)

	// sign the extended SignedInfo in the namespace scope the signer uses.
	nsCtx, err := etreeutils.NSBuildParentContext(legitEl)
	require.NoError(t, err)
	nsCtx, err = nsCtx.SubContext(legitEl)
	require.NoError(t, err)
	nsCtx, err = nsCtx.SubContext(sig)
	require.NoError(t, err)
	detached, err := etreeutils.NSDetatch(nsCtx, signedInfo)
	require.NoError(t, err)
	canonical, err := ctx.Canonicalizer.Canonicalize(detached)
	require.NoError(t, err)
	value, err := ctx.SignString(string(canonical))
	require.NoError(t, err)
	sig.FindElement("./SignatureValue").SetText(base64.StdEncoding.EncodeToString(value))

	legit.Signature = sig
	forged.Signature = sig.Copy()
	return legit.Element(), forged.Element()
}

// verifySignature checks the assertion's signature with goxmldsig alone.
func verifySignature(f *caddyfiletest.SAMLIdP, assertion *etree.Element) error {
	ctx := dsig.NewDefaultValidationContext(&dsig.MemoryX509CertificateStore{Roots: []*x509.Certificate{f.Cert}})
	_, err := ctx.Validate(assertion.Copy())
	return err
}

// paddedSignatureResponse is an unsigned response whose SignedInfo also holds filler, under a
// canonicalization method that copies each element's subtree.
func paddedSignatureResponse(f *caddyfiletest.SAMLIdP, tx *caddyfiletest.SAMLTransaction, filler string) []byte {
	return []byte(fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="id-1" Version="2.0" IssueInstant="%s" Destination="%s" InResponseTo="%s">`+
		`<saml:Issuer>%s</saml:Issuer>`+
		`<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#"><ds:SignedInfo>`+
		`<ds:CanonicalizationMethod Algorithm="http://www.w3.org/2006/12/xml-c14n11"/>`+
		`<ds:SignatureMethod Algorithm="http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"/>`+
		`<ds:Reference URI="#id-1"><ds:DigestMethod Algorithm="http://www.w3.org/2001/04/xmlenc#sha256"/><ds:DigestValue>AAAA</ds:DigestValue></ds:Reference>`+
		`%s</ds:SignedInfo><ds:SignatureValue>AAAA</ds:SignatureValue></ds:Signature>`+
		`<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status></samlp:Response>`,
		saml.TimeNow().UTC().Format(time.RFC3339), tx.ACS, tx.Request.ID, f.EntityID, filler))
}

func randomHex(n int) string { return caddyfiletest.RandomHex(n) }
