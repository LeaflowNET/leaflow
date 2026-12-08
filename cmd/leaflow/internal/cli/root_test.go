package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LeaflowNET/leaflow/pkg/naming"
	"github.com/LeaflowNET/leaflow/pkg/spec"

	"github.com/LeaflowNET/leaflow/internal/auth"
	"github.com/LeaflowNET/leaflow/internal/config"
)

func TestProjectSelectionPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, environment, flag, context, want string
	}{
		{name: "file", want: "p-file"},
		{name: "environment beats file", environment: "p-A", want: "p-A"},
		{name: "flag beats file", flag: "p-B", want: "p-B"},
		{name: "flag beats environment", environment: "p-A", flag: "p-B", want: "p-B"},
		{name: "flag with context", environment: "p-A", flag: "p-B", context: "other", want: "p-B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
			for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN"} {
				t.Setenv(name, "")
			}
			t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")
			t.Setenv("LEAFLOW_PROJECT", tc.environment)
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			cfg.EditContext("").Project = "p-file"
			cfg.EditContext("other").Project = "p-other"
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}

			args := []string{"project", "current", "-o", "json"}
			if tc.flag != "" {
				args = append(args, "--project", tc.flag)
			}
			if tc.context != "" {
				args = append(args, "--context", tc.context)
			}
			var out, stderr bytes.Buffer
			app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
			if code := app.Run(args); code != ExitOK {
				t.Fatalf("code=%d stderr=%s", code, stderr.String())
			}
			var result struct{ Project, Context string }
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Project != tc.want {
				t.Errorf("project=%q, want %q", result.Project, tc.want)
			}
			wantContext := config.DefaultContextName
			if tc.context != "" {
				wantContext = tc.context
			}
			if result.Context != wantContext {
				t.Errorf("context=%q, want %q", result.Context, wantContext)
			}
			if got := os.Getenv("LEAFLOW_PROJECT"); got != tc.environment {
				t.Errorf("environment changed to %q", got)
			}
		})
	}
}

