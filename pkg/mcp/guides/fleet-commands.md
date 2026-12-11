# Running Commands on Machines (Prefer Fleet)

## Prefer Fleet over Compute Instance Commands

- **Fleet (`fleet/run-machine-command`)** is the primary way to run commands on machines. It runs as the logged-in user's own Fleet directory account (not `root`; passwordless `sudo` requires `fleet:machines.admin`). The machine must be online and advertise command capability.
- **Legacy Cloud Instance Commands (`compute/run-instance-command`)** are being retired. They run over SSH with the project's key (requiring a running instance, public IP, and inbound TCP 22). If an instance is enrolled and online in Fleet, always use `fleet/run-machine-command` instead. On instances without Fleet, let the user know they should enroll/migrate to Fleet (requires outbound internet via an elastic IP or project NAT).

## Command Execution Rules

1. **No standard input (non-interactive only).** Always pass `-y`, `DEBIAN_FRONTEND=noninteractive`, or pipe input explicitly. Read files with `cat`/`tail -n`; avoid interactive pagers or editors.
2. **Timeouts & long-running jobs.**
   - Foreground `fleet/run-machine-command` allows `timeout_seconds` from 1 to 300 (default 60).
   - For long jobs (builds, installs, migrations, downloads), pass `background: true` instead of manual `nohup` wrappers. Fleet returns a `command` record with `command_id`.
   - Inspect background jobs with `fleet/list-machine-commands`, `fleet/get-machine-command`, and `fleet/read-machine-command-output` (`tail_lines`, `start_line`/`max_lines`, or `offset`/`max_bytes`), and terminate them with `fleet/stop-machine-command`.
   - Do not poll in a tight loop. Background command records are per-boot in memory: if `command_id` is not found, check `uptime -s` and target files first.
3. **Output size.** Each stream is capped at 1 MiB and truncated beyond that. Redirect verbose logs to a file and inspect bounded slices (`tail -n`). This MCP server automatically decodes Base64 UTF-8 output from `fleet/run-machine-command` and `fleet/read-machine-command-output`.
4. **Vault secrets (`secret_env`).** Never put passwords, API keys, or tokens into `command` strings or shell arguments (`ps` exposes arguments and commands enter history). Pass `secret_env` on foreground `fleet/run-machine-command` calls (for example `{"PGPASSWORD": "<secret_id>#password"}`) and reference `"$PGPASSWORD"` inside `command` — see `guide://leaflow/vault-secrets`.
5. **Never alter platform components.** Do not modify the Fleet agent, its systemd unit, or its `sshd` drop-in files to work around an error; report what looks broken instead.
6. **GUI apps & native machine tools.** Inspect native tools advertised by a Fleet machine with `fleet/list-tools` and call them with `fleet/call-tool` (such as `computer.*` desktop actions). Never launch GUI applications via shell `nohup`/`setsid` or drive GUIs with `xdotool`/`pyautogui`.
