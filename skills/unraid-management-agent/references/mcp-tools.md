# MCP Tool Catalog

All **163 MCP tools** exposed by the Unraid Management Agent, grouped by purpose.

- **R** = read-only (`ReadOnlyHint: true`) — safe to call freely.
- **W** = write/control — changes the system.
- **⚠️** = destructive; **requires `confirm=true`** and explicit user approval.

Tool names are exact. Do not invent or alias them.

> Counts: 163 tools + 5 resources + 6 prompts. Resources and prompts are listed
> in `diagnostics.md`.
>
> **Scoped API token RBAC (HTTP MCP):** When authenticating to `/mcp` or
> `/mcp-stateless` with a managed `uma_...` token, `tools/list` and `tools/call`
> enforce `read_only`, optional domain-scoped `operator`, or `admin` roles
> (composed as the most-restrictive intersection with `--read-only` and tool
> policies). Plugin lifecycle mutations (`install_plugin`, `update_plugin`,
> `update_all_plugins`, `remove_plugin`, `cancel_plugin_operation`) and
> `backup_flash_drive` require `admin`. API token CRUD is strictly REST-only
> (`/api/v1/auth/tokens*`).

---

## System & Health (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `run_self_test` | OS-resilience self-test: Unraid version, overall health, capabilities, per-subsystem source status (healthy/degraded/unavailable) |
| R | `get_system_info` | Hostname, CPU/RAM usage, temperatures, uptime |
| R | `get_health_status` | Quick health summary (API status, uptime, basics) |
| R | `get_diagnostic_summary` | Broad snapshot: health, array, recent alerts |
| R | `system_health_report` | Prioritised findings across array/disks/containers/alerts |
| R | `find_root_cause` | Correlates cached signals to a likely root cause |
| R | `get_hardware_info` | Motherboard, CPU, memory (DMI/dmidecode) |
| R | `get_pci_devices` | Host PCI devices from sysfs with IOMMU groups, active driver, VFIO status (`vfio_only` filter), and `lspci` names |
| R | `get_usb_devices` | Attached host USB devices from sysfs with `lsusb` descriptions (USB serial numbers excluded for privacy) |
| R | `get_boot_info` | Current boot device, Unraid 7.3+ internal-boot eligibility flags (`var.ini`), and candidate drive warnings |
| R | `get_temperatures` | All detected temperature sensors |
| R | `get_registration` | License/registration type and key status |
| R | `get_network_info` | Interfaces, IPs, speeds, traffic stats |
| R | `get_network_access_urls` | LAN/WAN/WireGuard/mDNS/IPv6 access URLs |

`get_health_status` disk counts:

- `healthy_disks`: native status `DISK_OK`, SMART `PASSED`, and not above 50 °C.
- `warning_disks`: native status set and not `DISK_OK`, SMART set and not `PASSED` or `UNKNOWN`,
  a current pre-fail SMART attribute (`smart_exit_status` bit 4), or above 50 °C. A warning takes precedence.
- `unknown_disks`: SMART `UNKNOWN` or empty (for example, a disk in standby), or native status empty,
  and no warning condition applies.

The counts do not include the flash device, the Docker vDisk, the log filesystem and vacant
`DISK_NP*` slots without a device and ID. The sum of the counts can be less than the number of
disks from `list_disks`. `get_diagnostic_summary` lists only `warning_disks` disks in `disk_issues`.

## Storage — Array, Disks, Shares (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_array_status` | Array state, capacity, parity, disk assignments |
| R | `list_disks` | All disks (array, cache, unassigned) + health, SMART, firmware, interface, sector size, and partitions |
| R | `get_disk_info` | One disk's detail incl. SMART, firmware, interface, sector size, and partitions |
| R | `get_assignable_disks` | Physical drives in native `devs.ini` eligible for array or pool slot assignment (zero spin-up kernel metadata) |
| R | `get_parity_history` | Past parity checks: dates, durations, speeds, errors |
| R | `list_shares` | All network shares + settings/usage |
| R | `get_share_config` | Allocation method, cache, disk inclusion for a share |
| R | `get_unassigned_devices` | USB/unassigned disks |
| R | `get_remote_shares` | SMB/NFS/ISO remote share mount status + usage |

