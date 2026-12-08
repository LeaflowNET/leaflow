package leaflow

import (
	"errors"
	"net/url"
	"strings"

	"github.com/LeaflowNET/leaflow/pkg/transport"
)

// DefaultConsoleURL is the hosted user console origin, aligned with the web
// console's /checkout and /billing/new routes.
const DefaultConsoleURL = "https://console.leaflow.net"

// CheckoutTarget identifies what the hosted Console checkout page should open.
//
// Precedence matches @leaflow/billing-sdk's buildExternalCheckoutUrl:
// SessionID > OrderID > OrderIDs > InvoiceID.
type CheckoutTarget struct {
	SessionID     string
	OrderID       string
	OrderIDs      []string
	InvoiceID     string
	PromotionCode string
	ReturnTo      string
	Locale        string
	Theme         string
}

// CheckoutURL builds a hosted Console checkout URL for target.
//
// Returns an empty string when target names no session, order, or invoice.
func CheckoutURL(consoleURL string, target CheckoutTarget) string {
	query := url.Values{}

	switch {
	case strings.TrimSpace(target.SessionID) != "":
		query.Set("session", strings.TrimSpace(target.SessionID))
	case strings.TrimSpace(target.OrderID) != "":
		query.Set("order", strings.TrimSpace(target.OrderID))
	case len(cleanIDs(target.OrderIDs)) > 0:
		ids := cleanIDs(target.OrderIDs)
		if len(ids) == 1 {
			query.Set("order", ids[0])
		} else {
			query.Set("orders", strings.Join(ids, ","))
		}
	case strings.TrimSpace(target.InvoiceID) != "":
		query.Set("invoice", strings.TrimSpace(target.InvoiceID))
	default:
		return ""
	}

	if promo := strings.TrimSpace(target.PromotionCode); promo != "" {
		query.Set("promotion", promo)
	}

	if ret := strings.TrimSpace(target.ReturnTo); ret != "" {
		query.Set("return", ret)
	}

	if locale := strings.TrimSpace(target.Locale); locale != "" {
		query.Set("locale", locale)
	}

	if theme := strings.TrimSpace(target.Theme); theme != "" {
		query.Set("theme", theme)
	}

	return normalizeConsoleURL(consoleURL) + "/checkout?" + query.Encode()
}

// BillingAccountSetupURL builds the hosted Console URL for opening a billing account.
func BillingAccountSetupURL(consoleURL string) string {
	return normalizeConsoleURL(consoleURL) + "/billing/new"
}

// FindCheckoutURL inspects a decoded API response and returns a hosted Console
// checkout URL when the reply represents an open checkout session or unpaid
// purchase awaiting web payment.
//
// If the service itself returned a non-empty checkout_url, that value wins so
// future backend-provided URLs pass through unchanged.
func FindCheckoutURL(consoleURL, service, operation string, value any) string {
	fields, ok := value.(map[string]any)
	if !ok || len(fields) == 0 {
		return ""
	}

	if existing := stringField(fields, "checkout_url"); existing != "" {
		return existing
	}

	if service == "billing" {
		return findBillingCheckoutURL(consoleURL, operation, fields)
	}

	return findProductCheckoutURL(consoleURL, service, fields)
}

// FindErrorCheckoutURL returns a hosted Console checkout or billing setup URL
// when an API refusal carries checkout metadata (such as COMPUTE_PURCHASE_PENDING)
// or indicates that the account has no billing account set up yet.
func FindErrorCheckoutURL(consoleURL string, err error) string {
	var refused *transport.APIError
	if !errors.As(err, &refused) {
		return ""
	}

	if sessionID := stringField(refused.Metadata, "checkout_session_id"); sessionID != "" {
		return CheckoutURL(consoleURL, CheckoutTarget{SessionID: sessionID})
	}

	if orderID := stringField(refused.Metadata, "order_id"); orderID != "" {
		return CheckoutURL(consoleURL, CheckoutTarget{OrderID: orderID})
	}

	if invoiceID := stringField(refused.Metadata, "invoice_id"); invoiceID != "" {
		return CheckoutURL(consoleURL, CheckoutTarget{InvoiceID: invoiceID})
	}

	switch refused.Code {
	case "BILLING_ACCOUNT_NOT_FOUND", "BILLING_PROJECT_BILLING_ACCOUNT_NOT_SET":
		return BillingAccountSetupURL(consoleURL)
	}

	return ""
}

