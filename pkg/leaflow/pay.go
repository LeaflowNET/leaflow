package leaflow

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

var (
	// ErrInvalidCheckoutOption indicates invalid client-side checkout payment flags.
	ErrInvalidCheckoutOption = errors.New("invalid checkout payment option")

	// ErrCheckoutIncomplete indicates a checkout session could not be confirmed headlessly.
	ErrCheckoutIncomplete = errors.New("checkout did not complete")
)

// CheckoutPayment configures headless confirmation and atomic balance/credit payment
// of an open Billing Checkout Session.
type CheckoutPayment struct {
	SessionID       string
	PromotionCode   string
	TrialGrantID    string
	AutoRenew       *bool
	ExpectedAmount  string
	MaxAmount       string
	Yes             bool
	ExpireOnFailure bool
	ConsoleURL      string
}

// Validate checks client-side payment guardrails before calling any service.
func (p CheckoutPayment) Validate() error {
	if strings.TrimSpace(p.ExpectedAmount) != "" {
		if _, err := parseNonNegativeDecimal(p.ExpectedAmount); err != nil {
			return fmt.Errorf("%w: expected-amount must be a non-negative decimal number", ErrInvalidCheckoutOption)
		}
	}
	if strings.TrimSpace(p.MaxAmount) != "" {
		if _, err := parseNonNegativeDecimal(p.MaxAmount); err != nil {
			return fmt.Errorf("%w: max-amount must be a non-negative decimal number", ErrInvalidCheckoutOption)
		}
	}
	return nil
}

// FindCheckoutSessionID extracts an open Checkout Session ID from a product purchase response.
// Returns empty when the response already has an order_id or does not carry an open session.
func FindCheckoutSessionID(service string, value any) string {
	fields, ok := value.(map[string]any)
	if !ok || len(fields) == 0 {
		return ""
	}
	if service == "swas" {
		if stringField(fields, "state") == "checkout_open" {
			return stringField(fields, "checkout_session_id")
		}
		return ""
	}
	if sessionID := stringField(fields, "checkout_session_id"); sessionID != "" && stringField(fields, "order_id") == "" {
		status := stringField(fields, "status")
		if (status == "" || status == "pending") && stringField(fields, "failure_reason") == "" {
			return sessionID
		}
	}
	if pending, ok := fields["pending_change"].(map[string]any); ok {
		if sessionID := stringField(pending, "checkout_session_id"); sessionID != "" && stringField(pending, "order_id") == "" {
			return sessionID
		}
	}
	return ""
}