func TestProjectFlagUsesMatchingCredentials(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")
	t.Setenv("LEAFLOW_PROJECT", "p-A")

	specs, err := spec.Load()
	if err != nil {
		t.Fatal(err)
	}
	account, ok := specs.Service("account")
	if !ok {
		t.Fatal("missing account service")
	}
	exchange, ok := account.Operation(auth.ExchangeOperation)
	if !ok {
		t.Fatal("missing token exchange operation")
	}
	exchangePath := strings.ReplaceAll(exchange.Path, "{projectId}", "p-B")
	var exchanges, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case exchangePath:
			exchanges.Add(1)
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer account-token" {
				t.Errorf("unexpected exchange request: %s %s", r.Method, r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"token":"token-B","expires_in":3600}`))
		case "/api/v1/enablement":
			requests.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer token-B" {
				t.Errorf("authorization=%q, want project B token", got)
			}
			_, _ = w.Write([]byte(`{"status":"active"}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Project = "p-file"
	cfg.EditContext("").Endpoints = map[string]string{"account": server.URL, "canopy": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{
		AccountToken: "account-token",
		AccessToken:  "token-A",
		ProjectID:    "p-A",
	}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
	for range 2 {
		if code := app.Run([]string{"--project", "p-B", "canopy", "get-enablement", "-o", "json"}); code != ExitOK {
			t.Fatalf("code=%d stderr=%s", code, stderr.String())
		}
	}
	if got := exchanges.Load(); got != 1 {
		t.Errorf("exchanges=%d, want 1 followed by reuse of project B's cached token", got)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests=%d, want 2", got)
	}
	creds, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if creds.ProjectID != "p-B" || creds.AccessToken != "token-B" {
		t.Errorf("cached credentials do not belong to project B")
	}
}

func TestAnonymousCommandsWithoutLoginOrProject(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT", "LEAFLOW_CONTEXT"} {
		t.Setenv(name, "")
	}
	specs, err := spec.Load()
	if err != nil {
		t.Fatal(err)
	}
	operations := map[spec.Credential]*spec.Operation{}
	for _, service := range specs.Services() {
		for _, op := range service.Operations() {
			if op.Method != http.MethodGet || len(op.Inputs().Path) > 0 || op.RequiresBody() {
				continue
			}
			required := false
			for _, parameter := range op.Inputs().Query {
				required = required || parameter.Required
			}
			if !required && operations[op.Credential] == nil {
				operations[op.Credential] = op
			}
		}
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("public command sent authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.CredentialStore = "file"
	cfg.EditContext("").Endpoints = map[string]string{}
	for _, op := range operations {
		cfg.EditContext("").Endpoints[op.Service] = server.URL
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	for _, credential := range []spec.Credential{spec.NoCredential, spec.AccountToken, spec.AccessToken} {
		op := operations[credential]
		if op == nil {
			t.Fatalf("no argument-free GET available for %s credential", credential)
		}
		command := append(strings.Split(op.Service, "/"), naming.Kebab(op.ID), "-o", "json")
		var out, stderr bytes.Buffer
		app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
		code := app.Run(command)
		if credential == spec.NoCredential {
			if code != ExitOK || !strings.Contains(out.String(), `"items"`) {
				t.Fatalf("%v: code=%d output=%s stderr=%s", command, code, out.String(), stderr.String())
			}
		} else if code != ExitAuth {
			t.Fatalf("%v: code=%d stderr=%s", command, code, stderr.String())
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests=%d, want only the public call", got)
	}
}

func TestDynamicCommandPrintsCheckoutNoticeToStderr(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_TOKEN", "scoped-token")
	t.Setenv("LEAFLOW_CONSOLE_URL", "https://console.leaflow.test")

	const (
		purchaseID = "11111111-1111-4111-8111-111111111111"
		sessionID  = "22222222-2222-4222-8222-222222222222"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/purchases/" + purchaseID:
			_, _ = w.Write([]byte(`{
				"id": "` + purchaseID + `",
				"state": "checkout_open",
				"checkout_session_id": "` + sessionID + `",
				"delivered": false,
				"billing_settled": false
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"swas": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
	if code := app.Run([]string{"swas", "get-purchase", purchaseID, "-o", "json"}); code != ExitOK {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}

	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\n%s", err, out.String())
	}
	if _, leaked := decoded["checkout_url"]; leaked {
		t.Fatalf("stdout JSON should keep raw contract payload without injected checkout_url: %s", out.String())
	}

	wantURL := "https://console.leaflow.test/checkout?session=" + sessionID
	if !strings.Contains(stderr.String(), wantURL) {
		t.Fatalf("stderr missing checkout notice %q:\n%s", wantURL, stderr.String())
	}
}

func TestConflictPendingPurchaseIncludesCheckoutHint(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_TOKEN", "scoped-token")
	t.Setenv("LEAFLOW_CONSOLE_URL", "https://console.leaflow.test")

	const (
		instanceID = "ins_01h2xcejqtf2nbrexx3vqjhp41"
		sessionID  = "22222222-2222-4222-8222-222222222222"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{
			"code": "COMPUTE_PURCHASE_PENDING",
			"message": "purchase still awaits checkout",
			"meta": {"checkout_session_id": "` + sessionID + `"}
		}`))
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"compute": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
	if code := app.Run([]string{"compute", "delete-instance", instanceID, "-o", "json"}); code != ExitAPI {
		t.Fatalf("code=%d want=%d stderr=%s", code, ExitAPI, stderr.String())
	}

	wantURL := "https://console.leaflow.test/checkout?session=" + sessionID
	if !strings.Contains(stderr.String(), wantURL) {
		t.Fatalf("error hint missing checkout url %q:\n%s", wantURL, stderr.String())
	}
}

func TestCheckoutCommandBuildsURLAndWaitsForPayment(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")
	t.Setenv("LEAFLOW_CONSOLE_URL", "https://console.leaflow.test")

	const (
		sessionID = "22222222-2222-4222-8222-222222222222"
		orderID   = "33333333-3333-4333-8333-333333333333"
		invoiceID = "44444444-4444-4444-8444-444444444444"
	)

	// Without --wait, no credentials are required.
	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
	if code := app.Run([]string{"checkout", sessionID, "--promotion", "WELCOME", "--no-browser", "-o", "json"}); code != ExitOK {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}

	var immediate struct {
		CheckoutURL       string `json:"checkout_url"`
		CheckoutSessionID string `json:"checkout_session_id"`
	}
	if err := json.Unmarshal(out.Bytes(), &immediate); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	wantURL := "https://console.leaflow.test/checkout?promotion=WELCOME&session=" + sessionID
	if immediate.CheckoutURL != wantURL || immediate.CheckoutSessionID != sessionID {
		t.Fatalf("unexpected immediate output: %+v", immediate)
	}

	// Invalid usage returns ExitUsage.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout"}); code != ExitUsage {
		t.Fatalf("missing target code=%d, want %d", code, ExitUsage)
	}
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--order", orderID}); code != ExitUsage {
		t.Fatalf("conflicting target code=%d, want %d", code, ExitUsage)
	}

	// With --wait, poll session (open -> complete) and then order (invoice open -> paid).
	var sessionPolls, orderPolls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer account-token" {
			t.Errorf("unexpected authorization: %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/api/v1/checkout-sessions/" + sessionID:
			if sessionPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"open","order_id":null,"subscriptions":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"complete","order_id":"` + orderID + `","subscriptions":[]}`))
		case "/api/v1/orders/" + orderID:
			if orderPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"open"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"paid"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"billing": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{AccountToken: "account-token"}); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--wait", "--interval", "10ms", "--no-browser", "-o", "json"}); code != ExitOK {
		t.Fatalf("wait code=%d stderr=%s", code, stderr.String())
	}

	var waited map[string]any
	if err := json.Unmarshal(out.Bytes(), &waited); err != nil {
		t.Fatalf("invalid wait json: %v\n%s", err, out.String())
	}
	if waited["order_id"] != orderID || waited["invoice_status"] != "paid" {
		t.Fatalf("unexpected wait result: %#v", waited)
	}
	if sessionPolls.Load() < 2 || orderPolls.Load() < 2 {
		t.Fatalf("expected polling across open->complete->paid, got sessionPolls=%d orderPolls=%d", sessionPolls.Load(), orderPolls.Load())
	}
}

func TestCheckoutWaitFailsOnExpiredSession(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")

	const sessionID = "22222222-2222-4222-8222-222222222222"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"expired","order_id":null,"subscriptions":[]}`))
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"billing": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{AccountToken: "account-token"}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}
	if code := app.Run([]string{"checkout", sessionID, "--wait", "--interval", "10ms", "--no-browser"}); code == ExitOK {
		t.Fatalf("expected non-zero exit for expired session, got ok; out=%s", out.String())
	}
	if !strings.Contains(stderr.String(), "expired") {
		t.Fatalf("expected expired message on stderr, got: %s", stderr.String())
	}
}

