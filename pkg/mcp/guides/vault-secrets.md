# Passwords, Credentials, and Project Vault (MCP)

External MCP clients do **not** render console-internal `leaflow://` URIs or browser secret-input cards. Never emit `leaflow://` links; use real HTTPS web console URLs (`{{console_url}}`) or concrete `leaflow` CLI commands instead.

## Core Security Rules

1. **Keep plaintext out of chat and model context.**
   - Never ask the user to paste passwords, API keys, private keys, or 2FA/TOTP seeds or QR codes into chat.
   - To add or rotate a secret, direct the user to the web console (`{{console_url}}` → Project Settings → Vault) or have them run `leaflow vault create-*` in their own terminal, then use `vault/list-secrets` (or the secret's `id` UUID they provide).
2. **Zero-decrypt discovery and live TOTP.**
   - Inspect secrets safely with `vault/list-secrets`, `vault/get-secret`, and typed `vault/get-*` operations (`get-login`, `get-basic-auth`, `get-api-key`, `get-kv-secret`, `get-ssh-key`, `get-tls-certificate`, `get-docker-registry`, `get-secure-note`).
   - For 2FA verification codes on `login` secrets with `has_totp: true`, call `vault/generate-login-totp` instead of revealing the TOTP seed.
3. **Avoid calling `vault/reveal-*` directly.**
   - Direct `vault/reveal-*` replies enter the model context window and upstream LLM logs. Do not call `vault/reveal-*` unless the user explicitly asks to see a specific secret's plaintext.
   - To consume a Vault secret on a Fleet machine without exposing it to the model, use `secret_env` on `fleet/run-machine-command` (below).
   - For local shell commands on the user's own machine, prefer piping `leaflow vault reveal-* -o json` into stdin or a `umask 077` temporary file rather than reading the plaintext into chat.

## Injecting Vault Secrets into Fleet Commands (`secret_env`)

On foreground `fleet/run-machine-command` calls (`background` omitted or `false`), pass top-level `secret_env` mapping POSIX environment variable names to `"<secret_id>#<field>"` (or `"<secret_id>"` for single-value default fields), where `<secret_id>` is the secret's UUID from `vault/list-secrets`:

```json
{
  "machineId": "<machine-id>",
  "secret_env": {
    "REGISTRY_HOST": "<secret-uuid>#server",
    "REGISTRY_USER": "<secret-uuid>#username",
    "REGISTRY_PASS": "<secret-uuid>#password"
  },
  "body": {
    "command": "printf '%s' \"$REGISTRY_PASS\" | docker login \"$REGISTRY_HOST\" -u \"$REGISTRY_USER\" --password-stdin"
  }
}
```

The MCP server resolves each binding directly from Vault, injects POSIX single-quoted `export` statements before `command`, scrubs resolved values from memory immediately, and automatically redacts raw, trimmed, Base64, URL-encoded, and multi-line key material from `stdout`, `stderr`, and errors before returning to the model.

### Supported Field Names by Secret Type

- `login`: `username`, `password`, `totp` (seed), `totp_code` (live TOTP via `generate-login-totp`), or any custom key in `fields`
- `basic_auth`: `username`, `password`
- `api_key`: `token` (default if `#field` omitted), `provider`, or any custom key in `fields`
- `kv_secret`: any key in `data` (`<secret_id>#<key>`)
- `ssh_key`: `private_key` (default; alias `ssh-privatekey`), `passphrase`, `public_key`
- `tls_certificate`: `certificate` (alias `tls.crt`), `private_key` (alias `tls.key`), `ca_certificate` (alias `ca.crt`)
- `docker_registry`: `server`, `username`, `password`, `email`, `dockerconfigjson` (alias `.dockerconfigjson`)
- `secure_note`: `content` (default if `#field` omitted)

### Rules for `secret_env`

- Foreground only (`background: true` is rejected so secrets never persist in unredacted background logs).
- Dangerous loader/shell variables (`PATH`, `IFS`, `HOME`, `SHELL`, `USER`, `LD_PRELOAD`, `LD_LIBRARY_PATH`, `DYLD_INSERT_LIBRARIES`, `BASH_ENV`, `NODE_OPTIONS`, etc.) are blocked.
- Never `echo "$VAR"` or dump `env`. If a tool strictly requires a file (for example an SSH key or TLS cert), create a temp file with `umask 077`, `mktemp`, and `trap 'rm -f ...' EXIT` inside the same command.
- Note on sealed secrets: `secret_env` in the CLI MCP server uses Vault's tenant reveal API (except `totp_code`, which uses `generate-login-totp`), so `revealable: false` secrets cannot be resolved via client-side `secret_env`.
