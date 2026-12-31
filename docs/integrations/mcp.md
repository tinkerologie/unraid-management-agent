# Model Context Protocol (MCP) Integration

> **Status: Production-Ready (GA)** — Built on the
> [official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) v1.8.0
> with stateful Streamable HTTP through `2025-11-25` at `/mcp`.
> The sessionless endpoint at `/mcp-stateless` also supports `2026-07-28` and `server/discover`.

The agent serves [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) by default.
The daemon serves MCP and REST from the same HTTP server.

## Connect with an MCP connect URL

Use the Connect URL if your client accepts a server URL without custom headers:

1. Open **Settings → Utilities → Unraid Management Agent**.
2. Scroll to **AI Agent Access (MCP)**.
3. If **Connect URL(s)** has no direct access URL, click **Generate** next to **MCP Connect Secret**.
4. If you generated a secret, click **Apply**.
5. Under **Connect URL(s)**, click **Copy** next to the direct access URL.

The URL includes the secret in its path:

```text
http://<unraid-ip>:8043/mcp/<connect-secret>
```

Use the copied URL in your client's configuration. For Claude Code, use this command:

```bash
# Claude Code (one command)
claude mcp add --transport http unraid "http://<unraid-ip>:8043/mcp/<connect-secret>"
```

- **No custom headers required**: Works in clients that only accept a single server URL.
- **Log redaction.** The agent records `/mcp/<redacted>` in place of the secret path in its logs and diagnostics bundles.
- **Revocation**: Clicking **Regenerate** or **Clear** takes effect after clicking **Apply** and restarting the daemon. The old URL then returns `404 Not Found`.

## ChatGPT through Secure MCP Tunnel

### Configure the agent

1. Open **Settings → Utilities → Unraid Management Agent**.
2. Under **Endpoints**, turn on **MCP endpoint**.
3. For monitoring-only access, turn on **Read-Only Mode**.
4. Click **Apply**.

> [!CAUTION]
> Before you apply a token, prepare to update clients that use protected endpoints without one.
> **Apply** restarts a running service. Clients without the bearer header can then receive HTTP 401.
> An API token disables the network write lock. Set **Read-Only Mode** or tool policies first to preserve MCP write restrictions.