## Storage — ZFS (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_zfs_pools` | Pool health, capacity, config |
| R | `get_zfs_datasets` | Datasets, quotas, usage |
| R | `get_zfs_snapshots` | Snapshots across pools/datasets |
| R | `get_zfs_arc_stats` | ARC hit ratio + memory usage |

## Docker (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_containers` | All containers: status, resources, config |
| R | `search_containers` | Find containers by name/image/state |
| R | `get_container_info` | One container's detail |
| R | `get_container_logs` | Container stdout/stderr (docker logs) |
| R | `get_docker_log` | Docker **daemon** log |
| R | `get_container_size` | Writable-layer, rootfs, image, and nullable local log file (`size_log_bytes`) disk usage of a container |
| R | `get_docker_stats` | Aggregate CPU/memory across running containers |
| R | `list_docker_networks` | Docker networks: driver, scope, IPAM |
| R | `get_port_conflicts` | Host ports bound by more than one running container |
| R | `check_container_updates` | Check all containers for image updates |
| R | `check_container_update` | Check one container for an image update |
| R | `refresh_container_updates` | Force registry digest re-check (all) |

## Virtual Machines (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_vms` | All VMs: status + config |
| R | `search_vms` | Find VMs by name/state |
| R | `get_vm_info` | One VM's detail |
| R | `list_vm_snapshots` | Snapshots for a VM |

## Power & Sensors (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_ups_status` | UPS battery level, load, runtime |
| R | `get_ups_config` | Built-in `apcupsd` UPS configuration (`dynamix.apcupsd.cfg` + `apcupsd.conf` + defaults) and live running state |
| R | `get_nut_status` | NUT (Network UPS Tools) variables/metrics |
| R | `get_gpu_metrics` | GPU utilization, temp, memory |

## Logs & Processes (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_log_files` | Available log files |
| R | `get_log_content` | Tail/last-N lines of a log file |
| R | `get_syslog` | System log shortcut |
| R | `list_processes` | Processes with filtering (`name`, `command`, `pid`, `user`), sorting (`cpu`, `memory`, `pid`, `name`), `offset`/`limit` pagination, and `compact` mode |
| R | `list_process_io` | Top processes by current disk I/O rate |

## Notifications (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_notifications` | Alerts, warnings, info messages |
| R | `get_notifications_overview` | Counts by type/importance |
| R | `get_warnings_and_alerts` | Deduplicated unread warnings and alerts newest-first (optional `limit`, 1–200, default 50) |

## Settings & Collectors (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_system_settings` | Server name, timezone, security mode, date |
| R | `get_system_time` | Current UTC time, configured timezone, NTP state, and 4 positional NTP server slots |
| R | `list_timezones` | Selectable Unraid timezones (`value` IANA ID + `label`) from Unraid's timezone table |
| R | `get_ssh_settings` | Persistent SSH configuration (`enabled`, `port`) and live `sshd` daemon `running` status |
| R | `get_docker_settings` | Docker enabled state, image path, networking |
| R | `get_vm_settings` | VM Manager state, PCI/USB passthrough |
| R | `get_disk_settings` | Spindown delay, auto-start, spinup groups |
| R | `list_collectors` | All data collectors: status, intervals |
| R | `get_collector_status` | One collector's detail |
| R | `query_metric_history` | Buffered samples + stats for a metric series |

## Updates & Services (read/check)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_os_update` | Cached Unraid OS update availability |
| R | `check_plugin_updates` | Cached plugin update status |
| R | `refresh_plugin_updates` | Force a plugin update check (all) |
| R | `list_plugin_operations` | List active and recently completed in-memory plugin lifecycle operations |
| R | `get_plugin_operation` | Get status, bounded output lines, timestamps, and batch results for one plugin operation |
| R | `get_mover_status` | Mover active state, schedule, last run |
| R | `get_storage_topology` | SAS controllers, HBA ports, shelves (PSUs, fans, sensors, IOM firmware, cabling), drive paths |
| R | `get_network_cards` | PCI network cards: ASIC/PHY/MAC temperatures, port link state, SFP/QSFP optic diagnostics (DDM) |
| R | `get_service_status` | Status of one system service |
| R | `list_services` | All managed services + status |

