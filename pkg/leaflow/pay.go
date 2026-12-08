package leaflow

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/LeaflowNET/leaflow/pkg/transport"
)

const expireCleanupTimeout = 10 * time.Second

var (
	// ErrInvalidCheckoutOption indicates invalid client-side checkout payment flags.
	ErrInvalidCheckoutOption = errors.New("invalid checkout payment option")

	// ErrCheckoutIncomplete indicates a checkout session could not be confirmed headlessly.
	ErrCheckoutIncomplete = errors.New("checkout did not complete")
)

// CheckoutPaymentError carries structured checkout recovery state when headless payment fails.
type CheckoutPaymentError struct {
	SessionID   string
	CheckoutURL string
	Expired     bool
	ExpireErr   error
	Ambiguous   bool
	Err         error
}

func (e *CheckoutPaymentError) Error() string {
	if e == nil || e.Err == nil {
		return ErrCheckoutIncomplete.Error()
	}
	if e.ExpireErr != nil {
		return fmt.Sprintf("%s (failed to expire checkout session %s: %v)", e.Err.Error(), e.SessionID, e.ExpireErr)
	}
	return e.Err.Error()
}

func (e *CheckoutPaymentError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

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
	var expected, limit *big.Rat
	var err error
	if strings.TrimSpace(p.ExpectedAmount) != "" {
		expected, err = parseNonNegativeDecimal(p.ExpectedAmount)
		if err != nil {
			return fmt.Errorf("%w: expected-amount must be a non-negative decimal number", ErrInvalidCheckoutOption)
		}
	}
	if strings.TrimSpace(p.MaxAmount) != "" {
		limit, err = parseNonNegativeDecimal(p.MaxAmount)
		if err != nil {
			return fmt.Errorf("%w: max-amount must be a non-negative decimal number", ErrInvalidCheckoutOption)
		}
	}
	if expected != nil && limit != nil && expected.Cmp(limit) > 0 {
		return fmt.Errorf("%w: expected-amount (%s) exceeds max-amount (%s)", ErrInvalidCheckoutOption, strings.TrimSpace(p.ExpectedAmount), strings.TrimSpace(p.MaxAmount))
	}
	return nil
}

// FindCheckoutSessionID extracts an open Checkout Session ID from a billing or product response.
// Returns empty when the response already has an order_id or does not carry an open session.
func FindCheckoutSessionID(service string, value any) string {
	fields, ok := value.(map[string]any)
	if !ok || len(fields) == 0 {
		return ""
	}
	if service == "billing" {
		id := stringField(fields, "id")
		if id == "" || stringField(fields, "status") != "open" {
			return ""
		}
		if _, hasSubscriptions := fields["subscriptions"]; !hasSubscriptions {
			if _, hasCheckout := fields["checkout"]; !hasCheckout {
				return ""
			}
		}
		return id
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
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: checkoutURL,
			Ambiguous:   isAmbiguousCheckoutError(err),
			Err:         err,
		}
	}
	session, ok := res.Value.(map[string]any)
	if !ok {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: checkoutURL,
			Err:         fmt.Errorf("%w: checkout session %s returned an unexpected payload", ErrCheckoutIncomplete, sessionID),
		}
	}

	promotion := strings.TrimSpace(payment.PromotionCode)
	trialGrant := strings.TrimSpace(payment.TrialGrantID)
	hasUpdates := promotion != "" || trialGrant != "" || payment.AutoRenew != nil

	switch status := stringField(session, "status"); status {
	case "complete":
		return c.verifyCompletedSession(ctx, sessionID, session, payment, hasUpdates)
	case "open":
	default:
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: checkoutURL,
			Expired:     status == "expired",
			Err:         fmt.Errorf("%w: checkout session %s is %s", ErrCheckoutIncomplete, sessionID, status),
		}
	}

	if hasUpdates {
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
			return nil, c.failPayment(ctx, sessionID, checkoutURL, payment.ExpireOnFailure, updateErr)
		}
		fields, ok := updated.Value.(map[string]any)
		if !ok {
			return nil, c.failPayment(ctx, sessionID, checkoutURL, payment.ExpireOnFailure,
				fmt.Errorf("%w: checkout session %s update returned an unexpected payload", ErrCheckoutIncomplete, sessionID))
		}
		session = fields
	}

	totalStr, total, currency, err := checkSessionGuardrails(sessionID, session, payment, checkoutURL)
	if err != nil {
		return nil, c.failPayment(ctx, sessionID, checkoutURL, payment.ExpireOnFailure, err)
	}
	if total.Sign() > 0 && !payment.Yes {
		guardErr := fmt.Errorf("%w: session total is %s %s; pass --yes to confirm charging account balance/credits",
			ErrCheckoutIncomplete, totalStr, currency)
		return nil, c.failPayment(ctx, sessionID, checkoutURL, payment.ExpireOnFailure, guardErr)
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
		return nil, c.failPayment(ctx, sessionID, checkoutURL, payment.ExpireOnFailure, confirmErr)
	}

	payload, _ := confirmed.Value.(map[string]any)
	order, _ := payload["order"].(map[string]any)
	return buildPaidResult(sessionID, order, totalStr, currency, payment.ConsoleURL)
}