func findBillingCheckoutURL(consoleURL, operation string, fields map[string]any) string {
	// CheckoutSessionResult from confirm-checkout-session wraps {checkout_session, order}.
	if nestedOrder, ok := fields["order"].(map[string]any); ok {
		if target := findBillingOrderCheckoutURL(consoleURL, nestedOrder); target != "" {
			return target
		}
	}

	if nestedSession, ok := fields["checkout_session"].(map[string]any); ok {
		if target := findBillingSessionCheckoutURL(consoleURL, nestedSession); target != "" {
			return target
		}
	}

	// PaymentResult from pay-invoice / pay-together when browser action is required.
	if stringField(fields, "status") == "requires_action" {
		if orderID := stringField(fields, "order_id"); orderID != "" {
			return CheckoutURL(consoleURL, CheckoutTarget{OrderID: orderID})
		}

		if invoiceID := stringField(fields, "invoice_id"); invoiceID != "" {
			return CheckoutURL(consoleURL, CheckoutTarget{InvoiceID: invoiceID})
		}
	}

	// Open CheckoutSession (get-checkout-session, create-checkout-session, update-checkout-session).
	// preview-checkout-session has id == nil and produces no link.
	if target := findBillingSessionCheckoutURL(consoleURL, fields); target != "" {
		return target
	}

	// Pending Order whose invoice is still open.
	if target := findBillingOrderCheckoutURL(consoleURL, fields); target != "" {
		return target
	}

	// Open Invoice with remaining amount due.
	if isBillingInvoice(operation, fields) {
		if id := stringField(fields, "id"); id != "" && stringField(fields, "status") == "open" && hasPositiveAmountDue(fields) {
			return CheckoutURL(consoleURL, CheckoutTarget{InvoiceID: id})
		}
	}

	return ""
}

func findBillingSessionCheckoutURL(consoleURL string, fields map[string]any) string {
	if existing := stringField(fields, "checkout_url"); existing != "" {
		return existing
	}

	id := stringField(fields, "id")
	if id == "" || stringField(fields, "status") != "open" {
		return ""
	}

	// Distinguish CheckoutSession from Invoice (both can have status == "open").
	if _, hasSubscriptions := fields["subscriptions"]; !hasSubscriptions {
		if _, hasCheckout := fields["checkout"]; !hasCheckout {
			return ""
		}
	}

	return CheckoutURL(consoleURL, CheckoutTarget{SessionID: id})
}

func findBillingOrderCheckoutURL(consoleURL string, fields map[string]any) string {
	id := stringField(fields, "id")
	if id == "" || stringField(fields, "status") != "pending" {
		return ""
	}

	invoice, hasInvoice := fields["invoice"].(map[string]any)
	if !hasInvoice {
		return ""
	}

	if stringField(invoice, "status") != "open" {
		return ""
	}

	return CheckoutURL(consoleURL, CheckoutTarget{OrderID: id})
}

func isBillingInvoice(operation string, fields map[string]any) bool {
	if strings.Contains(operation, "invoice") {
		return true
	}

	_, hasAmountDue := fields["amount_due"]
	_, hasTotal := fields["total"]
	_, hasSubscriptions := fields["subscriptions"]

	return hasAmountDue && hasTotal && !hasSubscriptions
}

func hasPositiveAmountDue(fields map[string]any) bool {
	due := strings.TrimSpace(stringField(fields, "amount_due"))
	if due == "" {
		return true
	}

	return !isZeroDecimal(due)
}

func isZeroDecimal(value string) bool {
	sawDigit := false

	for _, r := range value {
		switch {
		case r == '0':
			sawDigit = true
		case r == '.' || r == '+' || r == '-':
		default:
			return false
		}
	}

	return sawDigit
}

func findProductCheckoutURL(consoleURL, service string, fields map[string]any) string {
	// SWAS Purchase progresses asynchronously; checkout_session_id is only ready
	// once state reaches checkout_open.
	if service == "swas" {
		if stringField(fields, "state") == "checkout_open" {
			if sessionID := stringField(fields, "checkout_session_id"); sessionID != "" {
				return CheckoutURL(consoleURL, CheckoutTarget{SessionID: sessionID})
			}
		}

		return ""
	}

	// Direct purchase response or pending resource: compute, fleet, membership,
	// canopy, mail, okdata.
	if sessionID := stringField(fields, "checkout_session_id"); sessionID != "" && stringField(fields, "order_id") == "" {
		status := stringField(fields, "status")
		if (status == "" || status == "pending") && stringField(fields, "failure_reason") == "" {
			return CheckoutURL(consoleURL, CheckoutTarget{SessionID: sessionID})
		}
	}

	// Fleet subscription pending plan change carries its own checkout_session_id.
	if pending, ok := fields["pending_change"].(map[string]any); ok {
		if sessionID := stringField(pending, "checkout_session_id"); sessionID != "" && stringField(pending, "order_id") == "" {
			return CheckoutURL(consoleURL, CheckoutTarget{SessionID: sessionID})
		}
	}

	return ""
}

func normalizeConsoleURL(consoleURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(consoleURL), "/")
	if trimmed == "" {
		return DefaultConsoleURL
	}

	return trimmed
}

func stringField(fields map[string]any, key string) string {
	if fields == nil {
		return ""
	}

	value, ok := fields[key].(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(value)
}

func cleanIDs(values []string) []string {
	out := make([]string, 0, len(values))

	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}
