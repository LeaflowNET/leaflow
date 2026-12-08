# Signing In to Machines over SSH

## Key Types (Do Not Confuse)

- **Account SSH keys** (`account/list-ssh-keys`, `account/create-ssh-key`; web console: `{{console_url}}` → Account → SSH Keys) identify the individual human user. On Fleet machines, these keys sign into that person's own directory account and nobody else's.
- **Project SSH keys** (`iam/list-ssh-keys`, `iam/create-ssh-key`; web console: `{{console_url}}` → Project → SSH Keys) are injected into the default image account (`login_username`) of newly created Compute instances for automation. Adding a user's key here does **not** grant SSH access to their Fleet directory account.
- **Platform key** (key whose `purposes` contains `platform`): its private half stays inside the platform. Never offer it to users.

## Fleet Machine Login

- Always sign in as the person's own directory account, **never as `root`**.
- Look up the directory `username` with `fleet/list-directory-accounts` (filtered by `user_id` or `keyword`). That username is the same across every Fleet machine (`ssh <username>@<address>`, home directory `/home/<uid>`).
- The user needs `fleet:machines.login` on the machine (web console: `{{console_url}}` → Fleet → Machines → Members). Passwordless `sudo` requires `fleet:machines.admin`; otherwise `sudo` requests await approval in the web console.
- Never append keys to `/root/.ssh/authorized_keys`, never hand out or reset `root` passwords, and never edit the Fleet agent or `sshd` drop-ins to force a login to work. If login fails, report what the live configuration/logs show.

## Non-Fleet Compute Instance Login

- Only the image's default account (`login_username` from `compute/get-instance`) is available; it accepts project SSH keys and the creating member's account keys.
- `compute/reset-instance-password` resets `login_username`'s password, never `root`'s.
- Testing SSH from an instance to its own public IP never leaves the host and does not prove external reachability.
