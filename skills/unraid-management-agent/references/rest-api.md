# REST API (for non-MCP clients)

For clients that cannot speak MCP (ChatGPT Custom GPTs, shell scripts, other
integrations). MCP-capable agents should prefer the tools in `mcp-tools.md`.

- **Base path:** `http://<unraid-ip>:8043/api/v1`
- **Auth:** optional by default (trusted LAN / VPN; writes locked until a token is configured). Supports legacy `API_TOKEN` (implicit `admin`) and managed scoped `uma_...` tokens (`read_only`, domain-scoped `operator`, `admin`).
- **Full spec:** `http://<unraid-ip>:8043/swagger/` (198 documented paths). The
  curated subset for ChatGPT Actions is in `docs/integrations/chatgpt/openapi-actions.yaml`.
- **Conventions:** Docker endpoints use the container id/name as `{id}`; VM
  endpoints use the VM name as `{name}`. Control endpoints are `POST`.

## Monitoring (GET)

| Path | Returns |
| --- | --- |
| `/health` | Liveness check (always auth-exempt) |
| `/auth/me` | Current authenticated principal (`id`, `name`, `role`, `domains`, `legacy`) |
| `/auth/tokens` | List managed API token metadata (`admin` only; `POST /auth/tokens` creates, `DELETE /auth/tokens/{id}` revokes; REST-only) |
| `/health/report` | Aggregated health report |
| `/system` | System info (CPU + state breakdown & per-package power/temp, RAM, uptime, temps) |
| `/system/boot` | Current boot device, Unraid 7.3+ internal-boot eligibility flags (`var.ini`), and non-USB candidate drive warnings |
| `/array` | Array status |
| `/disks`, `/disks/{id}`, `/disks/assignable` | All disks / one disk (SMART + kernel partitions/hardware metadata) / native `devs.ini` assignable drives |
| `/shares` | Network shares |
| `/docker`, `/docker/{id}` | Containers / one container |
| `/docker/{id}/logs`, `/docker/{id}/size`, `/docker/{id}/icon` | Container logs / size / local icon image |
| `/docker/stats`, `/docker/networks`, `/docker/updates` | Aggregate stats / networks / update status |
| `/vm`, `/vm/{id}`, `/vm/{id}/icon` | VMs / one VM / local icon image |
| `/vm/{name}/snapshots` | VM snapshots |
| `/hardware/pci`, `/hardware/usb` | Host PCI devices (IOMMU groups, VFIO binding/config, `?vfio_only=true`) / privacy-safe host USB devices (no serials) |
| `/gpu`, `/ups`, `/nut` | GPU / UPS / NUT status |
| `/network/access-urls` | Access URLs (LAN/WAN/WireGuard/mDNS/IPv6) |
| `/notifications`, `/notifications/overview`, `/notifications/warnings-and-alerts` | Notifications / counts / deduplicated unread warnings and alerts |
| `/array/parity-check/history`, `/array/parity-check/schedule` | Parity history / schedule |
| `/settings/system`, `/settings/docker`, `/settings/vm`, `/settings/disks`, `/settings/ups` | Settings & built-in `apcupsd` UPS configuration |
| `/system/flash` | USB flash drive health |
| `/system/flash/backup` | Stream a pure-Go ZIP backup of `/boot` (verified bearer `API_TOKEN` required) |
| `/user-scripts` | User Scripts list |
| `/healthchecks`, `/healthchecks/status`, `/healthchecks/history` | Health checks |

## Control (POST) — confirm destructive actions with the user first

| Path | Effect |
| --- | --- |
| `/docker/{id}/start` `/stop` `/restart` `/pause` `/unpause` | Container lifecycle |
| `/docker/{id}/update`, `/docker/update-all` | Update one / all containers |
| `/vm/{name}/start` `/stop` `/restart` `/pause` `/resume` `/hibernate` `/force-stop` | VM lifecycle |
| `/vm/{name}/snapshot`, `/vm/{name}/clone` | Create snapshot / clone VM |
| `/vm/{name}/snapshots/{snapshot_name}/restore` (POST), `…/{snapshot_name}` (DELETE) | Restore / delete snapshot ⚠️ |
| `/array/start`, `/array/stop` ⚠️ | Start / stop array |
| `/array/slots/{slot}` (PUT / DELETE) ⚠️ | Assign / unassign stopped-array Data or Parity slot via `emhttpd` (verified bearer token required; REST-only) |
| `/array/parity-check/start` `/stop` `/pause` `/resume` | Parity check control |
| `/system/reboot` ⚠️, `/system/shutdown` ⚠️ | Reboot / power off |
| `/system/flash/backup` (POST) | Atomically save a pure-Go ZIP backup of `/boot` (`0600`) under `/mnt/...` (mounted, persistent filesystem only) and return metadata + SHA-256 (verified bearer `API_TOKEN` required) |
| `/user-scripts/{name}/execute` ⚠️ | Run a user script |
| `/notifications` (POST) | Create notification (supports `if_unique`) |
| `/notifications/{id}/archive`, `/notifications/archive/all`, `/notifications/archive/batch` | Archive one / all (optional `importance`) / batch of notifications |
| `/notifications/{id}/unarchive`, `/notifications/unarchive/all`, `/notifications/unarchive/batch` | Unarchive one (`409` if an unread copy exists) / all (optional `importance`) / batch of notifications |
| `/notifications/archive` (DELETE) ⚠️ | Purge all archived `.notify` files |
| `/settings/ups` (PUT) ⚠️ | Persist built-in `apcupsd` UPS configuration (tri-state `override_ups_capacity`, transactional rollback) |

⚠️ = high-impact: confirm with the user before calling.

## Live data

Use the WebSocket at `ws://<unraid-ip>:8043/api/v1/ws` for push updates instead
of polling these GET endpoints in a loop.
