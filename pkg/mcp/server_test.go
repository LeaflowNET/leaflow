package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
	"github.com/LeaflowNET/leaflow/pkg/transport"
)

func connectInMemory(t *testing.T, server *Server) *sdk.ClientSession {
	t.Helper()

	ctx := context.Background()
	ct, st := sdk.NewInMemoryTransports()

	mcpServer := server.newSession()
	serverSession, err := mcpServer.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("connect server: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })

	return clientSession
}

func TestInstructionsMentionGuidanceAndNeverEmitLeaflowScheme(t *testing.T) {
	fullClient, err := leaflow.New(leaflow.Options{Services: []string{"compute", "fleet", "vault", "billing", "dns", "okdata"}})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{Client: fullClient, ConsoleURL: "https://console.leaflow.test"})
	if err != nil {
		t.Fatal(err)
	}

	instructions := server.writeInstructions()
	for _, want := range []string{
		"list-services",
		"search-operations",
		"list-operations",
		"get-operation-schema",
		"call-operation",
		"supports_fleet: true",
		"fleet/run-machine-command",
		"fleet/call-tool",
		"secret_env",
		"checkout_url",
		"error_if_incomplete",
		"dns/modify-record-set",
		"okdata",
		"https://console.leaflow.test",
		"guide://leaflow/create-instances",
		"guide://leaflow/vault-secrets",
	} {
		if !strings.Contains(instructions, want) {
			t.Errorf("instructions missing %q:\n%s", want, instructions)
		}
	}

	readOnlyClient, err := leaflow.New(leaflow.Options{Services: []string{"billing"}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	readOnlyServer, err := New(Options{Client: readOnlyClient})
	if err != nil {
		t.Fatal(err)
	}
	if got := readOnlyServer.writeInstructions(); strings.Contains(got, "checkout_url") {
		t.Fatalf("read-only instructions should not mention purchasing:\n%s", got)
	}

	dnsClient, err := leaflow.New(leaflow.Options{Services: []string{"dns"}})
	if err != nil {
		t.Fatal(err)
	}
	dnsServer, err := New(Options{Client: dnsClient})
	if err != nil {
		t.Fatal(err)
	}
	dnsInst := dnsServer.writeInstructions()
	if strings.Contains(dnsInst, "checkout_url") {
		t.Fatalf("dns-only instructions should not mention purchasing:\n%s", dnsInst)
	}
	if !strings.Contains(dnsInst, "dns/modify-record-set") {
		t.Fatalf("dns-only instructions missing DNS guidance:\n%s", dnsInst)
	}
}

func TestInMemorySessionExposesSymmetricToolsResourcesAndPrompts(t *testing.T) {
	client, err := leaflow.New(leaflow.Options{
		Services: []string{"compute", "fleet", "vault", "billing", "dns", "okdata"},
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{
		Client:     client,
		Version:    "test",
		ConsoleURL: "https://console.leaflow.test/",
	})
	if err != nil {
		t.Fatal(err)
	}

	session := connectInMemory(t, server)
	ctx := context.Background()

	toolsRes, err := session.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	toolNames := make([]string, 0, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	slices.Sort(toolNames)
	wantTools := []string{
		"call-operation",
		"get-operation-schema",
		"list-operations",
		"list-services",
		"search-operations",
	}
	if !slices.Equal(toolNames, wantTools) {
		t.Fatalf("tools = %v, want %v", toolNames, wantTools)
	}

	resourcesRes, err := session.ListResources(ctx, &sdk.ListResourcesParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resourcesRes.Resources) != len(guideCatalog) {
		t.Fatalf("resources count = %d, want %d", len(resourcesRes.Resources), len(guideCatalog))
	}

	for _, res := range resourcesRes.Resources {
		readRes, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: res.URI})
		if err != nil {
			t.Fatalf("read resource %s: %v", res.URI, err)
		}
		if len(readRes.Contents) != 1 || readRes.Contents[0].Text == "" {
			t.Fatalf("resource %s returned empty contents", res.URI)
		}
		text := readRes.Contents[0].Text
		if strings.Contains(text, "{{console_url}}") {
			t.Errorf("resource %s still contains unrendered template placeholder", res.URI)
		}
		// Never emit clickable leaflow:// deep links in MCP guides (mentioning the
		// rule against them in vault-secrets.md is fine, but no leaflow://foo links).
		if strings.Contains(text, "](leaflow://") {
			t.Errorf("resource %s contains a leaflow:// link", res.URI)
		}
	}

	vaultGuide, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: "guide://leaflow/vault-secrets"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(vaultGuide.Contents[0].Text, "https://console.leaflow.test") {
		t.Fatalf("vault guide did not render custom console URL")
	}

	promptsRes, err := session.ListPrompts(ctx, &sdk.ListPromptsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(promptsRes.Prompts) != len(guideCatalog) {
		t.Fatalf("prompts count = %d, want %d", len(promptsRes.Prompts), len(guideCatalog))
	}

	gotPrompt, err := session.GetPrompt(ctx, &sdk.GetPromptParams{
		Name: "create-instance",
		Arguments: map[string]string{
			"requirements": "2 vCPU 4 GiB web server",
			"region":       "hk-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotPrompt.Messages) != 1 {
		t.Fatalf("prompt messages = %d, want 1", len(gotPrompt.Messages))
	}
	promptText := gotPrompt.Messages[0].Content.(*sdk.TextContent).Text
	if !strings.Contains(promptText, "supports_fleet: true") || !strings.Contains(promptText, "2 vCPU 4 GiB web server") {
		t.Fatalf("unexpected create-instance prompt text:\n%s", promptText)
	}
}

func TestSearchOperationsAndBatchSchema(t *testing.T) {
	client, err := leaflow.New(leaflow.Options{
		Services: []string{"compute", "fleet", "vault", "billing"},
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{Client: client})
	if err != nil {
		t.Fatal(err)
	}

	session := connectInMemory(t, server)
	ctx := context.Background()

	searchRes, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "search-operations",
		Arguments: map[string]any{
			"query": "run machine command",
			"limit": 5,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if searchRes.IsError {
		t.Fatalf("search failed: %s", contentText(searchRes))
	}
	if got := contentText(searchRes); !strings.Contains(got, "<operation>run-machine-command</operation>") {
		t.Fatalf("search did not find fleet/run-machine-command:\n%s", got)
	}

	legacySearch, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "search-operations",
		Arguments: map[string]any{
			"query":   "run instance command",
			"service": "compute",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := contentText(legacySearch); !strings.Contains(got, "retired") {
		t.Fatalf("expected retirement note for compute/run-instance-command:\n%s", got)
	}

	batchSchema, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "get-operation-schema",
		Arguments: map[string]any{
			"operations": []any{
				map[string]any{"service": "fleet", "operation": "run-machine-command"},
				map[string]any{"service": "vault", "operation": "reveal-login"},
				map[string]any{"service": "compute", "operation": "run-instance-command"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if batchSchema.IsError {
		t.Fatalf("batch get-operation-schema failed: %s", contentText(batchSchema))
	}
	schemaText := contentText(batchSchema)
	for _, want := range []string{"<secret_env>", "<security_note>", "<retirement>"} {
		if !strings.Contains(schemaText, want) {
			t.Errorf("batch schema missing %s:\n%s", want, schemaText)
		}
	}
}

func TestFleetBase64AutoDecodeAndSecretEnvInjectionRedaction(t *testing.T) {
	const (
		machineID      = "11111111-1111-4111-8111-111111111111"
		ghcrSecretID   = "01960000-0000-7000-8000-000000000001"
		loginSecretID  = "01960000-0000-7000-8000-000000000002"
		commandID      = "cmd-01"
		secretVal      = "s3cr'et&Pass/2026!"
		totpCode       = "654321"
	)

	var (
		getCalls    atomic.Int32
		revealCalls atomic.Int32
		seenCommand string
	)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/api/v1/secrets/"+ghcrSecretID:
			getCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":"` + ghcrSecretID + `","name":"Prod GHCR","type":"docker_registry","status":"active","revealable":true}`))
		case r.URL.Path == "/api/v1/docker-registries/"+ghcrSecretID+":reveal":
			revealCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"id": "` + ghcrSecretID + `",
				"version": 1,
				"server": "ghcr.io",
				"username": "deployer",
				"password": "` + secretVal + `",
				"email": "ops@example.com",
				"dockerconfigjson": "{\"auths\":{\"ghcr.io\":{\"username\":\"deployer\",\"password\":\"` + secretVal + `\"}}}"
			}`))
		case r.URL.Path == "/api/v1/secrets/"+loginSecretID:
			_, _ = w.Write([]byte(`{"id":"` + loginSecretID + `","name":"Corp Login","type":"login","status":"active","revealable":false}`))
		case r.URL.Path == "/api/v1/logins/"+loginSecretID+":generateTotp":
			_, _ = w.Write([]byte(`{"code":"` + totpCode + `","digits":6,"period_seconds":30,"expires_at":"2026-12-08T10:30:00Z"}`))
		case r.URL.Path == "/api/v1/machines/"+machineID+":runCommand":
			rawBody, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(rawBody, &payload)
			seenCommand, _ = payload["command"].(string)

			if strings.Contains(seenCommand, "FAIL_WITH_LEAK") {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"COMMAND_FAILED","message":"boom near ` + secretVal + `"}`))
				return
			}

			stdoutPlain := "login ok raw=" + secretVal + " b64=" + base64.StdEncoding.EncodeToString([]byte(secretVal)) +
				" url=" + url.QueryEscape(secretVal) + " totp=" + totpCode + " host=ghcr.io"
			stderrPlain := "warn near " + secretVal

			_, _ = w.Write([]byte(`{
				"exit_status": 0,
				"signal": null,
				"timed_out": false,
				"stdout": "` + base64.StdEncoding.EncodeToString([]byte(stdoutPlain)) + `",
				"stdout_truncated": false,
				"stderr": "` + base64.StdEncoding.EncodeToString([]byte(stderrPlain)) + `",
				"stderr_truncated": false,
				"command": null
			}`))
		case r.URL.Path == "/api/v1/machines/"+machineID+"/commands/"+commandID+"/output":
			// Non-UTF-8 binary payload stays base64 with data_encoding="base64".
			if r.URL.Query().Get("stream") == "stderr" {
				bin := []byte{0xff, 0xfe, 0x00, 0x01}
				_, _ = w.Write([]byte(`{
					"machine_id": "` + machineID + `",
					"command_id": "` + commandID + `",
					"stream": "stderr",
					"data": "` + base64.StdEncoding.EncodeToString(bin) + `",
					"start_line": 1, "end_line": 1, "total_lines": 1,
					"start_offset": 0, "next_offset": 4, "total_bytes": 4,
					"has_more": false, "output_truncated": false, "output_path": "/tmp/out"
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"machine_id": "` + machineID + `",
				"command_id": "` + commandID + `",
				"stream": "combined",
				"data": "` + base64.StdEncoding.EncodeToString([]byte("line 1\nline 2\n")) + `",
				"start_line": 1, "end_line": 2, "total_lines": 2,
				"start_offset": 0, "next_offset": 14, "total_bytes": 14,
				"has_more": false, "output_truncated": false, "output_path": "/tmp/out"
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	client, err := leaflow.New(leaflow.Options{
		Services: []string{"fleet", "vault"},
		Endpoints: transport.Endpoints{
			Overrides: map[string]string{
				"fleet": backend.URL,
				"vault": backend.URL,
			},
		},
		Credentials: leaflow.Token{Access: "scoped-token"},
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{Client: client})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Secret injection + single get/reveal cache + Base64 decode + redaction.
	res := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId": machineID,
		"secret_env": map[string]any{
			"REG_HOST": ghcrSecretID + "#server",
			"REG_PASS": ghcrSecretID + "#password",
			"OTP":      loginSecretID + "#totp_code",
		},
		"body": map[string]any{
			"command": `printf '%s' "$REG_PASS" | docker login "$REG_HOST" --password-stdin`,
		},
	})
	if res.IsError {
		t.Fatalf("secret_env command failed: %s", contentText(res))
	}
	if getCalls.Load() != 1 || revealCalls.Load() != 1 {
		t.Fatalf("expected 1 get & 1 reveal for prod-ghcr, got get=%d reveal=%d", getCalls.Load(), revealCalls.Load())
	}
	wantExport := "export REG_PASS='s3cr'\\''et&Pass/2026!'\n"
	if !strings.Contains(seenCommand, wantExport) {
		t.Fatalf("wrapped command missing safely single-quoted export:\n%s", seenCommand)
	}
	if !strings.Contains(seenCommand, "export OTP='654321'\n") {
		t.Fatalf("wrapped command missing live TOTP export:\n%s", seenCommand)
	}

	out := contentText(res)
	for _, leaked := range []string{
		secretVal,
		base64.StdEncoding.EncodeToString([]byte(secretVal)),
		url.QueryEscape(secretVal),
		totpCode,
	} {
		if strings.Contains(out, leaked) {
			t.Fatalf("output leaked secret form %q:\n%s", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") || !strings.Contains(out, "login ok") || !strings.Contains(out, "<injected_secret_env>") {
		t.Fatalf("expected decoded + redacted output with injected_secret_env:\n%s", out)
	}

	// 2. Upstream error echoing secret is redacted.
	errRes := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId": machineID,
		"secret_env": map[string]any{
			"REG_PASS": ghcrSecretID + "#password",
		},
		"body": map[string]any{
			"command": "FAIL_WITH_LEAK",
		},
	})
	if !errRes.IsError {
		t.Fatalf("expected error reply")
	}
	if got := contentText(errRes); strings.Contains(got, secretVal) ||
		strings.Contains(got, xmlEscapeText(secretVal)) ||
		!strings.Contains(got, "[REDACTED]") ||
		!strings.Contains(got, "<code>COMMAND_FAILED</code>") {
		t.Fatalf("error reply leaked secret, missed redaction, or dropped error code:\n%s", got)
	}

	// 2b. Explicit null secret_env is stripped cleanly.
	nullRes := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId":  machineID,
		"secret_env": nil,
		"body":       map[string]any{"command": "echo ok"},
	})
	if nullRes.IsError {
		t.Fatalf("expected null secret_env to succeed, got:\n%s", contentText(nullRes))
	}

	// 3. Background + secret_env is refused.
	bgRes := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId":  machineID,
		"secret_env": map[string]any{"REG_PASS": ghcrSecretID + "#password"},
		"body":       map[string]any{"command": "sleep 10", "background": true},
	})
	if !bgRes.IsError || !strings.Contains(contentText(bgRes), "foreground") {
		t.Fatalf("expected background+secret_env refusal, got:\n%s", contentText(bgRes))
	}

	// 4. Blocked env var is refused.
	blockedRes := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId":  machineID,
		"secret_env": map[string]any{"LD_PRELOAD": ghcrSecretID + "#password"},
		"body":       map[string]any{"command": "id"},
	})
	if !blockedRes.IsError || !strings.Contains(contentText(blockedRes), "cannot be overridden") {
		t.Fatalf("expected LD_PRELOAD refusal, got:\n%s", contentText(blockedRes))
	}

	// 4b. Non-UUID secret_env reference is refused.
	nonUUIDRes := server.call(ctx, "fleet", "run-machine-command", map[string]any{
		"machineId":  machineID,
		"secret_env": map[string]any{"REG_PASS": "prod-ghcr#password"},
		"body":       map[string]any{"command": "id"},
	})
	if !nonUUIDRes.IsError || !strings.Contains(contentText(nonUUIDRes), "UUID") {
		t.Fatalf("expected non-UUID secret_env refusal, got:\n%s", contentText(nonUUIDRes))
	}

	// 5. read-machine-command-output decodes UTF-8 and preserves non-UTF-8 binary as base64.
	textSlice := server.call(ctx, "fleet", "read-machine-command-output", map[string]any{
		"machineId": machineID,
		"commandId": commandID,
	})
	if textSlice.IsError || !strings.Contains(contentText(textSlice), xmlEscapeText("line 1\nline 2")) {
		t.Fatalf("expected decoded UTF-8 command output:\n%s", contentText(textSlice))
	}

	binSlice := server.call(ctx, "fleet", "read-machine-command-output", map[string]any{
		"machineId": machineID,
		"commandId": commandID,
		"stream":    "stderr",
	})
	if binSlice.IsError || !strings.Contains(contentText(binSlice), "<data_encoding>base64</data_encoding>") {
		t.Fatalf("expected base64 encoding tag for binary output:\n%s", contentText(binSlice))
	}
}

func TestCallAttachesCheckoutURLOnSuccessAndRefusal(t *testing.T) {
	const (
		purchaseID = "11111111-1111-4111-8111-111111111111"
		sessionID  = "22222222-2222-4222-8222-222222222222"
		invoiceID  = "33333333-3333-4333-8333-333333333333"
		instanceID = "ins_01h2xcejqtf2nbrexx3vqjhp41"
	)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "/api/v1/checkout-sessions/" + sessionID:
			_, _ = w.Write([]byte(`{
				"id": "` + sessionID + `",
				"status": "open",
				"subscriptions": []
			}`))
		case "/api/v1/invoices/" + invoiceID + ":pay":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{
				"code": "BILLING_INSUFFICIENT_FUNDS",
				"message": "insufficient account funds"
			}`))
		case "/api/v2/instances/" + instanceID:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{
				"code": "COMPUTE_PURCHASE_PENDING",
				"message": "purchase still awaits checkout",
				"meta": {"checkout_session_id": "` + sessionID + `"}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	client, err := leaflow.New(leaflow.Options{
		Services: []string{"swas", "billing", "compute"},
		Endpoints: transport.Endpoints{
			Overrides: map[string]string{
				"swas":    backend.URL,
				"billing": backend.URL,
				"compute": backend.URL,
			},
		},
		Credentials: leaflow.Token{
			Access:  "scoped-token",
			Account: "account-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{
		Client:     client,
		ConsoleURL: "https://console.leaflow.test/",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	swasRes := server.call(ctx, "swas", "get-purchase", map[string]any{"purchaseId": purchaseID})
	if swasRes.IsError {
		t.Fatalf("swas call failed: %s", contentText(swasRes))
	}
	wantSessionURL := "https://console.leaflow.test/checkout?session=" + sessionID
	if got := contentText(swasRes); !strings.Contains(got, "<checkout_url>"+wantSessionURL+"</checkout_url>") {
		t.Fatalf("swas reply missing checkout_url:\n%s", got)
	}

	billingRes := server.call(ctx, "billing", "get-checkout-session", map[string]any{"checkoutSessionId": sessionID})
	if billingRes.IsError {
		t.Fatalf("billing call failed: %s", contentText(billingRes))
	}
	if got := contentText(billingRes); !strings.Contains(got, "<checkout_url>"+wantSessionURL+"</checkout_url>") {
		t.Fatalf("billing reply missing checkout_url:\n%s", got)
	}

	payRes := server.call(ctx, "billing", "pay-invoice", map[string]any{"invoiceId": invoiceID})
	if !payRes.IsError {
		t.Fatalf("expected pay-invoice error, got:\n%s", contentText(payRes))
	}
	wantInvoiceURL := "https://console.leaflow.test/checkout?invoice=" + invoiceID
	if got := contentText(payRes); !strings.Contains(got, "<checkout_url>"+wantInvoiceURL+"</checkout_url>") {
		t.Fatalf("pay-invoice refusal missing checkout_url:\n%s", got)
	}

	pendingRes := server.call(ctx, "compute", "delete-instance", map[string]any{"instanceId": instanceID})
	if !pendingRes.IsError {
		t.Fatalf("expected delete-instance conflict, got:\n%s", contentText(pendingRes))
	}
	if got := contentText(pendingRes); !strings.Contains(got, "<checkout_url>"+wantSessionURL+"</checkout_url>") {
		t.Fatalf("pending purchase refusal missing checkout_url:\n%s", got)
	}
}

func TestAnnotateMarksQueryAsReadOnly(t *testing.T) {
	client, err := leaflow.New(leaflow.Options{Services: []string{"billing"}})
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"search-prices", "query-quotes"} {
		op, err := client.Operation("billing", id)
		if err != nil {
			t.Fatal(err)
		}

		annotations := annotate(op)
		if !annotations.ReadOnlyHint {
			t.Fatalf("billing/%s ReadOnlyHint = false, want true", id)
		}
	}
}

func contentText(result *sdk.CallToolResult) string {
	var parts []string
	for _, item := range result.Content {
		if text, ok := item.(*sdk.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}

	return strings.Join(parts, "\n")
}
