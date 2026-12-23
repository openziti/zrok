package caddyfiletest

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/stretchr/testify/require"
)

const SAMLSSOURL = "https://idp.zrok.test/sso"

func SAMLACS(realm string) string { return Base + "/auth/saml/" + realm }

func SAMLForm(response []byte, relayState string) url.Values {
	return url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(response)}, "RelayState": {relayState}}
}

// SAMLTransaction is one visitor's sign-in between the portal's AuthnRequest and the identity
// provider's answer.
type SAMLTransaction struct {
	IdP        *SAMLIdP
	Share      *Share
	Browser    *Visitor
	Login      *url.URL
	Request    saml.AuthnRequest
	RelayState string
	Cookie     *http.Cookie
	ACS        string
}

func (f *SAMLIdP) Begin(t testing.TB, share *Share) *SAMLTransaction {
	t.Helper()
	return f.BeginWith(t, share, share.Visitor(t), SAMLACS(f.Realm))
}

// BeginWith follows start, the portal's link to this provider.
func (f *SAMLIdP) BeginWith(t testing.TB, share *Share, browser *Visitor, start string) *SAMLTransaction {
	t.Helper()
	resp := browser.Open(t, start)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	login, err := resp.Location()
	require.NoError(t, err)
	tx := &SAMLTransaction{IdP: f, Share: share, Browser: browser, Login: login, RelayState: login.Query().Get("RelayState"), ACS: SAMLACS(f.Realm)}
	require.NotEmpty(t, tx.RelayState)

	deflated, err := base64.StdEncoding.DecodeString(login.Query().Get("SAMLRequest"))
	require.NoError(t, err)
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(deflated)))
	require.NoError(t, err)
	require.NoError(t, xml.Unmarshal(raw, &tx.Request))

	tx.Cookie = FindCookie(resp.Cookies(), "AUTHP_SAML_SESSION_ID_"+tx.RelayState)
	require.NotNil(t, tx.Cookie, "no SAML session cookie")
	return tx
}

func (tx *SAMLTransaction) SetCookie(c *http.Cookie) {
	tx.Browser.SetCookie(tx.ACS, c)
}

// Answer delivers the assertion through the visitor's browser, as the identity provider's POST
// binding does, and requires that the portal accepts it.
func (tx *SAMLTransaction) Answer(t testing.TB, assertion *etree.Element) *Response {
	t.Helper()
	mark := tx.Share.LogSize(t)
	resp := tx.Browser.Submit(t, tx.ACS, SAMLForm(tx.IdP.Response(t, tx, assertion), tx.RelayState))
	require.Less(t, resp.StatusCode, 400, "sign-in refused: %s", tx.Share.LoggedSince(t, mark))
	return resp
}

type SAMLIdP struct {
	Key        *rsa.PrivateKey
	Cert       *x509.Certificate
	IdP        *saml.IdentityProvider
	EntityID   string
	SPEntityID string
	Realm      string
	// Unpinned is listed as a signing certificate in the metadata file and nowhere else.
	Unpinned *x509.Certificate
}

func NewSAMLIdP(t testing.TB) *SAMLIdP {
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
	ssoURL, err := url.Parse(SAMLSSOURL)
	require.NoError(t, err)
	return &SAMLIdP{
		Key:  key,
		Cert: cert,
		IdP: &saml.IdentityProvider{
			Key:             key,
			Certificate:     cert,
			MetadataURL:     *metadataURL,
			SSOURL:          *ssoURL,
			SignatureMethod: dsig.RSASHA256SignatureMethod,
		},
		EntityID:   entityID,
		SPEntityID: "urn:zrok:test:share",
	}
}

