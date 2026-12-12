package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeaflowNET/leaflow/internal/config"
	"github.com/LeaflowNET/leaflow/pkg/spec"
)

func generateTestEd25519(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string, []byte) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	}))
	return pub, priv, pemStr, der
}

func makeFakeScopedJWT(t *testing.T, sub, projectID string) string {
	t.Helper()
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	pBytes, err := json.Marshal(map[string]any{
		"sub":        sub,
		"project_id": projectID,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := base64.RawURLEncoding.EncodeToString(pBytes)
	return h + "." + p + ".fakesig"
}

func clearSAEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		EnvToken,
		EnvCredentials,
		EnvCredentialsBase64,
		EnvServiceAccountID,
		EnvServiceAccountKeyID,
		EnvServiceAccountPrivateKey,
		EnvTokenURI,
	} {
		t.Setenv(key, "")
	}
}

func TestSignServiceAccountAssertionMatchesRFC7523(t *testing.T) {
	pub, _, pemStr, _ := generateTestEd25519(t)

	creds := &ServiceAccountCredentials{
		Type:             "service_account",
		ProjectID:        "proj-123",
		ServiceAccountID: "sa-user-1",
		KeyID:            "01950000-0000-7000-8000-000000000001",
		Algorithm:        "EdDSA",
		PrivateKey:       pemStr,
		TokenURI:         "https://account.leaflow.cloud/api/v1/oauth/token",
	}

	now := time.Unix(1797050000, 0).UTC()
	assertion, err := SignServiceAccountAssertion(creds, "", now)
	if err != nil {
		t.Fatalf("SignServiceAccountAssertion() error = %v", err)
	}

	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWS parts, got %d", len(parts))
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatalf("Ed25519 signature verification failed")
	}

	var hdr map[string]string
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if err := json.Unmarshal(hb, &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr["alg"] != "EdDSA" || hdr["typ"] != "JWT" || hdr["kid"] != creds.KeyID {
		t.Fatalf("unexpected header: %+v", hdr)
	}

	var claims struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud string `json:"aud"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	pb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(pb, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != creds.ServiceAccountID || claims.Sub != creds.ServiceAccountID {
		t.Fatalf("iss/sub mismatch: %+v", claims)
	}
	if claims.Aud != creds.TokenURI {
		t.Fatalf("aud = %q, want %q", claims.Aud, creds.TokenURI)
	}
	if claims.Exp-claims.Iat != 60 {
		t.Fatalf("lifetime = %d, want 60", claims.Exp-claims.Iat)
	}
}

func TestLoadServiceAccountFromEnvFormats(t *testing.T) {
	_, _, pemStr, der := generateTestEd25519(t)

	rawCreds := ServiceAccountCredentials{
		Type:             "service_account",
		ProjectID:        "proj-abc",
		ServiceAccountID: "sa-1",
		Name:             "deploy-bot",
		KeyID:            "01950000-0000-7000-8000-000000000002",
		Algorithm:        "EdDSA",
		PrivateKey:       pemStr,
		TokenURI:         "https://account.leaflow.cloud/api/v1/oauth/token",
	}
	rawJSON, err := json.Marshal(rawCreds)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("inline JSON in LEAFLOW_CREDENTIALS", func(t *testing.T) {
		clearSAEnv(t)
		t.Setenv(EnvCredentials, string(rawJSON))

		got, src, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src != EnvCredentials || got.ServiceAccountID != "sa-1" || got.KeyID != rawCreds.KeyID {
			t.Fatalf("unexpected result: src=%q creds=%+v", src, got)
		}
	})

	t.Run("Base64 JSON in LEAFLOW_CREDENTIALS", func(t *testing.T) {
		clearSAEnv(t)
		t.Setenv(EnvCredentials, base64.RawURLEncoding.EncodeToString(rawJSON))

		got, src, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src != EnvCredentials || got.ProjectID != "proj-abc" {
			t.Fatalf("unexpected result: src=%q creds=%+v", src, got)
		}
	})

	t.Run("file path in LEAFLOW_CREDENTIALS", func(t *testing.T) {
		clearSAEnv(t)
		p := filepath.Join(t.TempDir(), "sa.json")
		if err := os.WriteFile(p, rawJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvCredentials, p)

		got, src, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src != EnvCredentials || got.Name != "deploy-bot" {
			t.Fatalf("unexpected result: src=%q creds=%+v", src, got)
		}
	})

	t.Run("LEAFLOW_CREDENTIALS_BASE64", func(t *testing.T) {
		clearSAEnv(t)
		t.Setenv(EnvCredentialsBase64, base64.StdEncoding.EncodeToString(rawJSON))

		got, src, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src != EnvCredentialsBase64 || got.ServiceAccountID != "sa-1" {
			t.Fatalf("unexpected result: src=%q creds=%+v", src, got)
		}
	})

	t.Run("split env vars with escaped PEM newlines", func(t *testing.T) {
		clearSAEnv(t)
		t.Setenv(EnvServiceAccountID, "sa-uploaded")
		t.Setenv(EnvServiceAccountKeyID, "01950000-0000-7000-8000-000000000003")
		t.Setenv(EnvServiceAccountPrivateKey, strings.ReplaceAll(pemStr, "\n", `\n`))
		t.Setenv(EnvTokenURI, "https://custom.example/api/v1/oauth/token")

		got, src, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if src != EnvServiceAccountID || got.TokenURI != "https://custom.example/api/v1/oauth/token" {
			t.Fatalf("unexpected result: src=%q creds=%+v", src, got)
		}
	})

	t.Run("split env vars with Base64 PKCS8 DER", func(t *testing.T) {
		clearSAEnv(t)
		t.Setenv(EnvServiceAccountID, "sa-der")
		t.Setenv(EnvServiceAccountKeyID, "01950000-0000-7000-8000-000000000004")
		t.Setenv(EnvServiceAccountPrivateKey, base64.StdEncoding.EncodeToString(der))

		got, _, err := LoadServiceAccountFromEnv()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(got.PrivateKey, "BEGIN PRIVATE KEY") {
			t.Fatalf("expected canonical PEM, got %q", got.PrivateKey)
		}
	})
}

func TestManagerServiceAccountLoginCacheAndEnv(t *testing.T) {
	pub, _, pemStr, _ := generateTestEd25519(t)

	var exchanges atomic.Int32
	var rejectNext atomic.Bool
	scopedJWT := makeFakeScopedJWT(t, "sa-bot-1", "proj-999")

	var serverURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/oauth/token" {
			http.NotFound(w, r)
			return
		}
		if rejectNext.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		var body struct {
			GrantType string `json:"grant_type"`
			Assertion string `json:"assertion"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if body.GrantType != GrantTypeJWTBearer {
			http.Error(w, "bad grant_type", http.StatusBadRequest)
			return
		}

		parts := strings.Split(body.Assertion, ".")
		if len(parts) != 3 {
			http.Error(w, "bad assertion", http.StatusUnauthorized)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}

		var claims struct {
			Aud string `json:"aud"`
		}
		pb, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(pb, &claims)
		if claims.Aud != serverURL+"/api/v1/oauth/token" {
			http.Error(w, "bad aud", http.StatusUnauthorized)
			return
		}

		exchanges.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": scopedJWT,
			"token_type":   "Bearer",
			"expires_in":   900,
			"expires_at":   time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)
	serverURL = srv.URL

	sa := &ServiceAccountCredentials{
		ServiceAccountID: "sa-bot-1",
		Name:             "ci-bot",
		KeyID:            "01950000-0000-7000-8000-000000000005",
		PrivateKey:       pemStr,
		TokenURI:         serverURL + "/api/v1/oauth/token",
	}

	t.Run("stored service account login, cache, invalidate, and account-token rejection", func(t *testing.T) {
		clearSAEnv(t)
		exchanges.Store(0)
		m := manager(t, "https://unused.example/realms/user")

		creds, err := m.LoginWithServiceAccount(t.Context(), sa)
		if err != nil {
			t.Fatalf("LoginWithServiceAccount() error = %v", err)
		}
		if creds.ProjectID != "proj-999" {
			t.Fatalf("ProjectID = %q, want proj-999", creds.ProjectID)
		}
		if exchanges.Load() != 1 {
			t.Fatalf("exchanges = %d, want 1", exchanges.Load())
		}

		// Cached token reused without another network call.
		tok, err := m.Token(t.Context(), spec.AccessToken)
		if err != nil || tok != scopedJWT {
			t.Fatalf("Token() = (%q, %v), want %q", tok, err, scopedJWT)
		}
		if exchanges.Load() != 1 {
			t.Fatalf("expected cached token, exchanges = %d", exchanges.Load())
		}

		// AccountToken must fail clearly for service accounts.
		if _, err := m.Token(t.Context(), spec.AccountToken); !errors.Is(err, ErrAccountTokenWithServiceAccount) {
			t.Fatalf("AccountToken err = %v, want ErrAccountTokenWithServiceAccount", err)
		}

		// Status reflects service account metadata.
		st, err := m.Status()
		if err != nil {
			t.Fatal(err)
		}
		if !st.LoggedIn || st.AuthType != "service_account" || st.ServiceAccountID != "sa-bot-1" || st.Project != "proj-999" {
			t.Fatalf("unexpected status: %+v", st)
		}

		// Invalidate forces a fresh exchange.
		if err := m.Invalidate(spec.AccessToken); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Token(t.Context(), spec.AccessToken); err != nil {
			t.Fatal(err)
		}
		if exchanges.Load() != 2 {
			t.Fatalf("exchanges after invalidate = %d, want 2", exchanges.Load())
		}
	})

	t.Run("stateless env SA works even with unrelated config project and blocks explicit --project mismatch", func(t *testing.T) {
		clearSAEnv(t)
		exchanges.Store(0)

		rawJSON, _ := json.Marshal(sa)
		t.Setenv(EnvCredentials, base64.StdEncoding.EncodeToString(rawJSON))
		t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
		t.Setenv("LEAFLOW_CREDENTIAL_STORE", string(StorageFile))

		cfg, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		// Unrelated project left in user's config.yaml must NOT block SA env auth.
		cfg.EditContext("").Project = "old-personal-project"

		m, err := NewManager(cfg, &http.Client{
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		tok, err := m.Token(t.Context(), spec.AccessToken)
		if err != nil || tok != scopedJWT {
			t.Fatalf("Token() = (%q, %v), want %q", tok, err, scopedJWT)
		}
		if exchanges.Load() != 1 {
			t.Fatalf("exchanges = %d, want 1", exchanges.Load())
		}

		// Explicit --project override pointing elsewhere must fail loudly.
		cfg.ProjectOverride = "wrong-project"
		mMismatch, err := NewManager(cfg, &http.Client{
			Timeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mMismatch.Token(t.Context(), spec.AccessToken); !errors.Is(err, ErrServiceAccountProjectMismatch) {
			t.Fatalf("err = %v, want ErrServiceAccountProjectMismatch", err)
		}
	})

	t.Run("401 from token endpoint maps to ErrServiceAccountRejected", func(t *testing.T) {
		clearSAEnv(t)
		rejectNext.Store(true)
		defer rejectNext.Store(false)

		m := manager(t, "https://unused.example/realms/user")
		if _, err := m.LoginWithServiceAccount(t.Context(), sa); !errors.Is(err, ErrServiceAccountRejected) {
			t.Fatalf("err = %v, want ErrServiceAccountRejected", err)
		}
	})
}
