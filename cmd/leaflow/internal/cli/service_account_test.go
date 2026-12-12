package cli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LeaflowNET/leaflow/internal/auth"
)

func TestServiceAccountLoginStatusAndPrintAccessToken(t *testing.T) {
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

	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"sa-cli-1","project_id":"proj-cli-1"}`))
	scopedToken := h + "." + p + ".sig"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			GrantType string `json:"grant_type"`
			Assertion string `json:"assertion"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		parts := strings.Split(req.Assertion, ".")
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": scopedToken,
			"token_type":   "Bearer",
			"expires_in":   900,
			"expires_at":   time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)

	cfgDir := t.TempDir()
	t.Setenv("LEAFLOW_CONFIG_DIR", cfgDir)
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", string(auth.StorageFile))
	for _, k := range []string{
		auth.EnvToken,
		auth.EnvCredentials,
		auth.EnvCredentialsBase64,
		auth.EnvServiceAccountID,
		auth.EnvServiceAccountKeyID,
		auth.EnvServiceAccountPrivateKey,
		auth.EnvTokenURI,
	} {
		t.Setenv(k, "")
	}

	rawJSON, err := json.Marshal(auth.ServiceAccountCredentials{
		Type:             "service_account",
		ProjectID:        "proj-cli-1",
		ServiceAccountID: "sa-cli-1",
		Name:             "release-bot",
		KeyID:            "01950000-0000-7000-8000-000000000010",
		Algorithm:        "EdDSA",
		PrivateKey:       pemStr,
		TokenURI:         srv.URL + "/api/v1/oauth/token",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sign in via Base64 on stdin (`leaflow login --service-account - -o json`).
	var out, errBuf bytes.Buffer
	app := &App{
		Out: &out,
		Err: &errBuf,
		In:  strings.NewReader(base64.StdEncoding.EncodeToString(rawJSON)),
	}
	if code := app.Run([]string{"login", "--service-account", "-", "-o", "json"}); code != ExitOK {
		t.Fatalf("login exit = %d, stderr = %s", code, errBuf.String())
	}
	var loginRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &loginRes); err != nil {
		t.Fatalf("parse login json: %v (%s)", err, out.String())
	}
	if loginRes["auth_type"] != "service_account" || loginRes["project"] != "proj-cli-1" {
		t.Fatalf("unexpected login result: %+v", loginRes)
	}

	// `leaflow auth status -o json`
	out.Reset()
	errBuf.Reset()
	app = &App{
		Out: &out,
		Err: &errBuf,
		In:  strings.NewReader(""),
	}
	if code := app.Run([]string{"auth", "status", "-o", "json"}); code != ExitOK {
		t.Fatalf("auth status exit = %d, stderr = %s", code, errBuf.String())
	}
	var statusRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &statusRes); err != nil {
		t.Fatalf("parse status json: %v (%s)", err, out.String())
	}
	if statusRes["auth_type"] != "service_account" || statusRes["service_account_id"] != "sa-cli-1" {
		t.Fatalf("unexpected status: %+v", statusRes)
	}

	// `leaflow auth print-access-token` prints raw Bearer token cleanly.
	out.Reset()
	errBuf.Reset()
	app = &App{
		Out: &out,
		Err: &errBuf,
		In:  strings.NewReader(""),
	}
	if code := app.Run([]string{"auth", "print-access-token"}); code != ExitOK {
		t.Fatalf("print-access-token exit = %d, stderr = %s", code, errBuf.String())
	}
	if got := strings.TrimSpace(out.String()); got != scopedToken {
		t.Fatalf("print-access-token = %q, want %q", got, scopedToken)
	}

	// `leaflow auth print-access-token --account` exits with ExitAuth for SA.
	out.Reset()
	errBuf.Reset()
	app = &App{
		Out: &out,
		Err: &errBuf,
		In:  strings.NewReader(""),
	}
	if code := app.Run([]string{"auth", "print-access-token", "--account"}); code != ExitAuth {
		t.Fatalf("print-access-token --account exit = %d, want ExitAuth (%d); stderr = %s", code, ExitAuth, errBuf.String())
	}
}
