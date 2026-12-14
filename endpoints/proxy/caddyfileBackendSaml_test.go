package proxy

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/russellhaering/goxmldsig/etreeutils"
	"github.com/stretchr/testify/require"
)

// TestCaddyfileBackendSamlLogin covers SAML sign-in through the caddy-security authentication
// portal in a share owner's Caddyfile. the portal verifies the identity provider's XML signature
// with github.com/russellhaering/goxmldsig over github.com/beevik/etree documents. a signed
// assertion signs the user in and reaches the protected route as that user; a changed, unsigned
// or reference-swapped assertion signs nobody in.
func TestCaddyfileBackendSamlLogin(t *testing.T) {
	idp := newSamlTestIdP(t)
	base := idp.startPortal(t)

	// sign-in here is identity-provider-initiated: the post carries no RelayState and answers no
	// AuthnRequest, and the portal issues its token in the 'access_token' cookie. caddy-security
	// v1.7.0 (go-authcrunch v1.6.0) accepts only service-provider-initiated sign-in and renames
	// the cookie, so this subtest fails there.
	t.Run("signed assertion", func(t *testing.T) {
		require.Equal(t, "owner@example.com", idp.loginAs(t, base, idp.signedAssertion(t, "owner@example.com")))
	})

	t.Run("changed after signing", func(t *testing.T) {
		el := idp.signedAssertion(t, "owner@example.com")
		for _, v := range el.FindElements("//AttributeValue") {
			v.SetText("intruder@example.com")
		}
		idp.refused(t, base, el)
	})

	t.Run("unsigned", func(t *testing.T) {
		idp.refused(t, base, idp.assertion("intruder@example.com").Element())
	})

	// the identity provider signs two references; the first names the assertion. the control
	// shows the constructed signature verifies; the forgery replaces the assertion with the
	// content the second reference digests (GHSA-479m-364c-43vc).
	t.Run("two references control", func(t *testing.T) {
		legit, _ := idp.twoReferenceAssertions(t, "owner@example.com", "intruder@example.com")
		require.Equal(t, "owner@example.com", idp.loginAs(t, base, legit))
	})

	t.Run("two references forged", func(t *testing.T) {
		_, forged := idp.twoReferenceAssertions(t, "owner@example.com", "intruder@example.com")
		idp.refused(t, base, forged)
	})

	// an unsigned post with deep nesting under SignedInfo is refused, not dropped. etree caps
	// nesting at 1024; goxmldsig v1.6.1 also caps a response at 1000 elements, and crewjam/saml
	// v0.4.14 dereferences nil when that cap trips, so depths just under 1024 would drop the
	// connection instead (GHSA-qhrp-hfff-vphr).
	t.Run("deeply nested signature", func(t *testing.T) {
		for _, depth := range []int{1000, 1020, 2800} {
			status, cookies := idp.postXML(t, idp.deeplyNestedResponse(depth))
			require.Equal(t, http.StatusUnauthorized, status, "depth %d", depth)
			require.Nil(t, accessToken(cookies), "depth %d", depth)
		}
	})
}

type samlTestIdP struct {
	key        *rsa.PrivateKey
	cert       *x509.Certificate
	idp        *saml.IdentityProvider
	entityID   string
	spEntityID string
	acsURL     string
	dir        string
}

func newSamlTestIdP(t *testing.T) *samlTestIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "zrok test identity provider"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	entityID := "https://idp.zrok.test/metadata"
	metadataURL, err := url.Parse(entityID)
	require.NoError(t, err)
	ssoURL, err := url.Parse("https://idp.zrok.test/sso")
	require.NoError(t, err)
	return &samlTestIdP{
		key:  key,
		cert: cert,
		idp: &saml.IdentityProvider{
			Key:             key,
			Certificate:     cert,
			MetadataURL:     *metadataURL,
			SSOURL:          *ssoURL,
			SignatureMethod: dsig.RSASHA256SignatureMethod,
		},
		entityID:   entityID,
		spEntityID: "urn:zrok:test:share",
		dir:        t.TempDir(),
	}
}

