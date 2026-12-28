# Creating Compute Instances (Fleet-First)

## Image Selection

- If the user names an OS family or version, pick the newest `on_sale` image for it from `compute/list-public-images`.
- Otherwise, pick the newest `created_at` among the region's public images that are `on_sale`, have `supports_fleet: true`, and match the chosen instance type's architecture. Pass its `id` as `boot_volume.image_id`.
- Never pick an image from memory or by display name alone: only `compute/list-public-images` tells whether a build carries the Leaflow Fleet Agent. If no image in the region supports Fleet, inform the user before falling back to one that does not.

## Network Requirements for Fleet Enrollment

- A Fleet-enabled instance must reach Leaflow Fleet over the internet on its first boot.
- Attach a public IPv4 (for example `floating_ip` in `compute/create-instance`, or `fabric/create-floating-ip` + `fabric/associate-floating-ip`) or route through a project router/NAT gateway. A private-only instance with no outbound internet stays offline in Fleet even though `fleet_machine_id` is set.
- To opt out of Fleet on an image that supports it, set `join_fleet: false`.

## Before Calling `compute/create-instance`

- Read schemas for the chain in one `get-operation-schema` batch call (`location/list-regions`, `compute/list-instance-types`, `compute/list-public-images`, `blockstorage/list-volume-types`, `fabric/list-subnets`, `fabric/list-security-groups`, `billing/search-prices`, `compute/create-instance`).
- Resolve the instance type, subnet, security groups, volume type, and Billing `price_id`s from live lists. The default security group is **not** applied automatically.
- Ensure `boot_volume.size_gib >= min_volume_size_gib` and instance type memory `>= min_memory_mib`.
- Prefer omitting `password` when Fleet or SSH keys are used. Only set `password: {"type": "generated"}` when password login is explicitly needed; never invent weak hand-typed passwords.
- `compute/create-instance` always opens a Billing Checkout Session (it accepts no `checkout` field). Complete it via `checkout_url` in the browser, or via `billing/confirm-checkout-session` with `payment_behavior: "error_if_incomplete"` when the user explicitly requests headless balance payment.

## After Creating

- If the reply includes `checkout_url` (`{{console_url}}/checkout?session=...`), present that link to the user so they can review pricing, apply promotion codes or trial grants, and pay in the browser.
- Once paid, poll `compute/get-instance` until `status` is `running` or `failed`.
- When `fleet_machine_id` is present, check `fleet/get-machine` until the machine comes online, then manage it through Fleet (`fleet/run-machine-command`).
- A generated password belongs to the image's default account (`login_username`); Fleet login uses the user's own directory account (see `guide://leaflow/machine-login`).
