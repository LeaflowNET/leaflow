package leaflow

import (
	"testing"

	"github.com/LeaflowNET/leaflow/pkg/transport"
)

func TestCheckoutURL(t *testing.T) {
	tests := []struct {
		name    string
		console string
		target  CheckoutTarget
		want    string
	}{
		{
			name:   "session with default console",
			target: CheckoutTarget{SessionID: "sess-123"},
			want:   "https://console.leaflow.net/checkout?session=sess-123",
		},
		{
			name:    "session trims trailing slash and includes optional params",
			console: "https://console.leaflow.test/",
			target: CheckoutTarget{
				SessionID:     "sess-123",
				PromotionCode: "WELCOME",
				ReturnTo:      "/products/compute/instances",
				Locale:        "zh-Hans",
				Theme:         "dark",
			},
			want: "https://console.leaflow.test/checkout?locale=zh-Hans&promotion=WELCOME&return=%2Fproducts%2Fcompute%2Finstances&session=sess-123&theme=dark",
		},
		{
			name:   "order",
			target: CheckoutTarget{OrderID: "ord-1"},
			want:   "https://console.leaflow.net/checkout?order=ord-1",
		},
		{
			name:   "single order in OrderIDs uses order param",
			target: CheckoutTarget{OrderIDs: []string{"ord-1"}},
			want:   "https://console.leaflow.net/checkout?order=ord-1",
		},
		{
			name:   "multiple orders uses orders param",
			target: CheckoutTarget{OrderIDs: []string{"ord-1", "ord-2"}},
			want:   "https://console.leaflow.net/checkout?orders=ord-1%2Cord-2",
		},
		{
			name:   "invoice",
			target: CheckoutTarget{InvoiceID: "inv-1"},
			want:   "https://console.leaflow.net/checkout?invoice=inv-1",
		},
		{
			name:   "precedence prefers session over order and invoice",
			target: CheckoutTarget{SessionID: "sess-1", OrderID: "ord-1", InvoiceID: "inv-1"},
			want:   "https://console.leaflow.net/checkout?session=sess-1",
		},
		{
			name:   "empty target returns empty string",
			target: CheckoutTarget{},
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckoutURL(tc.console, tc.target); got != tc.want {
				t.Fatalf("CheckoutURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFindCheckoutURL(t *testing.T) {
	const console = "https://console.leaflow.test"

	tests := []struct {
		name      string
		service   string
		operation string
		value     any
		want      string
	}{
		{
			name:    "backend checkout_url passes through",
			service: "billing",
			value: map[string]any{
				"id":           "sess-1",
				"status":       "open",
				"checkout_url": "https://custom.example/pay/sess-1",
			},
			want: "https://custom.example/pay/sess-1",
		},
		{
			name:      "compute deferred create-instance",
			service:   "compute",
			operation: "create-instance",
			value: map[string]any{
				"checkout_session_id": "sess-compute",
				"order_id":            nil,
				"instances":           []any{map[string]any{"id": "ins_1", "status": "pending"}},
			},
			want: "https://console.leaflow.test/checkout?session=sess-compute",
		},
		{
			name:      "compute automatic create-instance already has order_id",
			service:   "compute",
			operation: "create-instance",
			value: map[string]any{
				"checkout_session_id": "sess-compute",
				"order_id":            "ord-1",
			},
			want: "",
		},
		{
			name:      "compute failed instance does not emit checkout link",
			service:   "compute",
			operation: "get-instance",
			value: map[string]any{
				"id":                  "ins_1",
				"status":              "failed",
				"failure_reason":      "checkout_expired",
				"checkout_session_id": "sess-expired",
				"order_id":            nil,
			},
			want: "",
		},
		{
			name:      "compute pending instance emits checkout link",
			service:   "compute",
			operation: "get-instance",
			value: map[string]any{
				"id":                  "ins_1",
				"status":              "pending",
				"failure_reason":      nil,
				"checkout_session_id": "sess-open",
				"order_id":            nil,
			},
			want: "https://console.leaflow.test/checkout?session=sess-open",
		},
		{
			name:      "swas purchase checkout_open emits link",
			service:   "swas",
			operation: "get-purchase",
			value: map[string]any{
				"id":                  "pur-1",
				"state":               "checkout_open",
				"checkout_session_id": "sess-swas",
				"delivered":           false,
				"billing_settled":     false,
			},
			want: "https://console.leaflow.test/checkout?session=sess-swas",
		},
		{
			name:      "swas purchase submitted before checkout ready emits nothing",
			service:   "swas",
			operation: "create-purchase",
			value: map[string]any{
				"id":                  "pur-1",
				"state":               "submitted",
				"checkout_session_id": "sess-swas",
				"delivered":           false,
				"billing_settled":     false,
			},
			want: "",
		},
		{
			name:      "fleet pending_change emits link",
			service:   "fleet",
			operation: "get-subscription",
			value: map[string]any{
				"status": "active",
				"pending_change": map[string]any{
					"checkout_session_id": "sess-fleet-change",
					"order_id":            nil,
				},
			},
			want: "https://console.leaflow.test/checkout?session=sess-fleet-change",
		},
		{
			name:      "billing open checkout session emits link",
			service:   "billing",
			operation: "get-checkout-session",
			value: map[string]any{
				"id":            "sess-bill",
				"status":        "open",
				"subscriptions": []any{},
			},
			want: "https://console.leaflow.test/checkout?session=sess-bill",
		},
		{
			name:      "billing query-quotes batch emits nothing",
			service:   "billing",
			operation: "query-quotes",
			value: map[string]any{
				"billing_account_id": 1,
				"currency":           "USD",
				"tax_status":         "complete",
				"items": []any{
					map[string]any{
						"index": 0,
						"quote": map[string]any{
							"product_id":    "compute",
							"type":          "new",
							"currency":      "USD",
							"total":         "12.50",
							"subscriptions": []any{},
						},
					},
				},
			},
			want: "",
		},
		{
			name:      "billing confirm-checkout-session with unpaid order emits order link",
			service:   "billing",
			operation: "confirm-checkout-session",
			value: map[string]any{
				"checkout_session": map[string]any{"id": "sess-1", "status": "complete"},
				"order": map[string]any{
					"id":         "ord-unpaid",
					"status":     "pending",
					"invoice_id": "inv-1",
					"invoice":    map[string]any{"id": "inv-1", "status": "open"},
				},
			},
			want: "https://console.leaflow.test/checkout?order=ord-unpaid",
		},
		{
			name:      "billing confirm-checkout-session with paid order emits nothing",
			service:   "billing",
			operation: "confirm-checkout-session",
			value: map[string]any{
				"checkout_session": map[string]any{"id": "sess-1", "status": "complete"},
				"order": map[string]any{
					"id":         "ord-paid",
					"status":     "pending",
					"invoice_id": "inv-1",
					"invoice":    map[string]any{"id": "inv-1", "status": "paid"},
				},
			},
			want: "",
		},
		{
			name:      "billing pay-invoice requires_action prefers order link",
			service:   "billing",
			operation: "pay-invoice",
			value: map[string]any{
				"status":     "requires_action",
				"order_id":   "ord-3ds",
				"invoice_id": "inv-3ds",
			},
			want: "https://console.leaflow.test/checkout?order=ord-3ds",
		},
		{
			name:      "billing pay-invoice requires_action without order falls back to invoice link",
			service:   "billing",
			operation: "pay-invoice",
			value: map[string]any{
				"status":     "requires_action",
				"invoice_id": "inv-3ds",
			},
			want: "https://console.leaflow.test/checkout?invoice=inv-3ds",
		},
		{
			name:      "billing open invoice with positive amount_due emits invoice link",
			service:   "billing",
			operation: "get-invoice",
			value: map[string]any{
				"id":         "inv-open",
				"status":     "open",
				"amount_due": "12.50",
				"total":      "12.50",
			},
			want: "https://console.leaflow.test/checkout?invoice=inv-open",
		},
		{
			name:      "billing open invoice with zero amount_due emits nothing",
			service:   "billing",
			operation: "get-invoice",
			value: map[string]any{
				"id":         "inv-zero",
				"status":     "open",
				"amount_due": "0.00",
				"total":      "0.00",
			},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FindCheckoutURL(console, tc.service, tc.operation, tc.value); got != tc.want {
				t.Fatalf("FindCheckoutURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFindErrorCheckoutURL(t *testing.T) {
	const console = "https://console.leaflow.test"

	if got := FindErrorCheckoutURL(console, &transport.APIError{
		Status:   409,
		Code:     "COMPUTE_PURCHASE_PENDING",
		Metadata: map[string]any{"checkout_session_id": "sess-pending"},
	}); got != "https://console.leaflow.test/checkout?session=sess-pending" {
		t.Fatalf("pending session url = %q", got)
	}

	if got := FindErrorCheckoutURL(console, &transport.APIError{
		Status:   409,
		Code:     "COMPUTE_PURCHASE_PENDING",
		Metadata: map[string]any{"order_id": "ord-pending"},
	}); got != "https://console.leaflow.test/checkout?order=ord-pending" {
		t.Fatalf("pending order url = %q", got)
	}

	if got := FindErrorCheckoutURL(console, &transport.APIError{
		Status: 412,
		Code:   "BILLING_PROJECT_BILLING_ACCOUNT_NOT_SET",
	}); got != "https://console.leaflow.test/products/billing/new" {
		t.Fatalf("setup url = %q", got)
	}

	if got := FindErrorCheckoutURL(console, &transport.APIError{
		Status: 404,
		Code:   "NOT_FOUND",
	}); got != "" {
		t.Fatalf("unrelated error url = %q, want empty", got)
	}
}
