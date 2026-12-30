# Unraid Management Agent

The Management Agent exposes monitoring and control of one Unraid server to external consumers.
This vocabulary distinguishes server resources, collection policy, and access to control operations.

## Language

### Server and consumers

**Management Agent**:
The community Unraid plugin that exposes a server's monitoring data and supported control operations.
_Avoid_: Home Assistant integration, official Unraid API.

**Embedded AI agent**:
The optional assistant within the Management Agent that uses a language model and server tools.
_Avoid_: Management Agent when referring specifically to the assistant.

**VM guest telemetry**:
Measurements taken inside a configured virtual machine, distinct from the host's view of that VM.

**Resource icon**:
The icon Unraid associates with a container or VM: a locally cached or installed image, or an external icon URL.
_Avoid_: Fallback icon, consumer icon.

**Boot config file**:
A persisted Unraid configuration file stored on the server's boot device (such as `ident.cfg` or `shares/<name>.cfg`), distinct from live runtime state.
_Avoid_: Runtime state, emhttp INI state.

**Orphaned container**:
A Docker container on Unraid that has neither a matching native Docker Manager user template (`templates-user/*.xml`) nor the Docker Manager label (`net.unraid.docker.managed=dockerman`) nor Docker Compose project labels (`com.docker.compose.project`), reported with `managed_by: "other"` and `is_orphaned: true`. Several templates with the same name still count as a match, and a failed template scan never marks a container orphaned.
_Avoid_: Calling Docker Compose containers orphaned, or conflating orphaned containers with dangling images.

**Tailscale container integration**:
Unraid 7.x's built-in per-container Tailscale sidecar configuration detected from `net.unraid.docker.tailscale.*` labels or `TAILSCALE_STATE_DIR`, queried locally via Docker exec without outbound Tailscale internet requests and with raw `auth_url` login tokens omitted.
_Avoid_: Host-level Tailscale telemetry or external Tailscale control-plane API queries.

**VFIO-bound device**:
A host PCI device whose active kernel driver is `vfio-pci` (`vfio_bound: true`), reserving it from host drivers for direct assignment to a virtual machine. Distinct from a VFIO-configured device (`vfio_configured: true`), which is listed in `/boot/config/vfio-pci.cfg` for boot-time isolation but may still be bound to a host driver until reboot.
_Avoid_: Host-managed PCI device, USB passthrough device, calling a `vfio-pci.cfg`-only device VFIO-bound.

### Collection and source health

**Collector**:
A part of the Management Agent that collects one class of data, such as disk, container, or UPS data.

**Collection mode**:
The server-wide choice between Dynamic mode and Manual mode for scheduling collectors.

**Dynamic mode**:
The collection mode in which the Management Agent chooses collection timing according to demand,
resource policy, and monitoring requirements.
_Avoid_: Manual mode, automatic hardware detection.

**Manual mode**:
The collection mode in which enabled collectors run at their configured intervals.
_Avoid_: Dynamic mode, on-demand collection.

**Demand**:
Evidence that a consumer is using a collector's data, through a subscription or a recent read.
_Avoid_: Configured interval, collector enabled state.

**Hardware-gated collector**:
A collector whose eligibility to run depends on the presence of its required hardware.

**Capability**:
A detected server facility, such as a required binary, operating-system source, or hardware class.
Its presence can be confirmed, absent, or unknown.

**Source health**:
The condition of the source that gives a collector its data.
A source may be healthy, degraded, unavailable, or intentionally disabled.
_Avoid_: Hardware presence, overall server health.

### Storage

**Array**:
Unraid's collection of assigned data disks and any parity disks, distinct from named storage pools.
_Avoid_: Pool, all server storage.

**Pool**:
A named Unraid storage resource separate from the array. A pool can use ZFS or another supported filesystem.
_Avoid_: Array, cache when no particular pool is meant.

**Parity disk**:
An array disk assigned to parity information used to reconstruct data after a supported disk failure.
_Avoid_: Data disk, backup.

