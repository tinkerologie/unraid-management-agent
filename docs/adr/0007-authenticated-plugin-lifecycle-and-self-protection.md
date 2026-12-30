# Require verified bearer authentication and self-protection for .plg plugin lifecycle operations

Decision recorded 2026-12-28 (#410, #411).

Unraid `.plg` plugin manifests execute arbitrary root shell scripts during installation, upgrade, and removal,
and share Unraid's native Plugin Manager state under `/var/log/plugins`, `/boot/config/plugins`, and
`/tmp/plugins`. Allowing unauthenticated LAN callers to trigger plugin lifecycle mutations—even on servers
where general unauthenticated writes (`ALLOW_UNAUTHENTICATED_WRITES=true`) are enabled—exposes root script
execution to any host on the network. Similarly, allowing the Management Agent to update or remove itself
(`unraid-management-agent`) or core Unraid system plugins (`unRAIDServer`, `unRAIDServer-`, `dynamix`) can
terminate the running daemon mid-operation, sever active operation tracking and WebSocket streams, or leave
the server without a working WebGUI.

All plugin lifecycle mutations (`POST /api/v1/plugins/install`, `POST /api/v1/plugins/{name}/update`,
`POST /api/v1/plugins/update-all`, `DELETE /api/v1/plugins/{name}`, `POST /api/v1/plugins/operations/{id}/cancel`,
and their MCP control counterparts) require a verified bearer API token (`hasVerifiedCredential` on REST and
verified request credentials on HTTP MCP) and refuse requests in read-only mode (`403 Forbidden`). Unauthenticated
callers receive `401 Unauthorized` with `WWW-Authenticate: Bearer realm="unraid-management-agent"` even when
general unauthenticated network writes are enabled. Read-only operation inspection endpoints
(`GET /api/v1/plugins/operations` and `GET /api/v1/plugins/operations/{id}`) follow standard API read
authentication and remain available in read-only mode.

Plugin lifecycle mutations execute asynchronously behind a single in-memory operation manager sharing one
serialized plugin-manager slot with native plugin update checks (`plugin check`), rejecting any overlapping
mutation immediately with `409 Conflict` including the active `operation_id`. Install URLs are restricted to
`https://` with a safe `.plg` path suffix, no embedded credentials, no control characters or traversal, and
no loopback, link-local, `0.0.0.0/8`, unspecified, or multicast literal or DNS-resolved targets. To prevent
DNS-rebinding TOCTOU and renamed-manifest bypasses, the install worker downloads the remote `.plg` manifest
itself over a pinned-IP SSRF-safe HTTPS transport (re-validating the scheme, credentials, host, and IP of every
redirect target, which may be a signed URL without a `.plg` path, and enforcing a 1 MiB cap into an isolated
`0700` temporary directory), parses the XML manifest with literal-only entity expansion to verify declared identity (`name`, `pluginURL`, and live inventory) against protected-plugin and
duplicate-install guardrails, and passes the verified local manifest path to `/usr/local/sbin/plugin install`.
Single-plugin and batch updates similarly re-verify target existence, protection, and candidate eligibility
after acquiring the serialization slot, and mid-batch cancellation records the interrupted plugin with
`cancelled` item status. Each install, check, and update command runs with a 5-minute timeout in its own Unix
process group so cancellation or timeout terminates child and grandchild processes and removes allowlisted temp
files owned by that group, plus the package files that the interrupted command created in the plugin's own
`/boot/config/plugins` directory, because the plugin CLI would otherwise reuse a partial download. The plugin CLI
unregisters a plugin before it runs the remove scripts, so a running remove cannot be cancelled and has a
30-minute limit. Output and history are bounded in memory (500 lines at 4096 bytes per line, 50 completed
operations, 1-hour TTL), broadcast on `plugin_operation_update`, and followed by an automatic plugin inventory
refresh on `plugin_updates_update`.

Mutations targeting a protected plugin (`unraid-management-agent`, `unRAIDServer`, `unRAIDServer-`, or
`dynamix`, matched case-insensitively with or without `.plg`) are rejected with `409 Conflict` directing the
operator to Unraid's native Plugin Manager, and batch updates skip protected plugins automatically with a
recorded skip reason.

## Consequences

- Operators must configure `API_TOKEN` and present `Authorization: Bearer <token>` to install, update, remove,
  or cancel plugin operations; enabling `ALLOW_UNAUTHENTICATED_WRITES` alone is never sufficient.
- Upgrading or removing the Management Agent itself and core Unraid OS/WebGUI packages remains an explicit
  operator action in Unraid's native Plugin Manager.
- Only one plugin check or lifecycle mutation touches `/tmp/plugins` and `/var/log/plugins` at a time,
  preventing concurrent archive corruption while avoiding HTTP write timeouts on slow downloads.

## Considered options

- **Follow `ALLOW_UNAUTHENTICATED_WRITES` for plugin mutations:** Rejected because `.plg` execution runs
  arbitrary root shell commands, matching the stricter credential boundary established for Community
  Applications installs.
- **Synchronous HTTP mutation endpoints:** Rejected because archive downloads and install scripts routinely
  exceed standard HTTP write timeouts.
- **Detached self-update for `unraid-management-agent`:** Rejected because stopping the running daemon drops
  in-memory operation tracking, WebSocket notifications, and deterministic error reporting mid-flight.

## Evidence

- [Plugin URL, target, and protected-plugin validation](../../daemon/lib/validation.go)
- [Plugin lifecycle service and shared serialization slot](../../daemon/services/controllers/plugin_lifecycle.go)
- [Plugin lifecycle REST handlers and verified-bearer gate](../../daemon/services/api/handlers_plugin_lifecycle.go)
- [Network write access and MCP tool policy (ADR 0005)](0005-separate-network-write-access-and-mcp-tool-policy.md)