If the agent has no token, [set an API token](../../README.md#set-an-api-token) after you apply the required MCP tool restrictions.
The existing MCP connect URL still uses its path secret.

### Configure the tunnel

Use the [OpenAI Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels) to create a tunnel.

1. Set the private upstream URL to the agent's `/mcp-stateless` endpoint.
2. Set `UNRAID_MCP_AUTHORIZATION` to `Bearer <agent-api-token>` in the tunnel client's secret environment.
3. Set `MCP_EXTRA_HEADERS` to `Authorization: env:UNRAID_MCP_AUTHORIZATION`.
4. Start the tunnel client.

The [tunnel client header settings](https://github.com/openai/tunnel-client/blob/master/docs/configuration.md) describe secret references.

### Connect from ChatGPT

1. Add a custom MCP server with **Tunnel** as the connection type.
2. Select the configured tunnel.
3. Make sure that ChatGPT lists the tools.
4. Call `get_system_info` to verify read access.

This endpoint has no connect-secret URL.

The stateless endpoint uses the same MCP read-only mode, tool policies, and network write lock as `/mcp`.
It accepts MCP requests via POST without a `Mcp-Session-Id`. GET and DELETE return `405 Method Not Allowed`.
Server-to-client requests are unavailable on this transport.

## Overview

MCP is an open protocol that standardizes how AI applications can securely connect to external data sources and services. With MCP support, you can:

- **Monitor** your Unraid server using natural language queries
- **Control** Docker containers, VMs, and the array through AI assistants
- **Analyze** disk health, system performance, and troubleshoot issues
- **Automate** routine tasks with AI-powered workflows

> **Related integrations:**
>
> - **Claude (skill):** install the [Agent Skill](claude/README.md) so Claude
>   knows how to use these tools effectively — works in Claude Code, Claude
>   Desktop, claude.ai, Cursor, Copilot, and Gemini CLI.
> - **ChatGPT Custom GPTs:** See the [REST Actions guide](chatgpt/README.md).
> - See the [integrations index](README.md) for all options (MQTT, Home
>   Assistant, Grafana, …) and the [MCP Onboarding Design Doc](../design/mcp-onboarding.md).

## Transports

| Transport                 | Endpoint or command                 | Use                                                             |
| ------------------------- | ----------------------------------- | --------------------------------------------------------------- |
| Stateful Streamable HTTP  | `/mcp` or `/mcp/<connect-secret>`   | Clients that use MCP sessions                                   |
| Stateless Streamable HTTP | `/mcp-stateless`                    | ChatGPT through Secure MCP Tunnel and other sessionless clients |
| STDIO                     | `unraid-management-agent mcp-stdio` | Clients that run on the Unraid server                           |

### Authentication Options

The network write lock blocks MCP write tools on all HTTP routes when no API token is set.
The lock permits MCP read tools. Local MCP through STDIO operates outside the network write lock.
The setting `ALLOW_UNAUTHENTICATED_WRITES` disables the lock.
See [Authentication](../guides/configuration.md#authentication).

When you set `API_TOKEN`, use the method for your MCP route.

#### Option 1: Single-URL Connect Secret (`/mcp/<connect-secret>`) — Recommended

Set `MCP_CONNECT_SECRET` in the Unraid web UI or environment. Use 32 to 256 characters from `[A-Za-z0-9_-]`.

The agent checks the secret in the URL. An unknown `/mcp/<other>` path returns `404 Not Found`.
When you set an API token, both `/mcp` and `/mcp-stateless` require its bearer header.

> [!WARNING]
> Keep the MCP connect URL private.
> A client or proxy can record the secret in its configuration or logs.
> Use HTTPS for remote connections. HTTP sends the secret in cleartext.

The connect secret grants access only to its MCP URL. Enable **Read-Only Mode** to block MCP write tools.
Use tool policies to set access for individual tools.

All MCP HTTP routes return `404 Not Found` when `mcp_enabled` is false. See
[Endpoint toggles](../guides/configuration.md#endpoint-toggles-rest-only-mode).

#### Option 2: Standard Bearer Token Header (`Authorization: Bearer <token>`)

Clients can send `Authorization: Bearer <token>` — using either the legacy `API_TOKEN` or a scoped managed API token (`uma_...`) — to `/mcp` or `/mcp-stateless`.
This example uses the stateful route:

```json
{
  "url": "http://your-unraid-ip:8043/mcp",
  "headers": {
    "Authorization": "Bearer your-generated-token"
  }
}
```

##### Scoped Token Enforcement over HTTP MCP

When an HTTP MCP client authenticates with a managed scoped token (`/mcp` or `/mcp-stateless`), the MCP server enforces the token's role and optional domain allowlist per message alongside global MCP read-only mode, the dynamic network write lock, and per-tool policies (composed as the **most-restrictive intersection**):

- **`read_only` tokens:** `tools/list` filters out all write and admin tools, and `get_user_script` (retaining monitoring tools plus the dual-mode `system_health_report` and `run_runbook` tools for read/dry-run use). `tools/call` rejects write/admin tools and rejects `confirm=true` action execution in `system_health_report` and `run_runbook` with a permission error — even if a per-tool policy is set to `allow`.
- **`operator` tokens:** `tools/list` and `tools/call` enforce the token's optional `domains` allowlist (empty = all 15 canonical operator domains; non-empty = only matching domains; confirmed `system_health_report` and `run_runbook` execution requires the target action or runbook's canonical domain — e.g. `docker` or `vm` — or `system` when no specific domain applies). Delegated automation tools also enforce target domain scopes (failing closed to `admin` for unknown actions/tools): alert `action://` channels in `create_alert_rule`/`enable_alert_template` require `docker` or `vm`, watchdog `on_fail` actions (e.g. `restart_container:*`) in `create_health_check`/`run_health_check` require `docker`, and embedded agent tools (`agent_start_session`, `agent_send_message`, `agent_approve_action`, `agent_confirm_preference`) bind and enforce the caller's token scope for every mutating agent tool and `auto_approve_tool` preference. `operator` tokens are always blocked from `admin`-only MCP tools (`install_plugin`, `update_plugin`, `update_all_plugins`, `remove_plugin`, `cancel_plugin_operation`, and `backup_flash_drive`).
- **`admin` tokens and legacy `API_TOKEN`:** Retain full access to all registered MCP tools, still subject to global `--read-only` mode and per-tool policies (`hidden`, `read_only`, `ask`, `allow`).
- **`MCP_CONNECT_SECRET` (`/mcp/<secret>`):** Continues working per ADR 0005 on its MCP path only (never accepted on REST `/api/v1/*`) and respects global read-only mode and per-tool policies.
- **No token-CRUD MCP tools:** Creating, listing, and revoking API tokens is strictly **REST-only** (`/api/v1/auth/tokens*`); zero MCP tools exist for API token management.
- **Dynamic network write lock & mDNS auth advertisement:** Creating, revoking, or expiring managed tokens updates both the HTTP MCP network write lock and the mDNS `mcp_auth=bearer|none` TXT record dynamically without restarting the daemon.

For stdio-only clients (such as Claude Desktop without native remote URL config), `mcp-remote` can connect to either `/mcp/<connect-secret>` or `/mcp` with `--header`:

```json
{
  "command": "npx",
  "args": ["-y", "mcp-remote", "http://your-unraid-ip:8043/mcp/<connect-secret>"]
}
```

The STDIO transport (`mcp-stdio`) does not go through the HTTP server, so no token is needed and local-admin access is preserved per ADR 0005 (still governed by `--read-only` and per-tool policies).

## Available Tools (163 total)

### System Monitoring Tools

| Tool                      | Description                                                                                                           |
| ------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `get_system_info`         | System information including hostname, CPU (with state breakdown & per-package power/temp), RAM, temps, and uptime    |
| `run_self_test`           | OS-resilience self-test: Unraid version, overall data-source health, capabilities, per-subsystem status               |
| `get_array_status`        | Array state, capacity, parity information, and disk assignments                                                       |
| `get_hardware_info`       | Motherboard, CPU, and memory details from DMI/SMBIOS                                                                  |
| `get_pci_devices`         | Host PCI devices from sysfs with IOMMU groups, active driver, VFIO status (`vfio_only` filter), and `lspci` names     |
| `get_usb_devices`         | Attached host USB devices from sysfs enriched with `lsusb` descriptions (USB serial numbers excluded for privacy)     |
| `get_boot_info`           | Current boot device, Unraid 7.3+ internal-boot eligibility flags from `var.ini`, and non-USB candidate drive warnings |
| `get_registration`        | Unraid license and registration information                                                                           |
| `get_health_status`       | Overall system health status                                                                                          |
| `get_diagnostic_summary`  | Comprehensive diagnostic summary including all subsystems                                                             |
| `get_network_access_urls` | All available access URLs (LAN, WAN, mDNS, IPv6)                                                                      |

#### Disk counts in health summaries

`get_health_status` puts each disk in one of these counts:

- `healthy_disks`: The native status is `DISK_OK` and the SMART status is `PASSED`.
  The temperature is not above 50 °C.
- `warning_disks`: The native status is set and is not `DISK_OK`, or the SMART status is set and is not
  `PASSED` or `UNKNOWN`. A current pre-fail SMART attribute (`smart_exit_status` bit 4) or a temperature
  above 50 °C also puts the disk in this count. Historic SMART exit bits do not.
- `unknown_disks`: The SMART status is `UNKNOWN` or empty, or the native status is empty, and no warning
  condition applies. A disk in standby is usually in this count.

A warning condition takes precedence over an unknown reading.

The counts do not include the flash device, the Docker vDisk, the log filesystem and vacant slots.
A vacant slot has a native status that starts with `DISK_NP`, and it has no device and no ID.
Thus, the sum of the counts can be less than the number of disk entries.

`get_diagnostic_summary` uses the same rules. Its `disk_issues` list contains only the disks in `warning_disks`.

### Disk & Storage Tools

| Tool                     | Description                                                                                                                                                                    |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `list_disks`             | All disks with health status, SMART data, and kernel-only metadata (`firmware_revision`, `interface_type`, `bytes_per_sector`, `partitions`)                                   |
| `get_disk_info`          | Detailed information about a specific disk including SMART data and kernel-only hardware/partition metadata                                                                    |
| `get_assignable_disks`   | Physical drives reported in Unraid's native `devs.ini` as eligible for array or pool slot assignment (enriched with kernel-only `lsblk` metadata without waking standby disks) |
| `list_shares`            | All network shares with settings and usage                                                                                                                                     |
| `get_share_config`       | Detailed configuration for a specific share                                                                                                                                    |
| `get_unassigned_devices` | Unassigned devices (non-array disks, USB drives)                                                                                                                               |
| `get_disk_settings`      | Disk configuration settings                                                                                                                                                    |

> **Note:** Array slot assignment (`PUT`/`DELETE /api/v1/array/slots/{slot}`) is intentionally guarded and **REST-only** (requiring a verified bearer API token even when `ALLOW_UNAUTHENTICATED_WRITES=true`); no array slot-assignment write tool is exposed over MCP.

### ZFS Tools

| Tool                | Description                                     |
| ------------------- | ----------------------------------------------- |
| `get_zfs_pools`     | ZFS pool information and health status          |
| `get_zfs_datasets`  | ZFS dataset information including quotas/usage  |
| `get_zfs_snapshots` | ZFS snapshot information for all pools/datasets |
| `get_zfs_arc_stats` | ZFS ARC (cache) statistics including hit ratio  |

### Docker Tools

| Tool                        | Description                                                                                                                                                                                                                                                                                                    |
| --------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_containers`           | Docker containers, optionally filtered by state or `compose_project`, or grouped via `group_by_compose` (includes update status, autostart order/wait, local Tailscale status, native DockerMan template metadata, `managed_by`/`is_orphaned`, and Compose labels)                                             |
| `list_compose_projects`     | Group Docker containers by their label-derived Compose project (`com.docker.compose.*`) with standalone container count (read-only)                                                                                                                                                                            |
| `get_container_info`        | Detailed information about a specific container (includes update status, autostart order/wait, local Tailscale status, native template metadata, and `managed_by`/`is_orphaned`)                                                                                                                               |
| `get_container_config`      | Live inspected container configuration (`security`, `image_info`, `health`, `env`, `labels`, `cmd`, `entrypoint`, normalized `mounts`, `networks`, `restart_policy`, `healthcheck`), redacting secret-like env vars unless `include_secrets: true`, which needs the admin role with a scoped token (read-only) |
| `get_container_logs`        | Container stdout/stderr logs supporting legacy `tail` mode and forward-window pagination (`until`, `contains`, `limit`, `cursor`)                                                                                                                                                                              |
| `search_containers`         | Search containers by name or state                                                                                                                                                                                                                                                                             |
| `get_docker_settings`       | Docker daemon configuration settings                                                                                                                                                                                                                                                                           |
| `check_container_updates`   | Synchronous on-demand check of all containers for available image updates                                                                                                                                                                                                                                      |
| `check_container_update`    | Synchronous on-demand check of a specific container for an image update                                                                                                                                                                                                                                        |
| `refresh_container_updates` | Force an immediate registry digest re-check for all containers and publish the result (updates cache, WebSocket, and alerts)                                                                                                                                                                                   |
| `get_container_size`        | Get disk usage of a container (`size_rw_bytes`, `size_root_fs_bytes`, `image_size_bytes`, and nullable `size_log_bytes` summing primary + rotated log files on local Docker sockets)                                                                                                                           |
| `list_docker_networks`      | List all Docker networks with driver, scope, IPAM subnet/gateway, and connected container names (read-only)                                                                                                                                                                                                    |

> **Update status fields:** `list_containers` and `get_container_info` now include the following fields populated from the cached update check results:
>
> | Field              | Values                                        | Description                                   |
> | ------------------ | --------------------------------------------- | --------------------------------------------- |
> | `update_status`    | `up_to_date`, `update_available`, `unknown`   | Human-readable update state for the container |
> | `update_available` | `true` / `false`                              | Whether a newer image digest is available     |
> | `update_checked`   | RFC 3339 timestamp (omitted if never checked) | When the update check was last performed      |
>
> Use `refresh_container_updates` to force a fresh registry check and push results to the cache, WebSocket hub, and alerting engine. Use `check_container_updates` / `check_container_update` for synchronous on-demand checks that return results directly without publishing.

After a container is recreated, use its name as `container_id` in `get_container_info`
to get the current Docker ID. A Docker Manager container can include `catalog_link`, the public
link saved in its native Unraid user template. When the field is absent, the origin is unknown.
Ordinary removal keeps the template and appdata for **Apps → Previous Apps**.

### Community Applications Tools

| Tool                                | Arguments                                                                   | Description                                                             |
| ----------------------------------- | --------------------------------------------------------------------------- | ----------------------------------------------------------------------- |
| `search_community_applications`     | Optional `query` string                                                     | Find Docker listings in the host’s filtered CA catalog.                 |
| `inspect_community_application`     | `reference` string from search                                              | Read the exact variant’s editable fields and known blockers.            |
| `prepare_community_app_install`     | `reference` and optional `name`, `network`, `ports`, `paths`, `environment` | Preview an exact Docker install and receive a 15-minute approval token. |
| `confirm_community_app_install`     | `plan_id`, `approval_token`, and `confirm` when policy requires             | Confirm the operator-approved preview and return the durable attempt.   |
| `get_community_app_install_attempt` | `attempt_id` from confirmation                                              | Read progress or the redacted terminal result.                          |

Search and inspection are read-only. Search returns up to 100 listings and a total match count. A successful
search with no matches returns an empty `listings` array. An unavailable catalog returns a tool
error with code `catalog_unavailable`. Open the Unraid Apps tab to load the cache, then retry.
`catalog_unsupported` identifies an unsupported build or layout. When a template is withdrawn or
hidden, inspection returns `listing_unavailable`. Search again to select a visible listing.

Inspection shows environment variable names with flags for the presence of values or defaults.
The values and defaults are redacted. If `onboarding_accepted` is false, accept the CA warning in
the Unraid Apps tab before planning an installation.
Preparation uses Streamable HTTP MCP with a valid API bearer token or the configured MCP
connect-secret URL. Supply credentials on every request, including within an established session.
Ordinary network write access and MCP tool policy also apply. When the prepare tool policy is
`ask`, obtain operator consent and set `confirm: true` to prepare the preview. Present the exact
result for separate install approval. The preparation arguments and response match the REST
contract. To prepare from an MCP client using STDIO, connect that client over Streamable HTTP.

Use a direct local disk or pool path for appdata. Its ancestors must be root-owned and writable
only by root. If the preview reports `unprotected_mount_source`, override the mount with a
protected path. If it reports `exposed_mount_parent`, choose a path outside writable ancestor
binds. See the [REST preparation contract](../api/rest-api.md#post-community-applicationsinstall-plans).

After the operator approves the preview, confirm using the exact `plan_id` and `approval_token`.
Confirmation requires the same authenticated write access as preparation. The confirmation tool
also requires `confirm: true` when its policy is `ask`. Every policy that allows confirmation still
requires the exact approval token.

Use the returned `attempt_id` to check status. The installation continues across request disconnects,
and any MCP session can call the read-only status tool under the normal read policy. If a response is
lost, resend the exact confirmation to recover the original attempt ID. Prepare and approve a
fresh plan after a failed installation. After a daemon restart, poll the same attempt ID. If the
attempt is awaiting verification, check that Docker and the Unraid flash are available.
For `container_create_unverified` or `container_start_unverified`, check Docker Manager and keep
polling while the attempt's name is reserved. A host reboot lets recovery settle unresolved
requests while retaining any existing container and template for inspection. For
`started_template_missing`, use the returned container ID to find the
preserved container and restore the native template if needed. A failed attempt can include a
Docker ID or template basename in `cleanup_details` for
operator review. Success means Docker started the approved container and the agent saved its
native Unraid user template. Verify application readiness separately.

[Supported CA builds and response fields](../api/rest-api.md#community-applications)

### VM Tools

| Tool                | Description                              |
| ------------------- | ---------------------------------------- |
| `list_vms`          | Virtual machines, optionally filtered    |
| `get_vm_info`       | Detailed information about a specific VM |
| `search_vms`        | Search VMs by name or state              |
| `get_vm_settings`   | VM manager configuration settings        |
| `list_vm_snapshots` | List snapshots for a specific VM         |

### Network & UPS Tools

| Tool               | Description                                                                                        |
| ------------------ | -------------------------------------------------------------------------------------------------- |
| `get_network_info` | Network interfaces with IPs and traffic stats                                                      |
| `get_ups_status`   | UPS battery level, load, and runtime                                                               |
| `get_ups_config`   | Built-in `apcupsd` UPS configuration (`dynamix.apcupsd.cfg` + `apcupsd.conf`) & live running state |
| `get_nut_status`   | Detailed NUT (Network UPS Tools) status/metrics                                                    |
| `get_gpu_metrics`  | GPU utilization, temperature, and memory                                                           |

### Notifications & Logs Tools

| Tool                            | Description                                                                                                                     |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------------------- |
| `get_notifications`             | System notifications, alerts, and warnings                                                                                      |
| `get_notifications_overview`    | Summary counts of notifications by type                                                                                         |
| `get_warnings_and_alerts`       | Deduplicated unread warning and alert notifications ordered newest-first with optional `limit` (1–200, default 50)              |
| `create_notification`           | Create a system notification (`title`, `importance`, optional `subject`/`description`/`link`, and `if_unique`)                  |
| `archive_notifications`         | Archive unread notifications by `ids` (1–200) or `all: true` (optional `importance`; requires `confirm: true` when `all: true`) |
| `unarchive_notifications`       | Unarchive archived notifications by `ids` (1–200) or `all: true` (skips live unread copies; `confirm: true` on all)             |
| `delete_archived_notifications` | Permanently purge all archived `.notify` files while preserving the directory/non-`.notify` files (`confirm: true`)             |
| `list_log_files`                | List available log files                                                                                                        |
| `get_log_content`               | Retrieve content from a specific log file                                                                                       |
| `get_syslog`                    | System log entries with optional line limit                                                                                     |
| `get_docker_log`                | Docker daemon log entries                                                                                                       |

### Collector Management Tools

| Tool                   | Description                               |
| ---------------------- | ----------------------------------------- |
| `list_collectors`      | List all data collectors and their status |
| `get_collector_status` | Get status of a specific collector        |

`run_self_test` includes the detected hardware classes (`hardware.nic_optics`,
`hardware.storage_topology`, `hardware.gpu`, `hardware.ups`, `hardware.nut`,
`hardware.zfs`, `hardware.fan_control`) with a `state` and a `detail` reason
(see [Hardware Auto-Detection](../guides/configuration.md#hardware-auto-detection)).
Collector status includes `hardware_gated: true` while a hardware-dependent
collector follows detection (off while its hardware is absent) and `auto: true`
in automatic mode. Using `collector_action` or `update_collector_interval` on
such a collector takes it out of hardware control until the agent restarts. The tool
list does not change with detected hardware: tools for absent hardware stay
listed and report that no data is available.

### Plugin Tools

| Tool                      | Description                                                                                                                                           |
| ------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------- |
| `check_plugin_updates`    | Return cached installable plugin updates (read-only)                                                                                                  |
| `refresh_plugin_updates`  | Refresh native update metadata and publish installable plugin updates                                                                                 |
| `list_plugin_operations`  | List active and recently completed in-memory plugin lifecycle operations, newest first (read-only)                                                    |
| `get_plugin_operation`    | Inspect status, bounded output lines, timestamps, and batch results for one plugin operation by `id` or `operation_id` (read-only)                    |
| `install_plugin`          | Validate an HTTPS `.plg` URL and start an async plugin install (`forced: true` to reinstall; requires verified HTTP credential + `confirm: true`)     |
| `update_plugin`           | Start an async update, checking for a new version first (`force: true` overrides validation blocks only; verified HTTP cred + `confirm: true`)        |
| `update_all_plugins`      | Sequentially update all plugins with `update_available` in one async op, skipping protected/blocked ones (verified HTTP cred + `confirm: true`)       |
| `remove_plugin`           | Start an async removal, not cancellable once running (refuses protected plugins; requires verified HTTP credential + `confirm: true`)                 |
| `cancel_plugin_operation` | Cancel a plugin operation by `id` or `operation_id` and terminate its process group; a running removal is refused (requires verified HTTP credential) |

> **Security & self-protection (ADR 0007):** All five plugin lifecycle mutation tools (`install_plugin`, `update_plugin`, `update_all_plugins`, `remove_plugin`, `cancel_plugin_operation`) require Streamable HTTP MCP with a verified credential (`API_TOKEN` bearer or configured connect secret) and refuse STDIO or unauthenticated HTTP requests even when `ALLOW_UNAUTHENTICATED_WRITES=true`. Protected plugins (`unraid-management-agent`, `unRAIDServer`, `unRAIDServer-`, `dynamix`) are rejected for single-plugin mutations and skipped automatically in `update_all_plugins`. Read-only tools (`list_plugin_operations`, `get_plugin_operation`) remain available in read-only mode.

### Service & Process Tools

| Tool                 | Description                                                                                                                                                                                          |
| -------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_service_status` | Get running/stopped status of a system service                                                                                                                                                       |
| `list_services`      | List all manageable system services with their status                                                                                                                                                |
| `list_processes`     | List running system processes with server-side filtering (`name`, `command`, `pid`, `user`), deterministic sorting (`cpu`, `memory`, `pid`, `name`), `offset`/`limit` pagination, and `compact` mode |

### Parity & User Scripts Tools

| Tool                 | Description                                                                                                                                                                                |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `get_parity_history` | Parity check history with dates, durations, errors                                                                                                                                         |
| `list_user_scripts`  | List available user scripts from User Scripts plugin                                                                                                                                       |
| `get_user_script`    | Inspect a user script's raw body (bounded), byte size, SHA-256 hash, executable flag, and last-modified/last-run metadata. Needs an `operator` token with the `scripts` domain, or `admin` |

### OS & Mover Tools

| Tool               | Description                                                                                                                                                               |
| ------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_os_update`    | Return the cached Unraid OS update availability. Sources local files only — no outbound network calls. Status: `up_to_date`, `update_available`, or `unknown` (read-only) |
| `get_mover_status` | Return cached Mover activity, schedule, live progress and recorded last-run statistics                                                                                    |

### Storage Topology Tools

| Tool                   | Description                                                                                                                                                                                                                                                                              |
| ---------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_storage_topology` | Return the cached SAS storage topology from storcli and sg_ses: controllers (firmware, temperature, PCIe link, port link rates/widths), enclosures (PSUs, fans, sensors, I/O module firmware, cabling, path redundancy, problems) and drive paths/link speeds/error counters (read-only) |

### Network Card Tools

| Tool                | Description                                                                                                                                                                                                                                                                                                         |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_network_cards` | Return the cached PCI network cards: model, driver, firmware and hwmon temperatures (ASIC, PHY, MAC, module cages) per card; link state and the plugged SFP/QSFP optic's identity and diagnostics (module temperature/voltage, per-lane bias and TX/RX power, alarm/warning flags, thresholds) per port (read-only) |

### Alerting & Trend Analysis Tools

| Tool                    | Description                                                                                                                                                                                                                                   |
| ----------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_alert_templates`  | List curated, disabled-by-default alert rule templates that use trend/predictive metrics — array fill ETA, disk temp slope, container restart rate, reallocated sectors, disk errors (read-only)                                              |
| `enable_alert_template` | Instantiate and enable an alert rule from a template in one call. Pass `template_id` (e.g. `tmpl-array-fill`) and optional `channels` list (defaults to `["unraid"]`). Idempotent — re-enabling updates the existing rule without duplication |
| `query_metric_history`  | Query the in-memory ring-buffer history for a named metric. Returns all buffered samples plus summary statistics (slope/sec, min, max, avg, last). See below for valid metric names (read-only)                                               |

**`enable_alert_template` — arguments:**

| Argument      | Type             | Required | Description                                                                                       |
| ------------- | ---------------- | -------- | ------------------------------------------------------------------------------------------------- |
| `template_id` | string           | Yes      | Template ID to enable (e.g. `tmpl-array-fill`, `tmpl-disk-temp-climb`, `tmpl-container-flapping`) |
| `channels`    | array of strings | No       | Notification channels (e.g. `["unraid", "email"]`). Defaults to `["unraid"]` when omitted         |

The created rule's `id` matches the `template_id`, so repeated calls are idempotent — the rule is updated in-place rather than duplicated. Returns `503` if the alerting subsystem is not initialised, `404` for an unknown template, `400` for an invalid request body.

**Valid metric names for `query_metric_history`:**

| Metric name      | Scope      | Description                                                           |
| ---------------- | ---------- | --------------------------------------------------------------------- |
| `cpu_temp`       | global     | CPU temperature in °C                                                 |
| `array_used_pct` | global     | Array used percentage                                                 |
| `disk_temp`      | per-entity | Temperature of a specific disk (pass `entity` = disk ID/name)         |
| `disk_used_pct`  | per-entity | Used percentage of a specific disk                                    |
| `disk_errors`    | per-entity | Read/write error count for a specific disk                            |
| `reallocated`    | per-entity | Reallocated sector count for a specific disk                          |
| `pending`        | per-entity | Pending (uncorrectable) sector count for a specific disk              |
| `restart_count`  | per-entity | Restart count for a specific container (pass `entity` = container ID) |

**Example** — query the last hour of array fill percentage:

```bash
curl "http://192.168.20.21:8043/api/v1/metrics/history?metric=array_used_pct"
```

### AI Remediation Toolkit Tools

| Tool                   | Annotation          | Description                                                                                                                                         |
| ---------------------- | ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `system_health_report` | destructive (gated) | Aggregate health signals into prioritised findings with recommended actions. Read-only unless `confirm: true` AND `actions` list are both provided. |
| `list_runbooks`        | read-only           | List all reviewed remediation runbooks with their names, descriptions, and default step shapes.                                                     |
| `run_runbook`          | destructive (gated) | Run a named runbook. Without `confirm: true` it is a dry-run returning planned steps. With `confirm: true` it executes supported-action steps.      |
| `find_root_cause`      | read-only           | Correlate cached system signals (CPU, array, parity, disk temperatures, containers) to surface the most likely root causes of a degraded system.    |

**`system_health_report` — arguments:**

| Argument  | Type             | Description                                                                                                          |
| --------- | ---------------- | -------------------------------------------------------------------------------------------------------------------- |
| `confirm` | bool             | Must be `true` to execute actions. Without it the tool returns the report only.                                      |
| `actions` | array of objects | List of `{action, target}` pairs from a previous report's `recommended_actions`. Executed only when `confirm: true`. |

Supported actions: `start_container`, `stop_container`, `restart_container`, `start_vm`, `stop_vm`, `restart_vm`, `force_stop_vm`.

**`run_runbook` — arguments:**

| Argument  | Type             | Description                                                                                                               |
| --------- | ---------------- | ------------------------------------------------------------------------------------------------------------------------- |
| `name`    | string           | Runbook name (from `list_runbooks`)                                                                                       |
| `confirm` | bool             | Must be `true` to execute. Without it returns the planned steps (dry-run).                                                |
| `targets` | array of strings | Optional list of container or VM IDs. For `restart_unhealthy_containers`, omit to auto-resolve stopped/exited containers. |

### Settings Tools

| Tool                  | Description                                                                                    |
| --------------------- | ---------------------------------------------------------------------------------------------- |
| `get_system_settings` | System-wide configuration settings                                                             |
| `get_system_time`     | Current UTC time, configured timezone, NTP enabled/running state, and 4 positional NTP servers |
| `list_timezones`      | Selectable Unraid timezones parsed from Unraid's timezone table (`value` IANA ID + `label`)    |
| `get_ssh_settings`    | Persistent SSH configuration (`enabled`, `port`) and live `sshd` daemon `running` status       |
| `get_docker_settings` | Docker daemon settings                                                                         |
| `get_vm_settings`     | VM manager settings                                                                            |
| `get_disk_settings`   | Disk configuration settings                                                                    |
| `get_share_config`    | Share-specific configuration                                                                   |

### Control Tools (Require Confirmation)

| Tool                            | Description                                                                                            | Actions                                                    |
| ------------------------------- | ------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------- |
| `container_action`              | Docker container control                                                                               | start, stop, restart, pause, unpause                       |
| `set_container_autostart`       | Enable/disable container autostart with optional `wait_seconds` (0–3600; omitted preserves existing)   | Non-destructive (`idempotentHint: true`)                   |
| `set_docker_autostart_order`    | Replace the autostart list in order; unlisted containers are removed, omitted waits are preserved      | Destructive (`idempotentHint: true`), no confirmation      |
| `update_container`              | Pull and/or recreate a container (`pull`, `recreate`, `dry_run`, `expected_digest`)                    | Requires `confirm: true` (unless `dry_run: true`)          |
| `update_containers`             | Sequentially update a selected subset of 1–100 containers (`containers`, optional `force`)             | Requires `confirm: true`                                   |
| `docker_compose_recreate`       | Recreate a Compose-managed container from its label-derived Compose definition                         | Requires `confirm: true`                                   |
| `attach_container_network`      | Attach an existing container to an existing Docker network with optional `gw_priority`                 | Requires `confirm: true`                                   |
| `update_all_containers`         | Update all containers with available updates                                                           | Requires `confirm: true`                                   |
| `vm_action`                     | Virtual machine control                                                                                | start, stop, restart, pause, resume, hibernate, force-stop |
| `create_vm_snapshot`            | Create a snapshot of a VM                                                                              | Requires `confirm: true`                                   |
| `delete_vm_snapshot`            | Delete a VM snapshot                                                                                   | Requires `confirm: true`                                   |
| `restore_vm_snapshot`           | Restore a VM snapshot                                                                                  | Requires `confirm: true`                                   |
| `clone_vm`                      | Clone a VM to a new name                                                                               | Requires `confirm: true`                                   |
| `array_action`                  | Array control (**use with caution**)                                                                   | start, stop                                                |
| `parity_check_action`           | Start parity check                                                                                     | correcting or non-correcting                               |
| `parity_check_stop`             | Stop a running parity check                                                                            | -                                                          |
| `parity_check_pause`            | Pause a running parity check                                                                           | -                                                          |
| `parity_check_resume`           | Resume a paused parity check                                                                           | -                                                          |
| `disk_spin_down`                | Spin down a specific disk                                                                              | -                                                          |
| `disk_spin_up`                  | Spin up a specific disk                                                                                | -                                                          |
| `service_action`                | Start, stop, or restart a system service                                                               | start, stop, restart — requires `confirm: true`            |
| `update_system_time`            | Persist timezone, NTP sync, up to 4 NTP servers, or manual date/time via `emhttpd`                     | Requires `confirm: true`                                   |
| `update_ssh_settings`           | Persist SSH enabled state or port (`1–65535`) via `emhttpd` with port-collision & preflight checks     | Destructive — requires `confirm: true`                     |
| `update_ups_config`             | Persist built-in `apcupsd` UPS configuration with tri-state capacity override & transactional rollback | Destructive — requires `confirm: true`                     |
| `backup_flash_drive`            | Save a pure-Go ZIP backup of `/boot` atomically (`0600`) under `/mnt/...` (metadata-only response)     | Requires `confirm: true`                                   |
| `create_notification`           | Create a system notification with optional `if_unique` deduplication against live unread files         | Non-destructive                                            |
| `archive_notifications`         | Archive unread notifications by `ids` (1–200) or `all: true` (with optional `importance`)              | Requires `confirm: true` when `all: true`                  |
| `unarchive_notifications`       | Unarchive archived notifications by `ids` (1–200) or `all: true` (protects live unread copies)         | Requires `confirm: true` when `all: true`                  |
| `delete_archived_notifications` | Permanently purge all archived `.notify` files (preserves directory and non-`.notify` files)           | Destructive — requires `confirm: true`                     |
| `execute_user_script`           | Execute a user script with optional ordered positional `args` (**requires confirmation**)              | -                                                          |
| `collector_action`              | Enable or disable a data collector                                                                     | enable, disable                                            |
| `update_collector_interval`     | Update a collector's polling interval                                                                  | -                                                          |
| `system_reboot`                 | Reboot the server (**requires confirmation**)                                                          | -                                                          |
| `system_shutdown`               | Shutdown the server (**requires confirmation**)                                                        | -                                                          |

> **⚠️ Warning:** Destructive actions (array stop, reboot, shutdown, user scripts) require `confirm: true`.

## Read-Only Mode

Read-only mode blocks **every state-changing MCP tool** at the server.
AI agents can monitor and diagnose but never modify the system — regardless
of which client connects or what it asks for.

The no-token write lock acts the same way for HTTP clients: in tool policy
precedence it counts as global read-only (`hidden` still wins). Its message
names the cause instead: `This operation is blocked: write access is disabled
because no API token is configured. …`

Enable it in any of the usual configuration layers:

| Method                     | Setting                                    |
| -------------------------- | ------------------------------------------ |
| Plugin settings page       | **AI Agent Access (MCP) → Read-Only Mode** |
| Config file (`config.cfg`) | `READ_ONLY="true"`                         |
| YAML config (`config.yml`) | `read_only: true`                          |
| CLI flag / env var         | `--read-only` / `READ_ONLY=true`           |

Behaviour while enabled:

- Write tools stay visible in tool listings (less confusing for clients).
  Every invocation returns:
  `This operation is blocked: the agent is running in read-only mode`.
- All read-only monitoring tools work normally.
- The dual-mode tools `system_health_report` and `run_runbook` still return
  their report / dry-run plan, but never execute remediation actions, even
  with `confirm: true`.
- Blocked attempts are logged with the tool name for auditability.
- The REST API and WebSocket are **not** affected — read-only mode governs
  MCP access only.

Read-only mode is enforced in addition to the per-tool `confirm: true`
gating described below. Destructive tools always require explicit
confirmation even when read-only mode is off.

## Tool Safety Annotations

Tools include MCP safety annotations to help AI agents make safe decisions automatically:

### Read-Only Tools (97 tools)

All monitoring and query tools are annotated with `readOnlyHint: true`, signaling to AI agents that these tools are safe to call without side effects:

```
get_system_info, get_array_status, get_hardware_info, get_pci_devices, get_usb_devices,
get_boot_info, get_health_status,
get_diagnostic_summary, get_registration, get_network_info, get_network_access_urls,
get_ups_status, get_ups_config, get_nut_status, get_gpu_metrics, list_disks, get_disk_info,
get_assignable_disks, get_disk_settings, list_shares, get_share_config, get_unassigned_devices,
get_zfs_pools, get_zfs_datasets, get_zfs_snapshots, get_zfs_arc_stats,
list_containers, list_compose_projects, get_container_info, get_container_config,
search_containers, get_docker_settings, check_container_updates, check_container_update,
get_container_logs, get_container_size, list_docker_networks,
list_vms, get_vm_info, search_vms, get_vm_settings, list_vm_snapshots,
check_plugin_updates, list_plugin_operations, get_plugin_operation,
get_service_status, list_services, list_processes,
get_notifications, get_notifications_overview, get_warnings_and_alerts, list_log_files, get_log_content,
get_syslog, get_docker_log, get_parity_history, list_user_scripts, get_user_script,
list_collectors, get_collector_status, get_system_settings,
get_system_time, list_timezones, get_ssh_settings,
get_os_update, get_mover_status, get_storage_topology, get_network_cards,
list_alert_templates, query_metric_history, list_runbooks, find_root_cause
```

### Destructive Tools (36 tools) — `destructiveHint: true`

These tools make changes that may be difficult or impossible to reverse:

| Tool                            | Additional Hints       | Confirmation Required                               |
| ------------------------------- | ---------------------- | --------------------------------------------------- |
| `container_action`              | `idempotentHint: true` | No                                                  |
| `set_docker_autostart_order`    | `idempotentHint: true` | No                                                  |
| `update_container`              | `idempotentHint: true` | Yes (`confirm: true`, optional for `dry_run: true`) |
| `update_containers`             | —                      | Yes (`confirm: true`)                               |
| `docker_compose_recreate`       | —                      | Yes (`confirm: true`)                               |
| `attach_container_network`      | —                      | Yes (`confirm: true`)                               |
| `update_all_containers`         | —                      | Yes (`confirm: true`)                               |
| `vm_action`                     | `idempotentHint: true` | No                                                  |
| `create_vm_snapshot`            | —                      | Yes (`confirm: true`)                               |
| `delete_vm_snapshot`            | —                      | Yes (`confirm: true`)                               |
| `restore_vm_snapshot`           | —                      | Yes (`confirm: true`)                               |
| `clone_vm`                      | —                      | Yes (`confirm: true`)                               |
| `array_action`                  | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `service_action`                | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `execute_user_script`           | —                      | Yes (`confirm: true`)                               |
| `system_reboot`                 | —                      | Yes (`confirm: true`)                               |
| `system_shutdown`               | —                      | Yes (`confirm: true`)                               |
| `system_health_report`          | —                      | Yes (`confirm: true` + `actions` list)              |
| `run_runbook`                   | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `set_fan_speed`                 | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `set_fan_mode`                  | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `set_fan_profile`               | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `create_fan_profile`            | —                      | Yes (`confirm: true`)                               |
| `restore_fan_defaults`          | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `remote_share_action`           | `idempotentHint: true` | Yes (`confirm: true`)                               |
| `install_plugin`                | —                      | Yes (`confirm: true`, verified HTTP credential)     |
| `update_plugin`                 | —                      | Yes (`confirm: true`, verified HTTP credential)     |
| `update_all_plugins`            | —                      | Yes (`confirm: true`, verified HTTP credential)     |
| `remove_plugin`                 | —                      | Yes (`confirm: true`, verified HTTP credential)     |
| `update_ssh_settings`           | —                      | Yes (`confirm: true`)                               |
| `update_ups_config`             | —                      | Yes (`confirm: true`)                               |
| `delete_archived_notifications` | —                      | Yes (`confirm: true`)                               |

> **Note:** `system_health_report` carries `destructiveHint: true` because it can execute remediation actions when `confirm=true` and an `actions` list are supplied. Without those arguments it operates as a read-only health check.

### Non-Destructive Control Tools (30 tools) — `destructiveHint: false`

These tools make changes that are safe and easily reversible:

| Tool                        | Additional Hints       |
| --------------------------- | ---------------------- |
| `set_container_autostart`   | `idempotentHint: true` |
| `parity_check_action`       | `idempotentHint: true` |
| `parity_check_stop`         | `idempotentHint: true` |
| `parity_check_pause`        | `idempotentHint: true` |
| `parity_check_resume`       | `idempotentHint: true` |
| `disk_spin_down`            | `idempotentHint: true` |
| `disk_spin_up`              | `idempotentHint: true` |
| `collector_action`          | `idempotentHint: true` |
| `update_collector_interval` | `idempotentHint: true` |
| `refresh_plugin_updates`    | `idempotentHint: true` |
| `cancel_plugin_operation`   | —                      |
| `enable_alert_template`     | `idempotentHint: true` |
| `update_system_time`        | —                      |
| `create_notification`       | —                      |
| `archive_notifications`     | —                      |
| `unarchive_notifications`   | —                      |
| `backup_flash_drive`        | —                      |

> **How AI agents use annotations:** When an AI agent receives these annotations,
> it can automatically decide whether to ask for user confirmation before calling
> a tool. Tools with `readOnlyHint: true` can be called freely, while tools with
> `destructiveHint: true` should prompt the user first.

## MCP Resources

Resources provide real-time data streams that AI agents can subscribe to:

| Resource URI          | Description                     |
| --------------------- | ------------------------------- |
| `unraid://system`     | Real-time system information    |
| `unraid://array`      | Real-time array status          |
| `unraid://containers` | Real-time Docker container list |
| `unraid://vms`        | Real-time VM list               |
| `unraid://disks`      | Real-time disk information      |

## MCP Prompts

Prompts provide guided interactions for common tasks:

| Prompt                       | Description                                                                 |
| ---------------------------- | --------------------------------------------------------------------------- |
| `diagnose_disk_health`       | Walks SMART data, temperatures, error rates, and power-on hours per disk    |
| `diagnose_performance_issue` | Correlates CPU, RAM, Docker usage, and VM count to find bottlenecks         |
| `suggest_maintenance`        | Reviews parity history, disk ages, errors, and temps for a maintenance plan |
| `explain_array_state`        | Translates raw array status into plain language with recommended actions    |
| `system_overview`            | Comprehensive summary of system status                                      |
| `troubleshoot_issue`         | Interactive troubleshooting assistant                                       |

## Example Usage

### Using with VS Code / GitHub Copilot

Add to your VS Code workspace (`.vscode/mcp.json`):

```json
{
  "servers": {
    "unraid": {
      "type": "http",
      "url": "http://your-unraid-ip:8043/mcp"
    }
  }
}
```

After configuration, restart the MCP server in VS Code:

1. Open Command Palette (`Ctrl+Shift+P` / `Cmd+Shift+P`)
2. Run **"MCP: List Servers"** to verify configuration
3. Run **"MCP: Restart Server"** if needed

### Using with Cursor

Add to your Cursor MCP configuration (Settings → MCP → Add Server):

```json
{
  "mcpServers": {
    "unraid": {
      "type": "http",
      "url": "http://your-unraid-ip:8043/mcp"
    }
  }
}
```

### Using with Claude Desktop

**Custom connector (Streamable HTTP)**

Claude connects from Anthropic's cloud. Use a publicly reachable HTTPS endpoint with a trusted certificate.
For example, enter `https://<your-domain>/mcp/<connect-secret>` if you enabled a Connect URL.
See the [Claude connector requirements](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp).

**Local network (stdio bridge)**

For an agent on your LAN, use the stdio bridge in the [Claude integration guide](claude/README.md).

**On the Unraid server (stdio)**

Add to `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "unraid": {
      "command": "/usr/local/emhttp/plugins/unraid-management-agent/unraid-management-agent",
      "args": ["mcp-stdio"]
    }
  }
}
```

> STDIO is preferred for local use — zero network overhead, no port/firewall
> configuration, and the OS process model provides implicit security.

### Using with Windsurf

Add to your Windsurf MCP configuration (`~/.codeium/windsurf/mcp_config.json`):

```json
{
  "mcpServers": {
    "unraid": {
      "serverUrl": "http://your-unraid-ip:8043/mcp"
    }
  }
}
```

### Using with Codex (OpenAI)

Codex supports Streamable HTTP. Use this configuration:

```json
{
  "mcpServers": {
    "unraid": {
      "type": "http",
      "url": "http://your-unraid-ip:8043/mcp"
    }
  }
}
```

### Using with Gemini CLI

Add to your Gemini CLI MCP settings:

```json
{
  "mcpServers": {
    "unraid": {
      "url": "http://your-unraid-ip:8043/mcp"
    }
  }
}
```

### Direct API Calls

The MCP endpoint uses Streamable HTTP transport. All requests require proper
initialization with a session. Here are complete working examples:

**Example 1: Initialize a session and get system info**

```bash
# Step 1: Initialize and capture session ID
curl -s -D /tmp/mcp-headers -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{
    "jsonrpc": "2.0",
    "method": "initialize",
    "params": {
      "protocolVersion": "2025-06-18",
      "capabilities": {},
      "clientInfo": { "name": "my-client", "version": "1.0.0" }
    },
    "id": 1
  }'

# Extract session ID from response headers
SESSION_ID=$(grep -i "Mcp-Session-Id" /tmp/mcp-headers | tr -d '\r' | awk '{print $2}')

# Step 2: Call a tool using the session
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/call",
    "params": {
      "name": "get_system_info",
      "arguments": {}
    },
    "id": 2
  }'
```

**Example 2: List all available tools with annotations**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/list",
    "id": 3
  }'
```

Each tool in the response includes an `annotations` object with safety hints:

```json
{
  "name": "get_system_info",
  "annotations": { "readOnlyHint": true },
  "description": "...",
  "inputSchema": { ... }
}
```

**Example 3: Read a resource (real-time system data)**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "resources/read",
    "params": { "uri": "unraid://system" },
    "id": 4
  }'
```

**Example 4: List running Docker containers**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/call",
    "params": {
      "name": "list_containers",
      "arguments": { "state": "running" }
    },
    "id": 5
  }'
```

**Example 5: Get a diagnostic summary (comprehensive health check)**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/call",
    "params": {
      "name": "get_diagnostic_summary",
      "arguments": {}
    },
    "id": 6
  }'
```

**Example 6: Restart a Docker container (destructive, no confirmation needed)**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/call",
    "params": {
      "name": "container_action",
      "arguments": {
        "container_id": "plex",
        "action": "restart"
      }
    },
    "id": 7
  }'
