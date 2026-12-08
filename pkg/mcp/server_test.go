package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/LeaflowNET/leaflow/pkg/leaflow"
	"github.com/LeaflowNET/leaflow/pkg/transport"
)

func TestInstructionsMentionWebCheckout(t *testing.T) {
	fullClient, err := leaflow.New(leaflow.Options{Services: []string{"compute", "billing"}})
	if err != nil {
		t.Fatal(err)
	}

	server, err := New(Options{Client: fullClient})
	if err != nil {
		t.Fatal(err)
	}

	instructions := server.writeInstructions()
	if !strings.Contains(instructions, "checkout_url") || !strings.Contains(instructions, "deferred") {
		t.Fatalf("expected web checkout guidance in instructions:\n%s", instructions)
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

	if got := dnsServer.writeInstructions(); strings.Contains(got, "checkout_url") {
		t.Fatalf("dns-only instructions should not mention purchasing:\n%s", got)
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

	op, err := client.Operation("billing", "search-prices")
	if err != nil {
		t.Fatal(err)
	}

	annotations := annotate(op)
	if !annotations.ReadOnlyHint {
		t.Fatalf("billing/search-prices ReadOnlyHint = false, want true")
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
