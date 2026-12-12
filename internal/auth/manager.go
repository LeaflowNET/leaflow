package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/LeaflowNET/leaflow/internal/config"
	"github.com/LeaflowNET/leaflow/pkg/spec"
)

// EnvToken carries a scoped token straight from the environment. It bypasses
// storage, renewal and exchange, because CI has no browser and cannot run an
// interactive login.
const EnvToken = "LEAFLOW_TOKEN"

// accountService is the face that mints scoped tokens.
const accountService = "account"

var (
	ErrNeedProject = errors.New("no project selected")

	// ErrAccountTokenInCI is separate because retrying cannot help: the value in
	// LEAFLOW_TOKEN is a scoped token and the operation needs an account one.
	ErrAccountTokenInCI = errors.New(
		"this command needs an access token (register, list projects, exchange), which " +
			EnvToken + " cannot provide; run leaflow login")

	ErrNotAMember = errors.New("cannot obtain a token for that project; you may not be a member")

	ErrExchangeFailed = errors.New("scoped token exchange failed")

	// ErrLoginAborted means the caller gave up on the browser flow, not that
	// anything failed.
	ErrLoginAborted = errors.New("browser sign-in abandoned")

	ErrExchangeUnknown = errors.New(
		"the bundled contract does not declare " + ExchangeOperation + ", so a scoped token cannot be obtained")

	ErrTokenRejected = errors.New("the realm rejected that refresh token; it may be expired, revoked, or from another realm")

	// ErrCannotRetry says a refused token is not one this manager can replace,
	// so the transport reports the refusal rather than trying again.
	ErrCannotRetry = errors.New("this credential cannot be renewed automatically")
)

// Manager is the single entry point for "give me a usable token". Commands ask
// for one and get renewal, exchange, or a clear "log in" without each having to
// remember to check.
type Manager struct {
	ctx             *config.Context
	contextName     string
	projectOverride string
	store           *Store
	client          *http.Client

	// exchange is where the account face mints scoped tokens: both the path and
	// the address come from the contract rather than being hardcoded. The path
	// has moved once already, and a stale constant fails as "you may not be a
	// member", which sends people to look at permissions instead of at this line.
	exchangePath string
	exchangeBase string

	saExchangePath string
	saExchangeBase string

	envMu        sync.Mutex
	envSAToken   string
	envSAExpires time.Time
	envSAProject string

	discovered *endpoints
}

// ExchangeOperation is the contract's id for minting a scoped token.
const ExchangeOperation = "create-scoped-token"

// UseExchange tells the manager where the exchange lives. The CLI wires this
// from the loaded contract at startup.
func (m *Manager) UseExchange(base, path string) {
	m.exchangeBase = base
	m.exchangePath = path
}

// UseServiceAccountExchange tells the manager where the RFC 7523 service
// account token endpoint lives when credentials omit token_uri.
func (m *Manager) UseServiceAccountExchange(base, path string) {
	m.saExchangeBase = base
	m.saExchangePath = path
}

func NewManager(cfg *config.Config, client *http.Client) (*Manager, error) {
	name := cfg.CurrentName()

	mode, err := ParseStorageMode(cfg.CredentialStore)
	if err != nil {
		return nil, err
	}

	store, err := NewStore(name, mode)
	if err != nil {
		return nil, err
	}

	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
		}
	}

	return &Manager{
		ctx:             cfg.Context(),
		contextName:     name,
		projectOverride: cfg.ProjectOverride,
		store:           store,
		client:          client,
	}, nil
}

func (m *Manager) Token(ctx context.Context, kind spec.Credential) (string, error) {
	if token := os.Getenv(EnvToken); token != "" {
		if kind == spec.AccountToken {
			return "", ErrAccountTokenInCI
		}

		return token, nil
	}

	if sa, _, err := LoadServiceAccountFromEnv(); err != nil {
		return "", err
	} else if sa != nil {
		if kind == spec.AccountToken {
			return "", ErrAccountTokenWithServiceAccount
		}

		return m.envServiceAccountToken(ctx, sa)
	}

	if kind == spec.AccountToken {
		return m.accountToken(ctx)
	}

	return m.fetchAccessToken(ctx)
}