```

**Example 7: Stop the array (destructive, confirmation required)**

```bash
curl -s -X POST http://your-unraid-ip:8043/mcp \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{
    "jsonrpc": "2.0",
    "method": "tools/call",
    "params": {
      "name": "array_action",
      "arguments": {
        "action": "stop",
        "confirm": true
      }
    },
    "id": 8
  }'
```

**Example 8: Terminate a session**

```bash
curl -s -X DELETE http://your-unraid-ip:8043/mcp \
  -H "Mcp-Session-Id: $SESSION_ID"
```

### Python Client Example

```python
import json
import requests

class UnraidMCPClient:
    """MCP client for the Unraid Management Agent."""

    def __init__(self, base_url: str = "http://your-unraid-ip:8043/mcp"):
        self.base_url = base_url
        self.session_id = None
        self._request_id = 0

    def _next_id(self) -> int:
        self._request_id += 1
        return self._request_id

    def _headers(self) -> dict:
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self.session_id:
            headers["Mcp-Session-Id"] = self.session_id
        return headers

    def _parse_sse(self, text: str) -> dict:
        """Parse SSE response to extract JSON data."""
        for line in text.strip().split("\n"):
            if line.startswith("data: "):
                return json.loads(line[6:])
        return json.loads(text)

    def initialize(self) -> dict:
        """Initialize the MCP session."""
        resp = requests.post(self.base_url, headers=self._headers(), json={
            "jsonrpc": "2.0",
            "method": "initialize",
            "params": {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "python-client", "version": "1.0.0"},
            },
            "id": self._next_id(),
        })
        self.session_id = resp.headers.get("Mcp-Session-Id")
        return self._parse_sse(resp.text)

    def call_tool(self, name: str, arguments: dict = None) -> dict:
        """Call an MCP tool."""
        resp = requests.post(self.base_url, headers=self._headers(), json={
            "jsonrpc": "2.0",
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments or {}},
            "id": self._next_id(),
        })
        return self._parse_sse(resp.text)

    def read_resource(self, uri: str) -> dict:
        """Read an MCP resource."""
        resp = requests.post(self.base_url, headers=self._headers(), json={
            "jsonrpc": "2.0",
            "method": "resources/read",
            "params": {"uri": uri},
            "id": self._next_id(),
        })
        return self._parse_sse(resp.text)

    def list_tools(self) -> list:
        """List all available tools."""
        resp = requests.post(self.base_url, headers=self._headers(), json={
            "jsonrpc": "2.0",
            "method": "tools/list",
            "id": self._next_id(),
        })
        result = self._parse_sse(resp.text)
        return result.get("result", {}).get("tools", [])

    def close(self):
        """Terminate the MCP session."""
        if self.session_id:
            requests.delete(self.base_url, headers=self._headers())