func (c *Client) verifyCompletedSession(
	ctx context.Context,
	sessionID string,
	session map[string]any,
	payment CheckoutPayment,
	hasUpdates bool,
) (map[string]any, error) {
	orderID := stringField(session, "order_id")
	fallbackURL := CheckoutURL(payment.ConsoleURL, CheckoutTarget{OrderID: orderID})
	if fallbackURL == "" {
		fallbackURL = CheckoutURL(payment.ConsoleURL, CheckoutTarget{SessionID: sessionID})
	}
	if hasUpdates {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: fallbackURL,
			Err:         fmt.Errorf("%w: checkout session %s is already complete and cannot be updated", ErrCheckoutIncomplete, sessionID),
		}
	}
	if orderID == "" {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: fallbackURL,
			Err:         fmt.Errorf("%w: checkout session %s is complete without an order_id", ErrCheckoutIncomplete, sessionID),
		}
	}
	orderRes, err := c.Call(ctx, Call{
		Service:   "billing",
		Operation: "get-order",
		Arguments: map[string]any{"orderId": orderID},
	})
	if err != nil {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: fallbackURL,
			Ambiguous:   isAmbiguousCheckoutError(err),
			Err:         err,
		}
	}
	order, _ := orderRes.Value.(map[string]any)
	invoice, _ := order["invoice"].(map[string]any)
	totalStr := stringField(invoice, "total")
	if totalStr == "" {
		totalStr = stringField(session, "total")
	}
	currency := stringField(invoice, "currency")
	if currency == "" {
		currency = stringField(session, "currency")
	}
	if totalStr != "" {
		if _, _, _, guardErr := checkAmountGuardrails(sessionID, totalStr, currency, payment); guardErr != nil {
			return nil, &CheckoutPaymentError{
				SessionID:   sessionID,
				CheckoutURL: fallbackURL,
				Err:         guardErr,
			}
		}
	}
	return buildPaidResult(sessionID, order, totalStr, currency, payment.ConsoleURL)
}

func buildPaidResult(sessionID string, order map[string]any, totalStr, currency, consoleURL string) (map[string]any, error) {
	orderID := stringField(order, "id")
	orderStatus := stringField(order, "status")
	invoice, _ := order["invoice"].(map[string]any)
	invoiceID := stringField(order, "invoice_id")
	if invoiceID == "" {
		invoiceID = stringField(invoice, "id")
	}
	invoiceStatus := stringField(invoice, "status")

	fallbackURL := CheckoutURL(consoleURL, CheckoutTarget{OrderID: orderID})
	if fallbackURL == "" {
		fallbackURL = CheckoutURL(consoleURL, CheckoutTarget{SessionID: sessionID})
	}

	if orderStatus == "failed" || orderStatus == "canceled" {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: fallbackURL,
			Err:         fmt.Errorf("%w: order %s is %s", ErrCheckoutIncomplete, orderID, orderStatus),
		}
	}
	if invoiceStatus != "paid" {
		return nil, &CheckoutPaymentError{
			SessionID:   sessionID,
			CheckoutURL: fallbackURL,
			Err:         fmt.Errorf("%w: order %s invoice is %s, not paid", ErrCheckoutIncomplete, orderID, nonEmptyOr(invoiceStatus, "unpaid")),
		}
	}

	result := map[string]any{
		"checkout_session_id": sessionID,
		"status":              "complete",
		"paid":                true,
		"total":               totalStr,
		"currency":            currency,
	}
	if orderID != "" {
		result["order_id"] = orderID
	}
	if orderStatus != "" {
		result["order_status"] = orderStatus
	}
	if invoiceID != "" {
		result["invoice_id"] = invoiceID
	}
	result["invoice_status"] = invoiceStatus
	return result, nil
}