func (m *Manager) accountToken(ctx context.Context) (string, error) {
	creds, err := m.store.Load()
	if err != nil {
		return "", err
	}

	if creds.ServiceAccount != nil {
		return "", ErrAccountTokenWithServiceAccount
	}

	if isUsable(creds.AccountToken, creds.AccountExpires) {
		return creds.AccountToken, nil
	}

	if creds.RefreshToken == "" {
		return "", ErrNoCredentials
	}

	// Renew under a lock. On a realm with refresh token rotation the token is
	// single use, so two terminals (or one `xargs -P`) renewing at once kill the
	// session: the loser gets invalid_grant and both ends up logged out. That
	// looks exactly like being kicked out server-side and is miserable to trace.
	unlock := m.lock(ctx)
	defer unlock()

	// Re-read: whoever held the lock may have renewed already.
	creds, err = m.store.Load()
	if err != nil {
		return "", err
	}

	if isUsable(creds.AccountToken, creds.AccountExpires) {
		return creds.AccountToken, nil
	}

	ep, err := m.discoverEndpoints(ctx)
	if err != nil {
		return "", err
	}

	result, err := renew(ctx, m.client, ep, m.ctx.ClientID, creds.RefreshToken)
	if err != nil {
		return "", err
	}

	creds.AccountToken = result.AccessToken
	creds.AccountExpires = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)

	if result.RefreshToken != "" {
		creds.RefreshToken = result.RefreshToken
	}

	if err := m.store.Save(creds); err != nil {
		return "", err
	}

	return creds.AccountToken, nil
}

func (m *Manager) fetchAccessToken(ctx context.Context) (string, error) {
	creds, err := m.store.Load()
	if err != nil {
		return "", err
	}

	if creds.ServiceAccount != nil {
		return m.storedServiceAccountToken(ctx, creds)
	}

	if m.ctx.Project == "" {
		return "", ErrNeedProject
	}

	// The project has to match. A cached token from the previous project would
	// not fail — it would succeed against the wrong project.
	if creds.ProjectID == m.ctx.Project && isUsable(creds.AccessToken, creds.AccessTokenExpires) {
		return creds.AccessToken, nil
	}

	account, err := m.accountToken(ctx)
	if err != nil {
		return "", err
	}

	token, expires, err := m.exchange(ctx, account, m.ctx.Project)
	if err != nil {
		return "", err
	}

	creds.AccessToken = token
	creds.AccessTokenExpires = expires
	creds.ProjectID = m.ctx.Project

	if err := m.store.Save(creds); err != nil {
		return "", err
	}

	return token, nil
}

func (m *Manager) resolveServiceAccountTokenURI(sa *ServiceAccountCredentials) (string, error) {
	if override := strings.TrimSpace(os.Getenv(EnvTokenURI)); override != "" {
		if err := validateTokenURI(override); err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrInvalidServiceAccountCredentials, EnvTokenURI, err)
		}
		return override, nil
	}
	if sa != nil && strings.TrimSpace(sa.TokenURI) != "" {
		return strings.TrimSpace(sa.TokenURI), nil
	}
	if m.saExchangePath != "" {
		base, err := m.ctx.ServiceURL(accountService, m.saExchangeBase)
		if err == nil && base != "" {
			return strings.TrimRight(base, "/") + m.saExchangePath, nil
		}
	}
	return DefaultServiceAccountTokenURI, nil
}

func (m *Manager) checkServiceAccountProject(saProject string) error {
	if m.projectOverride == "" || saProject == "" {
		return nil
	}
	if m.projectOverride != saProject {
		return fmt.Errorf("%w: --project %s, service account belongs to %s", ErrServiceAccountProjectMismatch, m.projectOverride, saProject)
	}
	return nil
}

