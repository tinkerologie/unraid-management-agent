# Route persistent system time and SSH configuration through emhttpd

Decision recorded 2026-12-29 (#420, #421).

On Unraid OS, `emhttpd` is the authoritative owner of both live runtime state (`/var/local/emhttp/var.ini`)
and persisted boot configuration (`/boot/config/ident.cfg`), as well as the operating-system side effects
associated with time, NTP, and SSH configuration (`/etc/localtime`, NTP daemon configuration, system clock
updates, `sshd` port configuration, and service reloads). Editing `ident.cfg` directly and invoking
`/etc/rc.d/rc.ntpd` or `/etc/rc.d/rc.sshd` leaves `var.ini` stale until reboot, bypasses Unraid's WebGUI
state synchronization, and risks subsequent WebGUI saves overwriting changes made by the Management Agent.

All persistent service configuration writes for system time/NTP (`PUT /api/v1/settings/time`,
`setDateTime=apply`) and SSH access (`PUT /api/v1/settings/ssh`, `changePorts=Apply`) route through a
context-aware form-encoded `POST http://localhost/update` client over `/var/run/emhttpd.socket`. Each
submission attaches the runtime `csrf_token` read from `var.ini` without logging or exposing the token,
reads responses through a bounded reader, and treats either a non-2xx HTTP status or a non-empty trimmed
response body as an upstream `emhttpd` error (`502 Bad Gateway`). A missing socket, unreadable `var.ini`,
or missing `csrf_token` surfaces a distinct unavailability error (`503 Service Unavailable`). All settings
mutations share a single in-process mutex so concurrent time and SSH updates cannot race on `var.ini` or
`ident.cfg`.

Before submitting any form update to `emhttpd`, the controller validates all inputs strictly: timezones are
checked against Unraid's loaded `timezones.key` allowlist when present (falling back to safe IANA location
validation only when the table is absent, while always rejecting path traversal, whitespace, and `"Local"`
and preserving an already-configured `"custom"` timezone when omitted), NTP server slots are capped at four
validated hostnames/IPs up to 40 characters (with `pool.ntp.org` fallback in slot 1 when enabling NTP with
all empty slots), and manual timestamps require exact `YYYY-MM-DD HH:mm:ss` calendar values. When a
timezone changes, Unraid's `ResetTZ.php` watcher hook runs best-effort without failing the update. For SSH
updates, the controller additionally requires a complete Management Access baseline from `var.ini`
(failing closed with `503` when a field is missing or invalid; an empty web or Telnet port is sent back
unchanged and counts as Unraid's default 80, 443 or 23), rejects collisions against the HTTP and
HTTPS ports (whatever `USE_SSL` says), an enabled Telnet port, the Management Agent's own port, and, when
the port changes or SSH is being enabled, any port another service already listens on (`409 Conflict`),
and recovers from mid-apply socket disconnects only when post-apply `var.ini` polling confirms the
requested `USE_SSH` and `PORTSSH` took effect (`502 Bad Gateway` otherwise).

After `emhttpd` accepts an update, the controller briefly polls `var.ini` (up to ~2.5s) to confirm runtime
state convergence. `var.ini` does not show whether the clock was set, so a requested manual time is also
checked against the system clock (`502 Bad Gateway` if it did not change). The controller then immediately
invalidates and refreshes the cached network services snapshot so monitoring endpoints and metrics reflect
the new state without waiting for the 30-second cache TTL. REST write endpoints enforce ADR 0005 network
write lock and API token middleware, while MCP write tools require explicit `confirm=true` and respect MCP
read-only mode and per-tool policies (with SSH updates additionally marked destructive). Transient service
actions (`POST /api/v1/services/{name}/{action}`) remain separate from persistent service configuration.

## Consequences

- Live runtime state (`var.ini`), boot configuration (`ident.cfg`), and OS daemon state stay synchronized
  across both immediate operation and reboots.
- Persistent system time and SSH writes require a running `emhttpd` daemon and readable `var.ini` with a
  valid `csrf_token`; when unavailable, callers receive `503 Service Unavailable` rather than a partial
  boot-config-only mutation.
- Identity metadata patching (`POST /api/v1/settings/system`) remains cleanly separated from `emhttpd`-owned
  persistent service configuration.

## Considered options

- **Direct `ident.cfg` patching plus `/etc/rc.d/rc.*` scripts:** Rejected because `var.ini` drifts out of
  sync with disk, OS side effects such as `/etc/localtime` and WebGUI clock watchers are missed, and later
  WebGUI saves can overwrite the agent's edits.
- **Query-string `GET /update.htm` helper:** Rejected because live Unraid `emhttpd` form handlers
  (`DateTime.page`, `ManagementAccess.page`, `emcmd`) expect form-encoded `POST /update` requests and treat
  any non-empty response body as an error.
- **Optimistically ignoring socket disconnects on `changePorts=Apply`:** Rejected because masking genuine
  failures as success is unsafe; verification polling against `var.ini` is required before returning `200`.

## Evidence

- [emhttpd form-POST Unix-socket client](../../daemon/lib/emhttp.go)
- [System settings controller and shared mutation lock](../../daemon/services/controllers/system_settings.go)
- [System settings REST handlers](../../daemon/services/api/handlers_system_settings.go)
- [Network write access and MCP tool policy (ADR 0005)](0005-separate-network-write-access-and-mcp-tool-policy.md)
- [Domain terminology (Persistent service configuration vs Transient service action)](../../GLOSSARY.md)
