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
	// nor an unambiguous single target, or passed an invalid polling option.
	ErrInvalidCheckoutTarget = errors.New("invalid checkout target")

	// ErrCheckoutIncomplete means polling ended because the session expired, the
	// order failed/was canceled, or the invoice was voided.
	ErrCheckoutIncomplete = errors.New("checkout did not complete")
)

func newCheckoutCommand(ext *extension.Context) *cobra.Command {
	var (
		sessionID string
		orderID   string
		invoiceID string
		promotion string
		returnTo  string
		noBrowser bool
		wait      bool
		interval  time.Duration
		timeout   time.Duration
	)

	cmd := &cobra.Command{
		Use:   "checkout [<checkout-session-id>]",
		Short: "Open the web console checkout page for a purchase",
		Long: `Build or open the hosted Leaflow Console checkout URL for a pending purchase.

Purchases created with deferred checkout (such as compute create-instance with
--checkout-mode deferred, or swas create-purchase) return a checkout_session_id.
Pass it here to review pricing, apply promotion codes or trial grants, and pay
in the browser.

On an interactive local terminal this opens your browser automatically; over
SSH or in scripts use --no-browser (or -o json) to get the URL to open from any
device. Pass --wait to poll Billing until payment succeeds.`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	flags := cmd.Flags()
	flags.StringVar(&sessionID, "session", "", "Billing Checkout Session ID to open")
	flags.StringVar(&orderID, "order", "", "Billing Order ID to open")
	flags.StringVar(&invoiceID, "invoice", "", "Billing Invoice ID to open")
	flags.StringVar(&promotion, "promotion", "", "promotion code to pre-fill on the checkout page")
	flags.StringVar(&returnTo, "return", "", "URL or console path to return to after checkout")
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