func (m *Manager) envServiceAccountToken(ctx context.Context, sa *ServiceAccountCredentials) (string, error) {
	if err := m.checkServiceAccountProject(sa.ProjectID); err != nil {
		return "", err
	}

	m.envMu.Lock()
	defer m.envMu.Unlock()

	if isUsable(m.envSAToken, m.envSAExpires) {
		if err := m.checkServiceAccountProject(m.envSAProject); err != nil {
			return "", err
		}
		return m.envSAToken, nil
	}

	tokenURI, err := m.resolveServiceAccountTokenURI(sa)
	if err != nil {
		return "", err
	}

	token, expires, err := exchangeServiceAccount(ctx, m.client, sa, tokenURI)
	if err != nil {
		return "", err
	}

	projectID := sa.ProjectID
	if projectID == "" {
		projectID = readProjectID(token)
	}
	if err := m.checkServiceAccountProject(projectID); err != nil {
		return "", err
	}

	m.envSAToken = token
	m.envSAExpires = expires
	m.envSAProject = projectID

	return token, nil
}

func (m *Manager) storedServiceAccountToken(ctx context.Context, creds *Credentials) (string, error) {
	sa := creds.ServiceAccount
	projectID := sa.ProjectID
	if projectID == "" {
		projectID = creds.ProjectID
	}
	if err := m.checkServiceAccountProject(projectID); err != nil {
		return "", err
	}

	if isUsable(creds.AccessToken, creds.AccessTokenExpires) {
		return creds.AccessToken, nil
	}

	unlock := m.lock(ctx)
	defer unlock()

	creds, err := m.store.Load()
	if err != nil {
		return "", err
	}
	if creds.ServiceAccount == nil {
		return "", ErrNoCredentials
	}
	if isUsable(creds.AccessToken, creds.AccessTokenExpires) {
		return creds.AccessToken, nil
	}

	tokenURI, err := m.resolveServiceAccountTokenURI(creds.ServiceAccount)
	if err != nil {
		return "", err
	}

	token, expires, err := exchangeServiceAccount(ctx, m.client, creds.ServiceAccount, tokenURI)
	if err != nil {
		return "", err
	}

	resolvedProject := creds.ServiceAccount.ProjectID
	if resolvedProject == "" {
		resolvedProject = readProjectID(token)
	}
	if err := m.checkServiceAccountProject(resolvedProject); err != nil {
		return "", err
	}

	creds.AccessToken = token
	creds.AccessTokenExpires = expires
	if resolvedProject != "" {
		creds.ProjectID = resolvedProject
		if creds.ServiceAccount.ProjectID == "" {
			creds.ServiceAccount.ProjectID = resolvedProject
		}
	}

	if err := m.store.Save(creds); err != nil {
		return "", err
	}

	return token, nil
}

// LoginWithServiceAccount validates and exchanges a service account credential
// immediately, then persists it in the active context's credential store.
func (m *Manager) LoginWithServiceAccount(ctx context.Context, sa *ServiceAccountCredentials) (*Credentials, error) {
	normalized, err := NormalizeServiceAccountCredentials(sa)
	if err != nil {
		return nil, err
	}

	tokenURI, err := m.resolveServiceAccountTokenURI(normalized)
	if err != nil {
		return nil, err
	}
	if normalized.TokenURI == "" {
		normalized.TokenURI = tokenURI
	}

	token, expires, err := exchangeServiceAccount(ctx, m.client, normalized, tokenURI)
	if err != nil {
		return nil, err
	}

	projectID := normalized.ProjectID
	if projectID == "" {
		projectID = readProjectID(token)
		normalized.ProjectID = projectID
	}

	creds := &Credentials{
		Account:            normalized.displayName(),
		AccessToken:        token,
		AccessTokenExpires: expires,
		ProjectID:          projectID,
		ServiceAccount:     normalized,
	}

	if err := m.store.Save(creds); err != nil {
		return nil, err
	}

	return creds, nil
}