// startPortal runs a Caddyfile with a SAML identity provider, an authentication portal and an
// authorization policy that passes the signed-in email to the protected route.
func (f *samlTestIdP) startPortal(t *testing.T) string {
	t.Helper()
	metadata, err := xml.Marshal(f.idp.Metadata())
	require.NoError(t, err)
	metadataPath := filepath.Join(f.dir, "idp-metadata.xml")
	require.NoError(t, os.WriteFile(metadataPath, metadata, 0600))
	certPath := filepath.Join(f.dir, "idp-signing.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.cert.Raw}), 0600))

	addr := freeLoopbackAddr(t)
	f.acsURL = "http://" + addr + "/auth/saml/generic"
	secret := randomHex(32)
	global := fmt.Sprintf(`	security {
		saml identity provider generic {
			realm generic
			driver generic
			idp_metadata_location %s
			idp_sign_cert_location %s
			idp_login_url https://idp.zrok.test/sso
			entity_id %s
			acs_url %s
		}
		authentication portal zrokportal {
			crypto default token lifetime 3600
			crypto key sign-verify %s
			enable identity provider generic
			transform user {
				match realm generic
				action add role authp/user
			}
		}
		authorization policy zrokpolicy {
			set auth url /auth
			crypto key verify %s
			allow roles authp/user
			inject header "X-Zrok-Email" from email
		}
	}
`, metadataPath, certPath, f.spEntityID, f.acsURL, secret, secret)
	site := `	route /auth* {
		authenticate with zrokportal
	}
	route {
		authorize with zrokpolicy
		respond "{http.request.header.X-Zrok-Email}" 200
	}
`
	base, _ := startCaddyfileBackendAt(t, addr, global, site)
	return base
}

func (f *samlTestIdP) assertion(email string) *saml.Assertion {
	now := saml.TimeNow()
	attr := func(name, value string) saml.Attribute {
		return saml.Attribute{
			Name:       name,
			NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:uri",
			Values:     []saml.AttributeValue{{Type: "xs:string", Value: value}},
		}
	}
	return &saml.Assertion{
		ID:           "id-" + randomHex(20),
		IssueInstant: now,
		Version:      "2.0",
		Issuer:       saml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: f.entityID},
		Subject: &saml.Subject{
			NameID: &saml.NameID{Format: "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress", Value: email},
			SubjectConfirmations: []saml.SubjectConfirmation{{
				Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
				SubjectConfirmationData: &saml.SubjectConfirmationData{
					NotOnOrAfter: now.Add(5 * time.Minute),
					Recipient:    f.acsURL,
				},
			}},
		},
		Conditions: &saml.Conditions{
			NotBefore:            now.Add(-time.Minute),
			NotOnOrAfter:         now.Add(5 * time.Minute),
			AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: f.spEntityID}}},
		},
		AuthnStatements: []saml.AuthnStatement{{
			AuthnInstant: now,
			SessionIndex: "session-1",
			AuthnContext: saml.AuthnContext{
				AuthnContextClassRef: &saml.AuthnContextClassRef{Value: "urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport"},
			},
		}},
		AttributeStatements: []saml.AttributeStatement{{Attributes: []saml.Attribute{
			attr("http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress", email),
			attr("http://schemas.microsoft.com/identity/claims/displayname", email),
			attr("http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name", email),
		}}},
	}
}

// signedAssertion is the assertion element as the identity provider signs it.
func (f *samlTestIdP) signedAssertion(t *testing.T, email string) *etree.Element {
	t.Helper()
	req := &saml.IdpAuthnRequest{
		IDP:             f.idp,
		Assertion:       f.assertion(email),
		SPSSODescriptor: &saml.SPSSODescriptor{},
		ACSEndpoint:     &saml.IndexedEndpoint{Binding: saml.HTTPPostBinding, Location: f.acsURL},
		Now:             saml.TimeNow(),
	}
	require.NoError(t, req.MakeAssertionEl())
	return req.AssertionEl
}