// Start shares a Caddyfile with a SAML identity provider, an authentication portal and an
// authorization policy that passes the signed-in email to the protected route. directives run before
// both.
func (f *SAMLIdP) Start(t testing.TB, kind Kind, ingress Ingress, driver, driverOptions, directives string) *Share {
	t.Helper()
	f.Realm = driver
	dir := t.TempDir()
	descriptor := f.IdP.Metadata()
	if f.Unpinned != nil {
		keys := &descriptor.IDPSSODescriptors[0].KeyDescriptors
		*keys = append(*keys, saml.KeyDescriptor{Use: "signing", KeyInfo: saml.KeyInfo{X509Data: saml.X509Data{
			X509Certificates: []saml.X509Certificate{{Data: base64.StdEncoding.EncodeToString(f.Unpinned.Raw)}},
		}}})
	}
	metadata, err := xml.Marshal(descriptor)
	require.NoError(t, err)
	metadataPath := filepath.Join(dir, "idp-metadata.xml")
	require.NoError(t, os.WriteFile(metadataPath, metadata, 0600))
	certPath := filepath.Join(dir, "idp-signing.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.Cert.Raw}), 0600))
	if driver == "generic" {
		driverOptions += "			idp_login_url " + SAMLSSOURL + "\n"
	}

	secret := RandomHex(32)
	global := fmt.Sprintf(`	security {
		saml identity provider corporate {
			realm %[1]s
			driver %[1]s
			idp_metadata_location %[2]s
			idp_sign_cert_location %[3]s
			entity_id %[4]s
			acs_url %[5]s
%[6]s		}
		authentication portal zrokportal {
			crypto default token lifetime 3600
			crypto key sign-verify %[7]s
			enable identity provider corporate
			transform user {
				match realm %[1]s
				action add role authp/user
			}
%[8]s		}
		authorization policy zrokpolicy {
			set auth url /auth
			crypto key verify %[7]s
			allow roles authp/user
			inject header "X-Zrok-Email" from email
		}
	}
`, driver, metadataPath, certPath, f.SPEntityID, SAMLACS(f.Realm), driverOptions, secret, TrustReturn)
	return Start(t, kind, ingress, global, ProtectedSite(directives, directives))
}

func (f *SAMLIdP) Assertion(tx *SAMLTransaction, email string) *saml.Assertion {
	now := saml.TimeNow()
	attr := func(name, value string) saml.Attribute {
		return saml.Attribute{
			Name:       name,
			NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:uri",
			Values:     []saml.AttributeValue{{Type: "xs:string", Value: value}},
		}
	}
	return &saml.Assertion{
		ID:           "id-" + RandomHex(20),
		IssueInstant: now,
		Version:      "2.0",
		Issuer:       saml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: f.EntityID},
		Subject: &saml.Subject{
			NameID: &saml.NameID{Format: "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress", Value: email},
			SubjectConfirmations: []saml.SubjectConfirmation{{
				Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
				SubjectConfirmationData: &saml.SubjectConfirmationData{
					InResponseTo: tx.Request.ID,
					NotOnOrAfter: now.Add(5 * time.Minute),
					Recipient:    tx.ACS,
				},
			}},
		},
		Conditions: &saml.Conditions{
			NotBefore:            now.Add(-time.Minute),
			NotOnOrAfter:         now.Add(5 * time.Minute),
			AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: f.SPEntityID}}},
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

// SignedAssertion is the assertion element as the identity provider signs it.
func (f *SAMLIdP) SignedAssertion(t testing.TB, tx *SAMLTransaction, email string) *etree.Element {
	t.Helper()
	return f.Sign(t, tx, f.Assertion(tx, email))
}

func (f *SAMLIdP) Sign(t testing.TB, tx *SAMLTransaction, assertion *saml.Assertion) *etree.Element {
	t.Helper()
	req := &saml.IdpAuthnRequest{
		IDP:             f.IdP,
		Assertion:       assertion,
		SPSSODescriptor: &saml.SPSSODescriptor{},
		ACSEndpoint:     &saml.IndexedEndpoint{Binding: saml.HTTPPostBinding, Location: tx.ACS},
		Now:             saml.TimeNow(),
	}
	require.NoError(t, req.MakeAssertionEl())
	return req.AssertionEl
}

func (f *SAMLIdP) Response(t testing.TB, tx *SAMLTransaction, assertion *etree.Element) []byte {
	t.Helper()
	resp := &saml.Response{
		Destination:  tx.ACS,
		InResponseTo: tx.Request.ID,
		ID:           "id-" + RandomHex(20),
		IssueInstant: saml.TimeNow(),
		Version:      "2.0",
		Issuer:       &saml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: f.EntityID},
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