// exchange trades an access token for a scoped token. IAM has no renewal
// endpoint for scoped tokens; asking for another one is the renewal.
func (m *Manager) exchange(ctx context.Context, accountToken, projectID string) (string, time.Time, error) {
	path := m.exchangePath
	if path == "" {
		return "", time.Time{}, ErrExchangeUnknown
	}

	path = strings.ReplaceAll(path, "{projectId}", url.PathEscape(projectID))

	base, err := m.ctx.ServiceURL(accountService, m.exchangeBase)
	if err != nil {
		return "", time.Time{}, err
	}

	target := base + path

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return "", time.Time{}, err
	}

	request.Header.Set("Authorization", "Bearer "+accountToken)
	request.Header.Set("Accept", "application/json")

	response, err := m.client.Do(request)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))

		switch response.StatusCode {
		case http.StatusForbidden, http.StatusNotFound:
			return "", time.Time{}, fmt.Errorf("%w: %s", ErrNotAMember, projectID)
		case http.StatusUnauthorized:
			return "", time.Time{}, ErrNoCredentials
		default:
			return "", time.Time{}, fmt.Errorf("%w (%d): %s", ErrExchangeFailed, response.StatusCode, body)
		}
	}

	var result struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
		ExpiresIn int64     `json:"expires_in"`
	}

	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %v", ErrExchangeFailed, err)
	}

	expires := result.ExpiresAt
	if expires.IsZero() && result.ExpiresIn > 0 {
		expires = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	}

	return result.Token, expires, nil
}

// loginScope is what the CLI asks for.
//
// `iam` carries the audience mapper that makes IAM accept the resulting account
// token. Without it login succeeds and every IAM call then fails with a 401
// that looks like a session problem.
//
// `offline_access` is what makes signing in last. A normal refresh token is
// bound to the SSO session, and on this realm that session is capped at ten
// hours of absolute lifespan — so a CLI would demand a fresh browser login
// twice a day no matter how actively it was used. An offline token has no such
// cap and only lapses after thirty days of not being used at all.
//
// The cost is that it is a long-lived credential sitting on disk, which is
// exactly why it belongs in the system keychain and why `leaflow logout`
// revokes it rather than only forgetting it.
const loginScope = "openid profile email iam offline_access"

// Login signs in through the browser using authorization code with PKCE.
//
// A public client has no secret to prove it is itself, so PKCE supplies one per
// attempt: the verifier stays in this process and only its SHA-256 hash is sent
// with the request, which makes an intercepted code unusable. The realm
// requires S256 for this client, so a downgrade to `plain` is refused.
//
// The redirect is a loopback listener on a port the OS picks, per RFC 8252.
// abort, when closed, gives up on the browser flow and returns
// ErrLoginAborted. The caller offers it when a keypress should switch to the
// device flow instead.
func (m *Manager) Login(ctx context.Context, notify func(target string), abort <-chan struct{}) (*Credentials, error) {
	ep, err := m.discoverEndpoints(ctx)
	if err != nil {
		return nil, err
	}

	proof, err := newPKCE()
	if err != nil {
		return nil, err
	}

	loopback, err := listenLoopback()
	if err != nil {
		return nil, err
	}

	redirectURI := loopback.redirectURI()

	target, err := authorizeURL(ep, m.ctx.ClientID, redirectURI, loginScope, proof)
	if err != nil {
		return nil, err
	}

	server := loopback.serve(proof.state)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_ = server.Shutdown(shutdown)
	}()

	// The caller decides whether to open a browser: --no-browser is a command
	// line concern, and this package should not have to know about it.
	if notify != nil {
		notify(target)
	}

	var result callbackResult

	select {
	case result = <-loopback.results:
	case <-abort:
		return nil, ErrLoginAborted
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Minute):
		return nil, ErrLoginTimeout
	}

	if result.err != nil {
		return nil, result.err
	}

	tokens, err := redeem(ctx, m.client, ep, m.ctx.ClientID, result.code, redirectURI, proof.verifier)
	if err != nil {
		return nil, err
	}

	return m.persist(tokens)
}