## User Scripts (read)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_user_scripts` | Available User Scripts plugin scripts |
| R | `get_user_script` | Script body and metadata; needs an `operator` token with the `scripts` domain, or `admin` |

---

## Control — Containers & VMs (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W | `container_action` | start / stop / restart / pause / unpause a container |
| W ⚠️ | `container_action` (remove) | remove a container (+optional image) — requires confirm |
| W | `set_container_autostart` | Enable/disable a container's auto-start at boot with optional `wait_seconds` (0–3600) |
| W ⚠️ | `set_docker_autostart_order` | Atomically replace the whole autostart list, in order, with per-container `wait_seconds` (0–3600; omitted preserves existing). List every container that must keep autostarting: unlisted ones are removed and returned in `removed`. No `confirm` argument; get explicit user approval first |
| W | `vm_action` | start / stop / restart / pause / resume / hibernate / force-stop a VM |
| W ⚠️ | `vm_action` (reset) | hard-reset a running VM (power-cycle) — requires confirm |
| W ⚠️ | `update_container` | Update one container to latest image |
| W ⚠️ | `update_containers` | Sequentially update a selected subset of 1–100 containers (`containers`, optional `force`) |
| W ⚠️ | `update_all_containers` | Update all containers with available updates |
| W | `create_vm_snapshot` | Snapshot a VM |
| W ⚠️ | `delete_vm_snapshot` | Delete a VM snapshot (irreversible) |
| W ⚠️ | `restore_vm_snapshot` | Revert a VM to a snapshot (irreversible) |
| W | `clone_vm` | Clone a VM (source must be off) |

## Control — Array & Parity (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W ⚠️ | `array_action` | Start or **stop** the array (stop = data inaccessible) |
| W | `parity_check_action` | Start a parity check |
| W | `parity_check_stop` | Stop a running parity check |
| W | `parity_check_pause` | Pause a parity check |
| W | `parity_check_resume` | Resume a paused parity check |

## Control — Disks (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W | `disk_spin_down` | Spin a disk down (saves power) |
| W | `disk_spin_up` | Spin a disk up from standby |
| W | `clear_disk_stats` | Reset array disk I/O statistics counters (system-wide) |

## Control — System & Services (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W ⚠️ | `system_reboot` | Reboot the server |
| W ⚠️ | `system_shutdown` | Power off the server |
| W | `service_action` | start / stop / restart a system service |
| W | `update_system_time` | Persist timezone, NTP sync, NTP servers, or manual date/time via `emhttpd` (confirm=true) |
| W ⚠️ | `update_ssh_settings` | Persist SSH enabled state or port (`1–65535`) via `emhttpd` with port-collision guardrails (confirm=true) |
| W ⚠️ | `update_ups_config` | Persist built-in `apcupsd` UPS configuration (tri-state `override_ups_capacity`, transactional rollback; confirm=true) |
| W | `backup_flash_drive` | Create a pure-Go ZIP backup of `/boot` saved atomically (`0600`) under `/mnt/...` and return metadata only (`confirm=true`) |
| W ⚠️ | `execute_user_script` | Run a User Scripts script |
| W | `collector_action` | Enable/disable a collector at runtime |
| W | `update_collector_interval` | Change a collector's interval (5–86400s) |

## Control — Notifications (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W | `create_notification` | Create a system notification (`title`, `importance`, optional `if_unique` deduplication) |
| W | `archive_notifications` | Archive unread notifications by `ids` (1–200) or `all=true` (optional `importance`; `confirm=true` on `all=true`) |
| W | `unarchive_notifications` | Unarchive archived notifications by `ids` (1–200) or `all=true` (skips live unread copies; `confirm=true` on `all=true`) |
| W ⚠️ | `delete_archived_notifications` | Permanently purge all archived `.notify` files (preserves directory/non-`.notify` files; `confirm=true`) |

## Control — Plugins & Remote Shares (write)