# Usage
client = UnraidMCPClient("http://192.168.1.100:8043/mcp")
client.initialize()

# Get system info
system = client.call_tool("get_system_info")
data = json.loads(system["result"]["content"][0]["text"])
print(f"Hostname: {data['hostname']}, CPU: {data['cpu_usage_percent']:.1f}%")

# List running containers
containers = client.call_tool("list_containers", {"state": "running"})
for c in json.loads(containers["result"]["content"][0]["text"]):
    print(f"  {c['name']}: {c['state']} ({c['memory_display']})")

# Read system resource directly
resource = client.read_resource("unraid://system")
print(f"Resource: {resource['result']['contents'][0]['uri']}")

# List tools with safety annotations
tools = client.list_tools()
read_only = [t["name"] for t in tools if t.get("annotations", {}).get("readOnlyHint")]
destructive = [t["name"] for t in tools if t.get("annotations", {}).get("destructiveHint")]
print(f"Read-only tools: {len(read_only)}, Destructive tools: {len(destructive)}")

client.close()
```

## Security Considerations

1. **Network Access**: The MCP endpoint is exposed on the same port as the REST API. Ensure your firewall rules restrict access appropriately.

2. **Destructive Operations**: Array and system power operations require `confirm: true`.

3. **Input Validation**: All inputs are validated using the same security functions as the REST API to prevent command injection.

4. **Logging**: All MCP control actions are logged with timestamps for audit purposes.

## Tool Access Policy

The agent supports fine-grained, per-tool access policy configuration to control exactly what connected AI agents can discover and execute.

### Available Policies

| Policy      | Effect on `tools/list` | Effect on `tools/call`                                                                                           | Typical Use Case                                              |
| ----------- | ---------------------- | ---------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------- |
| `default`   | Visible                | Standard plugin behavior: safe tools execute directly; destructive tools require `confirm: true`                 | Standard operations                                           |
| `hidden`    | Omitted from catalog   | Blocked as unknown tool (`"tool \"<name>\" not found"`)                                                          | Prevent AI agent from discovering or invoking high-risk tools |
| `read_only` | Visible                | Write/state-changing tools are blocked (`"Blocked by tool access policy"`); read-only tools execute normally     | Allow agent to inspect state without making changes           |
| `allow`     | Visible                | Destructive tools execute immediately without requiring `confirm: true`                                          | Trusted automated autonomous workflows                        |
| `ask`       | Visible                | State-changing tools always require explicit `confirm: true` before execution (read-only tools execute normally) | Enforce human confirmation on state-changing actions          |

### Policy Precedence

1. **`hidden`**: Takes precedence over all other settings. The tool is invisible to agents and cannot be called.
2. **Read-Only Tools**: Pure read tools (`readOnlyHint: true`) are never blocked by `read_only` or `ask` policies (they run normally unless hidden).
3. **Global Read-Only Mode (`--read-only` / `READ_ONLY=true`)**: Overrides all state-changing tools to `read_only`, acting as a global kill switch regardless of per-tool `allow`/`ask` settings.
4. **Configured Per-Tool Policy**: Explicit policy configured for that tool (`read_only`, `allow`, `ask`).
5. **Default**: Standard plugin behavior.

### Automated actions

An alert `action://` channel or a health check `on_fail: restart_container:<id>` runs later with nobody there to confirm it.
While `container_action` (for containers) or `vm_action` (for VMs) is `hidden`, `read_only`, or `ask`, the agent refuses such an action in `create_alert_rule`, `enable_alert_template`, `create_health_check`, and `run_health_check`.
Rules and checks saved earlier keep running on their schedule. Delete them to stop their actions.

