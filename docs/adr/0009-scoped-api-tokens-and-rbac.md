# Scoped multi-key API tokens and role-based access control

Decision recorded 2026-12-30 (#446, #447).

ADR 0005 established a single global `API_TOKEN` alongside a network write lock for tokenless installs and
separate MCP read-only/per-tool policies, while ADR 0007 required a verified bearer credential for `.plg`
plugin lifecycle mutations. A single shared `API_TOKEN` forces every external consumer—such as Prometheus or
Grafana (monitoring only), Home Assistant (container, VM, array, and notification controls), and interactive
administrators—to share full administrative privileges and prevents revoking or rotating one consumer's
credential without reconfiguring every other client.

The Management Agent extends ADR 0005 with **Scoped API tokens** persisted in the plugin configuration
directory (`tokens.json`) alongside 100% backward compatibility for the legacy single `API_TOKEN` and
`MCP_CONNECT_SECRET`:

- **Hashed persistence at rest:** Managed tokens are generated with a fixed `uma_` prefix plus 32
  cryptographically random bytes encoded with URL-safe base64. Plaintext tokens are returned only once on
  creation and are never stored on disk, logged, or included in metadata listings or diagnostics bundles.
  `tokens.json` stores only lowercase SHA-256 hex digests, metadata (`id`, `name`, `prefix`, `role`, optional
  `domains`, `created_at`, optional `expires_at`, optional `last_used_at`, `revoked`), and is written
  atomically (`CreateTemp` → `Chmod(0600)` tolerating FAT32 `EPERM`/`ENOTSUP` on `/boot` → `Sync` →
  `Rename` → best-effort parent directory sync). Verification computes the SHA-256 digest of the presented
  bearer token once and compares against every stored hash in constant time (`crypto/subtle`) without early
  exit. `last_used_at` updates in memory on match and persists on first use or at most once per hour per
  token to avoid USB flash write amplification.
- **Three-tier role model with optional operator domain allowlist:**
  - `read_only`: permits monitoring `GET` endpoints, `/metrics`, `/api/v1/ws`, `/api/v1/auth/me`, and
    read-only MCP tools except `get_user_script`, which needs the `operator` role with the `scripts` domain
    because script bodies can contain credentials. Explicitly denied `GET /api/v1/system/flash/backup`, `/api/v1/auth/tokens*`, and
    all mutating endpoints (`403 Forbidden`).
  - `operator`: inherits `read_only` plus operational control routes (Docker/Community Applications, VM,
    Array start/stop/parity/clear-disk-stats, Disks spinup/spindown, Shares/remote shares, Services,
    Notifications, Settings, UPS, System power/fans/CPU/tuning/MQTT/agent/plugin-update refresh, User
    Scripts, Alerts, Watchdog, Collectors). An optional canonical `domains` allowlist drawn from 15 exact
    domain identifiers (`alerts`, `array`, `collectors`, `disks`, `docker`, `logs`, `notifications`,
    `scripts`, `services`, `settings`, `shares`, `system`, `ups`, `vm`, `watchdog`) narrows write access to
    matching domains (`PUT /api/v1/settings/ups` accepts either `ups` or `settings`). Delegated automation
    paths also enforce target token domain scopes (failing closed to `admin` for unknown actions/tools):
    alert `action://` channels require the target controller's domain (`docker` or `vm`), watchdog `on_fail`
    remediation actions (e.g. `restart_container:*`) require the target domain (`docker`) on create, update,
    and manual run, and embedded autonomous agent sessions bind the caller's token scope so tool execution,
    action approval, and `auto_approve_tool` preference confirmation cannot exceed the token's permitted
    domains. Explicitly denied `admin`-only endpoints (`403 Forbidden`).
  - `admin`: full access across all REST and MCP endpoints, including token management
    (`/api/v1/auth/tokens*`), `/boot` flash backups (`GET`/`POST /api/v1/system/flash/backup`), ADR 0007
    plugin lifecycle mutations, array slot assignment (`PUT`/`DELETE /api/v1/array/slots/{slot}`), and MCP
    tool policy mutation (`PUT /api/v1/mcp/tool-policy`) to prevent privilege escalation.
- **Dynamic authentication activation and ADR 0005/0007 composition:**
  - Network bearer authentication (`401 Unauthorized` with `WWW-Authenticate: Bearer
realm="unraid-management-agent"` on missing, invalid, expired, or revoked credentials) activates whenever
    either legacy `API_TOKEN` is configured **or** at least one non-revoked managed
    token exists. When neither exists, ADR 0005's unauthenticated monitoring reads and network write-lock
    behavior remain unchanged; HTTP write-lock middleware, MCP write locking, and mDNS `mcp_auth=bearer|none`
    advertisement all track managed token creation and revocation dynamically at runtime.
  - Expiry ends a credential's access but never turns authentication off: expired tokens still count until they
    are revoked. If every admin token has expired, set `API_TOKEN` to regain access. WebSocket and SSE log
    streams re-check their managed token before every write and close once it is revoked or expired (#466, #467).
  - Non-admin tokens cannot publish to the agent's own `cmd/*` MQTT topics (#464) or read unredacted container
    environment values with `include_secrets` (#465), because both would exceed the token's scope.
  - Legacy `API_TOKEN` always authenticates as an implicit `admin` principal (`legacy: true`) and cannot be
    revoked via the token store.
  - `MCP_CONNECT_SECRET` continues authorizing only `/mcp/<secret>` per ADR 0005 with a connect-secret
    principal; it is never accepted on REST `/api/v1/*` routes and is explicitly rejected on non-MCP routes
    as defense-in-depth.
  - Every registered REST route must appear in the exhaustive RBAC route policy map (enforced by automated
    router-walk testing); unmapped routes fail closed as `admin`-only.
  - The verified `AuthPrincipal` is propagated on the HTTP request context for REST handlers and bridged
    through package-private transport proof in `TokenInfo.Extra` for per-message HTTP MCP enforcement,
    composing as a most-restrictive intersection with MCP read-only mode and per-tool policies.
  - Revoking the last active non-expired `admin` token is refused (`ErrLastAdminToken` / `409 Conflict`) when
    no legacy `API_TOKEN` is configured, preventing accidental admin lockout. Token management remains
    strictly REST-only with no MCP tools for creating, listing, or revoking API tokens.

## Consequences

- Operators can issue separate least-privilege credentials for monitoring stacks (`read_only`), Home
  Assistant or automation (`operator` with specific domains), and administrative maintenance (`admin`), and
  rotate or revoke each token independently without disrupting other clients.
- Existing deployments using only `API_TOKEN` or running tokenless under ADR 0005 require zero migration
  steps and retain identical HTTP status codes.
- Every new REST endpoint added to the router must declare its RBAC tier and canonical domain(s) in
  `daemon/services/api/rbac.go` or `TestRBACRoutePolicyCoversAllRoutes` will fail in CI.
- Corrupted `tokens.json` fails startup closed rather than silently disabling authentication.

## Considered options

- **Full Casbin or arbitrary per-endpoint ACL matrices:** Rejected as disproportionately complex to configure
  and audit on a single-server local Unraid appliance; three fixed roles plus 15 canonical operator domains
  cover monitoring, automation, and administration cleanly.
- **Multi-user password or OIDC login flows:** Out of scope for a headless local management daemon without a
  user directory; scoped bearer tokens integrate directly with Home Assistant, Prometheus, Grafana, scripts,
  and HTTP MCP clients.
- **Exposing token CRUD via MCP tools:** Rejected to keep credential issuance and revocation strictly outside
  autonomous AI tool execution.
- **Allowing `operator` tokens to edit `PUT /api/v1/mcp/tool-policy`:** Rejected because modifying per-tool
  policies could escalate privileges or weaken confirmation gates on MCP tools.

## Evidence

- [Managed SHA-256 token store and domain types](../../daemon/domain/auth_tokens.go)
- [Configuration auth and write-lock helpers](../../daemon/domain/config.go)
- [HTTP auth and dynamic write-lock middleware](../../daemon/services/api/middleware.go)
- [Exhaustive REST RBAC policy map and middleware](../../daemon/services/api/rbac.go)
- [REST and MCP request principal propagation](../../daemon/services/api/mcp_credentials.go)
- [Startup token store wiring](../../daemon/services/orchestrator.go)
- [Network write access and MCP tool policy (ADR 0005)](0005-separate-network-write-access-and-mcp-tool-policy.md)
- [Authenticated .plg plugin lifecycle and self-protection (ADR 0007)](0007-authenticated-plugin-lifecycle-and-self-protection.md)
- [Domain terminology (Scoped API token)](../../GLOSSARY.md)
