# Web Checkout and Purchasing

## Recommended Workflow

1. **Discover catalog & pricing**:
   - Read product catalog items (e.g. `compute/list-instance-types`, `compute/list-volume-types`, `swas/list-plans`, `fleet/list-plans`, `membership/list-plans`).
   - Look up active prices with `billing/search-prices` (or `billing/list-prices-by-plan`) and preview totals with `billing/preview-checkout-session`.
2. **Create a deferred checkout session**:
   - For services accepting `CheckoutOptions` (`compute`, `fleet`, `membership`, `canopy`, `mail`, `okdata`), pass `checkout: {"mode": "deferred"}` unless the user explicitly asks to charge account balance directly (`automatic`).
   - For `swas/create-purchase`, purchases are always deferred and created asynchronously: poll `swas/get-purchase` until `state` becomes `checkout_open`.
   - For renewing existing subscriptions together, call `billing/create-checkout-session`.
3. **Hand the `checkout_url` to the user**:
   - Pending purchase responses, open checkout sessions, unpaid orders/invoices, and `COMPUTE_PURCHASE_PENDING` / `BILLING_INSUFFICIENT_FUNDS` refusals automatically include `checkout_url` (`{{console_url}}/checkout?session=...`, `?order=...`, or `?invoice=...`).
   - Show that HTTPS URL directly to the user so they can review exact pricing, apply promotion codes or trial grants, and complete payment (balance, credits, card/3DS, Alipay, or top-up) in the browser.
   - Users can also open and wait from a terminal via `leaflow checkout <checkout-session-id> --wait`.
4. **Verify delivery after payment**:
   - Once the user confirms payment, check `billing/get-checkout-session` / `billing/get-order` and poll the owning resource (`compute/get-instance`, `swas/get-purchase`, `fleet/get-subscription`, etc.) until ready.
   - If the account has no billing account yet, direct the user to `{{console_url}}/billing/new`.