// twoReferenceAssertions signs one SignedInfo with two references: the first to the legitimate
// assertion by its ID, the second, under another URI, to the digest of a forged assertion that
// carries the same ID. it returns the legitimate and the forged assertion, each carrying that
// signature.
func (f *samlTestIdP) twoReferenceAssertions(t *testing.T, email, forgedEmail string) (*etree.Element, *etree.Element) {
	t.Helper()
	legit := f.assertion(email)
	forged := f.assertion(forgedEmail)
	forged.ID = legit.ID
	forged.IssueInstant = legit.IssueInstant

	ctx := dsig.NewDefaultSigningContext(dsig.TLSCertKeyStore(tls.Certificate{Certificate: [][]byte{f.cert.Raw}, PrivateKey: f.key, Leaf: f.cert}))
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

func (f *samlTestIdP) response(t *testing.T, assertion *etree.Element) []byte {
	t.Helper()
	resp := &saml.Response{
		Destination:  f.acsURL,
		ID:           "id-" + randomHex(20),
		IssueInstant: saml.TimeNow(),
		Version:      "2.0",
		Issuer:       &saml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: f.entityID},
		Status:       saml.Status{StatusCode: saml.StatusCode{Value: saml.StatusSuccess}},
	}
	el := resp.Element()
	el.AddChild(assertion)
	doc := etree.NewDocument()
	doc.SetRoot(el)
	b, err := doc.WriteToBytes()
	require.NoError(t, err)
	return b
}

// deeplyNestedResponse is an unsigned response whose SignedInfo holds elements nested depth
// deep, under a canonicalization method that copies each element's subtree.
func (f *samlTestIdP) deeplyNestedResponse(depth int) []byte {
	return []byte(fmt.Sprintf(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="id-1" Version="2.0" IssueInstant="%s" Destination="%s">`+
		`<saml:Issuer>%s</saml:Issuer>`+
		`<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#"><ds:SignedInfo>`+
		`<ds:CanonicalizationMethod Algorithm="http://www.w3.org/2006/12/xml-c14n11"/>`+
		`<ds:SignatureMethod Algorithm="http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"/>`+
		`<ds:Reference URI="#id-1"><ds:DigestMethod Algorithm="http://www.w3.org/2001/04/xmlenc#sha256"/><ds:DigestValue>AAAA</ds:DigestValue></ds:Reference>`+
		`%s%s</ds:SignedInfo><ds:SignatureValue>AAAA</ds:SignatureValue></ds:Signature>`+
		`<samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/></samlp:Status></samlp:Response>`,
		saml.TimeNow().UTC().Format(time.RFC3339), f.acsURL, f.entityID, strings.Repeat("<a>", depth), strings.Repeat("</a>", depth)))
}

// post delivers the assertion to the portal's assertion consumer service as the identity
// provider's browser POST binding does, and returns the response and any session cookies.
func (f *samlTestIdP) post(t *testing.T, assertion *etree.Element) (int, []*http.Cookie) {
	t.Helper()
	return f.postXML(t, f.response(t, assertion))
}

func (f *samlTestIdP) postXML(t *testing.T, response []byte) (int, []*http.Cookie) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	form := url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(response)}}
	resp, err := client.PostForm(f.acsURL, form)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Cookies()
}

// loginAs signs in with the assertion and returns the email the protected route sees.
func (f *samlTestIdP) loginAs(t *testing.T, base string, assertion *etree.Element) string {
	t.Helper()
	status, cookies := f.post(t, assertion)
	require.Less(t, status, 400, "sign-in refused")
	require.NotNil(t, accessToken(cookies), "no access token issued")

	req, err := http.NewRequest(http.MethodGet, base+"/", nil)
	require.NoError(t, err)
	req.AddCookie(accessToken(cookies))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return string(body)
}

// refused asserts that the assertion signs nobody in.
func (f *samlTestIdP) refused(t *testing.T, base string, assertion *etree.Element) {
	t.Helper()
	status, cookies := f.post(t, assertion)
	require.Equal(t, http.StatusUnauthorized, status)
	require.Nil(t, accessToken(cookies), "access token issued")

	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(base + "/")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.True(t, strings.HasPrefix(resp.Header.Get("Location"), "/auth"), resp.Header.Get("Location"))
}

func accessToken(cookies []*http.Cookie) *http.Cookie {
	for _, c := range cookies {
		if c.Name == "access_token" && c.Value != "" && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

// randomHex relies on crypto/rand.Read, which never returns an error.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
