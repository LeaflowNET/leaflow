package builtin

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/LeaflowNET/leaflow/cmd/leaflow/internal/extension"
	"github.com/LeaflowNET/leaflow/internal/auth"
	"github.com/LeaflowNET/leaflow/pkg/leaflow"
)

var (
	// ErrInvalidCheckoutTarget means the caller gave neither a session/order/invoice
	// nor an unambiguous single target, or passed an invalid polling or payment option.
	ErrInvalidCheckoutTarget = errors.New("invalid checkout target")

	// ErrCheckoutIncomplete means polling or headless payment ended because the session
	// expired, failed guardrails, the order failed/was canceled, or the invoice was voided.
	ErrCheckoutIncomplete = errors.New("checkout did not complete")
)

func newCheckoutCommand(ext *extension.Context) *cobra.Command {
	var (
		sessionID       string
		orderID         string
		invoiceID       string
		promotion       string
		trialGrantID    string
		autoRenew       bool
		expectedAmount  string
		maxAmount       string
		yes             bool
		pay             bool
		expireOnFailure bool
		returnTo        string
		noBrowser       bool
		wait            bool
		interval        time.Duration
		timeout         time.Duration
	)

	cmd := &cobra.Command{
		Use:   "checkout [<checkout-session-id>]",
		Short: "Open or pay a Billing Checkout Session",
		Long: `Build, open, or headlessly pay a Billing Checkout Session for a pending purchase.

Purchases created on product services (such as compute, fleet, membership, canopy,
mail, okdata, or swas) return a checkout_session_id.

Browser checkout (default):
  Opens the hosted Leaflow Console checkout page to review pricing, apply promotion
  codes or trial grants, and pay with any payment method. Pass --no-browser (or
  -o json) over SSH/scripts, or --wait to poll Billing until payment succeeds.

Headless balance checkout (--pay):
  Confirms and pays an open Checkout Session atomically from account credits and
  balance (payment_behavior=error_if_incomplete) with no browser needed. Requires an
  account session (leaflow login, --device, or --with-token). Non-zero totals require
  --yes (optionally guarded by --expected-amount or --max-amount).`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	flags := cmd.Flags()
	flags.StringVar(&sessionID, "session", "", "Billing Checkout Session ID to open or pay")
	flags.StringVar(&orderID, "order", "", "Billing Order ID to open")
	flags.StringVar(&invoiceID, "invoice", "", "Billing Invoice ID to open")
	flags.StringVar(&promotion, "promotion", "", "promotion code to pre-fill (browser) or apply (with --pay)")
	flags.StringVar(&trialGrantID, "trial-grant", "", "trial grant ID to apply before confirming (with --pay)")
	flags.BoolVar(&autoRenew, "auto-renew", false, "set auto-renewal before confirming (with --pay)")
	flags.StringVar(&expectedAmount, "expected-amount", "", "exact expected total amount to verify before confirming (with --pay)")
	flags.StringVar(&maxAmount, "max-amount", "", "maximum allowed total amount before confirming (with --pay)")
	flags.BoolVar(&yes, "yes", false, "confirm charging a non-zero total from account balance/credits (with --pay)")
	flags.BoolVar(&pay, "pay", false, "confirm and pay an open checkout session headlessly from account balance/credits")
	flags.BoolVar(&expireOnFailure, "expire-on-failure", false, "expire the open checkout session if headless payment fails (with --pay)")
	flags.StringVar(&returnTo, "return", "", "URL or console path to return to after browser checkout")
	flags.BoolVar(&noBrowser, "no-browser", false, "print the URL instead of opening a browser")
	flags.BoolVar(&wait, "wait", false, "poll Billing until payment completes")
	flags.DurationVar(&interval, "interval", 2*time.Second, "polling interval when --wait is set")
	flags.DurationVar(&timeout, "timeout", 15*time.Minute, "maximum time to wait when --wait is set (0 for no timeout)")

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 {
			if strings.TrimSpace(sessionID) != "" {
				return fmt.Errorf("%w: pass the session ID either as a positional argument or with --session, not both", ErrInvalidCheckoutTarget)
			}

			sessionID = args[0]
		}

		sessionID = strings.TrimSpace(sessionID)
		orderID = strings.TrimSpace(orderID)
		invoiceID = strings.TrimSpace(invoiceID)

		count := 0
		for _, id := range []string{sessionID, orderID, invoiceID} {
			if id != "" {
				count++
			}
		}

		if count == 0 {
			return fmt.Errorf("%w: provide <checkout-session-id>, --session, --order, or --invoice", ErrInvalidCheckoutTarget)
		}

		if count > 1 {
			return fmt.Errorf("%w: specify only one of <checkout-session-id>/--session, --order, or --invoice", ErrInvalidCheckoutTarget)
		}

		if pay {
			if sessionID == "" {
				return fmt.Errorf("%w: --pay requires a <checkout-session-id> or --session", ErrInvalidCheckoutTarget)
			}

			var setAutoRenew *bool
			if flags.Changed("auto-renew") {
				v := autoRenew
				setAutoRenew = &v
			}

			opts := headlessPayOptions{
				SessionID:       sessionID,
				PromotionCode:   strings.TrimSpace(promotion),
				TrialGrantID:    strings.TrimSpace(trialGrantID),
				AutoRenew:       setAutoRenew,
				ExpectedAmount:  strings.TrimSpace(expectedAmount),
				MaxAmount:       strings.TrimSpace(maxAmount),
				Yes:             yes,
				ExpireOnFailure: expireOnFailure,
				CheckoutURL:     leaflow.CheckoutURL(ext.Config.Context().ConsoleURL, leaflow.CheckoutTarget{SessionID: sessionID, PromotionCode: promotion}),
			}

			if err := opts.validate(); err != nil {
				return err
			}

			client, err := leaflow.New(leaflow.Options{
				Services:    []string{"billing"},
				Endpoints:   ext.Config.Context().Addresses(),
				Credentials: ext.Tokens,
			})
			if err != nil {
				return err
			}

			result, err := payCheckoutSession(cmd.Context(), client, opts)
			if err != nil {
				if errors.Is(err, auth.ErrAccountTokenInCI) {
					return fmt.Errorf("%w; run `leaflow login --with-token` to pay headlessly, or open %s", err, opts.CheckoutURL)
				}
				return err
			}

			return ext.Printer.Print(result)
		}

		if wait {
			if interval <= 0 {
				return fmt.Errorf("%w: --interval must be positive", ErrInvalidCheckoutTarget)
			}

			if timeout < 0 {
				return fmt.Errorf("%w: --timeout cannot be negative", ErrInvalidCheckoutTarget)
			}
		}

		target := leaflow.CheckoutTarget{
			SessionID:     sessionID,
			OrderID:       orderID,
			InvoiceID:     invoiceID,
			PromotionCode: promotion,
			ReturnTo:      returnTo,
		}

		checkoutURL := leaflow.CheckoutURL(ext.Config.Context().ConsoleURL, target)

		out := cmd.ErrOrStderr()
		if !noBrowser && isInteractive(cmd) {
			fmt.Fprintln(out, "opening your browser to complete checkout...")
			fmt.Fprintf(out, "if it does not open, use:\n\n  %s\n\n", checkoutURL)
			auth.OpenBrowser(checkoutURL)
		} else if wait {
			fmt.Fprintf(out, "open this URL to complete checkout:\n\n  %s\n\n", checkoutURL)
		}

		if !wait {
			result := map[string]any{
				"checkout_url": checkoutURL,
			}

			if sessionID != "" {
				result["checkout_session_id"] = sessionID
			}

			if orderID != "" {
				result["order_id"] = orderID
			}

			if invoiceID != "" {
				result["invoice_id"] = invoiceID
			}

			return ext.Printer.Print(result)
		}

		fmt.Fprintln(out, "waiting for payment confirmation...")

		waitCtx := cmd.Context()
		if timeout > 0 {
			var cancel context.CancelFunc

			waitCtx, cancel = context.WithTimeout(waitCtx, timeout)
			defer cancel()
		}

		client, err := leaflow.New(leaflow.Options{
			Services:    []string{"billing"},
			Endpoints:   ext.Config.Context().Addresses(),
			Credentials: ext.Tokens,
		})
		if err != nil {
			return err
		}

		result, err := waitForCheckout(waitCtx, client, target, checkoutURL, interval)
		if err != nil {
			return err
		}

		return ext.Printer.Print(result)
	}

	return cmd
}