func TestCheckoutPayHeadless(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")

	const (
		sessionID = "22222222-2222-4222-8222-222222222222"
		orderID   = "33333333-3333-4333-8333-333333333333"
		invoiceID = "44444444-4444-4444-8444-444444444444"
	)

	var updatedBody, confirmedBody map[string]any
	var expiredCalled, failConfirm bool
	total := "12.5000000000"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID:
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"open","revision":1,"total":"` + total + `","currency":"USD","order_id":null,"subscriptions":[]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID:
			_ = json.NewDecoder(r.Body).Decode(&updatedBody)
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"open","revision":2,"total":"10.0000000000","currency":"USD","order_id":null,"subscriptions":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID+":confirm":
			_ = json.NewDecoder(r.Body).Decode(&confirmedBody)
			if failConfirm {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":{"code":422,"status":"FAILED_PRECONDITION","reason":"BILLING_INSUFFICIENT_FUNDS","message":"insufficient funds"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"checkout_session":{"id":"` + sessionID + `","status":"complete","order_id":"` + orderID + `"},"order":{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"paid"}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID+":expire":
			expiredCalled = true
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"expired","order_id":null,"subscriptions":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"billing": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{AccountToken: "account-token"}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}

	// Non-zero total without --yes refuses before calling confirm.
	if code := app.Run([]string{"checkout", sessionID, "--pay"}); code == ExitOK {
		t.Fatalf("expected non-zero exit without --yes; out=%s", out.String())
	}
	if confirmedBody != nil {
		t.Fatalf("confirm should not have been called without --yes")
	}

	// Exceeding --max-amount refuses before calling confirm.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--max-amount", "5", "--yes"}); code == ExitOK {
		t.Fatalf("expected non-zero exit when exceeding max-amount; out=%s", out.String())
	}

	// Update promotion + auto-renew then confirm atomically with payment_behavior=error_if_incomplete.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--promotion", "SAVE20", "--auto-renew=true", "--max-amount", "15", "--yes", "-o", "json"}); code != ExitOK {
		t.Fatalf("pay code=%d stderr=%s", code, stderr.String())
	}
	if updatedBody["promotion_code"] != "SAVE20" || updatedBody["auto_renew"] != true {
		t.Fatalf("unexpected update body: %#v", updatedBody)
	}
	if confirmedBody["expected_amount"] != "10.0000000000" || confirmedBody["payment_behavior"] != "error_if_incomplete" || confirmedBody["expected_revision"] != float64(2) {
		t.Fatalf("unexpected confirm body: %#v", confirmedBody)
	}
	var paid map[string]any
	if err := json.Unmarshal(out.Bytes(), &paid); err != nil {
		t.Fatalf("invalid pay json: %v\n%s", err, out.String())
	}
	if paid["paid"] != true || paid["order_id"] != orderID || paid["invoice_status"] != "paid" {
		t.Fatalf("unexpected pay output: %#v", paid)
	}

	// Zero-total succeeds without --yes.
	total = "0.0000000000"
	confirmedBody = nil
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "-o", "json"}); code != ExitOK {
		t.Fatalf("zero-total pay code=%d stderr=%s", code, stderr.String())
	}

	// --expire-on-failure expires the open session on definitive 422 insufficient funds (ExitAPI, not ExitValidation).
	total = "12.5000000000"
	failConfirm = true
	expiredCalled = false
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--yes", "--expire-on-failure"}); code != ExitAPI {
		t.Fatalf("expected ExitAPI (7) on 422 insufficient funds, got %d stderr=%s", code, stderr.String())
	}
	if !expiredCalled {
		t.Fatalf("expected expire-checkout-session to be called on --expire-on-failure")
	}

	// Flag mutual-exclusion & strict decimal validation return ExitUsage.
	for _, badArgs := range [][]string{
		{"checkout", "--order", orderID, "--pay", "--yes"},
		{"checkout", sessionID, "--pay", "--wait", "--yes"},
		{"checkout", sessionID, "--max-amount", "10", "--yes"},
		{"checkout", sessionID, "--pay", "--max-amount", "0x10", "--yes"},
		{"checkout", sessionID, "--pay", "--max-amount", "1p100000", "--yes"},
		{"checkout", sessionID, "--pay", "--max-amount", "-0", "--yes"},
		{"checkout", sessionID, "--pay", "--expected-amount", "20", "--max-amount", "10", "--yes"},
	} {
		out.Reset()
		stderr.Reset()
		if code := app.Run(badArgs); code != ExitUsage {
			t.Fatalf("args %v: got exit %d, want ExitUsage (%d); stderr=%s", badArgs, code, ExitUsage, stderr.String())
		}
	}
}

