package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// DefaultServiceAccountTokenURI is the hosted RFC 7523 token endpoint.
	DefaultServiceAccountTokenURI = "https://account.leaflow.cloud/api/v1/oauth/token"

	// ServiceAccountExchangeOperation is the bundled account contract operationId
	// for RFC 7523 service account token exchange.
	ServiceAccountExchangeOperation = "exchange-service-account-token"

	// GrantTypeJWTBearer is the RFC 7523 grant type accepted by IAM.
	GrantTypeJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"

	// EnvCredentials accepts a path to a service account JSON file, an inline
	// JSON object, or a Base64/Base64URL-encoded JSON object.
	EnvCredentials = "LEAFLOW_CREDENTIALS"

	// EnvCredentialsBase64 accepts a Base64/Base64URL-encoded service account JSON object.
	EnvCredentialsBase64 = "LEAFLOW_CREDENTIALS_BASE64"

	// Split environment variables allow authenticating without a credentials JSON
	// file (for example with user-uploaded Ed25519 keys or individual CI secrets).
	EnvServiceAccountID         = "LEAFLOW_SERVICE_ACCOUNT_ID"
	EnvServiceAccountKeyID      = "LEAFLOW_SERVICE_ACCOUNT_KEY_ID"
	EnvServiceAccountPrivateKey = "LEAFLOW_SERVICE_ACCOUNT_PRIVATE_KEY"
	EnvTokenURI                 = "LEAFLOW_TOKEN_URI"

	assertionLifetime = 60 * time.Second
)

var (
	// ErrInvalidServiceAccountCredentials means a service account credential file,
	// JSON payload, Base64 payload, or split environment configuration is malformed.
	ErrInvalidServiceAccountCredentials = errors.New("invalid service account credentials")

	// ErrServiceAccountRejected means IAM rejected the signed JWT assertion
	// (revoked/expired key, disabled/deleted service account, or wrong token_uri).
	ErrServiceAccountRejected = errors.New("service account credentials were rejected by IAM; check that the key is active and token_uri matches")

	// ErrAccountTokenWithServiceAccount means a command needs a personal Keycloak
	// access token, which a project-scoped service account cannot obtain.
	ErrAccountTokenWithServiceAccount = errors.New("this command requires a personal account session, which a service account cannot provide")

	// ErrServiceAccountProjectMismatch means --project explicitly named a project
	// other than the one that owns the configured service account.
	ErrServiceAccountProjectMismatch = errors.New("selected project does not match the service account's owning project")
)

// ServiceAccountCredentials matches the credential JSON returned when creating
// a generated key on an IAM service account, while also accepting minimal
// payloads built from user-uploaded Ed25519 key pairs.
type ServiceAccountCredentials struct {
	Type             string `json:"type,omitempty"`
	ProjectID        string `json:"project_id,omitempty"`
	ServiceAccountID string `json:"service_account_id"`
	Name             string `json:"name,omitempty"`
	KeyID            string `json:"key_id"`
	Algorithm        string `json:"algorithm,omitempty"`
	PrivateKey       string `json:"private_key"`
	TokenURI         string `json:"token_uri,omitempty"`
}

// ParseServiceAccountCredentials parses service account credentials from either
// raw JSON or Base64/Base64URL-encoded JSON.
func ParseServiceAccountCredentials(raw []byte) (*ServiceAccountCredentials, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty input", ErrInvalidServiceAccountCredentials)
	}

	payload := trimmed
	if payload[0] != '{' {
		decoded, ok := decodeBase64JSON(string(trimmed))
		if !ok {
			return nil, fmt.Errorf("%w: expected JSON or Base64-encoded JSON", ErrInvalidServiceAccountCredentials)
		}
		payload = decoded
	}

	var creds ServiceAccountCredentials
	if err := json.Unmarshal(payload, &creds); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidServiceAccountCredentials, err)
	}

	return NormalizeServiceAccountCredentials(&creds)
}

// LoadServiceAccountFile reads and validates credentials from a JSON (or Base64 JSON) file.
func LoadServiceAccountFile(path string) (*ServiceAccountCredentials, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s: %v", ErrInvalidServiceAccountCredentials, path, err)
	}
	return ParseServiceAccountCredentials(raw)
}

