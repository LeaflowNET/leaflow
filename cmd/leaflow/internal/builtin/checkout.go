package builtin

import (
	"context"
	"errors"
	"fmt"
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

	// ErrCheckoutIncomplete aliases leaflow.ErrCheckoutIncomplete so callers share one sentinel.
	ErrCheckoutIncomplete = leaflow.ErrCheckoutIncomplete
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

Purchases created on product services (such as compute, blockstorage, fabric, fleet,
membership, canopy, mail, okdata, or swas) return a checkout_session_id.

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
			for _, name := range []string{"wait", "return", "no-browser", "interval", "timeout"} {
				if flags.Changed(name) {
					return fmt.Errorf("%w: --%s cannot be combined with --pay", ErrInvalidCheckoutTarget, name)
				}
			}

			var setAutoRenew *bool
			if flags.Changed("auto-renew") {
				v := autoRenew
				setAutoRenew = &v
			}

			payment := leaflow.CheckoutPayment{
				SessionID:       sessionID,
				PromotionCode:   strings.TrimSpace(promotion),
				TrialGrantID:    strings.TrimSpace(trialGrantID),
				AutoRenew:       setAutoRenew,
				ExpectedAmount:  strings.TrimSpace(expectedAmount),
				MaxAmount:       strings.TrimSpace(maxAmount),
				Yes:             yes,
				ExpireOnFailure: expireOnFailure,
				ConsoleURL:      ext.Config.Context().ConsoleURL,
			}

			if err := payment.Validate(); err != nil {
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

			result, err := client.PayCheckoutSession(cmd.Context(), payment)
			if err != nil {
				return err
			}

			return ext.Printer.Print(result)
		}

		for _, name := range []string{"trial-grant", "auto-renew", "expected-amount", "max-amount", "yes", "expire-on-failure"} {
			if flags.Changed(name) {
				return fmt.Errorf("%w: --%s requires --pay", ErrInvalidCheckoutTarget, name)
			}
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
