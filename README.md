# pau

`pau` (Podman Auto-Update) is a standalone Go CLI wrapper for updating systemd-managed Podman containers in parallel with live terminal progress bars.

```text
[+] Updating 4/5 · 1 up to date (4.2s)
 ⠋ jellyfin     Downloading ████████████░░░░░░░░ 42.1 MiB / 70.0 MiB   4.2s
 ✔ caddy        Updated                                                2.8s
 ✔ postgres:16  Pulled                                                 1.9s
   ✔ pg-app-a   Updated                                                3.1s
   ✔ pg-app-b   Updated                                                3.6s
```

## Platform & Requirements

* **Linux-only** for now (requires Podman and systemd); cross-platform contributions are welcome.
* **Go 1.27+** is required only if building from source; prebuilt static binaries have no runtime dependencies beyond Podman and systemd.

## Installation

### Prebuilt Static Binaries (GitHub Releases)

Download `pau-linux-amd64` or `pau-linux-arm64` and `SHA256SUMS` from [GitHub Releases](https://github.com/yegle/pau/releases):

```bash
sha256sum -c --ignore-missing SHA256SUMS
install -m 0755 pau-linux-amd64 ~/.local/bin/pau
```

### Go Install

```bash
go install github.com/yegle/pau@latest
```

### Build from Source (`Makefile`)

System-wide install:

```bash
make build && sudo make install
```

User-local install:

```bash
make build && make install PREFIX=~/.local
```

Packager / staged install (`DESTDIR`):

```bash
make build && make install DESTDIR=/tmp/stage PREFIX=/usr
```

## Quick Start (Podman Quadlet)

Enable auto-updates on your systemd-managed containers via Podman Quadlet (`AutoUpdate=registry` or `AutoUpdate=local`):

```ini
# /etc/containers/systemd/caddy.container (rootful)
# or ~/.config/containers/systemd/caddy.container (rootless)
[Container]
Image=docker.io/library/caddy:2
AutoUpdate=registry
```

Then run:

```bash
# Rootful containers (default; elevates via /usr/bin/sudo if not root)
pau

# Rootless containers
pau --rootless
```

## Privilege Model & Authfiles

* **Rootful by default**: When run as a non-root user without `--rootless`, `pau` prints a one-line notice on `stderr` (when `stdin` is a TTY) and re-execs itself via `/usr/bin/sudo`. On systems without `/usr/bin/sudo` (such as NixOS, Guix, or minimal containers), invoke `sudo pau` directly, run as root, or pass `--rootless`.
* **Rootless mode**: Pass `--rootless` or export `PAU_ROOTLESS=1` in your shell profile or `systemd --user` environment. Rootless auto-updates require an active `systemd --user` session (use `loginctl enable-linger "$USER"` for headless/unattended timers).
* **Registry authentication (`REGISTRY_AUTH_FILE` / `--authfile`)**: When auto-elevating via `sudo` without an explicit `--authfile`, `pau` forwards `REGISTRY_AUTH_FILE` as an absolute `--authfile` path so `sudo`'s `env_reset` does not drop it. On hosts with root-squashed NFS home directories or restrictive SELinux policies, place rootful authfiles in a root-readable path (e.g., `/etc/containers/auth.json` or `/root/.config/containers/auth.json`).
* **Security warning (`NOPASSWD` `sudoers`)**: Do **not** grant untrusted users unrestricted `NOPASSWD` `sudoers` rules for `pau`. Because `--podman` and `--systemctl` allow overriding executable paths, unrestricted `sudo` access to `pau` permits running arbitrary binaries as root.

## Flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--authfile` | `REGISTRY_AUTH_FILE` | Path to the registry authentication file |
| `--dry-run` | `false` | Check for pending updates via `podman auto-update --dry-run` |
| `--format` | `""` | Final report format: `table` or `json` (Go templates also allowed with `--dry-run`) |
| `--rollback` | `true` | Roll back to the previous image if a unit restart fails |
| `--tls-verify` | `true` | Require HTTPS and verify TLS certificates when pulling images |
| `--no-restart` | `false` | Only pull images; skip restarting updated systemd units |
| `--plain` | `false` | Use plain line-by-line output instead of the interactive progress UI |
| `--rootless` | `PAU_ROOTLESS` | Run as current user without elevating via `sudo` |
| `--version` | `false` | Print version and exit |
| `--podman` | `podman` | Path to the `podman` executable |
| `--systemctl` | `systemctl` | Path to the `systemctl` executable |

## Exit Codes

* `0`: Success (including `--version` and `--help`)
* `1`: Runtime, pull, restart, or elevation error
* `2`: Invalid flags, unknown `--format`, or unexpected positional arguments
* `130`: Interrupted by `SIGINT` (`Ctrl+C`) or `SIGTERM`

## Scripting & JSON Output

When `--format json` is passed, `pau` routes progress output to `stderr` and writes strictly valid JSON to `stdout` (emitting `[]` when zero containers are discovered or updated). Use `--plain` for clean headless logs, and check the exit code before parsing `stdout` (discovery/UI errors and cancellations emit no JSON):

```bash
if out=$(pau --rootless --plain --format json); then
  printf '%s\n' "$out" | jq .
fi
```

## Systemd Timer Example

For rootful containers, run directly as root in a system unit (no `sudo` needed). For rootless containers, run in a `systemd --user` unit with `--rootless` (or `Environment=PAU_ROOTLESS=1`):

```ini
# ~/.config/systemd/user/pau.service
[Unit]
Description=Podman Auto-Update (pau)

[Service]
Type=oneshot
Environment=PAU_ROOTLESS=1
ExecStart=/usr/local/bin/pau --plain
```

```ini
# ~/.config/systemd/user/pau.timer
[Unit]
Description=Run pau daily

[Timer]
OnCalendar=daily
RandomizedDelaySec=15m
Persistent=true

[Install]
WantedBy=timers.target
```

## Known Limitations

* **Shared-image deduplication**: Multiple running containers sharing the same image are pulled once under a parent image row (explicit per-container `io.containers.autoupdate.authfile` labels override the default authfile, with a `stderr` warning if distinct explicit labels conflict) and restarted sequentially per unit underneath. If a unit rolls back the shared image tag, remaining unstarted siblings referencing that image are skipped.
* **`local` policy reporting**: Containers with `AutoUpdate=local` are inspected and restarted sequentially in a background goroutine concurrently with registry pulls (without live progress bars) and appear only in the post-run summary or `--format` report when an update is attempted (updated, rolled back, or failed).
* **Running systemd containers only**: Like `podman auto-update`, `pau` only inspects running containers that carry both `io.containers.autoupdate` and `PODMAN_SYSTEMD_UNIT`.

## License

[MIT](LICENSE)
