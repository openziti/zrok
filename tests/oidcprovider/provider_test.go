package oidcprovider

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// grant runs one sign-in through the provider as a relying party and its user's browser would, with the nonce and
// code challenge given, and returns the code
func grant(t *testing.T, p *Provider, c *Client, nonce, challenge string) string {
	t.Helper()
	hc := &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.Roots()}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	q := url.Values{"client_id": {c.ID}, "redirect_uri": {c.RedirectURI}, "response_type": {"code"}, "scope": {"openid email"},
		"state": {"state-1"}, "nonce": {nonce}}
	if challenge != "" {
		q.Set("code_challenge", challenge)
		q.Set("code_challenge_method", "S256")
	}
	resp, err := hc.Get(p.Issuer() + "/authorize?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	m := regexp.MustCompile(`name="request" value="([0-9a-f]+)"`).FindStringSubmatch(string(page))
	if m == nil {
		t.Fatalf("the provider served no sign-in page: %d", resp.StatusCode)
	}
	resp, err = hc.PostForm(p.Issuer()+"/signin", url.Values{"request": {m[1]}, "login": {"user"}, "decision": {"approve"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	location, err := resp.Location()
	if err != nil {
		t.Fatalf("approving returned no redirect: %v", err)
	}
	return location.Query().Get("code")
}

// exchange redeems a code with a verifier, returning the status and the ID token's claims
func exchange(t *testing.T, p *Provider, c *Client, code, verifier string) (int, jwt.MapClaims) {
	t.Helper()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.Roots()}}}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.RedirectURI},
		"client_id": {c.ID}, "client_secret": {c.Secret}}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	resp, err := hc.PostForm(p.Issuer()+"/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		IDToken string `json:"id_token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
		return resp.StatusCode, nil
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(body.IDToken, claims, func(*jwt.Token) (any, error) { return &p.key.PublicKey, nil }); err != nil {
		t.Fatalf("the ID token does not verify: %v", err)
	}
	return resp.StatusCode, claims
}

func TestProviderCarriesNonceAndChecksCodeChallenge(t *testing.T) {
	p := New(t, Identity{Login: "user", Subject: "subject-1", Email: "user@example.invalid"})
	plain := p.Register("plain", "https://rp.example.invalid/callback")
	withEmail := p.Register("with-email", "https://rp.example.invalid/callback", WithEmailInIDToken())
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	status, claims := exchange(t, p, plain, grant(t, p, plain, "nonce-1", ""), "")
	if status != http.StatusOK || claims["nonce"] != "nonce-1" || claims["email"] != nil {
		t.Errorf("without a challenge: status %d, nonce '%v', email '%v'", status, claims["nonce"], claims["email"])
	}
	status, claims = exchange(t, p, withEmail, grant(t, p, withEmail, "nonce-2", challenge), verifier)
	if status != http.StatusOK || claims["nonce"] != "nonce-2" || claims["email"] != "user@example.invalid" {
		t.Errorf("with the verifier: status %d, nonce '%v', email '%v'", status, claims["nonce"], claims["email"])
	}
	for name, wrong := range map[string]string{"another verifier": strings.Repeat("w", 43), "no verifier": ""} {
		if status, _ := exchange(t, p, withEmail, grant(t, p, withEmail, "nonce-3", challenge), wrong); status != http.StatusBadRequest {
			t.Errorf("with %v the code was redeemed: status %d", name, status)
		}
	}
}