### Configuration Methods

#### 1. Unraid WebUI

1. Open **Settings → Utilities → Unraid Management Agent**.
2. Scroll to **AI Agent Access (MCP)**.
3. Click **Configure Tool Policies**.
4. Set the tool policies.
5. Click **Apply Policies Instantly** to save them without a restart.

#### 2. REST API

- `GET /api/v1/mcp/tool-policy`: Retrieve the full tool catalog, metadata, and active policies.
- `PUT /api/v1/mcp/tool-policy`: Update policies in real-time. Payload:

  ```json
  {
    "policies": {
      "system_reboot": "ask",
      "system_shutdown": "hidden",
      "container_action": "read_only"
    }
  }
  ```

#### 3. Persistent File Storage

Saved in `/boot/config/plugins/unraid-management-agent/tool_policy.json` across reboots. When this file exists on disk, its policies take precedence over CLI flags and environment variables.

#### 4. Environment Variable / CLI Flag

Set `TOOL_POLICY` or `--tool-policy` as comma-separated `tool=policy` pairs:

```bash
TOOL_POLICY="system_reboot=ask,container_action=read_only,delete_vm_snapshot=hidden"
```

_Note: If `tool_policy.json` exists on disk, it takes precedence over `TOOL_POLICY`._

## Limitations