// PayCheckoutSession confirms and pays an open Billing Checkout Session atomically from
// eligible credits and account balance (payment_behavior=error_if_incomplete).
func (c *Client) PayCheckoutSession(ctx context.Context, payment CheckoutPayment) (map[string]any, error) {
	sessionID := strings.TrimSpace(payment.SessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("%w: checkout session id is required", ErrInvalidCheckoutOption)
	}
	if err := payment.Validate(); err != nil {
		return nil, err
	}

	checkoutURL := CheckoutURL(payment.ConsoleURL, CheckoutTarget{
		SessionID:     sessionID,
		PromotionCode: payment.PromotionCode,
	})

	res, err := c.Call(ctx, Call{
		Service:   "billing",
		Operation: "get-checkout-session",
		Arguments: map[string]any{"checkoutSessionId": sessionID},
	})
	if err != nil {
		return nil, err
	}
	session, _ := res.Value.(map[string]any)

	switch status := stringField(session, "status"); status {
	case "complete":
		result := map[string]any{
			"checkout_session_id": sessionID,
			"status":              status,
			"checkout_url":        checkoutURL,
		}
		if orderID := stringField(session, "order_id"); orderID != "" {
			result["order_id"] = orderID
		}
		return result, nil
	case "open":
	default:
		return nil, fmt.Errorf("%w: checkout session %s is %s", ErrCheckoutIncomplete, sessionID, status)
	}

	promotion := strings.TrimSpace(payment.PromotionCode)
	trialGrant := strings.TrimSpace(payment.TrialGrantID)
	if promotion != "" || trialGrant != "" || payment.AutoRenew != nil {
		updateBody := map[string]any{}
		if rev, ok := int64Field(session, "revision"); ok && rev > 0 {
			updateBody["expected_revision"] = rev
		}
		if promotion != "" {
			updateBody["promotion_code"] = promotion
		}
		if trialGrant != "" {
			updateBody["trial_grant_id"] = trialGrant
		}
		if payment.AutoRenew != nil {
			updateBody["auto_renew"] = *payment.AutoRenew
		}
		updated, updateErr := c.Call(ctx, Call{
			Service:   "billing",
			Operation: "update-checkout-session",
			Arguments: map[string]any{
				"checkoutSessionId": sessionID,
				"body":              updateBody,
			},
		})
		if updateErr != nil {
			return nil, updateErr
		}
		if fields, ok := updated.Value.(map[string]any); ok {
			session = fields
		}
	}

	totalStr := stringField(session, "total")
	if totalStr == "" {
		return nil, fmt.Errorf("%w: checkout session %s returned no quoted total", ErrCheckoutIncomplete, sessionID)
	}
	total, err := parseNonNegativeDecimal(totalStr)
	if err != nil {
		return nil, fmt.Errorf("%w: checkout session %s returned invalid total %q", ErrCheckoutIncomplete, sessionID, totalStr)
	}
	currency := stringField(session, "currency")

	if expectedStr := strings.TrimSpace(payment.ExpectedAmount); expectedStr != "" {
		expected, _ := parseNonNegativeDecimal(expectedStr)
		if total.Cmp(expected) != 0 {
			return nil, fmt.Errorf("%w: session total %s %s does not match expected-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, expectedStr)
		}
	}
	if maxStr := strings.TrimSpace(payment.MaxAmount); maxStr != "" {
		limit, _ := parseNonNegativeDecimal(maxStr)
		if total.Cmp(limit) > 0 {
			return nil, fmt.Errorf("%w: session total %s %s exceeds max-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, maxStr)
		}
	}
	if total.Sign() > 0 && !payment.Yes {
		return nil, fmt.Errorf("%w: session total is %s %s; pass --yes to confirm charging account balance/credits (or open %s)",
			ErrCheckoutIncomplete, totalStr, currency, checkoutURL)
	}

	confirmBody := map[string]any{
		"expected_amount":  totalStr,
		"payment_behavior": "error_if_incomplete",
	}
	if rev, ok := int64Field(session, "revision"); ok && rev > 0 {
		confirmBody["expected_revision"] = rev
	}
	if prorationDate := stringField(session, "proration_date"); prorationDate != "" {
		confirmBody["proration_date"] = prorationDate
	}

	confirmed, confirmErr := c.Call(ctx, Call{
		Service:   "billing",
		Operation: "confirm-checkout-session",
		Arguments: map[string]any{
			"checkoutSessionId": sessionID,
			"body":              confirmBody,
		},
	})
	if confirmErr != nil {
		if payment.ExpireOnFailure {
			_, _ = c.Call(ctx, Call{
				Service:   "billing",
				Operation: "expire-checkout-session",
				Arguments: map[string]any{"checkoutSessionId": sessionID},
			})
		}
		return nil, confirmErr
	}

	payload, _ := confirmed.Value.(map[string]any)
	order, _ := payload["order"].(map[string]any)
	invoice, _ := order["invoice"].(map[string]any)

	result := map[string]any{
		"checkout_session_id": sessionID,
		"status":              "complete",
		"paid":                true,
		"total":               totalStr,
		"currency":            currency,
	}
	if orderID := stringField(order, "id"); orderID != "" {
		result["order_id"] = orderID
	}
	if orderStatus := stringField(order, "status"); orderStatus != "" {
		result["order_status"] = orderStatus
	}
	if invoiceID := stringField(order, "invoice_id"); invoiceID != "" {
		result["invoice_id"] = invoiceID
	} else if invoiceID := stringField(invoice, "id"); invoiceID != "" {
		result["invoice_id"] = invoiceID
	}
	if invoiceStatus := stringField(invoice, "status"); invoiceStatus != "" {
		result["invoice_status"] = invoiceStatus
	}
	return result, nil
}

func parseNonNegativeDecimal(raw string) (*big.Rat, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "/eE") {
		return nil, fmt.Errorf("invalid decimal %q", raw)
	}
	rat, ok := new(big.Rat).SetString(trimmed)
	if !ok || rat.Sign() < 0 {
		return nil, fmt.Errorf("invalid non-negative decimal %q", raw)
	}
	return rat, nil
}

func int64Field(fields map[string]any, key string) (int64, bool) {
	if fields == nil {
		return 0, false
	}
	switch v := fields[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}