**Parity check**:
An operation that checks array parity consistency and may correct parity when configured to do so.
_Avoid_: Backup, filesystem scrub.

**User share**:
A named Unraid view of files stored on its assigned pool or array storage.
_Avoid_: Remote share, storage pool.

**Share content usage**:
The measured space that the contents of a user share use. A zero value records a measurement of zero bytes. An unavailable value means there is no measurement.
_Avoid_: Backing storage usage, share capacity.

**Backing storage usage**:
The used, free, and total capacity of the pool or array backing a user share.
Multiple shares on the same storage can report the same backing storage usage.
_Avoid_: Share content usage, per-share quota.

**Exclusive share**:
A user share whose access goes directly to its pool, bypassing Unraid's FUSE user-share layer.
_Avoid_: Private share, access-control setting.

**FUSE fallback**:
The condition in which an exclusive-eligible user share uses the FUSE user-share layer instead of direct pool access.

**Assignable disk**:
A physical drive reported in Unraid's native `devs.ini` as unassigned and eligible for assignment to an array or pool slot, independent of whether the Unassigned Devices plugin is installed.
_Avoid_: Unassigned device, array disk.

**Unassigned device**:
A locally attached storage device managed outside the array and named pools through Unassigned Devices.
_Avoid_: Array disk, remote share, assignable disk.

**Remote share**:
A network filesystem mounted on the Unraid server through Unassigned Devices.
_Avoid_: User share, locally attached unassigned device.

**Storage topology**:
The relationships among storage controllers, enclosures, slots, and attached drives.
_Avoid_: Filesystem layout, user-share layout.

**Enclosure**:
A storage chassis or expander that groups drive slots and associated hardware information.
_Avoid_: Storage pool, array.

### Control and automation

**MCP read-only mode**:
The Management Agent setting that prevents state-changing MCP tools while retaining monitoring tools.
_Avoid_: REST read-only mode, Home Assistant read-only mode.

**Network write lock**:
The refusal of network control operations when no API token (neither legacy `API_TOKEN` nor any active managed Scoped API token) is configured and unauthenticated writes are not allowed.
_Avoid_: MCP read-only mode.

**Scoped API token**:
A named, SHA-256-hashed bearer credential (`uma_` prefix) persisted in `tokens.json` with a fixed role (`read_only`, `operator` with an optional canonical domain allowlist, or `admin`), optional expiration, and independent revocation. Distinct from the legacy global `API_TOKEN` (implicit `admin`) and `MCP_CONNECT_SECRET` (MCP-path-only credential).
_Avoid_: Legacy `API_TOKEN`, `MCP_CONNECT_SECRET`, user account or OIDC session.

**Tool policy**:
The access policy for an individual MCP tool, distinct from the server's network authentication policy.

**Alert rule**:
A condition evaluated against server monitoring data that can produce an alert and configured notifications.
_Avoid_: Home Assistant repair issue.

**Watchdog**:
The optional server supervision facility that checks services and can perform configured recovery actions.
_Avoid_: Alert rule, collector.

**Plugin operation**:
An asynchronous Unraid `.plg` plugin install, update, batch update, or removal tracked in memory with a unique identifier, bounded output, live WebSocket updates, and process-group cancellation.
_Avoid_: Plugin update check, Community Applications install attempt.

**Protected plugin**:
A core Unraid plugin (`unRAIDServer`, `unRAIDServer-`, `dynamix`) or the Management Agent itself (`unraid-management-agent`) that the Management Agent refuses to install over, update, or remove, directing the operator to Unraid's native Plugin Manager instead.
_Avoid_: Built-in plugin when referring to lifecycle mutation guardrails.

**Persistent service configuration**:
Service settings applied through Unraid's management daemon (`emhttpd`) so both live runtime state and the boot config file stay synchronized across reboots.
_Avoid_: Transient service action, boot-config-only edit.

**Transient service action**:
Starting, stopping, or restarting a running service daemon without altering its persisted boot configuration.
_Avoid_: Persistent service configuration.