// NormalizeServiceAccountCredentials validates required fields and normalizes
// the Ed25519 private key to canonical PKCS#8 PEM.
func NormalizeServiceAccountCredentials(in *ServiceAccountCredentials) (*ServiceAccountCredentials, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: nil credentials", ErrInvalidServiceAccountCredentials)
	}

	out := *in
	out.Type = strings.TrimSpace(out.Type)
	out.ProjectID = strings.TrimSpace(out.ProjectID)
	out.ServiceAccountID = strings.TrimSpace(out.ServiceAccountID)
	out.Name = strings.TrimSpace(out.Name)
	out.KeyID = strings.TrimSpace(out.KeyID)
	out.Algorithm = strings.TrimSpace(out.Algorithm)
	out.TokenURI = strings.TrimSpace(out.TokenURI)

	if out.Type != "" && out.Type != "service_account" {
		return nil, fmt.Errorf("%w: unsupported credential type %q", ErrInvalidServiceAccountCredentials, out.Type)
	}
	if out.Type == "" {
		out.Type = "service_account"
	}

	if out.Algorithm != "" && out.Algorithm != "EdDSA" {
		return nil, fmt.Errorf("%w: unsupported algorithm %q (only EdDSA is supported)", ErrInvalidServiceAccountCredentials, out.Algorithm)
	}
	if out.Algorithm == "" {
		out.Algorithm = "EdDSA"
	}

	if out.ServiceAccountID == "" {
		return nil, fmt.Errorf("%w: missing service_account_id", ErrInvalidServiceAccountCredentials)
	}
	if out.KeyID == "" {
		return nil, fmt.Errorf("%w: missing key_id", ErrInvalidServiceAccountCredentials)
	}

	_, canonicalPEM, err := parseEd25519PrivateKey(out.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidServiceAccountCredentials, err)
	}
	out.PrivateKey = canonicalPEM

	if out.TokenURI != "" {
		if err := validateTokenURI(out.TokenURI); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidServiceAccountCredentials, err)
		}
	}

	return &out, nil
}

// LoadServiceAccountFromEnv loads service account credentials from environment
// variables. Returns (nil, "", nil) when no service account variables are set.
//
// Resolution order:
//  1. LEAFLOW_CREDENTIALS (inline JSON, Base64-encoded JSON, or file path)
//  2. LEAFLOW_CREDENTIALS_BASE64 (Base64-encoded JSON)
//  3. LEAFLOW_SERVICE_ACCOUNT_ID + LEAFLOW_SERVICE_ACCOUNT_KEY_ID + LEAFLOW_SERVICE_ACCOUNT_PRIVATE_KEY
//
// LEAFLOW_TOKEN_URI overrides token_uri when set.
func LoadServiceAccountFromEnv() (*ServiceAccountCredentials, string, error) {
	var (
		creds  *ServiceAccountCredentials
		source string
		err    error
	)

	switch {
	case strings.TrimSpace(os.Getenv(EnvCredentials)) != "":
		source = EnvCredentials
		val := strings.TrimSpace(os.Getenv(EnvCredentials))
		if strings.HasPrefix(val, "{") {
			creds, err = ParseServiceAccountCredentials([]byte(val))
		} else if decoded, ok := decodeBase64JSON(val); ok {
			creds, err = ParseServiceAccountCredentials(decoded)
		} else {
			creds, err = LoadServiceAccountFile(val)
		}
	case strings.TrimSpace(os.Getenv(EnvCredentialsBase64)) != "":
		source = EnvCredentialsBase64
		val := strings.TrimSpace(os.Getenv(EnvCredentialsBase64))
		decoded, ok := decodeBase64JSON(val)
		if !ok {
			return nil, source, fmt.Errorf("%w: %s is not valid Base64-encoded JSON", ErrInvalidServiceAccountCredentials, EnvCredentialsBase64)
		}
		creds, err = ParseServiceAccountCredentials(decoded)
	case strings.TrimSpace(os.Getenv(EnvServiceAccountID)) != "" ||
		strings.TrimSpace(os.Getenv(EnvServiceAccountKeyID)) != "" ||
		strings.TrimSpace(os.Getenv(EnvServiceAccountPrivateKey)) != "":
		source = EnvServiceAccountID
		creds, err = NormalizeServiceAccountCredentials(&ServiceAccountCredentials{
			ServiceAccountID: os.Getenv(EnvServiceAccountID),
			KeyID:            os.Getenv(EnvServiceAccountKeyID),
			PrivateKey:       os.Getenv(EnvServiceAccountPrivateKey),
			TokenURI:         os.Getenv(EnvTokenURI),
		})
	default:
		return nil, "", nil
	}

	if err != nil {
		return nil, source, err
	}

	if override := strings.TrimSpace(os.Getenv(EnvTokenURI)); override != "" {
		if err := validateTokenURI(override); err != nil {
			return nil, source, fmt.Errorf("%w: %s: %v", ErrInvalidServiceAccountCredentials, EnvTokenURI, err)
		}
		creds.TokenURI = override
	}

	return creds, source, nil
}

func (c *ServiceAccountCredentials) displayName() string {
	if c == nil {
		return ""
	}
	if c.Name != "" {
		return fmt.Sprintf("%s (%s)", c.Name, c.ServiceAccountID)
	}
	return c.ServiceAccountID
}