// LoginWithDeviceCode signs in without a browser on this machine.
//
// Needed wherever a loopback redirect cannot arrive: over ssh, inside a
// container, on a headless host. The two halves of the flow may happen on
// different machines, which is the whole point of RFC 8628.
//
// PKCE applies here too. It is not part of RFC 8628, but Keycloak implements
// the extension and this client requires it, so the verifier is carried through
// to redemption exactly as in the browser flow.
func (m *Manager) LoginWithDeviceCode(ctx context.Context) (*DeviceCode, func() (*Credentials, error), error) {
	ep, err := m.discoverEndpoints(ctx)
	if err != nil {
		return nil, nil, err
	}

	if ep.Device == "" {
		return nil, nil, ErrNoDeviceFlow
	}

	proof, err := newPKCE()
	if err != nil {
		return nil, nil, err
	}

	code, err := startDevice(ctx, m.client, ep, m.ctx.ClientID, loginScope, proof)
	if err != nil {
		return nil, nil, err
	}

	wait := func() (*Credentials, error) {
		tokens, err := pollDevice(ctx, m.client, ep, m.ctx.ClientID, code, proof)
		if err != nil {
			return nil, err
		}

		return m.persist(tokens)
	}

	return code, wait, nil
}

// LoginWithRefreshToken signs in from a refresh token read elsewhere, for CI.
//
// It redeems the token immediately rather than storing it as given: that proves
// it is valid and belongs to this realm, so a bad value fails at login instead
// of at the first real command, where it would look like an outage.
//
// A refresh token is what CI wants because it is the only credential this CLI
// can renew on its own. A scoped token expires in minutes, which is what
// LEAFLOW_TOKEN is for.
func (m *Manager) LoginWithRefreshToken(ctx context.Context, refreshToken string) (*Credentials, error) {
	ep, err := m.discoverEndpoints(ctx)
	if err != nil {
		return nil, err
	}

	tokens, err := renew(ctx, m.client, ep, m.ctx.ClientID, strings.TrimSpace(refreshToken))
	if err != nil {
		if errors.Is(err, ErrNoCredentials) {
			return nil, ErrTokenRejected
		}

		return nil, err
	}

	if tokens.RefreshToken == "" {
		tokens.RefreshToken = strings.TrimSpace(refreshToken)
	}

	return m.persist(tokens)
}

func (m *Manager) persist(tokens *tokenResponse) (*Credentials, error) {
	creds := &Credentials{
		AccountToken:   tokens.AccessToken,
		AccountExpires: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
		RefreshToken:   tokens.RefreshToken,
		Account:        readSubject(tokens.AccessToken),
		Offline:        isOfflineToken(tokens.RefreshToken),
	}

	if err := m.store.Save(creds); err != nil {
		return nil, err
	}

	return creds, nil
}

func (m *Manager) Logout(ctx context.Context) error {
	creds, err := m.store.Load()
	if err == nil && creds.RefreshToken != "" {
		if ep, derr := m.discoverEndpoints(ctx); derr == nil {
			revoke(ctx, m.client, ep, m.ctx.ClientID, creds.RefreshToken)
		}
	}

	return m.store.Clear()
}

type Status struct {
	LoggedIn           bool
	AuthType           string
	Account            string
	ServiceAccountID   string
	KeyID              string
	AccountExpires     time.Time
	Project            string
	AccessTokenExpires time.Time
	FromEnv            bool
	EnvSource          string
	Storage            string

	// Offline reports whether the stored credential outlives the SSO session.
	// Worth surfacing: it is the difference between signing in twice a day and
	// signing in once a month.
	Offline bool
}