- Use the WebSocket endpoint at `/api/v1/ws` for real-time events.
- To check the progress of a long operation, read its status endpoint.

## Transport Types

| Transport              | Best For                           | Features                                                |
| ---------------------- | ---------------------------------- | ------------------------------------------------------- |
| **Streamable HTTP** ⭐ | Remote AI clients over the network | Request/response, SSE streaming, session management     |
| **STDIO**              | Local AI clients on the server     | Newline-delimited JSON over stdin/stdout, zero overhead |

### Stateful Streamable HTTP Transport

Built on the [official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) v1.8.0,
the stateful transport at `/mcp` and `/mcp/<connect-secret>` supports versions
`2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`. It accepts:

- **POST**: Send JSON-RPC requests and notifications
  - Requests return `Content-Type: text/event-stream` (SSE-framed JSON-RPC) or `application/json`
  - Notifications return `202 Accepted` with no body
- **GET without `Mcp-Session-Id`** returns `405 Method Not Allowed` with `Allow: POST, DELETE` and `Content-Length`.
  The client can then send `initialize` with POST.
- **GET with a valid `Mcp-Session-Id`** opens a server-to-client SSE stream.
  The agent sends the first `: ok\n\n` frame immediately. It clears the HTTP read and write deadlines for the stream.
- **DELETE**: Terminate the session (requires `Mcp-Session-Id` header)
- **OPTIONS**: CORS preflight handling