func checkSessionGuardrails(sessionID string, session map[string]any, payment CheckoutPayment, _ string) (string, *big.Rat, string, error) {
	totalStr := stringField(session, "total")
	if totalStr == "" {
		return "", nil, "", fmt.Errorf("%w: checkout session %s returned no quoted total", ErrCheckoutIncomplete, sessionID)
	}
	currency := stringField(session, "currency")
	return checkAmountGuardrails(sessionID, totalStr, currency, payment)
}

func checkAmountGuardrails(sessionID, totalStr, currency string, payment CheckoutPayment) (string, *big.Rat, string, error) {
	total, err := parseNonNegativeDecimal(totalStr)
	if err != nil {
		return "", nil, "", fmt.Errorf("%w: checkout session %s returned invalid total %q", ErrCheckoutIncomplete, sessionID, totalStr)
	}
	if expectedStr := strings.TrimSpace(payment.ExpectedAmount); expectedStr != "" {
		expected, _ := parseNonNegativeDecimal(expectedStr)
		if total.Cmp(expected) != 0 {
			return "", nil, "", fmt.Errorf("%w: session total %s %s does not match expected-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, expectedStr)
		}
	}
	if maxStr := strings.TrimSpace(payment.MaxAmount); maxStr != "" {
		limit, _ := parseNonNegativeDecimal(maxStr)
		if total.Cmp(limit) > 0 {
			return "", nil, "", fmt.Errorf("%w: session total %s %s exceeds max-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, maxStr)
		}
	}
	return totalStr, total, currency, nil
}

func (c *Client) failPayment(ctx context.Context, sessionID, checkoutURL string, expireOnFailure bool, err error) error {
	ambiguous := isAmbiguousCheckoutError(err)
	payErr := &CheckoutPaymentError{
		SessionID:   sessionID,
		CheckoutURL: checkoutURL,
		Ambiguous:   ambiguous,
		Err:         err,
	}
	// Only expire automatically when the failure is definitive and the session is known to remain open;
	// never race expire against an ambiguous network/timeout/5xx/cancel outcome where confirm may have committed.
	if expireOnFailure && !ambiguous && isDefinitiveOpenSessionFailure(err) {
		expireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), expireCleanupTimeout)
		defer cancel()
		if _, expireErr := c.Call(expireCtx, Call{
			Service:   "billing",
			Operation: "expire-checkout-session",
			Arguments: map[string]any{"checkoutSessionId": sessionID},
		}); expireErr != nil {
			payErr.ExpireErr = expireErr
		} else {
			payErr.Expired = true
		}
	}
	return payErr
}

func isDefinitiveOpenSessionFailure(err error) bool {
	if errors.Is(err, ErrCheckoutIncomplete) {
		return true
	}
	var apiErr *transport.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status >= 400 && apiErr.Status < 500 &&
			apiErr.Status != 401 && apiErr.Status != 403 && apiErr.Status != 429 {
			return true
		}
	}
	return false
}

func isAmbiguousCheckoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRateLimited) ||
		errors.Is(err, transport.ErrRequestFailed) {
		return true
	}
	var apiErr *transport.APIError
	if errors.As(err, &apiErr) && (apiErr.Status >= 500 || apiErr.Status == 429) {
		return true
	}
	return false
}

func parseNonNegativeDecimal(raw string) (*big.Rat, error) {
	trimmed := strings.TrimSpace(raw)
	if !isStrictNonNegativeDecimal(trimmed) {
		return nil, fmt.Errorf("invalid non-negative decimal %q", raw)
	}
	rat, ok := new(big.Rat).SetString(trimmed)
	if !ok || rat.Sign() < 0 {
		return nil, fmt.Errorf("invalid non-negative decimal %q", raw)
	}
	return rat, nil
}

// isStrictNonNegativeDecimal accepts only plain base-10 non-negative decimals matching ^[0-9]+(\.[0-9]+)?$,
// rejecting signs, hex/binary/octal prefixes, underscores, and exponents (e/E/p/P).
func isStrictNonNegativeDecimal(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	dot := -1
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '.' {
			if dot != -1 {
				return false
			}
			dot = i
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
	}
	if dot == 0 || dot == len(s)-1 {
		return false
	}
	return true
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

func nonEmptyOr(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