| R/W | Tool | Purpose |
| --- | --- | --- |
| W ⚠️ | `install_plugin` | Validate an HTTPS `.plg` URL and start an async plugin install (verified HTTP credential + confirm=true) |
| W ⚠️ | `update_plugin` | Start an async update for an installed user plugin; checks for a new version first, and `force` overrides failed validation but not incompatibility (verified HTTP credential + confirm=true) |
| W ⚠️ | `update_all_plugins` | Sequentially update all plugins with `update_available` in one async op (verified HTTP credential + confirm=true) |
| W ⚠️ | `remove_plugin` | Start an async removal for an installed user plugin; cannot be cancelled once running (verified HTTP credential + confirm=true) |
| W | `cancel_plugin_operation` | Cancel a plugin operation and terminate its process group; a running removal is refused (verified HTTP credential) |
| W ⚠️ | `remote_share_action` | Mount/unmount an SMB/NFS remote share by source (confirm=true) |

---

## Alerting

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_alert_rules` | All alert rules (expr, severity, channels, enabled) |
| R | `get_alert_rule` | One alert rule by ID |
| R | `get_alert_status` | Evaluation status of enabled rules (ok/pending/firing) |
| R | `get_firing_alerts` | Only currently firing rules |
| R | `get_alert_history` | Recent alert events (firing/resolved) |
| R | `list_alert_templates` | Curated, disabled-by-default rule templates |
| W | `create_alert_rule` | Create a rule from an expr-lang expression |
| W | `enable_alert_template` | Enable a curated template by ID |
| W ⚠️ | `delete_alert_rule` | Delete a rule (confirm=true) |

## Health Checks (Watchdog)

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_health_checks` | All probes (type, target, interval, enabled) |
| R | `get_health_check` | One probe by ID |
| R | `get_health_check_status` | Healthy/unhealthy state, failures, last check |
| R | `get_health_check_history` | Recent state-change events |
| W | `create_health_check` | Create an HTTP/TCP/container-state probe |
| W | `run_health_check` | Manually trigger a probe |
| W ⚠️ | `delete_health_check` | Delete a probe (confirm=true) |

## Remediation Runbooks

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `list_runbooks` | Reviewed remediation runbooks + step shapes |
| W ⚠️ | `run_runbook` | Run a runbook (dry-run unless confirm=true) |

## Autonomous Agent

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `agent_get_session` | One session (status, steps, pending approval) |
| R | `agent_list_sessions` | All sessions, newest first |
| R | `agent_get_memory` | Episodic incidents + learned preferences |
| W | `agent_start_session` | Start an autonomous investigate/remediate session |
| W | `agent_approve_action` | Approve/deny an awaited high-risk action |
| W | `agent_send_message` | Continue a finished session with a follow-up |
| W | `agent_confirm_preference` | Activate a pending learned preference |

## Fan Control

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_fan_status` | Fan speeds, modes, profiles, config |
| W ⚠️ | `set_fan_speed` | Set PWM speed for a fan (confirm=true) |
| W ⚠️ | `set_fan_mode` | automatic (BIOS) or manual (software) (confirm=true) |
| W ⚠️ | `set_fan_profile` | Assign a temp-curve profile (quiet/balanced/performance) (confirm=true) |
| W ⚠️ | `create_fan_profile` | Create a custom temp-curve profile (confirm=true) |
| W ⚠️ | `restore_fan_defaults` | Return all fans to automatic (safe) (confirm=true) |

## CPU Control

| R/W | Tool | Purpose |
| --- | --- | --- |
| W | `set_cpu_governor` | Set scaling governor (performance/powersave/ondemand…) |

## System Tuning

| R/W | Tool | Purpose |
| --- | --- | --- |
| R | `get_tuning_status` | Turbo boost, disk cache (vm.dirty_*), inotify limits |
| W | `set_turbo_boost` | Enable/disable Intel Turbo / AMD Performance Boost |
| W | `set_disk_cache` | Set vm.dirty_* disk cache parameters |
| W | `set_inotify_limits` | Set inotify kernel limits (max_user_watches, …) |