**Reverse Proxy / Nginx Configuration (Optional):**
If you place Nginx, Traefik, or Cloudflare Tunnel in front of `/mcp`, disable response buffering on the `/mcp` location so SSE frames (`: ok` and server notifications) flush immediately:

```nginx
location /mcp {
    proxy_pass http://127.0.0.1:8043;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 3600s;
}
```

### STDIO Transport Details

The STDIO transport runs the MCP server over stdin/stdout using newline-delimited JSON.
Start it with the `mcp-stdio` command:

```bash
/usr/local/emhttp/plugins/unraid-management-agent/unraid-management-agent mcp-stdio
```

**Key characteristics:**

- **No HTTP server started** — communicates exclusively through stdin/stdout
- **Logs go to stderr + file** — stdout is reserved for MCP JSON-RPC protocol messages
- **Collectors run internally** — the STDIO process starts its own data collectors so all tools return live data
- **Graceful shutdown** — responds to SIGTERM/SIGINT with full collector cleanup
- **Designed for process spawning** — MCP clients like Claude Desktop launch the process and manage its lifecycle

## Open WebUI

Add the agent to Open WebUI as an MCP server, following the
[Open WebUI documentation](https://docs.openwebui.com/) for its menus and settings. The agent needs:

- **Transport:** Streamable HTTP.
- **URL:** one that the Open WebUI server can reach, which may differ from the one your browser uses
  when Open WebUI runs in a container. Use HTTPS when traffic leaves a trusted network.
- **Authentication:** set `API_TOKEN`, which is what protects `/mcp` and REST. Then send
  `Authorization: Bearer <token>`, or for a client that takes only a URL, use `/mcp/<connect-secret>`
  with `MCP_CONNECT_SECRET`. The connect secret authenticates only that URL: without `API_TOKEN`, `/mcp`
  and REST stay readable without authentication.

## Client Compatibility Matrix

| Client                        | Transport            | URL-Only Auth (`/mcp/<secret>`) | Header Auth (`Bearer <API_TOKEN>`)    | Plain LAN `http://`                                                  | Copy-Paste Config Snippet                                                                                                              |
| ----------------------------- | -------------------- | ------------------------------- | ------------------------------------- | -------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------- |
| **Claude Code (`claude`)**    | Streamable HTTP      | ✅ Supported                    | ✅ Supported (`--header`)             | ✅ Yes                                                               | `claude mcp add --transport http unraid "http://<ip>:8043/mcp/<secret>"`                                                               |
| **VS Code (GitHub Copilot)**  | Streamable HTTP      | ✅ Supported                    | ✅ Supported (`headers`)              | ✅ Yes                                                               | `.vscode/mcp.json`: `{"servers":{"unraid":{"type":"http","url":"http://<ip>:8043/mcp/<secret>"}}}`                                     |
| **Cursor**                    | Streamable HTTP      | ✅ Supported                    | ✅ Supported (`headers`)              | ✅ Yes                                                               | `.cursor/mcp.json`: `{"mcpServers":{"unraid":{"url":"http://<ip>:8043/mcp/<secret>"}}}`                                                |
| **OpenAI Codex CLI**          | Streamable HTTP      | ✅ Supported                    | ✅ Supported (`bearer_token_env_var`) | ✅ Yes                                                               | `~/.codex/config.toml`: `[mcp_servers.unraid]` `url = "http://<ip>:8043/mcp/<secret>"`                                                 |
| **Gemini CLI**                | Streamable HTTP      | ✅ Supported                    | ✅ Supported (`headers`)              | ✅ Yes                                                               | `~/.gemini/settings.json`: `{"mcpServers":{"unraid":{"httpUrl":"http://<ip>:8043/mcp/<secret>"}}}`                                     |
| **Claude Desktop**            | `mcp-remote` / STDIO | ✅ Supported                    | ✅ Supported (`--header`)             | ✅ Yes                                                               | `claude_desktop_config.json`: `{"mcpServers":{"unraid":{"command":"npx","args":["-y","mcp-remote","http://<ip>:8043/mcp/<secret>"]}}}` |
| **claude.ai (Web Connector)** | Streamable HTTP      | ✅ Supported                    | — (URL-only or OAuth)                 | ❌ Requires public `https://` (Cloudflare Tunnel / Tailscale Funnel) | Enter `https://<your-tunnel-domain>/mcp/<secret>` in **Settings → Connectors**                                                         |

## Troubleshooting & Connection Diagnostics

UMA records connection lifecycle counters in Prometheus (`/metrics`) under `mcp_connection_events_total{event="..."}` and writes redacted diagnostic messages to `/var/log/unraid-management-agent.log`.

| Symptom                                                                          | HTTP Status                                      | Metric (`mcp_connection_events_total`)            | Log Pattern in `/var/log/unraid-management-agent.log`                                                                                                                                                                         | Resolution                                                                                                                                                    |
| -------------------------------------------------------------------------------- | ------------------------------------------------ | ------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Write tools return `write access is disabled because no API token is configured` | `200 OK` (tool result)                           | —                                                 | `MCP: blocked write tool '<name>': This operation is blocked: write access is disabled …`                                                                                                                                     | Set `API_TOKEN` in **Settings → Utilities → Unraid Management Agent → Authentication**, click **Apply**, and connect with `Authorization: Bearer <API_TOKEN>` |
| Missing or invalid `Bearer` token on `/mcp`                                      | `401 Unauthorized`                               | `event="auth_rejected"`                           | `MCP connection rejected: category=auth method=<METHOD> path=/mcp`                                                                                                                                                            | Pass `Authorization: Bearer <API_TOKEN>` or use your `/mcp/<connect-secret>` Connect URL                                                                      |
| Mistyped or rotated `/mcp/<secret>` URL                                          | `404 Not Found`                                  | `event="not_found"`                               | `MCP connection rejected: category=not_found method=<METHOD> path=/mcp/<redacted>`                                                                                                                                            | Copy the current Connect URL from **Settings → Utilities → Unraid Management Agent → AI Agent Access (MCP)** and click **Apply**                              |
| Disallowed browser `Origin` header                                               | `403 Forbidden`                                  | `event="origin_rejected"`                         | `MCP connection rejected: category=origin method=<METHOD> path=/mcp`                                                                                                                                                          | Ensure `CORS_ORIGIN` includes your custom web UI origin (non-browser CLI/desktop MCP clients omit `Origin` and are allowed automatically)                     |
| Client probes `GET /mcp` without `Mcp-Session-Id`                                | `405 Method Not Allowed` (`Allow: POST, DELETE`) | — (normal spec probe)                             | `GET /mcp 405`                                                                                                                                                                                                                | Expected per MCP Streamable HTTP specification; compliant clients automatically proceed with `POST /mcp`                                                      |
| `GET /mcp` with `Mcp-Session-Id` hangs behind reverse proxy                      | Connection timeout                               | `event="initialize_ok"` (no SSE frames received)  | `GET /mcp 200`                                                                                                                                                                                                                | Add `proxy_buffering off; proxy_cache off; proxy_read_timeout 3600s;` to your Nginx/Traefik `/mcp` location block                                             |
| Healthy client handshake                                                         | `200 OK`                                         | `event="initialize_ok"` + `event="tools_list_ok"` | `MCP session initialized: client=<name> version=<ver> requested_protocol=<proto> negotiated_protocol=<proto> category=initialize_ok` followed by `MCP session tools/list completed: visible_tools=<N> category=tools_list_ok` | Connection is healthy and ready for tool invocations                                                                                                          |

## Related Documentation

- [MCP Onboarding Design Proposal](../design/mcp-onboarding.md)
- [Claude Agent Skill & Setup Guide](claude/README.md)
- [REST API Reference](../api/rest-api.md)
- [WebSocket Events](../api/websocket-events.md)
- [MCP Protocol Specification](https://modelcontextprotocol.io/docs)

## PSU telemetry tool

`get_psu_status` is a read-only tool returning the shared PSU snapshot. It reports
`pending` before a snapshot exists. See [PSU telemetry](../guides/psu-telemetry.md).