type headlessPayOptions struct {
	SessionID       string
	PromotionCode   string
	TrialGrantID    string
	AutoRenew       *bool
	ExpectedAmount  string
	MaxAmount       string
	Yes             bool
	ExpireOnFailure bool
	CheckoutURL     string
}

func (o headlessPayOptions) validate() error {
	if o.ExpectedAmount != "" {
		amount, err := parseNonNegativeDecimal(o.ExpectedAmount)
		if err != nil || amount == nil {
			return fmt.Errorf("%w: --expected-amount must be a non-negative decimal number", ErrInvalidCheckoutTarget)
		}
	}
	if o.MaxAmount != "" {
		amount, err := parseNonNegativeDecimal(o.MaxAmount)
		if err != nil || amount == nil {
			return fmt.Errorf("%w: --max-amount must be a non-negative decimal number", ErrInvalidCheckoutTarget)
		}
	}
	return nil
}

func payCheckoutSession(ctx context.Context, client *leaflow.Client, opts headlessPayOptions) (map[string]any, error) {
	session, err := fetchCheckoutSession(ctx, client, opts.SessionID)
	if err != nil {
		return nil, err
	}

	switch status := mapString(session, "status"); status {
	case "complete":
		result := map[string]any{
			"checkout_session_id": opts.SessionID,
			"status":              status,
			"checkout_url":        opts.CheckoutURL,
		}
		if orderID := mapString(session, "order_id"); orderID != "" {
			result["order_id"] = orderID
		}
		return result, nil
	case "open":
	default:
		return nil, fmt.Errorf("%w: checkout session %s is %s", ErrCheckoutIncomplete, opts.SessionID, status)
	}

	if opts.PromotionCode != "" || opts.TrialGrantID != "" || opts.AutoRenew != nil {
		updateBody := map[string]any{}
		if rev, ok := mapInt64(session, "revision"); ok && rev > 0 {
			updateBody["expected_revision"] = rev
		}
		if opts.PromotionCode != "" {
			updateBody["promotion_code"] = opts.PromotionCode
		}
		if opts.TrialGrantID != "" {
			updateBody["trial_grant_id"] = opts.TrialGrantID
		}
		if opts.AutoRenew != nil {
			updateBody["auto_renew"] = *opts.AutoRenew
		}
		res, updateErr := client.Call(ctx, leaflow.Call{
			Service:   "billing",
			Operation: "update-checkout-session",
			Arguments: map[string]any{
				"checkoutSessionId": opts.SessionID,
				"body":              updateBody,
			},
		})
		if updateErr != nil {
			return nil, updateErr
		}
		if updated, ok := res.Value.(map[string]any); ok {
			session = updated
		}
	}

	totalStr := mapString(session, "total")
	if totalStr == "" {
		return nil, fmt.Errorf("%w: checkout session %s returned no quoted total", ErrCheckoutIncomplete, opts.SessionID)
	}
	total, err := parseNonNegativeDecimal(totalStr)
	if err != nil {
		return nil, fmt.Errorf("%w: checkout session %s returned invalid total %q", ErrCheckoutIncomplete, opts.SessionID, totalStr)
	}
	currency := mapString(session, "currency")

	if opts.ExpectedAmount != "" {
		expected, _ := parseNonNegativeDecimal(opts.ExpectedAmount)
		if total.Cmp(expected) != 0 {
			return nil, fmt.Errorf("%w: session total %s %s does not match --expected-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, opts.ExpectedAmount)
		}
	}
	if opts.MaxAmount != "" {
		limit, _ := parseNonNegativeDecimal(opts.MaxAmount)
		if total.Cmp(limit) > 0 {
			return nil, fmt.Errorf("%w: session total %s %s exceeds --max-amount %s",
				ErrCheckoutIncomplete, totalStr, currency, opts.MaxAmount)
		}
	}
	if total.Sign() > 0 && !opts.Yes {
		return nil, fmt.Errorf("%w: session total is %s %s; pass --yes to confirm charging account balance/credits (or open %s)",
			ErrCheckoutIncomplete, totalStr, currency, opts.CheckoutURL)
	}

	confirmBody := map[string]any{
		"expected_amount":  totalStr,
		"payment_behavior": "error_if_incomplete",
	}
	if rev, ok := mapInt64(session, "revision"); ok && rev > 0 {
		confirmBody["expected_revision"] = rev
	}
	if prorationDate := mapString(session, "proration_date"); prorationDate != "" {
		confirmBody["proration_date"] = prorationDate
	}

	res, confirmErr := client.Call(ctx, leaflow.Call{
		Service:   "billing",
		Operation: "confirm-checkout-session",
		Arguments: map[string]any{
			"checkoutSessionId": opts.SessionID,
			"body":              confirmBody,
		},
	})
	if confirmErr != nil {
		if opts.ExpireOnFailure {
			_, _ = client.Call(ctx, leaflow.Call{
				Service:   "billing",
				Operation: "expire-checkout-session",
				Arguments: map[string]any{"checkoutSessionId": opts.SessionID},
			})
		}
		return nil, confirmErr
	}

	payload, _ := res.Value.(map[string]any)
	order, _ := payload["order"].(map[string]any)
	invoice, _ := order["invoice"].(map[string]any)

	result := map[string]any{
		"checkout_session_id": opts.SessionID,
		"status":              "complete",
		"paid":                true,
		"total":               totalStr,
		"currency":            currency,
	}
	if orderID := mapString(order, "id"); orderID != "" {
		result["order_id"] = orderID
	}
	if orderStatus := mapString(order, "status"); orderStatus != "" {
		result["order_status"] = orderStatus
	}
	if invoiceID := mapString(order, "invoice_id"); invoiceID != "" {
		result["invoice_id"] = invoiceID
	} else if invoiceID := mapString(invoice, "id"); invoiceID != "" {
		result["invoice_id"] = invoiceID
	}
	if invoiceStatus := mapString(invoice, "status"); invoiceStatus != "" {
		result["invoice_status"] = invoiceStatus
	}
	return result, nil
}

func fetchCheckoutSession(ctx context.Context, client *leaflow.Client, sessionID string) (map[string]any, error) {
	res, err := client.Call(ctx, leaflow.Call{
		Service:   "billing",
		Operation: "get-checkout-session",
		Arguments: map[string]any{"checkoutSessionId": sessionID},
	})
	if err != nil {
		return nil, err
	}
	session, _ := res.Value.(map[string]any)
	return session, nil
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

func mapInt64(fields map[string]any, key string) (int64, bool) {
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

func waitForCheckout(ctx context.Context, client *leaflow.Client, target leaflow.CheckoutTarget, checkoutURL string, interval time.Duration) (map[string]any, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		result, done, err := pollCheckoutOnce(ctx, client, target, checkoutURL)
		if err != nil {
			return nil, err
		}

		if done {
			return result, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func pollCheckoutOnce(ctx context.Context, client *leaflow.Client, target leaflow.CheckoutTarget, checkoutURL string) (map[string]any, bool, error) {
	switch {
	case target.SessionID != "":
		return pollCheckoutSession(ctx, client, target.SessionID, checkoutURL)
	case target.OrderID != "":
		return pollCheckoutOrder(ctx, client, target.OrderID, "", checkoutURL)
	default:
		return pollCheckoutInvoice(ctx, client, target.InvoiceID, checkoutURL)
	}
}

func pollCheckoutSession(ctx context.Context, client *leaflow.Client, sessionID, checkoutURL string) (map[string]any, bool, error) {
	res, err := client.Call(ctx, leaflow.Call{
		Service:   "billing",
		Operation: "get-checkout-session",
		Arguments: map[string]any{"checkoutSessionId": sessionID},
	})
	if err != nil {
		return nil, false, err
	}

	session, _ := res.Value.(map[string]any)
	status := mapString(session, "status")

	switch status {
	case "open", "":
		return nil, false, nil
	case "expired":
		return nil, false, fmt.Errorf("%w: checkout session %s expired", ErrCheckoutIncomplete, sessionID)
	case "complete":
		if orderID := mapString(session, "order_id"); orderID != "" {
			return pollCheckoutOrder(ctx, client, orderID, sessionID, checkoutURL)
		}

		return map[string]any{
			"checkout_session_id": sessionID,
			"status":              status,
			"checkout_url":        checkoutURL,
		}, true, nil
	default:
		return map[string]any{
			"checkout_session_id": sessionID,
			"status":              status,
			"checkout_url":        checkoutURL,
		}, true, nil
	}
}

func pollCheckoutOrder(ctx context.Context, client *leaflow.Client, orderID, sessionID, checkoutURL string) (map[string]any, bool, error) {
	res, err := client.Call(ctx, leaflow.Call{
		Service:   "billing",
		Operation: "get-order",
		Arguments: map[string]any{"orderId": orderID},
	})
	if err != nil {
		return nil, false, err
	}

	order, _ := res.Value.(map[string]any)
	orderStatus := mapString(order, "status")
	invoice, _ := order["invoice"].(map[string]any)
	invoiceStatus := mapString(invoice, "status")
	invoiceID := mapString(order, "invoice_id")
	if invoiceID == "" {
		invoiceID = mapString(invoice, "id")
	}

	switch orderStatus {
	case "failed", "canceled":
		return nil, false, fmt.Errorf("%w: order %s is %s", ErrCheckoutIncomplete, orderID, orderStatus)
	case "accepted", "completed", "partially_completed":
		return buildOrderResult(sessionID, orderID, orderStatus, invoiceID, invoiceStatus, checkoutURL), true, nil
	case "pending":
		switch invoiceStatus {
		case "paid":
			return buildOrderResult(sessionID, orderID, orderStatus, invoiceID, invoiceStatus, checkoutURL), true, nil
		case "void":
			return nil, false, fmt.Errorf("%w: order %s invoice is void", ErrCheckoutIncomplete, orderID)
		default:
			return nil, false, nil
		}
	default:
		return nil, false, nil
	}
}

func buildOrderResult(sessionID, orderID, orderStatus, invoiceID, invoiceStatus, checkoutURL string) map[string]any {
	result := map[string]any{
		"order_id":     orderID,
		"order_status": orderStatus,
		"checkout_url": checkoutURL,
	}

	if sessionID != "" {
		result["checkout_session_id"] = sessionID
	}

	if invoiceID != "" {
		result["invoice_id"] = invoiceID
	}

	if invoiceStatus != "" {
		result["invoice_status"] = invoiceStatus
	}

	return result
}

func pollCheckoutInvoice(ctx context.Context, client *leaflow.Client, invoiceID, checkoutURL string) (map[string]any, bool, error) {
	res, err := client.Call(ctx, leaflow.Call{
		Service:   "billing",
		Operation: "get-invoice",
		Arguments: map[string]any{"invoiceId": invoiceID},
	})
	if err != nil {
		return nil, false, err
	}

	invoice, _ := res.Value.(map[string]any)
	status := mapString(invoice, "status")

	switch status {
	case "paid":
		return map[string]any{
			"invoice_id":   invoiceID,
			"status":       status,
			"checkout_url": checkoutURL,
		}, true, nil
	case "void":
		return nil, false, fmt.Errorf("%w: invoice %s is void", ErrCheckoutIncomplete, invoiceID)
	default:
		return nil, false, nil
	}
}

func mapString(fields map[string]any, key string) string {
	if fields == nil {
		return ""
	}

	value, _ := fields[key].(string)

	return strings.TrimSpace(value)
}
