# Checkout and Purchasing

## Recommended Workflow

1. **Discover catalog & pricing**:
   - Read product catalog items (e.g. `compute/list-instance-types`, `blockstorage/list-volume-types`, `swas/list-plans`, `fleet/list-plans`, `membership/list-plans`).
   - Look up active prices with `billing/search-prices` (or `billing/list-prices-by-plan`) and quote totals with `billing/query-quotes` (`QUERY /api/v1/quotes` with `{ billing_account_id?, currency?, quotes: [...] }`, reading `items[i].quote`).
2. **Create a purchase (opens a Checkout Session)**:
   - Call the product service directly (`compute/create-instance`, `blockstorage/create-volume`, `fabric/create-floating-ip`, `fabric/create-nat-gateway`, `fleet/create-subscription`, `membership/create-membership`, `canopy/create-enablement`, `mail/create-enablement`, `okdata/create-enablement`). Product services take no checkout options and always open a Billing Checkout Session.
   - For `swas/create-purchase`, purchases are created asynchronously: poll `swas/get-purchase` until `state` becomes `checkout_open`.
   - For renewing existing subscriptions together, call `billing/create-checkout-session`.
3. **Complete checkout (browser or headless balance)**:
   - **Browser checkout (default / safest)**: Pending purchase responses, open checkout sessions, unpaid orders/invoices, and `COMPUTE_PURCHASE_PENDING` / `BILLING_INSUFFICIENT_FUNDS` refusals automatically include `checkout_url` (`{{console_url}}/checkout?session=...`, `?order=...`, or `?invoice=...`). Show that HTTPS URL directly to the user so they can review pricing, apply promotion codes or trial grants, and pay via balance, credits, card/3DS, Alipay, or top-up. Users can also open and wait from a terminal via `leaflow checkout <checkout-session-id> --wait`.
   - **Headless balance checkout** (when the caller holds an account session and the user explicitly asks to charge account balance/credits without opening a browser):
     1. Read the session with `billing/get-checkout-session` (`total`, `revision`, `currency`, `proration_date`).
     2. Optionally call `billing/update-checkout-session` to set `promotion_code`, `trial_grant_id`, or `auto_renew`.
     3. Call `billing/confirm-checkout-session` with `expected_amount`, `expected_revision`, `proration_date` (when non-null on resizes/upgrades), and `payment_behavior: "error_if_incomplete"` (atomically confirms and pays from credits/balance, or rolls back leaving the session open on `BILLING_INSUFFICIENT_FUNDS`). From a terminal or script, pass `--pay --max-amount <amount> --yes` directly to any synchronous purchase command (for example `leaflow compute create-instance ... --pay --max-amount 20 --yes`) for one-command creation and payment, or run `leaflow checkout <checkout-session-id> --pay --max-amount <amount> --yes` on an existing open session.
4. **Verify delivery after payment**:
   - Once payment succeeds, poll the owning resource (`compute/get-instance`, `swas/get-purchase`, `fleet/get-subscription`, etc.) until ready.
   - If the account has no billing account yet, direct the user to `{{console_url}}/products/billing/new`.