// Status reads state without renewing or exchanging: a command for inspecting
// state should not change it.
func (m *Manager) Status() (*Status, error) {
	if token := os.Getenv(EnvToken); token != "" {
		project := m.ctx.Project
		if project == "" {
			project = readProjectID(token)
		}
		return &Status{
			LoggedIn:  true,
			AuthType:  "token",
			FromEnv:   true,
			EnvSource: EnvToken,
			Project:   project,
		}, nil
	}

	if sa, source, err := LoadServiceAccountFromEnv(); err != nil {
		return nil, err
	} else if sa != nil {
		return &Status{
			LoggedIn:         true,
			AuthType:         "service_account",
			Account:          sa.displayName(),
			ServiceAccountID: sa.ServiceAccountID,
			KeyID:            sa.KeyID,
			Project:          sa.ProjectID,
			FromEnv:          true,
			EnvSource:        source,
		}, nil
	}

	creds, err := m.store.Load()
	if err != nil {
		if errors.Is(err, ErrNoCredentials) {
			return &Status{}, nil
		}

		return nil, err
	}

	if creds.ServiceAccount != nil {
		project := creds.ProjectID
		if project == "" {
			project = creds.ServiceAccount.ProjectID
		}
		return &Status{
			LoggedIn:           true,
			AuthType:           "service_account",
			Account:            creds.Account,
			ServiceAccountID:   creds.ServiceAccount.ServiceAccountID,
			KeyID:              creds.ServiceAccount.KeyID,
			Project:            project,
			AccessTokenExpires: creds.AccessTokenExpires,
			Storage:            m.store.Describe(),
		}, nil
	}

	return &Status{
		LoggedIn:           creds.RefreshToken != "" || creds.AccountToken != "",
		AuthType:           "user",
		Account:            creds.Account,
		AccountExpires:     creds.AccountExpires,
		Project:            creds.ProjectID,
		AccessTokenExpires: creds.AccessTokenExpires,
		Storage:            m.store.Describe(),
		Offline:            creds.Offline || isOfflineToken(creds.RefreshToken),
	}, nil
}

// InvalidateProject drops the cached scoped token. Switching projects without
// it means the next command runs against the previous project and succeeds.
// Invalidate satisfies the transport's Credentials interface.
//
// Only the scoped token is ever dropped. An access token comes from the realm
// and a refused one means the sign-in itself has to happen again, which no
// retry can do; throwing it away would only turn "log in again" into "log in
// again, and you are also logged out now".
func (m *Manager) Invalidate(kind spec.Credential) error {
	if kind == spec.AccountToken {
		return ErrCannotRetry
	}

	m.envMu.Lock()
	hasEnvToken := m.envSAToken != ""
	m.envSAToken = ""
	m.envSAExpires = time.Time{}
	m.envSAProject = ""
	m.envMu.Unlock()

	if hasEnvToken {
		return nil
	}

	return m.InvalidateProject()
}

func (m *Manager) InvalidateProject() error {
	creds, err := m.store.Load()
	if err != nil {
		if errors.Is(err, ErrNoCredentials) {
			return nil
		}

		return err
	}

	creds.AccessToken = ""
	creds.ProjectID = ""
	creds.AccessTokenExpires = time.Time{}

	return m.store.Save(creds)
}

func (m *Manager) discoverEndpoints(ctx context.Context) (*endpoints, error) {
	if m.discovered != nil {
		return m.discovered, nil
	}

	found, err := discover(ctx, m.client, m.ctx.Issuer)
	if err != nil {
		return nil, err
	}

	m.discovered = found

	return found, nil
}

// lock guards renewal across processes. Failing to acquire it costs at most one
// redundant renewal, whereas blocking forever costs everything.
func (m *Manager) lock(ctx context.Context) func() {
	dir, err := config.Dir()
	if err != nil {
		return func() {}
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return func() {}
	}

	lock := flock.New(dir + "/renew." + m.contextName + ".lock")

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if ok, err := lock.TryLockContext(waitCtx, 100*time.Millisecond); err != nil || !ok {
		return func() {}
	}

	return func() {
		_ = lock.Unlock()
	}
}
