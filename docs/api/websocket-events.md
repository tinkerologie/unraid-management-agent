# WebSocket Events Documentation

## Overview

The agent sends collector events over WebSocket connections. This guide describes common events and their payloads.

**WebSocket Endpoint**: `ws://<host>:<port>/api/v1/ws`  
**Default Port**: 8043  
**Protocol**: WebSocket (ws://)

---

## Event Architecture

### Event Flow

```
Collector → Event Bus → API Server Cache
                      → WebSocket Hub → Connected Clients
```

### Event Structure

The `event` field usually contains the topic name. This example shows a system update.

```json
{
  "event": "system_update",
  "timestamp": "2025-10-02T14:02:59.850035377+10:00",
  "data": { ... }
}
```

### Event Identification

Read `event` to select the event handler. If the agent sends `update`, check the payload for its own event name. The collector state event uses this format.

---

## Available Events

The agent sends events when collectors publish data. The rate depends on the collection mode, collector settings,
and change events. See [Collection Mode](../guides/configuration.md#collection-mode) for scheduling.

### 1. System Update (`system_update`)

**Collector**: `SystemCollector`  
**Topic**: `system_update`

**Identification**: Contains `hostname` AND `cpu_usage_percent`

**Data Structure**:

```json
{
  "hostname": "Tower",
  "version": "1.0.0",
  "uptime_seconds": 86400,
  "cpu_usage_percent": 12.5,
  "cpu_model": "Intel(R) Core(TM) i7-8700 CPU @ 3.20GHz",
  "cpu_cores": 6,
  "cpu_threads": 12,
  "cpu_mhz": 3200.0,
  "cpu_temp_celsius": 38.0,
  "ram_usage_percent": 45.2,
  "ram_total_bytes": 17179869184,
  "ram_used_bytes": 7767482368,
  "ram_free_bytes": 9412386816,
  "ram_buffers_bytes": 0,
  "ram_cached_bytes": 0,
  "server_model": "System Product Name",
  "bios_version": "1234",
  "bios_date": "01/01/2020",
  "motherboard_temp_celsius": 35.0,
  "fans": [
    {
      "name": "CPU Fan",
      "rpm": 1200
    }
  ],
  "timestamp": "2025-10-02T14:02:59.789972296+10:00"
}
```

**Key Fields**:

- `hostname` - Server hostname
- `cpu_usage_percent` - Overall CPU usage (0-100) since the previous successful collection;
  the first reading after collector start is the average since boot.
- `cpu_per_core_usage` - Optional per-core usage map from the same snapshot. New cores and reset counters
  use the since-boot average. Zero deltas retain the previous reading and baseline. Failed CPU reads
  preserve the baseline, so the next successful reading spans the gap.
- `cpu_temp_celsius` - CPU temperature
- `ram_usage_percent` - RAM usage (0-100)
- `motherboard_temp_celsius` - Motherboard temperature (`null` when unmeasured)
- `fans[]` - Array of fan sensors with RPM. A fan on a discrete GPU also has `role` (`gpu`) and
  `pci_id` (full PCI ID). See the [REST API reference](rest-api.md) for the fan names

---

### 2. Array Status Update (`array_status_update`)

**Collector**: `ArrayCollector`  
**Topic**: `array_status_update`

**Identification**: Contains `state` AND `parity_check_status` AND `num_disks`

**Data Structure**:

```json
{
  "state": "STARTED",
  "num_disks": 8,
  "num_data_disks": 6,
  "num_parity_disks": 2,
  "sync_percent": 100.0,
  "parity_valid": true,
  "parity_check_status": "idle",
  "parity_check_running": false,
  "parity_check_progress": 0.0,
  "timestamp": "2025-10-02T14:02:59.850035377+10:00"
}
```

**Key Fields**:

- `state` - Array state: "STARTED", "STOPPED", "STARTING", "STOPPING"
- `parity_valid` - Parity validation status
- `parity_check_running` - Whether parity check is active
- `parity_check_progress` - Parity check progress (0-100)

---

### 3. Disk List Update (`disk_list_update`)

**Collector**: `DiskCollector`  
**Topic**: `disk_list_update`

**Identification**: Contains `device` AND `mount_point`

**Data Structure** (array of disks):

```json
[
  {
    "id": "disk1",
    "device": "sda",
    "name": "disk1",
    "status": "DISK_OK",
    "size_bytes": 4000787030016,
    "used_bytes": 2000000000000,
    "free_bytes": 2000787030016,
    "temperature_celsius": 35.0,
    "smart_status": "PASSED",
    "smart_errors": 0,
    "spindown_delay": 0,
    "filesystem": "xfs",
    "mount_point": "/mnt/disk1",
    "usage_percent": 50.0,
    "power_on_hours": 12345,
    "power_cycle_count": 100,
    "read_bytes": 1234567890,
    "write_bytes": 987654321,
    "read_ops": 5000000,
    "write_ops": 4500000,
    "io_utilization_percent": 5.0,
    "timestamp": "2025-10-02T14:02:59.850035377+10:00"
  }
]
```

**Key Fields**:

- `id` - Disk identifier (disk1, disk2, parity, cache)
- `temperature_celsius` - Disk temperature (`null` if spun down or unreadable; measured 0 stays 0)
- `smart_status` - SMART health status
- `smart_errors` - Count of SMART errors
- `usage_percent` - Disk usage percentage

---

### 4. Container List Update (`container_list_update`)

**Collector**: `DockerCollector`  
**Topic**: `container_list_update`

**Identification**: Contains `image` AND `ports` AND (`id` OR `container_id`)

**Data Structure** (array of containers):

```json
[
  {
    "id": "abc123",
    "name": "nginx",
    "image": "nginx:latest",
    "state": "running",
    "status": "Up 2 hours",
    "cpu_percent": 0.5,
    "memory_usage_bytes": 52428800,
    "memory_limit_bytes": 2147483648,
    "network_rx_bytes": 1234567,
    "network_tx_bytes": 7654321,
    "ports": [
      {
        "container_port": 80,
        "host_port": 8080,
        "protocol": "tcp"
      }
    ],
    "icon_url": "https://example.com/icons/nginx.png",
    "has_local_icon": true,
    "icon_hash": "3f2a9c1b7d4e6f80",
    "timestamp": "2025-10-02T14:02:59.850035377+10:00"
  }
]
```

**Key Fields**:

- `state` - Container state: "running", "paused", "stopped", "exited"
- `cpu_percent` - CPU usage percentage
- `memory_usage_bytes` - Memory usage in bytes
- `ports[]` - Port mappings
- `icon_url` - External `http`/`https` icon URL from the Docker Manager label or user template; omitted when none
- `has_local_icon` - `true` when `GET /api/v1/docker/{id}/icon` can serve a validated local icon; omitted otherwise
- `icon_hash` - Short digest of the local icon, equal to that endpoint's `ETag`; changes when the icon changes

---

### 5. VM List Update (`vm_list_update`)

**Collector**: `VMCollector`  
**Topic**: `vm_list_update`

**Identification**: Contains `state` AND `cpu_count`

**Data Structure** (array of VMs):

```json
[
  {
    "id": "1",
    "name": "Ubuntu",
    "state": "running",
    "cpu_count": 4,
    "memory_allocated_bytes": 4294967296,
    "memory_used_bytes": 2147483648,
    "disk_path": "/mnt/user/domains/Ubuntu/vdisk1.img",
    "disk_size_bytes": 53687091200,
    "autostart": true,
    "persistent": true,
    "has_local_icon": true,
    "icon_hash": "9b1e04c7a2d35f68",
    "timestamp": "2025-10-02T14:02:59.850035377+10:00"
  }
]
```

**Key Fields**:

- `state` - VM state: "running", "paused", "shut off", "crashed"
- `cpu_count` - Number of virtual CPUs
- `memory_allocated_bytes` - Maximum configured memory
- `memory_used_bytes` - Guest memory use or host QEMU RSS. A value of 0 can mean that data is unavailable.
- `disk_path` - Primary disk source, empty when unavailable
- `disk_size_bytes` - Guest-visible capacity, 0 when unavailable
- `autostart` - Whether VM starts automatically
- `icon_url`, `has_local_icon`, `icon_hash` - VM icon, as for containers; the local icon is served by `GET /api/v1/vm/{id}/icon`

`memory_allocated_bytes` gives the configured maximum. `memory_used_bytes` is 0 when the VM does not run.
For a running VM, the collector uses `available - unused` if both guest balloon values are valid.
If guest values are unavailable, the collector uses the host QEMU resident set size (RSS) or reports 0.
QEMU overhead can make RSS larger than the configured maximum.
Guest values require a balloon driver that reports statistics. The collector does not set the statistics interval.

The primary disk is the first `device="disk"` entry with a source in the domain XML.
The collector skips CD-ROM and floppy devices.
`disk_path` gives the source path or identifier. The collector resolves storage volumes to paths when possible.
If the source is unavailable, `disk_path` is empty.
`disk_size_bytes` gives the virtual capacity that the guest sees, in bytes.
The collector tries to read capacity in all VM states. A value of 0 means that capacity is unavailable.

---

### 5a. VM Guest Update (`vm_guest_update`)

**Frequency**: Every `vm_guest_agent.interval` seconds (default 30) and after each custom sensor run
**Collector**: `VMCollector` (only when `vm_guest_agent` lists VMs)
**Topic**: `vm_guest_update`

**Identification**: Contains `vm_name` AND `agent_connected`

**Data Structure** (array, one entry per configured VM):

```json
[
  {
    "vm_name": "Windows 11",
    "running": true,
    "agent_connected": true,
    "hostname": "WIN11",
    "os_name": "Microsoft Windows 11 Pro",
    "filesystems": [{ "mountpoint": "C:\\", "type": "NTFS", "total_bytes": 1073741819904, "used_bytes": 173512880128 }],
    "gpus": [
      {
        "index": 0,
        "name": "NVIDIA GeForce RTX 4090",
        "temperature_celsius": 34,
        "utilization_percent": 12,
        "memory_used_bytes": 13631488,
        "memory_total_bytes": 25757220864,
        "power_watts": 63.29,
        "fan_percent": 0,
        "clock_mhz": 2535
      }
    ],
    "disks": [
      {
        "model": "WD_BLACK SN850X 4000GB",
        "serial": "E823_8FA6_BF53_0001_001B_448B_4EB4_93E5.",
        "bus": "NVMe",
        "temperature_celsius": 35,
        "temperature_max_celsius": 90,
        "wear_percent": 1
      }
    ],
    "sensors": [{ "name": "fps", "value": "144", "updated_at": "2026-10-14T12:00:05Z" }],
    "timestamp": "2026-10-14T12:00:00Z"
  }
]
```

**Key Fields**:

- `running` / `agent_connected` - whether the VM is running and its guest agent answers
- `gpus`, `disks`, `filesystems` - readings are `null` while the VM is off or a reading is unavailable; the entries seen last stay listed
- `sensors[].value` - trimmed output of a custom command, `null` while the VM is off or after a failed run (`error` says why)

---

### 6. UPS Status Update (`ups_status_update`)

**Collector**: `UPSCollector`  
**Topic**: `ups_status_update`

**Identification**: Contains `connected` AND `battery_charge_percent`

**Data Structure**:

```json
{
  "connected": true,
  "status": "OL",
  "load_percent": 25.0,
  "battery_charge_percent": 100.0,
  "runtime_left_seconds": 3600,
  "power_watts": 150.0,
  "nominal_power_watts": 600.0,
  "input_voltage": 230.0,
  "output_voltage": 230.0,
  "battery_voltage": 27.1,
  "line_frequency": 50.0,
  "temperature_celsius": null,
  "time_on_battery_seconds": 0,
  "cumulative_time_on_battery_seconds": null,
  "transfer_count": 2,
  "self_test": "OK",
  "serial_number": "3B1234X56789",
  "model": "Back-UPS RS 1500G",
  "timestamp": "2025-10-02T14:02:59.850035377+10:00"
}
```

**Key Fields**:

- `connected` - Whether UPS is connected
- `status` - UPS status as reported by apcupsd ("ONLINE", "ONBATT") or NUT ("OL", "OB LB")
- `battery_charge_percent` - Battery charge (0-100)
- `runtime_left_seconds` - Estimated runtime
- `load_percent` - Load percentage
- `power_watts` - Power draw: NUT's `ups.realpower`, or nominal power × load when the UPS reports both
- `input_voltage`, `output_voltage`, `battery_voltage` - Volts
- `line_frequency` - Input line frequency in hertz
- `temperature_celsius` - Internal UPS temperature
- `time_on_battery_seconds` - Seconds on battery in the current outage
- `cumulative_time_on_battery_seconds` - Total seconds on battery (apcupsd only)
- `transfer_count` - Number of transfers to battery
- `self_test` - Last self-test result as reported by apcupsd or NUT (omitted when unknown)
- `serial_number` - UPS serial number (omitted when unknown)

The numeric fields are `null` when the UPS does not report the value (many
UPSes have no load or power reading). They are never sent as a made-up `0`.

---

### 7. GPU Update (`gpu_metrics_update`)

**Collector**: `GPUCollector`  
**Topic**: `gpu_metrics_update`

**Identification**: Contains `available` AND `driver_version` AND `utilization_gpu_percent`

**Data Structure** (array of GPUs):

```json
[
  {
    "available": true,
    "name": "Intel UHD Graphics 630",
    "driver_version": "i915",
    "temperature_celsius": null,
    "memory_temperature_celsius": null,
    "cpu_temperature_celsius": 34,
    "utilization_gpu_percent": 0,
    "utilization_memory_percent": null,
    "memory_total_bytes": null,
    "memory_used_bytes": null,
    "power_draw_watts": null,
    "timestamp": "2025-10-02T14:02:59.789972296+10:00"
  }
]
```

**Key Fields**:

- `available` - Whether GPU is available
- `name` - GPU model name
- `driver_version` - GPU driver version; for Intel, the bound driver name plus module version when available
- `memory_temperature_celsius` - GPU memory (VRAM) temperature from the GPU's own hwmon
- `cpu_temperature_celsius` - CPU temp (for iGPUs)
- `utilization_gpu_percent` - GPU utilization
- `power_draw_watts` - Power consumption

GPU temperature, memory temperature, power, memory total, memory used and memory utilisation are `null` when
unmeasured, with keys retained. Measured zero values remain numbers. CPU temperature is separate from GPU temperature.

---

### 8. Network List Update (`network_list_update`)

**Collector**: `NetworkCollector`  
**Topic**: `network_list_update`

**Identification**: Contains `mac_address` AND `bytes_received`

**Data Structure** (array of interfaces):

```json
[
  {
    "name": "eth0",
    "mac_address": "00:11:22:33:44:55",
    "ip_address": "192.168.1.100",
    "speed_mbps": 1000,
    "state": "up",
    "bytes_received": 1234567890,
    "bytes_sent": 987654321,
    "packets_received": 5000000,
    "packets_sent": 4500000,
    "errors_received": 0,
    "errors_sent": 0,
    "timestamp": "2025-10-02T14:02:59.850035377+10:00"
  }
]
```

**Key Fields**:

- `name` - Interface name (eth0, br0, etc.)
- `state` - Interface state: "up", "down"
- `speed_mbps` - Link speed in Mbps
- `bytes_received` / `bytes_sent` - Traffic counters

---

### 9. Share List Update (`share_list_update`)

**Collector**: `ShareCollector`  
**Topic**: `share_list_update`

**Identification**: Contains `name` AND `path` AND `storage_total_bytes`

**Data Structure** (array of shares):

```json
[
  {
    "name": "appdata",
    "path": "/mnt/user/appdata",
    "storage_used_bytes": 53687091200,
    "storage_free_bytes": 53687091200,
    "storage_total_bytes": 107374182400,
    "storage_usage_percent": 50.0,
    "total_bytes": 107374182400,
    "used_bytes": 53687091200,
    "free_bytes": 53687091200,
    "usage_percent": 50.0,
    "timestamp": "2025-10-02T14:02:59.850035377+10:00"
  }
]
```

**Key Fields**:

- `name` - Share name
- `path` - Mount path
- `used_bytes` - Measured share content, including mounted descendants visible beneath the share;
  omitted when unknown, `0` when empty
- `storage_used_bytes`, `storage_free_bytes`, `storage_total_bytes` - Backing pool/array space in bytes
- `storage_usage_percent` - Backing pool/array usage percentage
- `free_bytes`, `total_bytes`, `usage_percent` - Deprecated aliases of the corresponding storage fields

Measured usage is available only for cache-only shares on their assigned mounted ZFS pool when all members
are known spinning. Descendants count only when mounted at or beneath the share dataset's mountpoint;
unknown mount metadata leaves usage unknown. The storage figures are shared by shares on the same storage.

---

## Event Frequency Summary

In Manual mode, collector settings determine polling intervals. Some collectors also run on change events.
In Dynamic mode, collector policies, consumer demand, and change events determine the schedule.
See [Collection Mode](../guides/configuration.md#collection-mode) for the schedules.

---

## Connection Management

### WebSocket Settings

- **Ping Interval**: 30 seconds
- **Max Clients**: 10 concurrent connections
- **Buffer Size**: 256 messages
- **Read Deadline**: 60 seconds

### Reconnection Strategy

The Home Assistant integration uses exponential backoff for reconnections:

- Delays: 1s, 2s, 4s, 8s, 16s, 32s, 60s (max)
- Max retries: 10
- Automatic reconnection on disconnect

---

## Usage Examples

### Python WebSocket Client

```python
import asyncio
import aiohttp

async def monitor_events():
    async with aiohttp.ClientSession() as session:
        async with session.ws_connect('ws://192.168.1.100:8043/api/v1/ws') as ws:
            async for msg in ws:
                if msg.type == aiohttp.WSMsgType.TEXT:
                    data = msg.json()
                    print(f"Event: {data['event']}")
                    print(f"Data: {data['data']}")

asyncio.run(monitor_events())
```

### JavaScript WebSocket Client

```javascript
const ws = new WebSocket("ws://192.168.1.100:8043/api/v1/ws");

ws.onmessage = (event) => {
  const message = JSON.parse(event.data);
  console.log(`Event: ${message.event}`, message.data);
};
```

---

## Testing & Monitoring

### Check the event stream

Use the WebSocket client examples above or connect with `wscat`. If the agent requires a token,
send the bearer header. See [Authentication](../guides/configuration.md#authentication).

The number of events depends on the collection mode, collector settings, and activity on the server.

## PSU telemetry updates

`psu_status_update` carries the same `PSUStatus` payload as `GET /api/v1/psu`, including
empty/unavailable snapshots after removal or disable. See [PSU telemetry](../guides/psu-telemetry.md).