func TestCheckoutPayVerifiesCompletedSessionInvoiceAndAmbiguousExpireSafety(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")
	t.Setenv("LEAFLOW_CONSOLE_URL", "https://console.leaflow.test")

	const (
		sessionID = "22222222-2222-4222-8222-222222222222"
		orderID   = "33333333-3333-4333-8333-333333333333"
		invoiceID = "44444444-4444-4444-8444-444444444444"
	)

	sessionStatus := "complete"
	invoiceStatus := "open"
	confirm503 := false
	expiredCalled := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID:
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"` + sessionStatus + `","revision":2,"total":"10.00","currency":"USD","order_id":"` + orderID + `","subscriptions":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orders/"+orderID:
			_, _ = w.Write([]byte(`{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"` + invoiceStatus + `","total":"10.00","currency":"USD"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID+":confirm":
			if confirm503 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"temporary unavailable"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"checkout_session":{"id":"` + sessionID + `","status":"complete","order_id":"` + orderID + `"},"order":{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"paid"}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID+":expire":
			expiredCalled = true
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"expired","order_id":null,"subscriptions":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"billing": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{AccountToken: "account-token"}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}

	// Completed session with UNPAID invoice must fail and include ?order= checkout hint.
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--yes", "-o", "json"}); code == ExitOK {
		t.Fatalf("expected failure when completed session invoice is still open; out=%s", out.String())
	}
	var errPayload struct {
		Error Failure `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &errPayload); err != nil {
		t.Fatalf("stderr must be pure JSON under -o json: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(errPayload.Error.Hint, "https://console.leaflow.test/checkout?order="+orderID) {
		t.Fatalf("expected order checkout hint, got %q", errPayload.Error.Hint)
	}

	// Completed session with PAID invoice succeeds with normalized paid payload.
	invoiceStatus = "paid"
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--max-amount", "10", "--yes", "-o", "json"}); code != ExitOK {
		t.Fatalf("expected ok for already-paid completed session, got %d stderr=%s", code, stderr.String())
	}
	var paid map[string]any
	if err := json.Unmarshal(out.Bytes(), &paid); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if paid["paid"] != true || paid["invoice_status"] != "paid" || paid["order_id"] != orderID {
		t.Fatalf("unexpected paid result: %#v", paid)
	}

	// Ambiguous 503 on confirm must NOT call expire even with --expire-on-failure.
	sessionStatus = "open"
	confirm503 = true
	expiredCalled = false
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"checkout", sessionID, "--pay", "--yes", "--expire-on-failure", "-o", "json"}); code == ExitOK {
		t.Fatalf("expected error on 503 confirm")
	}
	if expiredCalled {
		t.Fatalf("must not expire session on ambiguous 503 confirm failure")
	}
	if err := json.Unmarshal(stderr.Bytes(), &errPayload); err != nil {
		t.Fatalf("stderr must be pure JSON on ambiguous failure: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(errPayload.Error.Hint, "get-checkout-session") {
		t.Fatalf("expected ambiguous inspection hint, got %q", errPayload.Error.Hint)
	}
}

