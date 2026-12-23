package endpoints

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"
)

func TestOAuthOIDCCodeExchange(t *testing.T) {
	const clientID = "zrok-test-client"
	const accessToken = "provider-access-token"
	const keyID = "provider-key"
	const oversizedKeyID = "oversized-provider-key"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate provider signing key: %v", err)
	}
	oversizedKey, err := rsa.GenerateKey(rand.Reader, 4160)
	if err != nil {
		t.Fatalf("generate oversized provider signing key: %v", err)
	}

	mux := http.NewServeMux()
	provider := httptest.NewTLSServer(mux)
	t.Cleanup(provider.Close)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeOAuthTestJSON(t, w, map[string]string{
			"issuer":                 provider.URL,
			"authorization_endpoint": provider.URL + "/authorize",
			"token_endpoint":         provider.URL + "/token",
			"jwks_uri":               provider.URL + "/keys",
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		writeOAuthTestJSON(t, w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{KeyID: keyID, Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"},
			{KeyID: oversizedKeyID, Key: &oversizedKey.PublicKey, Algorithm: "RS256", Use: "sig"},
		}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		issuedAt := time.Now()
		signingKey, signingKeyID := key, keyID
		switch r.FormValue("code") {
		case "future-token":
			issuedAt = issuedAt.Add(time.Minute)
		case "oversized-key":
			signingKey, signingKeyID = oversizedKey, oversizedKeyID
		}
		idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
			Issuer:    provider.URL,
			Subject:   "test-user",
			Audience:  jwt.ClaimStrings{clientID},
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			ExpiresAt: jwt.NewNumericDate(issuedAt.Add(time.Hour)),
		})
		idToken.Header["kid"] = signingKeyID
		signed, err := idToken.SignedString(signingKey)
		if err != nil {
			t.Errorf("sign provider ID token: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeOAuthTestJSON(t, w, map[string]string{
			"id_token":     signed,
			"access_token": accessToken,
			"token_type":   "Bearer",
		})
	})

	ctx := t.Context()
	rpClient, err := rp.NewRelyingPartyOIDC(ctx, provider.URL, clientID, "test-secret",
		"https://zrok.example/auth/callback", []string{"openid"},
		rp.WithHTTPClient(provider.Client()), rp.WithVerifierOpts(rp.WithIssuedAtOffset(5*time.Second)))
	if err != nil {
		t.Fatalf("discover provider: %v", err)
	}
	tokens, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, "valid-token", rpClient)
	if err != nil {
		t.Fatalf("exchange code and verify provider token against its JWKS: %v", err)
	}
	if tokens.AccessToken != accessToken || tokens.IDTokenClaims.GetSubject() != "test-user" {
		t.Fatalf("unexpected access token or ID token subject")
	}
	if _, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, "future-token", rpClient); !errors.Is(err, oidc.ErrIatInFuture) {
		t.Errorf("future-issued ID token returned %v, want %v", err, oidc.ErrIatInFuture)
	}
	if _, err := rp.CodeExchange[*oidc.IDTokenClaims](ctx, "oversized-key", rpClient); !errors.Is(err, oidc.ErrSignatureInvalid) {
		t.Errorf("ID token signed with oversized key returned %v, want %v", err, oidc.ErrSignatureInvalid)
	}
}

func writeOAuthTestJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("write provider response: %v", err)
	}
}