// SignServiceAccountAssertion builds an RFC 7523 EdDSA JWT bearer assertion for
// exchanging a service account key at tokenURI.
func SignServiceAccountAssertion(creds *ServiceAccountCredentials, tokenURI string, now time.Time) (string, error) {
	normalized, err := NormalizeServiceAccountCredentials(creds)
	if err != nil {
		return "", err
	}

	uri := strings.TrimSpace(tokenURI)
	if uri == "" {
		uri = normalized.TokenURI
	}
	if uri == "" {
		uri = DefaultServiceAccountTokenURI
	}
	if err := validateTokenURI(uri); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidServiceAccountCredentials, err)
	}

	priv, _, err := parseEd25519PrivateKey(normalized.PrivateKey)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidServiceAccountCredentials, err)
	}

	headerJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}{
		Alg: "EdDSA",
		Typ: "JWT",
		Kid: normalized.KeyID,
	})
	if err != nil {
		return "", err
	}

	issuedAt := now.UTC()
	claimsJSON, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		Aud string `json:"aud"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{
		Iss: normalized.ServiceAccountID,
		Sub: normalized.ServiceAccountID,
		Aud: uri,
		Iat: issuedAt.Unix(),
		Exp: issuedAt.Add(assertionLifetime).Unix(),
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	sig := ed25519.Sign(priv, []byte(signingInput))

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func exchangeServiceAccount(
	ctx context.Context,
	client *http.Client,
	creds *ServiceAccountCredentials,
	tokenURI string,
) (string, time.Time, error) {
	assertion, err := SignServiceAccountAssertion(creds, tokenURI, time.Now())
	if err != nil {
		return "", time.Time{}, err
	}

	body, err := json.Marshal(struct {
		GrantType string `json:"grant_type"`
		Assertion string `json:"assertion"`
	}{
		GrantType: GrantTypeJWTBearer,
		Assertion: assertion,
	})
	if err != nil {
		return "", time.Time{}, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, bytes.NewReader(body))
	if err != nil {
		return "", time.Time{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	response, err := client.Do(request)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		switch response.StatusCode {
		case http.StatusUnauthorized:
			return "", time.Time{}, ErrServiceAccountRejected
		case http.StatusTooManyRequests:
			return "", time.Time{}, fmt.Errorf("%w (429): rate limit exceeded while exchanging service account token", ErrExchangeFailed)
		default:
			return "", time.Time{}, fmt.Errorf("%w (%d): %s", ErrExchangeFailed, response.StatusCode, strings.TrimSpace(string(raw)))
		}
	}

	var result struct {
		AccessToken string    `json:"access_token"`
		TokenType   string    `json:"token_type"`
		ExpiresIn   int64     `json:"expires_in"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}
	if result.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("%w: empty access_token in response", ErrExchangeFailed)
	}

	expires := result.ExpiresAt
	if expires.IsZero() && result.ExpiresIn > 0 {
		expires = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	}

	return result.AccessToken, expires, nil
}

// parseEd25519PrivateKey accepts PKCS#8 PEM, single-line PEM with literal `\n`
// escapes, Base64-encoded PEM, or Base64-encoded PKCS#8 DER bytes.
func parseEd25519PrivateKey(raw string) (ed25519.PrivateKey, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errors.New("missing private_key")
	}

	// Single-line env vars frequently escape newlines as literal "\n".
	if strings.Contains(trimmed, `\n`) && !strings.Contains(trimmed, "\n") {
		trimmed = strings.ReplaceAll(trimmed, `\r\n`, "\n")
		trimmed = strings.ReplaceAll(trimmed, `\n`, "\n")
	}

	var der []byte
	if block, _ := pem.Decode([]byte(trimmed)); block != nil {
		der = block.Bytes
	} else if decoded, ok := decodeBase64Any(trimmed); ok {
		if block, _ := pem.Decode(decoded); block != nil {
			der = block.Bytes
		} else {
			der = decoded
		}
	} else {
		return nil, "", errors.New("private_key must be PKCS#8 PEM or Base64-encoded PEM/DER")
	}

	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, "", fmt.Errorf("invalid PKCS#8 private_key: %v", err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, "", fmt.Errorf("private_key must be Ed25519, got %T", parsed)
	}

	canonicalDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, "", err
	}
	canonicalPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: canonicalDER,
	}))

	return priv, canonicalPEM, nil
}

func decodeBase64JSON(raw string) ([]byte, bool) {
	decoded, ok := decodeBase64Any(raw)
	if !ok {
		return nil, false
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	return trimmed, true
}

func decodeBase64Any(raw string) ([]byte, bool) {
	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, raw)
	if compact == "" {
		return nil, false
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if out, err := enc.DecodeString(compact); err == nil && len(out) > 0 {
			return out, true
		}
	}
	return nil, false
}

func validateTokenURI(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("invalid token_uri %q", raw)
	}
	return nil
}