func TestDynamicPurchaseOneCommandPayAndBrowserDefault(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")
	t.Setenv("LEAFLOW_CONSOLE_URL", "https://console.leaflow.test")

	const (
		sessionID = "22222222-2222-4222-8222-222222222222"
		orderID   = "33333333-3333-4333-8333-333333333333"
		invoiceID = "44444444-4444-4444-8444-444444444444"
	)

	var createCalls atomic.Int32
	var confirmedBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/enablement":
			createCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer scoped-token" {
				t.Errorf("canopy auth=%q, want scoped-token", r.Header.Get("Authorization"))
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{
				"enablement": {"status": "pending", "plan_id": "plan_canopy", "checkout_session_id": "` + sessionID + `", "order_id": null},
				"checkout_session_id": "` + sessionID + `",
				"order_id": null
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID:
			if r.Header.Get("Authorization") != "Bearer account-token" {
				t.Errorf("billing auth=%q, want account-token", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"open","revision":1,"total":"12.0000000000","currency":"USD","order_id":null,"subscriptions":[]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID:
			_, _ = w.Write([]byte(`{"id":"` + sessionID + `","status":"open","revision":2,"total":"9.5000000000","currency":"USD","order_id":null,"subscriptions":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/checkout-sessions/"+sessionID+":confirm":
			_ = json.NewDecoder(r.Body).Decode(&confirmedBody)
			_, _ = w.Write([]byte(`{"checkout_session":{"id":"` + sessionID + `","status":"complete","order_id":"` + orderID + `"},"order":{"id":"` + orderID + `","status":"pending","invoice_id":"` + invoiceID + `","invoice":{"id":"` + invoiceID + `","status":"paid"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Project = "proj-1"
	cfg.EditContext("").Endpoints = map[string]string{
		"canopy":  server.URL,
		"billing": server.URL,
	}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{
		AccountToken: "account-token",
		AccessToken:  "scoped-token",
		ProjectID:    "proj-1",
	}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}

	// Sub-flag without --pay fails fast with ExitUsage before hitting the service.
	if code := app.Run([]string{"canopy", "create-enablement", "--max-amount", "15"}); code != ExitUsage {
		t.Fatalf("code=%d want ExitUsage; stderr=%s", code, stderr.String())
	}
	if createCalls.Load() != 0 {
		t.Fatalf("expected 0 service calls on invalid payment flag usage, got %d", createCalls.Load())
	}

	// Default mode (no --pay): prints raw contract JSON and browser checkout_url notice on stderr.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"canopy", "create-enablement", "-o", "json"}); code != ExitOK {
		t.Fatalf("browser default code=%d stderr=%s", code, stderr.String())
	}
	var browserOut map[string]any
	if err := json.Unmarshal(out.Bytes(), &browserOut); err != nil {
		t.Fatalf("invalid browser mode json: %v\n%s", err, out.String())
	}
	if _, hasPayment := browserOut["checkout_payment"]; hasPayment {
		t.Fatalf("browser mode should not attach checkout_payment: %#v", browserOut)
	}
	wantURL := "https://console.leaflow.test/checkout?session=" + sessionID
	if !strings.Contains(stderr.String(), wantURL) {
		t.Fatalf("browser mode missing checkout URL notice %q:\n%s", wantURL, stderr.String())
	}

	// Guardrail failure after creation emits valid JSON error under -o json with fallback checkout_url hint.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"canopy", "create-enablement", "--pay", "--max-amount", "5", "--yes", "-o", "json"}); code == ExitOK {
		t.Fatalf("expected failure when total exceeds max-amount")
	}
	var errJSON struct {
		Error Failure `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &errJSON); err != nil {
		t.Fatalf("stderr must be pure JSON under -o json: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(errJSON.Error.Hint, wantURL) {
		t.Fatalf("failed --pay JSON error hint missing fallback browser URL %q: %+v", wantURL, errJSON.Error)
	}

	// Preflight check blocks CI LEAFLOW_TOKEN BEFORE creating a resource on canopy.
	beforeCalls := createCalls.Load()
	t.Setenv("LEAFLOW_TOKEN", "ci-scoped-only")
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"canopy", "create-enablement", "--pay", "--yes"}); code != ExitAuth {
		t.Fatalf("expected ExitAuth for CI LEAFLOW_TOKEN with --pay, got %d stderr=%s", code, stderr.String())
	}
	if createCalls.Load() != beforeCalls {
		t.Fatalf("expected preflight auth failure before calling canopy, got %d extra calls", createCalls.Load()-beforeCalls)
	}
	t.Setenv("LEAFLOW_TOKEN", "")

	// One-command unattended creation + atomic payment.
	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"canopy", "create-enablement", "--pay", "--promotion", "SAVE10", "--auto-renew=true", "--max-amount", "10", "--yes", "-o", "json"}); code != ExitOK {
		t.Fatalf("one-command --pay code=%d stderr=%s", code, stderr.String())
	}
	if confirmedBody["expected_amount"] != "9.5000000000" || confirmedBody["payment_behavior"] != "error_if_incomplete" {
		t.Fatalf("unexpected confirm body: %#v", confirmedBody)
	}
	var paidOut map[string]any
	if err := json.Unmarshal(out.Bytes(), &paidOut); err != nil {
		t.Fatalf("invalid one-command json: %v\n%s", err, out.String())
	}
	if paidOut["order_id"] != orderID {
		t.Fatalf("expected order_id=%s, got %#v", orderID, paidOut["order_id"])
	}
	payment, _ := paidOut["checkout_payment"].(map[string]any)
	if payment["paid"] != true || payment["invoice_status"] != "paid" {
		t.Fatalf("unexpected checkout_payment: %#v", payment)
	}
}

func TestProjectListAndUseSearchProjects(t *testing.T) {
	t.Setenv("LEAFLOW_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"LEAFLOW_CONFIG", "LEAFLOW_CONTEXT", "LEAFLOW_CURRENT", "LEAFLOW_TOKEN", "LEAFLOW_PROJECT"} {
		t.Setenv(name, "")
	}
	t.Setenv("LEAFLOW_CREDENTIAL_STORE", "file")

	const projectID = "11111111-1111-4111-8111-111111111111"

	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "QUERY" || r.URL.Path != "/account/v1/projects" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer account-token" {
			t.Errorf("authorization=%q, want account-token", got)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("content-type=%q, want application/json", ct)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("invalid json body: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"items": [
				{
					"project": {"id": "` + projectID + `", "name": "Demo Project", "slug": "demo-proj"},
					"grant": {"role": "OWNER"}
				}
			],
			"pagination": {"page": 1, "page_size": 50, "total_count": 1}
		}`))
	}))
	defer server.Close()

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.EditContext("").Endpoints = map[string]string{"account": server.URL}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.CurrentName(), auth.StorageFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&auth.Credentials{AccountToken: "account-token"}); err != nil {
		t.Fatal(err)
	}

	var out, stderr bytes.Buffer
	app := &App{Out: &out, Err: &stderr, In: strings.NewReader("")}

	if code := app.Run([]string{"project", "list", "-o", "json"}); code != ExitOK {
		t.Fatalf("project list code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(out.String(), projectID) {
		t.Fatalf("project list output missing project id: %s", out.String())
	}

	out.Reset()
	stderr.Reset()
	if code := app.Run([]string{"project", "use", "demo-proj", "-o", "json"}); code != ExitOK {
		t.Fatalf("project use code=%d stderr=%s", code, stderr.String())
	}
	var selected struct{ Project, Name string }
	if err := json.Unmarshal(out.Bytes(), &selected); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if selected.Project != projectID || selected.Name != "Demo Project" {
		t.Fatalf("unexpected project use result: %+v", selected)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2 QUERY requests, got %d", len(bodies))
	}
	if len(bodies[0]) != 0 {
		t.Fatalf("project list body = %#v, want empty object", bodies[0])
	}
	if bodies[1]["keyword"] != "demo-proj" || bodies[1]["page_size"] != float64(200) {
		t.Fatalf("project use body = %#v, want keyword=demo-proj page_size=200", bodies[1])
	}
}
