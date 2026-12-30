# API Reference Guide

Use this guide to send requests to the Unraid Management Agent. Open `/swagger/` on the agent for the generated REST reference.

**Base URL**: `http://YOUR_UNRAID_IP:8043/api/v1`

---

## Table of Contents

- [Authentication](#authentication)
- [Response Format](#response-format)
- [Error Handling](#error-handling)
- [Code Examples](#code-examples)
  - [Python Examples](#python-examples)
  - [JavaScript Examples](#javascript-examples)
  - [TypeScript Examples](#typescript-examples)
- [System & Health](#system--health)
- [Array Management](#array-management)
- [Disks](#disks)
- [Shares](#shares)
- [Docker Containers](#docker-containers)
- [Virtual Machines](#virtual-machines)
- [Hardware](#hardware)
- [Log Files](#log-files)
- [Configuration](#configuration)
- [OS & Mover](#os--mover)
- [Storage Topology](#storage-topology)
- [Alerting & Trend Analysis](#alerting--trend-analysis)
- [AI Remediation Toolkit](#ai-remediation-toolkit)
- [WebSocket](#websocket)
- [Prometheus Metrics](#prometheus-metrics)
- [Security Best Practices](#security-best-practices)
- [Rate Limiting](#rate-limiting)
- [Best Practices](#best-practices)

---

## Authentication

Bearer authentication activates automatically whenever either the legacy `API_TOKEN` is configured **or** at least one non-revoked managed API token exists in `/boot/config/plugins/unraid-management-agent/tokens.json`. Send `Authorization: Bearer <token>` on every protected request (including `/api/v1/ws`, `/mcp`, and `/mcp-stateless`). The agent keeps `GET /api/v1/health` and `/swagger/` open. Expired tokens still count, so expiry never opens the API; revoke them, or set `API_TOKEN` to regain access if every admin token has expired.

Without any configured token, the agent permits `GET`, `HEAD`, and `OPTIONS` requests and WebSocket subscriptions. It returns `403 Forbidden` for network writes unless you enable `ALLOW_UNAUTHENTICATED_WRITES` (high-impact credential-gated routes such as `/api/v1/auth/tokens*`, `/api/v1/system/flash/backup`, `/api/v1/array/slots/*`, plugin lifecycle mutations, and Community Applications installs always require a verified bearer token). See [Authentication](../guides/configuration.md#authentication) and [ADR 0009](../adr/0009-scoped-api-tokens-and-rbac.md).

### Roles and Operator Domains

Legacy `API_TOKEN` always authenticates as an implicit `admin` principal (`legacy: true`). Managed API tokens (`uma_...`) store only SHA-256 hashes at rest and enforce one of three roles:

| Role        | Permitted Access                                                                                                                                                          | Denied (`403 Forbidden`)                                                                                                                                                                                                                                  |
| ----------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `read_only` | All monitoring `GET` endpoints, `/metrics`, `/api/v1/ws`, `/api/v1/auth/me`, and read-only MCP tools (plus read/dry-run mode on `system_health_report` and `run_runbook`) | `GET /api/v1/system/flash/backup`, `/api/v1/auth/tokens*`, all mutating REST routes, and all write/admin MCP tools                                                                                                                                        |
| `operator`  | Everything in `read_only` plus operational write routes and MCP tools, optionally restricted to a `domains` allowlist (empty = all operator domains)                      | `admin`-only endpoints (`/api/v1/auth/tokens*`, `GET`/`POST /api/v1/system/flash/backup`, ADR 0007 `.plg` plugin lifecycle mutations, `PUT`/`DELETE /api/v1/array/slots/{slot}`, `PUT /api/v1/mcp/tool-policy`) and any operator domain outside `domains` |
| `admin`     | Full access across all REST endpoints, WebSocket, and MCP tools                                                                                                           | None (subject to global read-only mode / MCP tool policies where applicable)                                                                                                                                                                              |

Canonical `operator` domains (`15` exact values):

| Domain          | Scope                                                                                                                                                                                                                                                             |
| --------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `docker`        | Container lifecycle, updates, autostart, networks, and Community Applications install plans                                                                                                                                                                       |
| `vm`            | VM lifecycle, cloning, and snapshots                                                                                                                                                                                                                              |
| `array`         | Array start/stop, parity check controls, and clear-disk-stats                                                                                                                                                                                                     |
| `disks`         | Disk spin-up / spin-down                                                                                                                                                                                                                                          |
| `shares`        | Share config edits and Unassigned Devices remote share mount/unmount                                                                                                                                                                                              |
| `services`      | Transient system service start/stop/restart                                                                                                                                                                                                                       |
| `notifications` | Notification create, archive, unarchive, and purge                                                                                                                                                                                                                |
| `settings`      | System settings, persistent time/NTP, SSH settings, and UPS settings (`PUT /api/v1/settings/ups` accepts `ups` or `settings`)                                                                                                                                     |
| `ups`           | Built-in `apcupsd` UPS configuration (`PUT /api/v1/settings/ups` and MCP `update_ups_config`)                                                                                                                                                                     |
| `system`        | Reboot/shutdown, fan control, CPU governor, kernel tuning, plugin update refresh, MQTT publish/test, and autonomous agent sessions (mutating agent tools, approvals, and `auto_approve_tool` confirmations also require each tool's target domain, e.g. `docker`) |
| `scripts`       | User Scripts execution and reading script bodies over MCP (`get_user_script`)                                                                                                                                                                                     |
| `alerts`        | Alert rule/template management (`action://` channels also require the target domain, e.g. `docker` or `vm`, or `admin` for unknown actions)                                                                                                                       |
| `watchdog`      | Health check management and execution (`on_fail` remediation actions such as `restart_container:*` also require the target domain, e.g. `docker`, or `admin` for unknown actions)                                                                                 |
| `collectors`    | Runtime collector enable/disable and interval updates                                                                                                                                                                                                             |
| `logs`          | Reserved canonical domain (all current log endpoints are `GET` / `read_only`)                                                                                                                                                                                     |

### Token Management & Principal Inspection Endpoints

All `/api/v1/auth/*` responses set `Cache-Control: no-store` and `Pragma: no-cache`. Token management is **REST-only** — zero MCP tools exist for creating, listing, or revoking API tokens.

#### `GET /api/v1/auth/me`

Returns the effective principal for the presented bearer token (`read_only`, `operator`, `admin`, or legacy `API_TOKEN`). Returns `401 Unauthorized` with `WWW-Authenticate` when unauthenticated.

```json
{
  "id": "tok_0000000000000002",
  "name": "home-assistant",
  "role": "operator",
  "domains": ["docker", "vm"],
  "legacy": false
}
```

#### `GET /api/v1/auth/tokens` (`admin` only)

Lists safe metadata for all managed API tokens alongside `legacy_api_token_configured`. Never returns plaintext tokens or SHA-256 hashes.

#### `POST /api/v1/auth/tokens` (`admin` only)

Creates a new managed API token and returns the plaintext `uma_...` token **once** with `201 Created`. Rejects unknown JSON fields, duplicate active names (case-insensitive), non-operator `domains`, non-canonical domains, and non-future `expires_at` values with `400 Bad Request`.

```json
{
  "name": "home-assistant",
  "role": "operator",
  "domains": ["docker", "vm"],
  "expires_at": "2027-01-01T00:00:00Z"
}
```

#### `DELETE /api/v1/auth/tokens/{id}` (`admin` only)

Revokes a managed API token by ID (`200 OK`; idempotent if already revoked; `404 Not Found` if unknown). Returns `409 Conflict` if revoking the token would remove the last active non-expired `admin` token while no legacy `API_TOKEN` is configured.

**Security Note**: Use HTTPS when sending a token over untrusted networks, and keep the API on trusted networks. Plaintext `uma_*` tokens and SHA-256 token hashes are never written to logs or diagnostics bundles.

---

## Response Format

### Success Response

The response shape depends on the route. For example, `GET /api/v1/health` returns an object and `GET /api/v1/shares` returns an array.
See [the versioned producer fixtures](../../contracts/README.md) for wire examples.

### Error Response

```json
{
  "success": false,
  "message": "Error description",
  "timestamp": "2025-10-03T13:41:13.631962129+10:00"
}
```

---

## Error Handling

### HTTP Status Codes

- `200 OK` - Request successful
- `201 Created` - Resource created (e.g., new scoped API token or notification)
- `400 Bad Request` - Invalid request parameters
- `401 Unauthorized` - Missing, invalid, expired, or revoked bearer token
- `403 Forbidden` - Authenticated token lacks the required role or operator domain, or writes are locked
- `404 Not Found` - Resource not found
- `409 Conflict` - Resource state conflict (e.g., starting already-started array or revoking the last active admin token without legacy `API_TOKEN`)
- `500 Internal Server Error` - Server error

### Error Response Format

All errors follow this structure:

```json
{
  "success": false,
  "error_code": "ERROR_CODE_NAME",
  "message": "Human-readable error description",
  "details": {
    "additional": "context"
  },
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

### Common Error Codes

| Error Code                    | HTTP Status | Description                              | Resolution                                 |
| ----------------------------- | ----------- | ---------------------------------------- | ------------------------------------------ |
| `ARRAY_ALREADY_STARTED`       | 409         | Array is already running                 | Check array status before starting         |
| `ARRAY_ALREADY_STOPPED`       | 409         | Array is already stopped                 | Check array status before stopping         |
| `ARRAY_NOT_STARTED`           | 400         | Array must be started for this operation | Start the array first                      |
| `PARITY_CHECK_RUNNING`        | 409         | Parity check is already running          | Stop current check before starting new one |
| `PARITY_CHECK_NOT_RUNNING`    | 400         | No parity check is running               | Start a parity check first                 |
| `DISK_NOT_FOUND`              | 404         | Disk ID/name not found                   | Verify disk exists using GET /disks        |
| `CONTAINER_NOT_FOUND`         | 404         | Docker container not found               | Verify container name/ID using GET /docker |
| `CONTAINER_ALREADY_RUNNING`   | 409         | Container is already running             | Check container state first                |
| `CONTAINER_ALREADY_STOPPED`   | 409         | Container is already stopped             | Check container state first                |
| `VM_NOT_FOUND`                | 404         | Virtual machine not found                | Verify VM name/ID using GET /vm            |
| `VM_ALREADY_RUNNING`          | 409         | VM is already running                    | Check VM state first                       |
| `VM_ALREADY_STOPPED`          | 409         | VM is already stopped                    | Check VM state first                       |
| `SHARE_NOT_FOUND`             | 404         | Share not found                          | Verify share exists using GET /shares      |
| `NETWORK_INTERFACE_NOT_FOUND` | 404         | Network interface not found              | Verify interface using GET /network        |
| `VALIDATION_ERROR`            | 400         | Invalid request parameters               | Check request body format and values       |
| `INTERNAL_ERROR`              | 500         | Server error                             | Check server logs for details              |

### Validation Error Example

```json
{
  "success": false,
  "error_code": "VALIDATION_ERROR",
  "message": "Invalid request parameters",
  "errors": [
    {
      "field": "allocator",
      "message": "Must be one of: highwater, mostfree, fillup",
      "received": "invalid_value"
    }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

### Error Handling Best Practices

1. **Always check HTTP status code** - Don't rely solely on response body
2. **Handle specific error codes** - Different errors require different actions
3. **Implement retry logic** - For 500 errors, retry with exponential backoff
4. **Log error details** - Include error_code and timestamp for debugging
5. **Validate before sending** - Check parameters client-side to avoid validation errors

---

## Code Examples

This section provides practical code examples in multiple programming languages for integrating with the Unraid Management Agent API.

### Python Examples

#### Installation

```bash
pip install requests
```

#### Basic Usage - Get System Information

```python
import requests

# Configuration
UNRAID_HOST = "192.168.20.21"
UNRAID_PORT = 8043
BASE_URL = f"http://{UNRAID_HOST}:{UNRAID_PORT}/api/v1"

# Get system information
response = requests.get(f"{BASE_URL}/system")
system_info = response.json()

print(f"Hostname: {system_info['hostname']}")
print(f"CPU Usage: {system_info['cpu_usage_percent']}%")
print(f"Memory Usage: {system_info['memory_usage_percent']}%")
print(f"Uptime: {system_info['uptime_seconds']} seconds")
```

#### Health Check

```python
import requests

def check_health(base_url):
    """Check if the API is healthy."""
    try:
        response = requests.get(f"{base_url}/health", timeout=5)
        response.raise_for_status()
        return response.json().get('status') == 'ok'
    except requests.exceptions.RequestException as e:
        print(f"Health check failed: {e}")
        return False

# Usage
if check_health(BASE_URL):
    print("API is healthy")
else:
    print("API is not responding")
```

#### Array Management - Start/Stop Array

```python
import requests

def start_array(base_url):
    """Start the Unraid array."""
    try:
        response = requests.post(f"{base_url}/array/start", timeout=30)
        response.raise_for_status()
        result = response.json()
        print(f"Success: {result['message']}")
        return True
    except requests.exceptions.HTTPError as e:
        if e.response.status_code == 409:
            error = e.response.json()
            print(f"Conflict: {error['message']}")
        else:
            print(f"Error: {e}")
        return False

def stop_array(base_url):
    """Stop the Unraid array."""
    try:
        response = requests.post(f"{base_url}/array/stop", timeout=30)
        response.raise_for_status()
        result = response.json()
        print(f"Success: {result['message']}")
        return True
    except requests.exceptions.HTTPError as e:
        if e.response.status_code == 409:
            error = e.response.json()
            print(f"Conflict: {error['message']}")
        else:
            print(f"Error: {e}")
        return False

# Usage
start_array(BASE_URL)
```

#### Get Array Status

```python
import requests

def get_array_status(base_url):
    """Get current array status."""
    response = requests.get(f"{base_url}/array")
    array_info = response.json()

    print(f"Array State: {array_info['state']}")
    print(f"Total Disks: {array_info['num_disks']}")
    print(f"Data Disks: {array_info['num_data_disks']}")
    print(f"Parity Disks: {array_info['num_parity_disks']}")
    print(f"Usage: {array_info['used_percent']:.1f}%")
    print(f"Total: {array_info['total_bytes'] / (1024**4):.2f} TB")
    print(f"Free: {array_info['free_bytes'] / (1024**4):.2f} TB")

    return array_info

# Usage
array_status = get_array_status(BASE_URL)
```

#### Disk Operations - List and Get Disk

```python
import requests

def list_disks(base_url):
    """List all disks."""
    response = requests.get(f"{base_url}/disks")
    disks = response.json()

    for disk in disks:
        print(f"Disk: {disk['name']} ({disk['device']})")
        print(f"  Role: {disk['role']}")
        print(f"  Size: {disk['size_bytes'] / (1024**3):.1f} GB")
        print(f"  Temperature: {disk['temperature_celsius']}°C")
        print(f"  Spin State: {disk['spin_state']}")
        print()

    return disks

def get_disk(base_url, disk_id):
    """Get specific disk information."""
    try:
        response = requests.get(f"{base_url}/disks/{disk_id}")
        response.raise_for_status()
        return response.json()
    except requests.exceptions.HTTPError as e:
        if e.response.status_code == 404:
            print(f"Disk not found: {disk_id}")
        return None

# Usage
all_disks = list_disks(BASE_URL)
parity_disk = get_disk(BASE_URL, "parity")
```

---

### JavaScript Examples

#### Using Fetch API

```javascript
// Configuration
const UNRAID_HOST = "192.168.20.21";
const UNRAID_PORT = 8043;
const BASE_URL = `http://${UNRAID_HOST}:${UNRAID_PORT}/api/v1`;

// Get system information
async function getSystemInfo() {
  try {
    const response = await fetch(`${BASE_URL}/system`);

    if (!response.ok) {
      throw new Error(`HTTP error! status: ${response.status}`);
    }

    const systemInfo = await response.json();

    console.log(`Hostname: ${systemInfo.hostname}`);
    console.log(`CPU Usage: ${systemInfo.cpu_usage_percent}%`);
    console.log(`RAM Usage: ${systemInfo.ram_usage_percent}%`);
    console.log(`CPU Temp: ${systemInfo.cpu_temp_celsius}°C`);

    return systemInfo;
  } catch (error) {
    console.error("Error fetching system info:", error);
    throw error;
  }
}

// Health check
async function checkHealth() {
  try {
    const response = await fetch(`${BASE_URL}/health`);
    const data = await response.json();
    return data.status === "ok";
  } catch (error) {
    console.error("Health check failed:", error);
    return false;
  }
}

// Start array
async function startArray() {
  try {
    const response = await fetch(`${BASE_URL}/array/start`, {
      method: "POST",
    });

    if (!response.ok) {
      const error = await response.json();
      if (response.status === 409) {
        console.log(`Conflict: ${error.message}`);
      } else {
        throw new Error(error.message);
      }
      return false;
    }

    const result = await response.json();
    console.log(`Success: ${result.message}`);
    return true;
  } catch (error) {
    console.error("Error starting array:", error);
    return false;
  }
}

// Usage
getSystemInfo();
checkHealth().then((healthy) => {
  console.log(`API is ${healthy ? "healthy" : "not responding"}`);
});
```

#### Using Axios

```javascript
const axios = require("axios");

// Configuration
const BASE_URL = "http://192.168.20.21:8043/api/v1";

// Create axios instance with default config
const api = axios.create({
  baseURL: BASE_URL,
  timeout: 5000,
  headers: {
    "Content-Type": "application/json",
  },
});

// Get system information
async function getSystemInfo() {
  try {
    const { data } = await api.get("/system");
    console.log(`CPU Usage: ${data.cpu_usage_percent}%`);
    return data;
  } catch (error) {
    console.error("Error:", error.message);
    throw error;
  }
}

// Start array with error handling
async function startArray() {
  try {
    const { data } = await api.post("/array/start");
    console.log(data.message);
    return true;
  } catch (error) {
    if (error.response) {
      // Server responded with error
      const { status, data } = error.response;
      if (status === 409) {
        console.log(`Conflict: ${data.message}`);
      } else {
        console.error(`Error ${status}: ${data.message}`);
      }
    } else if (error.request) {
      // Request made but no response
      console.error("No response from server");
    } else {
      console.error("Error:", error.message);
    }
    return false;
  }
}

// List all disks
async function listDisks() {
  try {
    const { data } = await api.get("/disks");
    data.forEach((disk) => {
      console.log(`${disk.name}: ${disk.spin_state}`);
    });
    return data;
  } catch (error) {
    console.error("Error listing disks:", error.message);
    return [];
  }
}

// Usage
getSystemInfo();
startArray();
listDisks();
```

---

### TypeScript Examples

#### Type Definitions

```typescript
// Type definitions for API responses
interface SystemInfo {
  hostname: string;
  uptime_seconds: number;
  cpu_usage_percent: number;
  memory_total_bytes: number;
  memory_used_bytes: number;
  memory_usage_percent: number;
  load_average: number[];
  timestamp: string;
}

interface ArrayStatus {
  state: "STARTED" | "STOPPED" | "STARTING" | "STOPPING";
  total_disks: number;
  data_disks: number;
  parity_disks: number;
  cache_disks: number;
  size_bytes: number;
  used_bytes: number;
  free_bytes: number;
  usage_percent: number;
  timestamp: string;
}

interface DiskInfo {
  id: string;
  device: string;
  name: string;
  role?: "parity" | "parity2" | "data" | "cache" | "pool" | "flash" | "docker_vdisk" | "log" | "unknown";
  size_bytes: number;
  used_bytes: number;
  free_bytes: number;
  temperature_celsius: number;
  spin_state?: "active" | "standby" | "unknown";
  serial_number: string;
  model: string;
  filesystem: string;
  status: string;
  timestamp: string;
}

interface ContainerInfo {
  id: string;
  name: string;
  image: string;
  state: "running" | "stopped" | "paused";
  status: string;
  cpu_usage_percent: number;
  memory_usage_bytes: number;
  network_rx_bytes: number;
  network_tx_bytes: number;
  timestamp: string;
}

interface VMInfo {
  id: string;
  name: string;
  state: "running" | "blocked" | "paused" | "shutdown" | "shut off" | "crashed" | "suspended" | "unknown";
  cpu_count: number;
  memory_allocated_bytes: number; // Maximum configured memory.
  memory_used_bytes: number; // Guest available - unused, else QEMU RSS, else 0; 0 when not running.
  disk_path: string; // Primary disk source; empty when unavailable.
  disk_size_bytes: number; // Guest-visible virtual capacity; 0 when unavailable.
  timestamp: string;
}

interface APIError {
  success: false;
  error_code: string;
  message: string;
  details?: Record<string, any>;
  timestamp: string;
}

interface APISuccess {
  success: true;
  message: string;
  timestamp: string;
}
```

#### API Client Class

```typescript
class UnraidAPIClient {
  private baseURL: string;
  private timeout: number;

  constructor(host: string, port: number = 8043, timeout: number = 5000) {
    this.baseURL = `http://${host}:${port}/api/v1`;
    this.timeout = timeout;
  }

  private async request<T>(endpoint: string, method: "GET" | "POST" = "GET", body?: any): Promise<T> {
    const controller = new AbortController();
    const timeoutId = setTimeout(() => controller.abort(), this.timeout);

    try {
      const response = await fetch(`${this.baseURL}${endpoint}`, {
        method,
        headers: body ? { "Content-Type": "application/json" } : {},
        body: body ? JSON.stringify(body) : undefined,
        signal: controller.signal,
      });

      clearTimeout(timeoutId);

      if (!response.ok) {
        const error: APIError = await response.json();
        throw new Error(`${error.error_code}: ${error.message}`);
      }

      return await response.json();
    } catch (error) {
      clearTimeout(timeoutId);
      throw error;
    }
  }

  async getSystemInfo(): Promise<SystemInfo> {
    return this.request<SystemInfo>("/system");
  }

  async getArrayStatus(): Promise<ArrayStatus> {
    return this.request<ArrayStatus>("/array");
  }

  async startArray(): Promise<APISuccess> {
    return this.request<APISuccess>("/array/start", "POST");
  }

  async stopArray(): Promise<APISuccess> {
    return this.request<APISuccess>("/array/stop", "POST");
  }

  async listDisks(): Promise<DiskInfo[]> {
    return this.request<DiskInfo[]>("/disks");
  }

  async getDisk(id: string): Promise<DiskInfo> {
    return this.request<DiskInfo>(`/disks/${id}`);
  }

  async listContainers(): Promise<ContainerInfo[]> {
    return this.request<ContainerInfo[]>("/docker");
  }

  async getContainer(id: string): Promise<ContainerInfo> {
    return this.request<ContainerInfo>(`/docker/${id}`);
  }

  async startContainer(id: string): Promise<APISuccess> {
    return this.request<APISuccess>(`/docker/${id}/start`, "POST");
  }

  async stopContainer(id: string): Promise<APISuccess> {
    return this.request<APISuccess>(`/docker/${id}/stop`, "POST");
  }

  async listVMs(): Promise<VMInfo[]> {
    return this.request<VMInfo[]>("/vm");
  }

  async getVM(id: string): Promise<VMInfo> {
    return this.request<VMInfo>(`/vm/${id}`);
  }

  async startVM(id: string): Promise<APISuccess> {
    return this.request<APISuccess>(`/vm/${id}/start`, "POST");
  }

  async stopVM(id: string): Promise<APISuccess> {
    return this.request<APISuccess>(`/vm/${id}/stop`, "POST");
  }
}
```

#### Usage Example

```typescript
// Create client instance
const client = new UnraidAPIClient("192.168.20.21");

// Get system information
async function displaySystemInfo() {
  try {
    const systemInfo = await client.getSystemInfo();
    console.log(`Hostname: ${systemInfo.hostname}`);
    console.log(`CPU Usage: ${systemInfo.cpu_usage_percent}%`);
    console.log(`RAM Usage: ${systemInfo.ram_usage_percent}%`);
    console.log(`CPU Temp: ${systemInfo.cpu_temp_celsius}°C`);
  } catch (error) {
    console.error("Error:", error);
  }
}

// Manage array
async function manageArray() {
  try {
    const status = await client.getArrayStatus();

    if (status.state === "STOPPED") {
      console.log("Starting array...");
      await client.startArray();
    } else {
      console.log(`Array is ${status.state}`);
    }
  } catch (error) {
    console.error("Error managing array:", error);
  }
}

// List disks with type safety
async function listDisks() {
  try {
    const disks = await client.listDisks();

    disks.forEach((disk: DiskInfo) => {
      console.log(`${disk.name}: ${disk.spin_state} (${disk.temperature_celsius}°C)`);
    });
  } catch (error) {
    console.error("Error listing disks:", error);
  }
}

// Docker container management
async function manageContainer(containerName: string) {
  try {
    const container = await client.getContainer(containerName);

    if (container.state === "stopped") {
      console.log(`Starting ${containerName}...`);
      await client.startContainer(containerName);
    } else {
      console.log(`${containerName} is ${container.state}`);
    }
  } catch (error) {
    console.error("Error managing container:", error);
  }
}

// VM management
async function manageVM(vmName: string) {
  try {
    const vm = await client.getVM(vmName);

    if (vm.state === "stopped") {
      console.log(`Starting ${vmName}...`);
      await client.startVM(vmName);
    } else {
      console.log(`${vmName} is ${vm.state}`);
    }
  } catch (error) {
    console.error("Error managing VM:", error);
  }
}

// Usage
displaySystemInfo();
manageArray();
listDisks();
manageContainer("plex");
manageVM("windows-10");
```

#### Error Handling with Type Guards

```typescript
function isAPIError(response: any): response is APIError {
  return response.success === false && "error_code" in response;
}

async function safeAPICall<T>(apiCall: () => Promise<T>): Promise<T | null> {
  try {
    return await apiCall();
  } catch (error) {
    if (error instanceof Error) {
      console.error("API Error:", error.message);
    }
    return null;
  }
}

// Usage with type safety
const systemInfo = await safeAPICall(() => client.getSystemInfo());
if (systemInfo) {
  console.log(`CPU: ${systemInfo.cpu_usage_percent}%`);
}
```

---

## System & Health

### GET /health

Health check endpoint.

**Response**:

```json
{
  "status": "ok"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/health
```

---

### GET /system

Get system information including CPU, memory, temperatures, and uptime.

**Response**:

```json
{
  "hostname": "Cube",
  "version": "7.2.0",
  "agent_version": "2025.11.23",
  "uptime_seconds": 698918,
  "cpu_usage_percent": 0,
  "cpu_model": "Intel(R) Core(TM) i7-8700K CPU @ 3.70GHz",
  "cpu_cores": 1,
  "cpu_threads": 12,
  "cpu_mhz": 800.113,
  "cpu_per_core_usage": {
    "cpu0": 0.5,
    "cpu1": 0.3
  },
  "cpu_breakdown": {
    "user": 25.4,
    "nice": 0.2,
    "system": 8.1,
    "idle": 62.5,
    "iowait": 2.3,
    "irq": 0.1,
    "softirq": 1.2,
    "steal": 0.2,
    "guest": 0
  },
  "cpu_packages": [
    {
      "id": 0,
      "name": "package-0",
      "power_watts": 42.5,
      "temp_celsius": 48
    }
  ],
  "cpu_temp_celsius": 36,
  "ram_usage_percent": 41.82,
  "ram_total_bytes": 33328332800,
  "ram_used_bytes": 13937836032,
  "ram_free_bytes": 19390496768,
  "ram_buffers_bytes": 1073741824,
  "ram_cached_bytes": 8589934592,
  "swap_usage_percent": 12.5,
  "swap_total_bytes": 8589934592,
  "swap_used_bytes": 1073741824,
  "swap_free_bytes": 7516192768,
  "swappiness": 60,
  "server_model": "System Product Name",
  "bios_version": "1.0",
  "bios_date": "01/01/2020",
  "motherboard_temp_celsius": 36,
  "hvm_enabled": true,
  "iommu_enabled": true,
  "openssl_version": "OpenSSL 3.0.0",
  "kernel_version": "6.1.0-unRAID",
  "temperatures": [
    {
      "name": "octo-hid-3-13_Coolant_temp_temp1_input",
      "value_celsius": 31.2,
      "sensor_type": "other",
      "source": "octo-hid-3-13",
      "device_id": "07274-50017"
    }
  ],
  "fans": [
    {
      "name": "nct6798_fan2",
      "rpm": 1200,
      "source": "nct6798-isa-0290"
    },
    {
      "name": "octo_fan1",
      "rpm": 850,
      "source": "octo-hid-3-13",
      "device_id": "07274-50017"
    }
  ],
  "timestamp": "2025-11-17T14:39:17+10:00"
}
```

**Field Descriptions**:

- `hostname`: Server hostname
- `version`: Unraid OS version
- `agent_version`: Management Agent version
- `uptime_seconds`: System uptime in seconds
- `cpu_usage_percent`: Overall CPU usage percentage (0–100) since the previous successful collection;
  the first reading after collector start is the average since boot.
- `cpu_model`: CPU model name
- `cpu_cores`: Number of physical CPU cores
- `cpu_threads`: Number of CPU threads (with hyperthreading)
- `cpu_mhz`: Current CPU frequency in MHz
- `cpu_per_core_usage`: Per-core CPU usage map (optional), from the same snapshot as `cpu_usage_percent`.
  New cores and reset counters use the since-boot average. Zero deltas retain the previous reading and baseline.
  Failed CPU reads preserve the baseline, so the next successful reading spans the gap.
- `cpu_breakdown`: Optional `/proc/stat` CPU state breakdown (`user`, `nice`, `system`, `idle`, `iowait`, `irq`, `softirq`, `steal`, `guest`) computed over the same collection window as `cpu_usage_percent` (omitted when unavailable).
- `cpu_packages`: Optional per-socket CPU package telemetry array (`id`, `name`, optional `power_watts` from Intel RAPL, optional `temp_celsius` from `hwmon`/`sensors`, omitted when unavailable).
- `cpu_temp_celsius`: CPU temperature in Celsius
- `ram_usage_percent`: RAM usage percentage
- `ram_total_bytes`: Total RAM in bytes
- `ram_used_bytes`: Used RAM in bytes
- `ram_free_bytes`: Free RAM in bytes
- `ram_buffers_bytes`: RAM used for buffers in bytes
- `ram_cached_bytes`: RAM used for cache in bytes
- `swap_usage_percent`: Swap usage percentage (0 when no swap configured)
- `swap_total_bytes`: Total swap in bytes (from `/proc/meminfo`)
- `swap_used_bytes`: Used swap in bytes
- `swap_free_bytes`: Free swap in bytes
- `swappiness`: Kernel `vm.swappiness` tunable (0–200; `-1` when unavailable)
- `server_model`: Server/motherboard model
- `bios_version`: BIOS version
- `bios_date`: BIOS date
- `motherboard_temp_celsius`: Motherboard temperature in Celsius; `null` when no motherboard sensor is measured
- `hvm_enabled`: Hardware virtualization enabled
- `iommu_enabled`: IOMMU enabled for PCIe passthrough
- `openssl_version`: OpenSSL version (optional)
- `kernel_version`: Linux kernel version (optional)
- `temperatures`: Array of hwmon temperature readings (optional): `name`, `value_celsius`,
  `sensor_type` (`cpu`, `motherboard`, `chipset`, `other`), `source` (lm-sensors chip name)
  and `device_id` (see below)
- `fans`: Array of fan information (optional): `name`, `rpm`, `source` (lm-sensors chip
  name; omitted for the sysfs fallback) and `device_id`. Fans are named
  `<chip model>_<fanN>` (e.g. `nct6798_fan2`); when two or more chips of the same model
  report fans, all their fans are named `<chip model>-<device_id>_<fanN>`, or
  `<full chip name>_<fanN>` for chips without a `device_id`, so none overwrites another
- `role` and `pci_id` (fans): set only for a fan on the hwmon device of a display-class PCI
  function (a discrete GPU). `role` is `gpu` and `pci_id` is the full PCI ID, e.g. `0000:04:00.0`.
  The `sensors -u` path keeps the fan name and adds these fields only when the chip name
  identifies one hwmon device. The sysfs fallback names a GPU fan `<GPU name> <label>`,
  `<GPU name> Fan` (one fan channel) or `<GPU name> Fan N`. The GPU name is the same as the
  GPU `name`, e.g. `Intel Arc Pro B70`. When `lspci` gives no name, it is `GPU <pci_id>`
- `device_id` (temperatures and fans): stable identity of the physical device of a USB
  HID chip, whose lm-sensors name (`<driver>-hid-<bus>-<hid id>`) changes whenever the
  device re-enumerates: the USB serial number, or `usb-<busnum>-<devpath>` (USB port
  path) when the device has none. Omitted for all other chips, whose name is stable

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/system
```

**Note**: All size fields are in **bytes**, all temperatures are in **Celsius**, and all percentages use the `_percent` suffix.

Temperature telemetry keeps the global range −40 °C < reading < 125 °C. The raw label `SYSTIN`
and labels starting with `AUXTIN` (case-insensitive) additionally have a 100 °C ceiling.
Labels containing `PECI` or `DIMM` drop readings at or below 0 °C; other labels retain legitimate zero and negative readings.
An AUXTIN connected to a VRM running above 100 °C is therefore hidden too. These telemetry filters do not change
fan-control or thermal-safety policy.

A fan channel with a non-finite, negative or above-25000 RPM reading is hidden for 15 minutes from its last
implausible reading. Further implausible samples restart this per-channel quarantine; healthy channels keep their names.
A measured 25000 RPM is accepted. The `sensors` source retains 0 RPM; the sysfs fallback continues to omit
unpopulated 0 RPM channels. Fan DTO fields are unchanged.

---

### POST /system/reboot

Initiate a server reboot.

**⚠️ Warning**: This is a destructive operation. The server will reboot immediately. Ensure all critical operations are complete before calling this endpoint.

**Response**:

```json
{
  "success": true,
  "message": "System reboot initiated"
}
```

**Error Response** (if reboot command fails):

```json
{
  "success": false,
  "message": "Failed to initiate reboot: <error details>"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/system/reboot
```

**Use Cases**:

- Home Assistant integration for automated server power management
- Remote server administration
- Post-maintenance reboot automation

---

### POST /system/shutdown

Initiate a server shutdown (power off).

**⚠️ Warning**: This is a destructive operation. The server will shut down immediately. You will need physical access or out-of-band management (IPMI/iLO/iDRAC) to power the server back on.

**Response**:

```json
{
  "success": true,
  "message": "System shutdown initiated"
}
```

**Error Response** (if shutdown command fails):

```json
{
  "success": false,
  "message": "Failed to initiate shutdown: <error details>"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/system/shutdown
```

**Use Cases**:

- Home Assistant integration for scheduled server shutdowns
- Power-saving automation (shutdown during off-peak hours)
- Emergency shutdown with remote access

---

### GET /processes

List running processes, sorted by CPU (default), memory, or pid.

**Query parameters**: `sort_by` (`cpu`|`memory`|`pid`), `limit` (default 50, max 500).

---

### GET /processes/io

Top processes by current disk I/O rate (bytes/sec), sampled natively from
`/proc/<pid>/io` over a short interval. A lightweight alternative to `iotop-c`
(bundled in Unraid 7.3) with no always-on collection cost.

**Query parameters**: `limit` (default 20, max 500).

**Response**:

```json
{
  "processes": [
    {
      "pid": 1234,
      "command": "shfs",
      "disk_read_bytes_per_sec": 1048576,
      "disk_write_bytes_per_sec": 524288
    }
  ],
  "total_count": 1,
  "timestamp": "2026-05-29T13:41:13+10:00"
}
```

---

## Array Management

### GET /array

Get array status and information.

**Response**:

```json
{
  "state": "STARTED",
  "used_percent": 31.27,
  "free_bytes": 28864055205888,
  "total_bytes": 41996310249472,
  "capacity_sampled_at": "2025-11-17T14:38:57+10:00",
  "parity_valid": true,
  "parity_check_status": "idle",
  "parity_check_progress": 0,
  "num_disks": 5,
  "num_data_disks": 1,
  "num_parity_disks": 2,
  "timestamp": "2025-11-17T14:39:17+10:00"
}
```

**Field Descriptions**:

- `state`: Array state (`STARTED`, `STOPPED`, `STARTING`, `STOPPING`)
- `used_percent`: Percentage of array capacity used
- `free_bytes`: Free space in bytes
- `total_bytes`: Total array capacity in bytes
- `capacity_sampled_at`: Time of the last successful capacity measurement. A value older than
  `timestamp` indicates reused capacity. If the field is absent, capacity is unavailable.
- `parity_valid`: Whether parity is valid
- `parity_check_status`: Parity check status (`idle`, `running`, `paused`)
- `parity_check_progress`: Parity check progress percentage (0-100)
- `num_disks`: Total number of disks in array
- `num_data_disks`: Number of data disks
- `num_parity_disks`: Number of parity disks (0, 1, or 2)

Prometheus exposes the same measurement time in `unraid_array_capacity_sample_timestamp_seconds`
as Unix seconds. A value of 0 indicates that capacity is unavailable.

**Note**: Cache disks are shown in the `/api/v1/disks` endpoint with `role: "cache"` or `role: "pool"`.

---

### POST /array/start

Start the Unraid array.

**Response**:

```json
{
  "success": true,
  "message": "Array started successfully",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/array/start
```

---

### POST /array/stop

Stop the Unraid array.

**Response (Success)**:

```json
{
  "success": true,
  "message": "Array stopped successfully",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Array Already Stopped)**:

```json
{
  "success": false,
  "error_code": "ARRAY_ALREADY_STOPPED",
  "message": "Cannot stop array: array is already in STOPPED state",
  "details": {
    "current_state": "STOPPED"
  },
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/array/stop
```

---

### POST /array/parity-check/start

Start a parity check.

**Query Parameters**:

| Parameter    | Type    | Required | Description                                | Valid Values    | Default |
| ------------ | ------- | -------- | ------------------------------------------ | --------------- | ------- |
| `correcting` | boolean | No       | Whether to perform correcting parity check | `true`, `false` | `false` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Parity check started successfully",
  "details": {
    "correcting": false
  },
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Parity Check Already Running)**:

```json
{
  "success": false,
  "error_code": "PARITY_CHECK_RUNNING",
  "message": "Cannot start parity check: a parity check is already running",
  "details": {
    "current_progress": 45.2
  },
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
# Read-only parity check
curl -X POST http://192.168.20.21:8043/api/v1/array/parity-check/start

# Correcting parity check
curl -X POST "http://192.168.20.21:8043/api/v1/array/parity-check/start?correcting=true"
```

---

### POST /array/parity-check/stop

Stop the current parity check.

**Response (Success)**:

```json
{
  "success": true,
  "message": "Parity check stopped successfully",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - No Parity Check Running)**:

```json
{
  "success": false,
  "error_code": "PARITY_CHECK_NOT_RUNNING",
  "message": "Cannot stop parity check: no parity check is running",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/array/parity-check/stop
```

---

### POST /array/parity-check/pause

Pause the current parity check.

**Response (Success)**:

```json
{
  "success": true,
  "message": "Parity check paused successfully",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - No Parity Check Running)**:

```json
{
  "success": false,
  "error_code": "PARITY_CHECK_NOT_RUNNING",
  "message": "Cannot pause parity check: no parity check is running",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/array/parity-check/pause
```

---

### POST /array/parity-check/resume

Resume a paused parity check.

**Response (Success)**:

```json
{
  "success": true,
  "message": "Parity check resumed successfully",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - No Paused Parity Check)**:

```json
{
  "success": false,
  "error_code": "PARITY_CHECK_NOT_PAUSED",
  "message": "Cannot resume parity check: no paused parity check found",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/array/parity-check/resume
```

---

### GET /array/parity-check/history

Get parity check history.

**Response**:

```json
{
  "records": [
    {
      "action": "Parity-Check",
      "date": "2025-06-30T10:29:12+10:00",
      "duration_seconds": 131131,
      "speed_mbps": 123.4,
      "status": "OK",
      "errors": 0,
      "size_bytes": 16000000000000
    }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

---

### PUT /array/slots/{slot}

Assign an assignable drive from Unraid's native `devs.ini` to a canonical stopped-array Data or Parity slot (`disk1`, `parity`, `parity2`, etc.) via `emhttpd`.

- **Authentication**: Requires a **verified bearer API token** even when `ALLOW_UNAUTHENTICATED_WRITES=true`; unauthenticated callers and read-only mode are rejected with `403 Forbidden` (`Cache-Control: no-store`).
- **Scope**: Strictly limited to `Data` and `Parity` array slots while the array is stopped (`fsState == "Stopped"` in `var.ini`, as in the WebGUI; `mdState == "STOPPED"` only if `fsState` is absent). This includes stopped arrays whose `mdState` is `NEW_ARRAY`, `RECON_DISK`, `DISABLE_DISK`, or `ERROR:*`. Non-array slots (`Flash`, `Boot`, `Cache`) and arrays in any other state (including `Starting` and `Stopping`) return `409 Conflict`. Unknown slots return `404 Not Found`.
- **Guardrails**: Occupied slots require `"force": true`; `Parity` slots require `"allow_parity": true`; `disk_id` must match an entry in live `devs.ini` verbatim. A parity disk smaller than an assigned data disk, or a data disk larger than an assigned parity disk, returns `409 Conflict` even with `force`; disks whose size is unknown are not compared.
- **REST-only**: Intentionally excluded from MCP.

**Request Body**:

```json
{
  "disk_id": "WDC_WD120EFBX-68B0EN0_WD-ABC123",
  "force": false,
  "allow_parity": false
}
```

**Response (`200 OK`)**:

```json
{
  "slot": "disk1",
  "idx": 1,
  "role": "data",
  "disk_id": "WDC_WD120EFBX-68B0EN0_WD-ABC123",
  "device": "sde",
  "timestamp": "2026-12-29T12:00:00Z"
}
```

---

### DELETE /array/slots/{slot}

Unassign (clear) a canonical stopped-array Data or Parity slot via `emhttpd`.

- **Authentication & Scope**: Same verified-bearer `403 Forbidden` (`Cache-Control: no-store`) and stopped-array `Data`/`Parity` guardrails as `PUT /array/slots/{slot}`.
- **Request Body (optional)**: Omit or send `{}` for Data slots; send `{"allow_parity": true}` for Parity slots.

**Response (`200 OK`)**:

```json
{
  "slot": "disk2",
  "idx": 2,
  "role": "data",
  "disk_id": "",
  "device": "",
  "timestamp": "2026-12-29T12:00:00Z"
}
```

---

## Disks

### GET /disks

List all disks in the system.

**Response**:

```json
[
  {
    "id": "WUH721816ALE6L4_2CGV0URP",
    "device": "sdb",
    "name": "parity",
    "status": "DISK_OK",
    "size_bytes": 8000450304000,
    "used_bytes": 0,
    "free_bytes": 8000450304000,
    "temperature_celsius": null,
    "smart_status": "PASSED",
    "smart_errors": 0,
    "spindown_delay": 0,
    "filesystem": "xfs",
    "serial_number": "2CGV0URP",
    "model": "WDC WUH721816ALE6L4",
    "role": "parity",
    "spin_state": "standby",
    "smart_attributes": {
      "5": {
        "id": 5,
        "name": "Reallocated_Sector_Ct",
        "value": 100,
        "worst": 100,
        "threshold": 10,
        "raw_value": "0"
      }
    },
    "power_on_hours": 12345,
    "power_cycle_count": 100,
    "mount_point": "/mnt/disk1",
    "usage_percent": 50.5,
    "timestamp": "2025-11-17T14:39:17+10:00"
  }
]
```

**Field Descriptions**:

- `id`: Unique disk identifier (model_serial)
- `device`: Linux device name (e.g., `sdb`, `sdc`)
- `name`: Unraid disk name (e.g., `parity`, `disk1`, `cache`)
- `status`: Disk status (`DISK_OK`, `DISK_DSBL`, etc.)
- `size_bytes`: Physical disk capacity from `size` (KiB × 1024). ZFS records use a positive
  `fsSize` instead so size, used and free describe the whole pool. Other filesystems retain
  physical size unless `used_bytes + free_bytes` exceeds it, in which case a positive `fsSize` is used.
- `used_bytes`: Used space from `disks.ini` `fsUsed` (KiB × 1024) when `fsFree` is present
- `free_bytes`: Free space from `disks.ini` `fsFree` (KiB × 1024), including valid zero.
  When present, INI capacity takes precedence and skips statfs and ZFS capacity overrides for that disk;
  when absent or invalid, the existing statfs/ZFS fallback applies.
- `temperature_celsius`: Disk temperature in Celsius (`null` if spun down or unreadable; a measured 0 stays 0)
- `smart_status`: SMART health status (`PASSED`, `FAILED`)
- `smart_errors`: Number of SMART errors
- `spindown_delay`: Spindown delay in minutes (0 = never)
- `filesystem`: `disks.ini` `fsType` verbatim (`xfs`, `btrfs`, `zfs`, `vfat`, or `auto` for an empty slot).
  The `format` key describes partition layout and is not used.
- `serial_number`: Disk serial number
- `model`: Disk model name
- `role`: Disk role (`parity`, `parity2`, `data`, `cache`, `pool`, `flash`, `docker_vdisk`, `log`, `unknown`).
  `type="Flash"` identifies boot flash; exact name `flash` is a fallback.
  Prometheus disk temperature metrics label flash as `type="Flash"` (cache/pool remain `SSD`).
- `spin_state`: From `disks.ini` `spundown`: `0` → `active`, `1` → `standby`, missing/other → `unknown`.
  Omitted for empty slots. Temperature and device probes do not determine spin state.
- `firmware_revision`: Drive firmware revision from kernel-only `lsblk -J` (optional, zero spin-up)
- `interface_type`: Normalized drive transport (`sata`, `sas`, `nvme`, `usb`, `unknown`) from `lsblk -J` with `disks.ini` `transport` fallback (optional). SATA disks behind a SAS HBA are reported as `sata`
- `bytes_per_sector`: Logical sector size in bytes from `lsblk -J` (e.g., `512` or `4096`, optional)
- `partitions`: Kernel partition list from `lsblk -J` (`name`, `size_bytes`, optional `fs_type` omitted for raw/unformatted partitions, optional `part_label`, optional `part_type`)
- `smart_attributes`: SMART attribute details (optional)
- `power_on_hours`: Total power-on hours (optional)
- `power_cycle_count`: Number of power cycles (optional)
- `mount_point`: Mount point path (optional)
- `usage_percent`: `fsUsed / fsSize × 100` when source capacity is present and `fsSize > 0` (optional).
  `fsSize` is filesystem capacity (KiB × 1024).

**Note**: An unavailable temperature does not establish standby state. Reading these INI fields and running kernel-only `lsblk` does not wake standby disks.

---

### GET /disks/assignable

List physical drives reported in Unraid's native `/var/local/emhttp/devs.ini` as unassigned and eligible for array or pool slot assignment, enriched with a single kernel-only `lsblk -J` call without waking standby disks. Works independently of whether the Unassigned Devices plugin is installed.

- Returns `200 OK` with `{"disks": [], "count": 0, "timestamp": "..."}` when `devs.ini` is readable with no entries.
- Returns `503 Service Unavailable` when `devs.ini` is missing or unreadable.

**Response (`200 OK`)**:

```json
{
  "disks": [
    {
      "id": "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456",
      "name": "dev1",
      "device": "sde",
      "model": "WDC WD120EFBX-68B0EN0",
      "serial_number": "WD-WMC4N0123456",
      "size_bytes": 12000138625024,
      "interface_type": "sata",
      "bytes_per_sector": 512,
      "firmware_revision": "83.00A83",
      "partitions": [
        {
          "name": "sde1",
          "size_bytes": 12000137576448,
          "part_type": "0fc63daf-8483-4772-8e79-3d69d8477de4"
        }
      ]
    }
  ],
  "count": 1,
  "timestamp": "2026-12-29T12:00:00Z"
}
```

---

### GET /disks/{id}

Get a single disk by ID, device name, or disk name.

**Path Parameters**:

| Parameter | Type   | Required | Description     | Examples                                                      |
| --------- | ------ | -------- | --------------- | ------------------------------------------------------------- |
| `id`      | string | Yes      | Disk identifier | `sdb`, `parity`, `disk1`, `cache`, `WUH721816ALE6L4_2CGV0URP` |

**Supported ID Formats**:

- **Device name**: `sdb`, `sdc`, etc.
- **Disk name**: `parity`, `disk1`, `disk2`, `cache`, etc.
- **Disk ID**: Full disk ID like `WUH721816ALE6L4_2CGV0URP`

**Response (Success)**:

```json
{
  "id": "WUH721816ALE6L4_2CGV0URP",
  "device": "sdb",
  "name": "parity",
  "role": "parity",
  "size_bytes": 16000000000000,
  "used_bytes": 0,
  "free_bytes": 16000000000000,
  "temperature_celsius": 35,
  "spin_state": "standby",
  "serial_number": "2CGV0URP",
  "model": "WDC WUH721816ALE6L4",
  "filesystem": "xfs",
  "status": "DISK_OK",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Disk Not Found)**:

```json
{
  "success": false,
  "error_code": "DISK_NOT_FOUND",
  "message": "Disk not found: sdb99",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
# By device
curl http://192.168.20.21:8043/api/v1/disks/sdb

# By name
curl http://192.168.20.21:8043/api/v1/disks/parity

# By ID
curl http://192.168.20.21:8043/api/v1/disks/WUH721816ALE6L4_2CGV0URP
```

---

## Shares

### GET /shares

List all user shares.

**Response**:

```json
[
  {
    "name": "appdata",
    "storage_used_bytes": 50000000000,
    "storage_free_bytes": 50000000000,
    "storage_total_bytes": 100000000000,
    "storage_usage_percent": 50.0,
    "total_bytes": 100000000000,
    "used_bytes": 50000000000,
    "free_bytes": 50000000000,
    "usage_percent": 50.0,
    "use_cache": "only",
    "cache_pool": "cache",
    "exclusive": true,
    "exclusive_eligible": true,
    "exclusive_pool": "cache",
    "timestamp": "2025-10-03T13:41:13+10:00"
  },
  {
    "name": "media",
    "storage_used_bytes": 2000000000000,
    "storage_free_bytes": 1000000000000,
    "storage_total_bytes": 3000000000000,
    "storage_usage_percent": 66.7,
    "total_bytes": 3000000000000,
    "free_bytes": 1000000000000,
    "usage_percent": 66.7,
    "use_cache": "only",
    "cache_pool": "fast",
    "exclusive": false,
    "exclusive_eligible": true,
    "exclusive_pool": "fast",
    "locations": ["disk1", "fast"],
    "timestamp": "2025-10-03T13:41:13+10:00"
  }
]
```

`used_bytes` is optional measured share content, including mounted descendant filesystems whose mountpoints
are at or beneath the share dataset's mountpoint. It is available only for
cache-only shares on their assigned mounted ZFS pool when every pool member is known spinning.
It is omitted when usage or mount metadata is unknown; a measured empty share reports `0`.
No directory walks are performed.
The `storage_*` figures describe backing storage and are shared by shares on the same storage.

| Field                   | Description                                               |
| ----------------------- | --------------------------------------------------------- |
| `used_bytes`            | Measured share content in bytes; omitted when unavailable |
| `storage_used_bytes`    | Backing pool/array used space in bytes                    |
| `storage_free_bytes`    | Backing pool/array free space in bytes                    |
| `storage_total_bytes`   | Backing pool/array capacity in bytes                      |
| `storage_usage_percent` | Backing pool/array usage percentage                       |
| `free_bytes`            | Deprecated alias of `storage_free_bytes`                  |
| `total_bytes`           | Deprecated alias of `storage_total_bytes`                 |
| `usage_percent`         | Deprecated alias of `storage_usage_percent`               |

**Exclusive shares (Unraid 6.12+)**: with _Permit exclusive shares_ enabled,
Unraid makes `/mnt/user/<share>` a symlink to `/mnt/<pool>/<share>` for shares
that live on a single pool, so their I/O bypasses the FUSE user share layer.
If a top-level folder for the share also exists on another pool or array disk,
the share silently stays on FUSE.

| Field                 | Description                                                                                                                                                                                                                                                                                                          |
| --------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `exclusive`           | `true` when `/mnt/user/<share>` is a symlink (exclusive access)                                                                                                                                                                                                                                                      |
| `exclusive_eligible`  | `true` when exclusive shares are enabled and the share is pool-only (an existing primary pool, no secondary storage; on servers without array slots any primary pool with no secondary pool; before Unraid 7.2 also not NFS-exported). Omitted when this cannot be determined (share config or disk list unreadable) |
| `exclusive_pool`      | The share's pool: the symlink target when exclusive, otherwise the pool a pool-only share would be exclusive on                                                                                                                                                                                                      |
| `locations`           | Pools and array disks holding a top-level folder for the share; only when eligible but not exclusive (`[]` when none was found). Entries other than `exclusive_pool` keep the share on FUSE                                                                                                                          |
| `locations_unchecked` | Disks and pools not checked because a device is spun down, its spin state is unknown or the check failed, so the check never wakes a disk                                                                                                                                                                            |

`exclusive` is the flag emhttp records in `shares.ini` when it sets up the
symlink, so nothing under `/mnt/user` (FUSE) is accessed. The fields are
omitted on releases without the setting, while the array is stopped and when
user shares are disabled. `locations` comes from one `lstat` of
`/mnt/<disk or pool>/<share>` per branch; both lists are omitted if the
disk list (`disks.ini`) cannot be read. Only disks and pools that take part in user shares are checked: array disks
allowed by the global included/excluded disk settings and pools whose user
share participation is not disabled.

---

### GET /shares/{name}/config

Get share configuration.

**Path Parameters**:

| Parameter | Type   | Required | Description | Examples                      |
| --------- | ------ | -------- | ----------- | ----------------------------- |
| `name`    | string | Yes      | Share name  | `appdata`, `media`, `backups` |

**Response (Success)**:

```json
{
  "name": "appdata",
  "allocator": "highwater",
  "floor": "50000000",
  "use_cache": "only",
  "export": "e",
  "security": "public",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Share Not Found)**:

```json
{
  "success": false,
  "error_code": "SHARE_NOT_FOUND",
  "message": "Share not found: invalid_share",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/shares/appdata/config
```

---

### POST /shares/{name}/config

Update share configuration.

**Path Parameters**:

| Parameter | Type   | Required | Description | Examples                      |
| --------- | ------ | -------- | ----------- | ----------------------------- |
| `name`    | string | Yes      | Share name  | `appdata`, `media`, `backups` |

**Request Body Parameters**:

| Parameter   | Type   | Required | Description                | Valid Values                      | Default       |
| ----------- | ------ | -------- | -------------------------- | --------------------------------- | ------------- |
| `allocator` | string | No       | Allocation method          | `highwater`, `mostfree`, `fillup` | Current value |
| `floor`     | string | No       | Minimum free space (bytes) | Numeric string (e.g., `50000000`) | `0`           |
| `use_cache` | string | No       | Cache usage policy         | `yes`, `no`, `only`, `prefer`     | Current value |
| `export`    | string | No       | Export protocol            | `e` (SMB), `n` (NFS), `-` (none)  | Current value |
| `security`  | string | No       | Security mode              | `public`, `secure`, `private`     | Current value |

**Validation Rules**:

- `allocator`: Must be one of the valid values
- `floor`: Must be a valid numeric string
- `use_cache`: Must be one of the valid values
- At least one parameter must be provided

**Request Body Example**:

```json
{
  "allocator": "highwater",
  "floor": "50000000",
  "use_cache": "only"
}
```

**Response (Success)**:

```json
{
  "success": true,
  "message": "Share configuration updated successfully",
  "backup_created": "/boot/config/shares/appdata.cfg.bak",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Validation Error)**:

```json
{
  "success": false,
  "error_code": "VALIDATION_ERROR",
  "message": "Invalid request parameters",
  "errors": [
    {
      "field": "allocator",
      "message": "Must be one of: highwater, mostfree, fillup",
      "received": "invalid_value"
    }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
# Update share configuration
curl -X POST http://192.168.20.21:8043/api/v1/shares/appdata/config \
  -H "Content-Type: application/json" \
  -d '{
    "allocator": "highwater",
    "floor": "50000000",
    "use_cache": "only"
  }'
```

---

## Community Applications

The read endpoints use the host’s Community Applications (CA) catalog. The supported CA build is
**2026.07.21**, verified on **Unraid 7.4.0**. The Management Agent’s minimum Unraid version is 7.2.
The adapter reads the cache written by the verified CA release. Open the Unraid Apps tab to load
the cache after a reboot and to accept CA’s first-run warning before planning an installation.
[Verified CA release artifact](https://github.com/unraid/community.applications/blob/ec8657092da8c444e6ca7b9f68cdd960cbef8d70/archive/community.applications-2026.07.21-x86_64-1.txz)

### GET /community-applications

Search Docker listings using the optional `q` query parameter (up to 256 bytes). Matching is case
insensitive and covers app names, images, publishers, repository names, and variant names. Results
follow CA’s visibility settings for deprecated and incompatible apps and exclude blacklisted
listings. Variants available from a visible app are separate results. An app can appear in search
while its settings prevent installation.

The response contains `ca_version`, `listings`, and `total`. It returns up to 100 listings and
`total` counts all matches. Refine the query if there are more matches. Use each listing’s opaque
`reference` to select the published template and variant, including when several use the same
Docker image. A successful query with zero matches returns HTTP 200 with `listings: []`.

### GET /community-applications/{reference}

Inspect the exact listing selected by search. The response includes the listing, configured
`network`, editable `fields`, `onboarding_accepted`, and `eligibility_issues`. Fields describe declared
ports, paths, and environment variables. Environment fields give the variable name and the
`has_value` and `has_default` flags. The values and defaults are redacted. Inspection reports blockers
it can determine from the catalog, including unresolved publisher requirements and unsupported
runtime settings. Installation planning additionally verifies the host’s network, storage, and
port state.

Both endpoints follow the regular API read authentication settings. Errors include a stable
`code` and an actionable `message`.

| HTTP status | Code                  | Action                                                        |
| ----------- | --------------------- | ------------------------------------------------------------- |
| 400         | `invalid_search`      | Use a query of at most 256 bytes without null bytes.          |
| 400         | `invalid_reference`   | Copy a listing reference from a search result.                |
| 404         | `listing_unavailable` | Search again to find listings allowed by current host policy. |
| 501         | `catalog_unsupported` | Check the installed CA build and supported catalog layout.    |
| 503         | `catalog_unavailable` | Open the Unraid Apps tab to load the catalog, then retry.     |

### POST /community-applications/install-plans

Prepare an exact install preview from a listing reference. Send the configured API bearer token.
The agent requires authenticated write access and refuses preparation in read-only mode. Enabling
tokenless writes for other operations does not authorize this endpoint.

```json
{
  "reference": "<listing reference>",
  "name": "heimdall-secondary",
  "network": "bridge",
  "ports": {
    "80/tcp": { "host_port": 18080, "bind_address": "127.0.0.1" },
    "443/tcp": { "host_port": 18443, "bind_address": "127.0.0.1" }
  },
  "paths": {
    "/config": { "source": "/mnt/cache/managed-appdata/heimdall-secondary", "allow_shared": false }
  },
  "environment": { "PUID": "99", "PGID": "100" }
}
```

Only `reference` is required. Override keys must match declared container ports and protocols, path
targets, or environment variable names. Choose Docker’s default bridge or an existing local bridge.
Published ports must be fixed TCP or UDP bindings. With no declared or requested IP address the
preview uses the bridge’s configured binding address, or explicit all-IPv4 binding `0.0.0.0`.

The response includes the configured image, registry digest, container name, Docker network
identity, exact port bindings, canonical host mount sources and targets, planned directory creation,
PID limit, and environment variable names with `set` flags. Environment values are redacted. Host mount
sources must resolve to a local Unraid disk or pool with Unix ownership and permissions. Every
ancestor of the source must be root-owned and writable only by root. The leaf itself can be
writable by the app. If the host default uses a user-share alias such as `/mnt/user/appdata` or
has a writable parent, the preview reports `unprotected_mount_source`. Use a protected
direct disk or pool path in the override. Supported bind modes are `ro` and `rw`. Privileged
mode, Docker socket and device mounts, raw Docker arguments, and other effective unsupported
settings make the preview ineligible. An ineligible HTTP 200 preview returns `eligible: false` and
specific codes in `issues`.

An eligible preview has an opaque `plan_id`, `approval_token`, and `expires_at` 15 minutes after
preparation. Present the effective configuration to the operator for approval. Preparing a plan
leaves Docker containers, native templates, and appdata unchanged.

| HTTP status | Code                                        | Action                                                                          |
| ----------- | ------------------------------------------- | ------------------------------------------------------------------------------- |
| 400         | `invalid_plan_request`                      | Send typed overrides for declared settings.                                     |
| 401         | `credential_required`                       | Supply the configured API bearer token.                                         |
| 403         | `read_only`                                 | Request preparation from a write-enabled installation.                          |
| 409         | `onboarding_required`                       | Accept the first-run warning in the Unraid Apps tab.                            |
| 409         | `name_conflict`                             | Choose a name unused by containers or saved Unraid user templates.              |
| 409         | `port_conflict`                             | Choose distinct available port bindings.                                        |
| 409         | `shared_appdata`                            | Select a distinct path or supply the intended source with `allow_shared: true`. |
| 409         | `exposed_mount_parent`                      | Select a path whose ancestors are outside writable Docker binds.                |
| 429         | `plan_capacity`                             | Retry after an outstanding preview expires.                                     |
| 503         | `image_digest_unavailable`                  | Verify that Docker can resolve the configured image in its registry.            |
| 503         | `docker_unavailable`, `storage_unavailable` | Verify Docker and Unraid storage are available.                                 |

The appdata conflict check examines existing containers, saved templates, and user-share aliases
for array and pool paths. A writable bind that exposes a parent blocks the plan even with
`allow_shared: true`. Sharing a protected leaf or its contents still requires explicit approval.
Installation uses the local Docker Unix socket. New intermediate directories are root-owned.
New appdata leaf directories are owned by Unraid's `nobody:users` (UID 99, GID 100).

### POST /community-applications/install-plans/{id}/confirm

After the operator has approved the exact preview, send its `plan_id` in the path and its
`approval_token` in the JSON body. This endpoint has the same authenticated write requirements
as preparation. The service rechecks current CA eligibility, native settings and Docker conflicts
before accepting the plan.

```json
{ "approval_token": "<exact approval token from the reviewed preview>" }
```

HTTP 202 returns the accepted attempt, including its `attempt_id`. The `Location` header points to
the status resource. Installation continues after the client disconnects. If the confirmation
response is lost, resend the same plan ID and token to retrieve the original attempt. An expired
or changed pending plan requires a new preview and approval. After an attempt fails, prepare and
approve a fresh plan to try another installation.

| HTTP status | Code                          | Action                                                           |
| ----------- | ----------------------------- | ---------------------------------------------------------------- |
| 400         | `invalid_plan_approval`       | Supply the exact token from the reviewed preview.                |
| 400         | `install_plan_too_large`      | Install through Unraid Docker Manager.                           |
| 409         | `plan_changed`                | Prepare and review a new preview.                                |
| 409         | `install_recovery_pending`    | Poll the existing attempt for that installation name.            |
| 410         | `plan_expired`                | Prepare and review a new preview.                                |
| 429         | `install_capacity`            | Retry when an active attempt settles.                            |
| 503         | `attempt_storage_unavailable` | Verify that the agent can write to its persistent configuration. |

### GET /community-applications/install-attempts/{id}

Use the returned `attempt_id` to poll under the regular API read policy. The response includes
`state` (`pending`, `running`, `succeeded`, or `failed`), `phase`, and redacted `configuration`.
A successful attempt returns `container_id`, with the installed name and CA listing reference in
`configuration`. Success means that Docker started the approved image and the native user template
was saved. Check readiness in the application separately.

The daemon reconciles interrupted attempts in the background. Poll or resend the original
confirmation to retrieve the same attempt ID after a restart. While verification is pending, the
attempt may report `install_recovery_pending`. Check that Docker and the Unraid flash are
available. If Docker lost the create response and has no conclusive result, the attempt
reports `container_create_unverified`. If Docker has an approved container but cannot confirm its start
or a definitive rejection, the attempt reports `container_start_unverified`. Check Docker Manager
and keep polling the same attempt. Its name stays reserved while the result is ambiguous.
A host reboot proves that an earlier in-flight request can no longer complete. After a reboot,
recovery can settle an unresolved attempt while retaining any existing container and template
for operator review. It still recovers a verified late success. Receipts without saved boot
evidence record the first boot on which recovery sees them. Status requests only read the receipt.

The daemon records start intent after saving the native template. On restart, a start for the
exact owned Docker ID and approved image can recover success, including after a native template
edit or if the container has since exited. If the native template is missing, the attempt reports
`started_template_missing` and includes the preserved container ID. Check Docker Manager and
restore the template if needed. If the exact container was removed or replaced before completion
could be confirmed, recovery preserves the native template. When the daemon can establish a partial
install, it cleans up only the container and template files whose ownership it can verify. It preserves appdata,
volumes, images, unrelated containers, and replaced templates. Completed receipts remain available
after later container or template changes.

A failed attempt returns a `problem` with a stable code. For `install_interrupted`, review any
remaining resources, then prepare and approve a fresh plan. For `install_receipt_unverified`,
inspect the installation in Docker Manager and the Unraid user templates before preparing another
plan. The existing `cleanup_failures` array lists safe failure codes. When available,
`cleanup_details` identifies the resource, an original full Docker ID or template basename, and
whether ownership could be verified. Review those resources before retrying. The native user
template stores effective environment values for Unraid’s editing and update workflow.

### Manage an installed application

Use **Edit** and **Update** in Unraid’s Docker tab to apply changes from the saved user template.
The Management Agent’s existing Docker operations start, stop, restart, update, and remove these
containers. A running agent update uses the configured image reference and the current Docker
settings. The replacement uses the same mounted data, and the agent restores the original
container if replacement fails and recovery succeeds.

After a replacement, look up the container by name to get its current Docker ID. The install
attempt retains the ID reported at completion. To install the same listing twice, choose
different names and free host ports. Use separate appdata paths for independent instances.

Ordinary agent removal keeps the native user template and appdata. Open **Apps → Previous Apps**
to reinstall with the saved settings.

---

## Docker Containers

### GET /docker

List all Docker containers.

**Response**:

```json
[
  {
    "id": "fedcb3e1ba1f",
    "name": "jackett",
    "image": "linuxserver/jackett:latest",
    "state": "running",
    "status": "Up 9 hours",
    "ip_address": "172.17.0.2",
    "mac_address": "02:42:ac:11:00:02",
    "networks": [
      {
        "network": "bridge",
        "network_id": "sample-network-id",
        "ip_address": "172.17.0.2",
        "mac_address": "02:42:ac:11:00:02"
      }
    ],
    "cpu_percent": 0.5,
    "memory_usage_bytes": 104857600,
    "configured_memory_limit_bytes": 536870912,
    "network_rx_bytes": 1000000,
    "network_tx_bytes": 500000,
    "network_rx_bytes_per_sec": 1024,
    "network_tx_bytes_per_sec": 512,
    "restart_count": 0,
    "update_status": "up_to_date",
    "update_available": false,
    "update_checked": "2026-05-30T06:00:00Z",
    "timestamp": "2025-10-03T13:41:13+10:00"
  }
]
```

`networks` lists inspected running-container attachments in network-name order. Each entry gives
the network name, network ID, IPv4 address, and any IPv6 or MAC address. The existing
`ip_address` and `mac_address` fields prefer the configured primary network, then use the
available addresses in network-name order. The attachment list is omitted when unavailable.

`configured_memory_limit_bytes` is Docker's configured hard cap. Zero means unlimited.
An omitted field means the cap is unavailable. The collector reuses running-container inspections
and refreshes a bounded number of stopped containers per cycle. `memory_limit_bytes` remains
the live statistics denominator and can contain host RAM for an unlimited running container.

`memory_usage_bytes` is cgroup v2 `memory.current` minus `inactive_file` from `memory.stat`,
clamped at zero; if `memory.stat` is missing, unreadable or lacks a valid `inactive_file`, raw
`memory.current` is used. Memory usage in MB, percentage, display and aggregates use this same value.

**Container statistics fields**

| Field                      | Type      | Description                                                         |
| -------------------------- | --------- | ------------------------------------------------------------------- |
| `network_rx_bytes`         | int       | Total bytes received since container start                          |
| `network_tx_bytes`         | int       | Total bytes transmitted since container start                       |
| `network_rx_bytes_per_sec` | float     | Receive throughput, sampled from `/proc/<pid>/net/dev`              |
| `network_tx_bytes_per_sec` | float     | Transmit throughput, sampled from `/proc/<pid>/net/dev`             |
| `restart_count`            | int       | Number of times the container has restarted                         |
| `update_status`            | string    | `up_to_date`, `update_available`, or `unknown`                      |
| `update_available`         | bool      | Whether a newer image digest is available                           |
| `update_checked`           | timestamp | When the last update check was performed (omitted if never checked) |

---

### GET /docker/{id}

Get a single container by ID or name. The agent resolves the current identity against Docker.
During recreation, look up the container by name for the replacement’s 12-character ID.
The old ID returns 404 once Docker removes that container. Live statistics appear after the
collector samples the replacement. An unavailable Docker engine returns HTTP 503.

For a container managed by Docker Manager on this Unraid host, `catalog_link` shows the public
`TemplateURL` from its saved native user template. A missing, ambiguous, or invalid link leaves
the origin unknown and the field is omitted.

**Path Parameters**:

| Parameter | Type   | Required | Description          | Examples                          |
| --------- | ------ | -------- | -------------------- | --------------------------------- |
| `id`      | string | Yes      | Container ID or name | `jackett`, `plex`, `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "id": "fedcb3e1ba1f",
  "name": "jackett",
  "image": "linuxserver/jackett:latest",
  "state": "running",
  "status": "Up 9 hours",
  "cpu_usage_percent": 0.5,
  "memory_usage_bytes": 104857600,
  "network_rx_bytes": 1000000,
  "network_tx_bytes": 500000,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Container Not Found)**:

```json
{
  "success": false,
  "error_code": "CONTAINER_NOT_FOUND",
  "message": "Container not found: invalid_container",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/docker/jackett
```

---

### GET /docker/{id}/icon

Get a container's locally cached Unraid icon by ID, unique ID prefix or name, resolved as for
`GET /docker/{id}`.

Container payloads (`GET /docker`, `GET /docker/{id}` and the `container_list_update` WebSocket
event) carry optional resource icon fields:

| Field            | Description                                                                            |
| ---------------- | -------------------------------------------------------------------------------------- |
| `icon_url`       | External `http`/`https` icon URL from the Docker Manager label or user template        |
| `has_local_icon` | `true` when this endpoint can serve a validated local icon                             |
| `icon_hash`      | Short SHA-256 digest of the local icon; equals the `ETag` value, use it to bust caches |

The agent reads `<name>-icon.png` from Docker Manager's RAM and persistent icon caches. Containers
without a configured icon, or with Unraid's `question.png` fallback, report no icon fields. Prefer
the local icon and fall back to `icon_url`.

The response holds the raw image bytes with the sniffed `Content-Type` (PNG, JPEG, WebP, GIF or
ICO), a quoted `ETag`, `Cache-Control: private, max-age=3600` and `X-Content-Type-Options: nosniff`.
A request whose `If-None-Match` matches the `ETag` returns `304 Not Modified`. A missing container
or local icon returns `404` with a standard error body, and `503` when Docker cannot be reached.
The agent never serves SVG, non-image files,
files over 2 MiB, or files outside the allowlisted icon directories.

```bash
curl -H "Authorization: Bearer $TOKEN" -o plex.png http://192.168.20.21:8043/api/v1/docker/plex/icon
```

---

### GET /docker/{id}/logs/stream

Stream live stdout/stderr (or TTY) logs from a Docker container over Server-Sent Events (`text/event-stream`).

**Path Parameters**:

| Parameter | Type   | Required | Description          | Examples               |
| --------- | ------ | -------- | -------------------- | ---------------------- |
| `id`      | string | Yes      | Container ID or name | `plex`, `fedcb3e1ba1f` |

**Query Parameters**:

| Parameter    | Type    | Required | Description                                                                        | Default |
| ------------ | ------- | -------- | ---------------------------------------------------------------------------------- | ------- |
| `lines`      | integer | No       | Initial tail lines (`0`-`500`; `0` streams new output only)                        | `50`    |
| `since`      | string  | No       | Only logs since this timestamp (RFC3339/RFC3339Nano or non-negative Unix seconds)  | —       |
| `timestamps` | boolean | No       | Include parsed RFC3339Nano `timestamp` field on each `event: log` (`true`/`false`) | `false` |

**Response Headers**:

- `Content-Type: text/event-stream`
- `Cache-Control: no-cache`
- `Connection: keep-alive`
- `X-Accel-Buffering: no`

**SSE Event Types**:

- `event: log` — JSON object `{"stream":"stdout"|"stderr"|"tty","line":"...","timestamp":"...","truncated":true}` (`timestamp` is present when `timestamps=true`; `truncated` is included only when a line exceeds 64 KiB and is safely truncated at a UTF-8 boundary)
- `event: heartbeat` — Periodic keepalive every 20 seconds: `{"timestamp":"2026-05-01T10:00:20Z"}`
- `event: eof` — Emitted after flushing any trailing partial line when the container log stream ends: `{"reason":"stream_ended","timestamp":"2026-05-01T10:01:00Z"}`
- `event: error` — Emitted if a daemon or stream read error occurs after streaming begins: `{"error":"...","timestamp":"2026-05-01T10:01:00Z"}`

**Pre-Stream Error Responses** (`application/json` `dto.Response`):

- `400 Bad Request` — Invalid container reference or query parameter
- `401 Unauthorized` — Missing or invalid Bearer token when `API_TOKEN` is configured
- `404 Not Found` — Container not found
- `429 Too Many Requests` — Global concurrent SSE stream limit (`16`, shared with `GET /logs/{filename}/stream`) reached
- `500 Internal Server Error` — Failed to open Docker container log stream

**Example**:

```bash
curl -N -H "Authorization: Bearer $TOKEN" \
  "http://192.168.20.21:8043/api/v1/docker/plex/logs/stream?lines=50&timestamps=true"
```

---

### PUT /docker/autostart

Replace Unraid's Docker autostart list in the requested order. Containers the list does not name stop
autostarting and are returned in `removed`, so include every container that must keep starting
automatically. The autostart file is removed when no entry has `auto_start: true`.

**Request Body**:

```json
{
  "containers": [
    { "id": "plex", "auto_start": true, "wait_seconds": 30 },
    { "id": "sonarr", "auto_start": true },
    { "id": "radarr", "auto_start": false }
  ]
}
```

`wait_seconds` (`0..3600`) is optional: when omitted, the container keeps its existing wait delay; `0` clears it.
Invalid or duplicate references return `400`, and unknown containers return `404`, without changing the file.

---

### POST /docker/{id}/start

Start a Docker container.

**Path Parameters**:

| Parameter | Type   | Required | Description                        | Examples       |
| --------- | ------ | -------- | ---------------------------------- | -------------- |
| `id`      | string | Yes      | 12- or 64-character hexadecimal ID | `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Container started successfully",
  "container_id": "fedcb3e1ba1f",
  "container_name": "jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Container Already Running)**:

```json
{
  "success": false,
  "error_code": "CONTAINER_ALREADY_RUNNING",
  "message": "Container is already running: jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/docker/fedcb3e1ba1f/start
```

---

### POST /docker/{id}/stop

Stop a Docker container.

**Path Parameters**:

| Parameter | Type   | Required | Description                        | Examples       |
| --------- | ------ | -------- | ---------------------------------- | -------------- |
| `id`      | string | Yes      | 12- or 64-character hexadecimal ID | `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Container stopped successfully",
  "container_id": "fedcb3e1ba1f",
  "container_name": "jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Container Already Stopped)**:

```json
{
  "success": false,
  "error_code": "CONTAINER_ALREADY_STOPPED",
  "message": "Container is already stopped: jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/docker/fedcb3e1ba1f/stop
```

---

### POST /docker/{id}/restart

Restart a Docker container.

**Path Parameters**:

| Parameter | Type   | Required | Description                        | Examples       |
| --------- | ------ | -------- | ---------------------------------- | -------------- |
| `id`      | string | Yes      | 12- or 64-character hexadecimal ID | `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Container restarted successfully",
  "container_id": "fedcb3e1ba1f",
  "container_name": "jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/docker/fedcb3e1ba1f/restart
```

---

### POST /docker/{id}/pause

Pause a Docker container.

**Path Parameters**:

| Parameter | Type   | Required | Description                        | Examples       |
| --------- | ------ | -------- | ---------------------------------- | -------------- |
| `id`      | string | Yes      | 12- or 64-character hexadecimal ID | `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Container paused successfully",
  "container_id": "fedcb3e1ba1f",
  "container_name": "jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/docker/fedcb3e1ba1f/pause
```

---

### POST /docker/{id}/unpause

Unpause a Docker container.

**Path Parameters**:

| Parameter | Type   | Required | Description                        | Examples       |
| --------- | ------ | -------- | ---------------------------------- | -------------- |
| `id`      | string | Yes      | 12- or 64-character hexadecimal ID | `fedcb3e1ba1f` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Container unpaused successfully",
  "container_id": "fedcb3e1ba1f",
  "container_name": "jackett",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/docker/fedcb3e1ba1f/unpause
```

---

### GET /docker/networks

List all Docker networks with driver, scope, IPAM settings, and connected containers.
The endpoint serves the `docker_networks` collector cache and returns an empty list before the
first collection. When Docker cannot inspect a network, that entry has an empty
`container_names` array and `membership_unavailable: true`. Other networks still report their
membership.

**Response**:

```json
{
  "networks": [
    {
      "id": "7fca4eb53c",
      "name": "bridge",
      "driver": "bridge",
      "scope": "local",
      "internal": false,
      "attachable": false,
      "subnet": "172.17.0.0/16",
      "gateway": "172.17.0.1",
      "container_names": ["jackett", "plex"],
      "created": "2025-01-01T00:00:00Z",
      "timestamp": "2026-05-30T12:00:00Z"
    }
  ],
  "count": 1,
  "timestamp": "2026-05-30T12:00:00Z"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/docker/networks
```

---

## Virtual Machines

### GET /vm

List all virtual machines.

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

**Response**:

```json
[
  {
    "id": "windows-10",
    "name": "Windows 10",
    "state": "running",
    "cpu_count": 4,
    "memory_allocated_bytes": 8589934592,
    "memory_used_bytes": 4294967296,
    "disk_path": "/mnt/user/domains/Windows 10/vdisk1.img",
    "disk_size_bytes": 107374182400,
    "timestamp": "2025-10-03T13:41:13+10:00"
  }
]
```

---

### GET /vm/{id}

Get a single VM by ID or name.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "id": "windows-10",
  "name": "Windows 10",
  "state": "running",
  "cpu_count": 4,
  "memory_allocated_bytes": 8589934592,
  "memory_used_bytes": 4294967296,
  "disk_path": "/mnt/user/domains/Windows 10/vdisk1.img",
  "disk_size_bytes": 107374182400,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - VM Not Found)**:

```json
{
  "success": false,
  "error_code": "VM_NOT_FOUND",
  "message": "Virtual machine not found: invalid_vm",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/vm/windows-10
```

---

### GET /vm/{id}/icon

Get a VM's Unraid OS or custom icon by ID or name.

VM payloads (`GET /vm`, `GET /vm/{id}` and the `vm_list_update` WebSocket event) carry the same
optional `icon_url`, `has_local_icon` and `icon_hash` fields as containers. The agent reads the
`icon` attribute of the domain's Unraid `vmtemplate` metadata. Without one, it follows VM Manager:
`windows.png` for a `localtime` clock offset and `linux.png` otherwise. Icons resolve from VM
Manager's built-in template images and the user's custom images in
`/boot/config/plugins/dynamix.vm.manager/templates/images`. VM Manager's generic `default.png` is not
reported. Responses, caching headers and limits match `GET /docker/{id}/icon`.

```bash
curl -H "Authorization: Bearer $TOKEN" -o vm.png "http://192.168.20.21:8043/api/v1/vm/Windows%2011/icon"
```

---

### POST /vm/{id}/start

Start a virtual machine.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine started successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - VM Already Running)**:

```json
{
  "success": false,
  "error_code": "VM_ALREADY_RUNNING",
  "message": "Virtual machine is already running: Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/start
```

---

### POST /vm/{id}/stop

Stop a virtual machine (graceful shutdown).

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine stopped successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - VM Already Stopped)**:

```json
{
  "success": false,
  "error_code": "VM_ALREADY_STOPPED",
  "message": "Virtual machine is already stopped: Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/stop
```

---

### POST /vm/{id}/restart

Restart a virtual machine.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine restarted successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/restart
```

---

### POST /vm/{id}/pause

Pause a virtual machine.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine paused successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/pause
```

---

### POST /vm/{id}/resume

Resume a paused virtual machine.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine resumed successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/resume
```

---

### POST /vm/{id}/hibernate

Hibernate a virtual machine.

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine hibernated successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/hibernate
```

---

### POST /vm/{id}/force-stop

Force stop a virtual machine (immediate shutdown).

**Path Parameters**:

| Parameter | Type   | Required | Description   | Examples                      |
| --------- | ------ | -------- | ------------- | ----------------------------- |
| `id`      | string | Yes      | VM ID or name | `windows-10`, `ubuntu-server` |

**Response (Success)**:

```json
{
  "success": true,
  "message": "Virtual machine force stopped successfully",
  "vm_id": "windows-10",
  "vm_name": "Windows 10",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Warning**: Force stop does not allow the guest OS to shut down gracefully. Use regular stop for graceful shutdown.

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/vm/windows-10/force-stop
```

---

## Hardware

### GET /ups

Get UPS status and information.

**Response**:

```json
{
  "connected": true,
  "device_name": "ups",
  "status": "OL",
  "load_percent": null,
  "battery_charge_percent": 100,
  "runtime_left_seconds": 623,
  "power_watts": null,
  "nominal_power_watts": null,
  "input_voltage": null,
  "output_voltage": null,
  "battery_voltage": 134.7,
  "line_frequency": null,
  "temperature_celsius": null,
  "time_on_battery_seconds": null,
  "cumulative_time_on_battery_seconds": null,
  "transfer_count": null,
  "serial_number": "AS0000000000",
  "model": "Smart-UPS X 3000",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

Every numeric reading is `null` when the UPS does not report it. The example
above is a UPS that reports battery data but no load, power or line readings.
The numeric readings in `GET /nut` (`status`) follow the same rule.

| Field                                | Unit    | apcupsd     | NUT                                                              |
| ------------------------------------ | ------- | ----------- | ---------------------------------------------------------------- |
| `input_voltage`                      | volts   | `LINEV`     | `input.voltage`                                                  |
| `output_voltage`                     | volts   | `OUTPUTV`   | `output.voltage`                                                 |
| `battery_voltage`                    | volts   | `BATTV`     | `battery.voltage`                                                |
| `line_frequency`                     | hertz   | `LINEFREQ`  | `input.frequency`                                                |
| `temperature_celsius`                | °C      | `ITEMP`     | `ups.temperature`                                                |
| `time_on_battery_seconds`            | seconds | `TONBATT`   | `battery.runtime.elapsed`                                        |
| `cumulative_time_on_battery_seconds` | seconds | `CUMONBATT` | — (always `null`)                                                |
| `transfer_count`                     | count   | `NUMXFERS`  | `input.transfers` (driver-specific, not a standard NUT variable) |
| `self_test`                          | —       | `SELFTEST`  | `ups.test.result`                                                |
| `serial_number`                      | —       | `SERIALNO`  | `device.serial`/`ups.serial`                                     |

`self_test` is the last battery self-test result exactly as the backend reports
it (apcupsd `NO`, `OK`, `NG`; NUT for example `Done and passed`). `self_test`
and `serial_number` are omitted when unknown.

With NUT, `device_name` is the NUT device the data comes from: the first one
`upsc -l` lists. It is absent for apcupsd.

---

### GET /nut

Get Network UPS Tools (NUT) status for every NUT device.

**Response** (abridged):

```json
{
  "installed": true,
  "running": true,
  "devices": [
    { "name": "ups", "description": "UPS device: ups", "available": true },
    { "name": "ats", "description": "UPS device: ats", "available": true }
  ],
  "status": {
    "device_name": "ups",
    "type": "ups",
    "status": "OL",
    "battery_charge_percent": 100,
    "load_percent": null
  },
  "statuses": [
    { "device_name": "ups", "type": "ups", "status": "OL", "battery_charge_percent": 100, "load_percent": null },
    { "device_name": "ats", "type": "ats", "status": "OL", "battery_charge_percent": null, "output_frequency": 60 }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

- `statuses` has the detailed status of every device in `devices` that
  answered, in the same order. A device whose query fails is left out.
- `status` is the first device's status, kept for clients that only handle
  one UPS. It is the same object as the first entry of `statuses` (or absent
  if the first device did not answer).
- Numeric readings a device does not report are `null`. An ATS, for example,
  has no battery.

---

### GET /gpu

Get GPU information and metrics.

**Response**:

```json
[
  {
    "available": true,
    "index": 0,
    "pci_id": "0000:00:02.0",
    "name": "Intel UHD Graphics 770",
    "vendor": "intel",
    "driver_version": "i915",
    "temperature_celsius": null,
    "memory_temperature_celsius": null,
    "cpu_temperature_celsius": 45,
    "utilization_gpu_percent": 10,
    "utilization_memory_percent": null,
    "memory_total_bytes": null,
    "memory_used_bytes": null,
    "power_draw_watts": null,
    "timestamp": "2025-10-03T13:41:13+10:00"
  }
]
```

`temperature_celsius`, `memory_temperature_celsius`, `power_draw_watts`, `memory_total_bytes`, `memory_used_bytes`
and `utilization_memory_percent` are `null` when unmeasured. Their keys stay present, and a measured zero stays 0.
Memory utilisation requires both total and used memory readings and a positive total.
This contract applies to all GPU vendors, including unsupported NVIDIA and unreadable AMD measurements.

For Intel GPUs, the agent reads `temperature_celsius` from the PCI device's hwmon channel with the label `pkg` or
`package`. If there is no usable package channel, the agent uses the first usable channel without a `vram` label.
The agent does not report VRAM temperature in `temperature_celsius`.

`memory_temperature_celsius` is the GPU memory (VRAM) temperature. The agent reads it only from the hwmon of the GPU's
PCI device. For Intel GPUs, the agent uses the channel with the label `vram`. For AMD GPUs that the agent monitors with
`radeontop`, it uses the channel with the label `mem`. If no channel has that label, the value is `null`. The agent
never uses a different channel or device. The value is always `null` for NVIDIA GPUs and for AMD GPUs that the agent
monitors with `rocm-smi`. An Intel `i915` GPU usually has no `vram` channel.

Intel temperature is read only from the detected PCI device's hwmon; CPU temperature remains separate.
Intel `driver_version` is the bound driver name (`i915` or `xe`), followed by a space and the contents of
`/sys/module/<driver>/version` when available (for example `xe 1.2.3`). It is empty if no supported bound driver
can be resolved. The kernel release/vermagic is never reported as the driver version.
The `intel_gpu_top` sample is still not bound to an individual GPU on multi-Intel-GPU hosts.

---

### GET /network

Get network interfaces and statistics.

**Response**:

```json
[
  {
    "interface": "eth0",
    "ip_address": "192.168.20.21",
    "mac_address": "00:11:22:33:44:55",
    "rx_bytes": 1000000000,
    "tx_bytes": 500000000,
    "rx_packets": 1000000,
    "tx_packets": 500000,
    "timestamp": "2025-10-03T13:41:13+10:00"
  }
]
```

---

### GET /network/access-urls

Get all methods to access the Unraid server, including LAN IP, mDNS hostname, WireGuard VPN IPs, WAN IP, and IPv6 addresses.

**Response**:

```json
{
  "urls": [
    {
      "type": "lan",
      "name": "LAN (br0)",
      "ipv4": "http://192.168.20.21"
    },
    {
      "type": "mdns",
      "name": "mDNS",
      "ipv4": "http://cube.local"
    },
    {
      "type": "wireguard",
      "name": "VPN (wg0)",
      "ipv4": "http://10.0.0.1"
    },
    {
      "type": "wan",
      "name": "Remote Access (WAN)",
      "ipv4": "http://203.0.113.45"
    },
    {
      "type": "ipv6",
      "name": "IPv6 (br0)",
      "ipv6": "http://[2001:db8::1]"
    }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**URL Types**:

| Type        | Description                                                |
| ----------- | ---------------------------------------------------------- |
| `lan`       | Local Area Network IPv4 addresses                          |
| `mdns`      | mDNS hostname (hostname.local) for Bonjour/Avahi discovery |
| `wireguard` | WireGuard VPN interface addresses                          |
| `wan`       | Public WAN IP (if accessible)                              |
| `ipv6`      | IPv6 global unicast addresses                              |
| `other`     | Other access methods                                       |

---

### GET /network/cards

Return the cached physical (PCI) network cards. Collected by the `nic` background
collector (`INTERVAL_NIC`; disabled by default, 60 s recommended when enabled) from sysfs and the `SIOCETHTOOL` ioctl; reading
the module EEPROMs through the ioctl spawns no process per module (`lspci -Dmm` and
`ethtool -i` are still used for card identity and firmware).

- **Cards:** every `/sys/class/net` interface whose `device` resolves to a PCI function,
  grouped per PCI slot (domain:bus:device without the function), so a dual-port card is one
  entry. Virtual interfaces (bridges, bonds, VLANs, veth, tunnels), USB NICs, SR-IOV virtual
  functions and switchdev representors are skipped. Vendor, device and subsystem names come
  from `lspci -Dmm` (once per card); `model` is a short product name derived from the device
  name. `firmware_version` is what `ethtool -i` shows.
- **Temperatures:** the hwmon chips of the card's PCI functions (or of devices below them,
  such as PHYs): `sensor` is `asic`, `phy`, `mac`, `module` (transceiver cage) or `other`.
  The ASIC sensor every function of a multi-function card exposes is the one shared die and
  is reported once, with the highest reading; every other sensor is kept per PCI function
  and names its port in `interface`.
- **Optics:** each port's module EEPROM is read with `ETHTOOL_GMODULEINFO` and
  `ETHTOOL_GMODULEEEPROM` (the driver hooks `ethtool -m` uses) and decoded per SFF-8472
  (SFP/SFP+/SFP28, including external calibration) or SFF-8636/SFF-8436 (QSFP+/QSFP28).
  Other module types (CMIS) report the identifier only, with no `standard` and no `error`. Ports whose driver has no
  module support (BASE-T NICs) and empty cages have no `module`. `alarms`/`warnings` name
  the set flags (`temperature_high`, `voltage_low`, `lane<N>_rx_power_low`,
  `lane<N>_tx_bias_high`, `lane<N>_tx_power_high`, ...); SFF-8636 flags are latched (events
  since the previous read). Optical power is reported in mW and dBm, with dBm floored at -40
  for no light. While a module flags its monitors as not ready (powering up or resetting),
  `data_not_ready` is `true`, and readings and flags are omitted. Vendor serial numbers are
  never decoded or reported.

`state` is `pending` until the first collection and `ok` afterwards. `errors` lists
unexpected module read failures.

**Response** (ConnectX-6 Dx with two 100G AOCs and an Aquantia AQC113CS; trimmed):

```json
{
  "state": "ok",
  "cards": [
    {
      "id": "0000:41:00",
      "vendor": "Mellanox Technologies",
      "model": "ConnectX-6 Dx",
      "device_name": "MT2892 Family [ConnectX-6 Dx]",
      "subsystem_name": "Device 0016",
      "vendor_id": "15b3", "device_id": "101d", "subsystem_vendor_id": "15b3", "subsystem_device_id": "0016",
      "driver": "mlx5_core",
      "firmware_version": "22.47.3576 (MT_0000000359)",
      "temperatures": [
        { "sensor": "asic", "label": "asic", "pci_address": "0000:41:00.0", "celsius": 89, "highest_celsius": 90, "crit_celsius": 105 },
        { "sensor": "module", "label": "Module0", "interface": "eth0", "pci_address": "0000:41:00.0", "celsius": 51, "highest_celsius": 55.875, "crit_celsius": 80 }
      ],
      "ports": [
        {
          "id": "0000:41:00.0", "interface": "eth0", "pci_address": "0000:41:00.0", "dev_port": 0,
          "operstate": "up", "carrier": true, "speed_mbps": 100000, "duplex": "full", "mtu": 1500, "master": "bond0",
          "module": {
            "identifier": "QSFP28", "standard": "SFF-8636", "connector": "No separable connector",
            "compliance": "100G AOC or 25GAUI C2M AOC (BER 5e-5)",
            "vendor_name": "CISCO-PROLINE", "vendor_pn": "QSFP-100G-AOC-3M", "vendor_rev": "D1",
            "wavelength_nm": 850, "ddm_supported": true,
            "temperature_celsius": 51.01, "voltage_volts": 3.2688, "rx_power_type": "average",
            "lanes": [
              { "lane": 1, "tx_bias_ma": 6.216, "tx_power_mw": 1.2432, "tx_power_dbm": 0.95, "rx_power_mw": 2.3192, "rx_power_dbm": 3.65 },
              ...
            ],
            "alarms": [], "warnings": [],
            "thresholds": {
              "temperature_celsius": { "high_alarm": 90, "high_warning": 80, "low_warning": -10, "low_alarm": -20 },
              "voltage_volts": { "high_alarm": 3.62, "high_warning": 3.6, "low_warning": 3, "low_alarm": 2.95 },
              "tx_bias_ma": { "high_alarm": 14, "high_warning": 12, "low_warning": 1.5, "low_alarm": 1 },
              "tx_power_dbm": { "high_alarm": 8.13, "high_warning": 7.99, "low_warning": -6.99, "low_alarm": -10 },
              "rx_power_dbm": { "high_alarm": 8.13, "high_warning": 7.99, "low_warning": -10, "low_alarm": -13.01 }
            }
          }
        },
        ...
      ]
    },
    {
      "id": "0000:d5:00",
      "vendor": "Aquantia Corp.",
      "model": "AQC113CS",
      "device_name": "AQtion AQC113CS NBase-T/IEEE 802.3an Ethernet Controller [Antigua 10G]",
      "driver": "atlantic",
      "firmware_version": "1.3.24",
      "temperatures": [
        { "sensor": "phy", "label": "PHY Temperature", "interface": "eth2", "pci_address": "0000:d5:00.0", "celsius": 42 },
        { "sensor": "mac", "label": "MAC Temperature", "interface": "eth2", "pci_address": "0000:d5:00.0", "celsius": 42 }
      ],
      "ports": [
        { "id": "0000:d5:00.0", "interface": "eth2", "pci_address": "0000:d5:00.0", "dev_port": 0, "operstate": "down", "carrier": false, "mtu": 1500 }
      ]
    }
  ],
  "collection_duration_ms": 217,
  "timestamp": "2026-10-11T13:48:02-04:00"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/network/cards
```

**Use Cases**:

- Display all connection methods in a dashboard
- Auto-discover server addresses for mobile apps
- Generate connection links automatically
- Verify remote access configuration

---

### GET /hardware/pci

List host PCI devices discovered directly from Linux sysfs (`/sys/bus/pci/devices`), including IOMMU group, active kernel driver, live VFIO binding state (`driver == "vfio-pci"`), and Unraid `/boot/config/vfio-pci.cfg` configuration, optionally enriched with friendly vendor/device/class names from `lspci -Dmm`. Degrades gracefully to hex IDs when `lspci` or `vfio-pci.cfg` is unavailable.

**Query Parameters**:

| Parameter   | Type    | Required | Description                                                                                 | Default |
| ----------- | ------- | -------- | ------------------------------------------------------------------------------------------- | ------- |
| `vfio_only` | boolean | No       | When `true`, return only VFIO-bound or VFIO-configured PCI devices (`400` on invalid value) | `false` |

**Response (200 OK)**:

```json
{
  "devices": [
    {
      "address": "0000:00:00.0",
      "vendor_id": "8086",
      "device_id": "191f",
      "class_code": "060000",
      "vendor_name": "Intel Corporation",
      "device_name": "Xeon Host Bridge",
      "class_name": "Host bridge",
      "iommu_group": 0,
      "vfio_bound": false,
      "vfio_configured": false
    },
    {
      "address": "0000:01:00.0",
      "vendor_id": "10de",
      "device_id": "1b80",
      "class_code": "030000",
      "vendor_name": "NVIDIA Corporation",
      "device_name": "GP104 [GeForce GTX 1080]",
      "class_name": "VGA compatible controller",
      "iommu_group": 12,
      "driver": "vfio-pci",
      "vfio_bound": true,
      "vfio_configured": true
    }
  ],
  "count": 2,
  "timestamp": "2026-01-01T00:00:00Z"
}
```

**Example**:

```bash
curl "http://192.168.20.21:8043/api/v1/hardware/pci?vfio_only=true"
```

---

### GET /hardware/usb

List attached host USB devices discovered directly from Linux sysfs (`/sys/bus/usb/devices`, excluding interface sub-entries containing `:`), optionally enriched with descriptions from `lsusb`. USB serial numbers are intentionally excluded for privacy. Degrades gracefully when `lsusb` is unavailable.

**Response (200 OK)**:

```json
{
  "devices": [
    {
      "bus": 1,
      "device": 2,
      "vendor_id": "0781",
      "product_id": "5567",
      "manufacturer": "SanDisk",
      "product": "Cruzer Blade",
      "description": "SanDisk Corp. Cruzer Blade",
      "speed": "480",
      "class": "00",
      "max_power": "200mA"
    }
  ],
  "count": 1,
  "timestamp": "2026-01-01T00:00:00Z"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/hardware/usb
```

---

## Collector Management

The agent runs multiple collectors that gather data at configurable intervals. These endpoints allow runtime management of collectors without restarting the agent.

### GET /collectors/status

Get status of all collectors including enabled state, interval, and runtime information.

Every collector also reports how it is scheduled (#280):

| Field                        | Description                                                                                                                                                                                               |
| ---------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `mode`                       | `dynamic` or `manual` (also at the top level of the response)                                                                                                                                             |
| `effective_interval_seconds` | The interval the collector runs at right now; `0` while it is stopped                                                                                                                                     |
| `reason`                     | `manual` (configured interval), `active` (a consumer reads it), `idle` (no consumer), `event` (no consumer, event-driven with a safety-net poll) or `floor` (held at its Manual default by an alert rule) |
| `event_driven`               | `true` when change events trigger the collector in Dynamic mode                                                                                                                                           |
| `publish_count`              | Updates the collector published since the agent started                                                                                                                                                   |

`interval_seconds` stays the configured (saved) interval; in Dynamic mode it is not used.
Reading this endpoint never triggers a collection.

**Freshness headers.** In Dynamic mode, GET endpoints that serve collector data (and
`/metrics`) refresh data older than the collector's staleness limit before responding, waiting
up to 2 seconds. They set `X-Cache-Updated-At` (RFC 3339, the oldest of the collectors behind
the endpoint) and, when the refresh failed or timed out and cached data is returned,
`X-Cache-Stale: true`. Collectors on long fixed schedules (`hardware`, `registration`, `tuning`,
`docker_update`, `plugin_update`, `os_update`) are never refreshed by a read and never marked
stale; their data is as old as their last scheduled run. `GET /vm/guest` is never refreshed either: the guest
poller updates it on its own interval, and it is marked stale once it is older than two intervals.

**Response**:

```json
{
  "collectors": [
    {
      "name": "system",
      "enabled": true,
      "interval_seconds": 15,
      "status": "running",
      "last_run": "2026-01-07T12:05:10.959716559+10:00",
      "error_count": 0,
      "required": true
    },
    {
      "name": "docker",
      "enabled": true,
      "interval_seconds": 30,
      "status": "running",
      "last_run": "2026-01-07T12:05:10.959676097+10:00",
      "error_count": 0,
      "required": false
    },
    {
      "name": "gpu",
      "enabled": false,
      "interval_seconds": 60,
      "status": "stopped",
      "error_count": 0,
      "required": false
    }
  ],
  "total": 15,
  "enabled_count": 11,
  "disabled_count": 4,
  "timestamp": "2026-01-07T12:05:25+10:00"
}
```

**Status Values**:

| Status       | Description                                 |
| ------------ | ------------------------------------------- |
| `running`    | Collector is actively collecting data       |
| `stopped`    | Collector has been disabled at runtime      |
| `disabled`   | Collector was disabled at startup           |
| `registered` | Collector is registered but not yet started |

---

### GET /collectors/{name}

Get status of a specific collector.

**Path Parameters**:

- `name` - Collector name (system, array, disk, docker, vm, ups, nut, gpu, shares, network, hardware, zfs, notification, registration, unassigned)

**Response**:

```json
{
  "success": true,
  "message": "collector gpu status retrieved",
  "collector": {
    "name": "gpu",
    "enabled": true,
    "interval_seconds": 60,
    "status": "running",
    "last_run": "2026-01-07T12:05:10.959614279+10:00",
    "error_count": 0,
    "required": false
  },
  "timestamp": "2026-01-07T12:05:31+10:00"
}
```

**Error Response (404)**:

```json
{
  "success": false,
  "message": "unknown collector: invalid_name",
  "timestamp": "2026-01-07T12:05:31+10:00"
}
```

---

### POST /collectors/{name}/enable

Enable a collector at runtime. The collector will start immediately using its configured interval.

**Path Parameters**:

- `name` - Collector name

**Response**:

```json
{
  "success": true,
  "message": "gpu collector enabled",
  "collector": {
    "name": "gpu",
    "enabled": true,
    "interval_seconds": 60,
    "status": "running",
    "last_run": "2026-01-07T12:05:35+10:00",
    "error_count": 0,
    "required": false
  },
  "timestamp": "2026-01-07T12:05:35+10:00"
}
```

**Notes**:

- Enabling an already-enabled collector is a no-op (returns success)
- If interval was 0, a default interval is used

---

### POST /collectors/{name}/disable

Disable a collector at runtime. The collector will stop gracefully.

**Path Parameters**:

- `name` - Collector name

**Response**:

```json
{
  "success": true,
  "message": "gpu collector disabled",
  "collector": {
    "name": "gpu",
    "enabled": false,
    "interval_seconds": 60,
    "status": "stopped",
    "last_run": "2026-01-07T12:05:10+10:00",
    "error_count": 0,
    "required": false
  },
  "timestamp": "2026-01-07T12:05:31+10:00"
}
```

**Error Response (400)** - Required Collector:

```json
{
  "success": false,
  "message": "cannot disable system collector (always required)",
  "timestamp": "2026-01-07T12:05:47+10:00"
}
```

**Notes**:

- The `system` collector cannot be disabled (it's required)
- Disabling an already-disabled collector is a no-op (returns success)

---

### PATCH /collectors/{name}/interval

Update the collection interval for a collector. If the collector is running, it will be restarted with the new interval.

**Path Parameters**:

- `name` - Collector name

**Request Body**:

```json
{
  "interval": 120
}
```

**Response**:

```json
{
  "success": true,
  "message": "docker collector interval updated to 120 seconds",
  "collector": {
    "name": "docker",
    "enabled": true,
    "interval_seconds": 120,
    "status": "running",
    "last_run": "2026-01-07T12:05:40+10:00",
    "error_count": 0,
    "required": false
  },
  "timestamp": "2026-01-07T12:05:40+10:00"
}
```

**Validation**:

- Interval must be between 5 and 3600 seconds

**Error Response (409)** - Dynamic collection mode, where the agent manages intervals:

```json
{
  "success": false,
  "message": "collector intervals are managed by the agent in dynamic collection mode; switch to manual mode to set them",
  "timestamp": "2026-10-18T12:05:47+10:00"
}
```

**Error Response (400)** - Invalid Interval:

```json
{
  "success": false,
  "message": "invalid interval: must be between 5 and 3600 seconds",
  "timestamp": "2026-01-07T12:05:47+10:00"
}
```

---

### WebSocket Event: collector_state_change

When a collector is enabled or disabled, a WebSocket event is broadcast to all connected clients.

**Event Payload**:

```json
{
  "event": "collector_state_change",
  "collector": "gpu",
  "enabled": true,
  "status": "running",
  "interval": 60,
  "timestamp": "2026-01-07T12:05:35+10:00"
}
```

---

## Log Files

### GET /logs

List available log files or retrieve log content.

**Query Parameters**:

- `path` (optional) - Full path to log file. If omitted, lists all available log files.
- `lines` (optional) - Number of lines to return (tail behavior if start not specified)
- `start` (optional) - Starting line number for range retrieval

**List All Logs Response**:

```json
{
  "logs": [
    {
      "name": "syslog",
      "path": "/var/log/syslog",
      "size_bytes": 1048576,
      "modified_at": "2025-11-28T12:00:00+10:00"
    },
    {
      "name": "docker.log",
      "path": "/var/log/docker.log",
      "size_bytes": 524288,
      "modified_at": "2025-11-28T11:30:00+10:00"
    }
  ]
}
```

**Get Log Content Response** (with `?path=/var/log/syslog&lines=100`):

```json
{
  "path": "/var/log/syslog",
  "content": "Nov 28 12:00:00 Cube ...\n...",
  "lines": ["Nov 28 12:00:00 Cube ...", "..."],
  "total_lines": 10000,
  "lines_returned": 100,
  "start_line": 9900,
  "end_line": 10000
}
```

**Available Log Files**:

- `/var/log/syslog` - System log
- `/var/log/dmesg` - Kernel ring buffer
- `/var/log/messages` - System messages
- `/var/log/cron` - Cron job logs
- `/var/log/docker.log` - Docker daemon logs
- `/var/log/libvirt/libvirtd.log` - Libvirt daemon logs
- `/var/log/unraid-management-agent.log` - This plugin's logs
- `/var/log/graphql-api.log` - Unraid GraphQL API logs
- `/var/log/nginx/error.log` - Nginx error logs
- `/var/log/nginx/access.log` - Nginx access logs
- `/var/log/apcupsd.events` - UPS events
- And 20+ more system and application logs

---

### GET /logs/{filename}

Retrieve a specific log file by filename.

**Path Parameters**:

- `filename` - The name of the log file (e.g., `syslog`, `docker.log`)

**Query Parameters**:

- `lines` (optional) - Number of lines to return
- `start` (optional) - Starting line number

**Response**:

```json
{
  "path": "/var/log/syslog",
  "content": "Nov 28 12:00:00 Cube ...\n...",
  "lines": ["Nov 28 12:00:00 Cube ...", "..."],
  "total_lines": 10000,
  "lines_returned": 50,
  "start_line": 9950,
  "end_line": 10000
}
```

**Error Response** (invalid filename):

```json
{
  "success": false,
  "message": "Invalid filename",
  "timestamp": "2025-11-28T12:00:00+10:00"
}
```

**Error Response** (not found):

```json
{
  "success": false,
  "message": "Log file not found: unknown.log",
  "timestamp": "2025-11-28T12:00:00+10:00"
}
```

---

### GET /logs/{filename}/stream

Stream an initial tail followed by live appended lines from an allowlisted Unraid system or plugin log file over Server-Sent Events (`text/event-stream`).

**Path Parameters**:

| Parameter  | Type   | Required | Description                                | Examples               |
| ---------- | ------ | -------- | ------------------------------------------ | ---------------------- |
| `filename` | string | Yes      | Log filename from the known-logs allowlist | `syslog`, `docker.log` |

**Query Parameters**:

| Parameter | Type    | Required | Description                                                  | Default |
| --------- | ------- | -------- | ------------------------------------------------------------ | ------- |
| `lines`   | integer | No       | Initial tail lines (`0`-`500`; `0` streams new appends only) | `50`    |

**Response Headers**:

- `Content-Type: text/event-stream`
- `Cache-Control: no-cache`
- `Connection: keep-alive`
- `X-Accel-Buffering: no`

**SSE Event Types**:

- `event: log` — JSON object `{"line":"...","truncated":true}` (`truncated` is included only when a line exceeds 64 KiB and is safely truncated at a UTF-8 boundary)
- `event: heartbeat` — Periodic keepalive every 20 seconds: `{"timestamp":"2026-05-01T10:00:20Z"}`
- `event: rotated` — Emitted when the watched file is truncated in place (`"reason":"truncated"`) or renamed/replaced (`"reason":"rotated"`): `{"filename":"syslog","reason":"rotated","timestamp":"2026-05-01T10:01:00Z"}`
- `event: error` — Emitted if a stream error occurs after streaming begins (for example, rotation to a non-regular file): `{"error":"...","timestamp":"2026-05-01T10:01:00Z"}`

**Pre-Stream Error Responses** (`application/json` `dto.Response`):

- `400 Bad Request` — Invalid filename, query parameter, or non-regular file target
- `401 Unauthorized` — Missing or invalid Bearer token when `API_TOKEN` is configured
- `404 Not Found` — Log file not in the known-logs allowlist or missing on disk
- `429 Too Many Requests` — Global concurrent SSE stream limit (`16`, shared with `GET /docker/{id}/logs/stream`) reached
- `500 Internal Server Error` — Failed to open or inspect the log file

**Example**:

```bash
curl -N -H "Authorization: Bearer $TOKEN" \
  "http://192.168.20.21:8043/api/v1/logs/syslog/stream?lines=50"
```

---

## Configuration

### GET /settings/system

Get system settings.

**Response**:

```json
{
  "server_name": "Cube",
  "description": "Home Server",
  "security_mode": "user",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

---

### POST /settings/system

Update system settings.

**Request Body Parameters**:

| Parameter     | Type   | Required | Description        | Examples                           |
| ------------- | ------ | -------- | ------------------ | ---------------------------------- |
| `description` | string | No       | Server description | `Home Server`, `Production Server` |
| `server_name` | string | No       | Server hostname    | `Tower`, `Cube`                    |

**Validation Rules**:

- At least one parameter must be provided
- `server_name`: Must be a valid hostname (alphanumeric, hyphens allowed)
- `description`: Maximum 255 characters

**Request Body Example**:

```json
{
  "description": "Updated description",
  "server_name": "Cube"
}
```

**Response (Success)**:

```json
{
  "success": true,
  "message": "System settings updated successfully",
  "backup_created": "/boot/config/ident.cfg.bak",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Validation Error)**:

```json
{
  "success": false,
  "error_code": "VALIDATION_ERROR",
  "message": "Invalid request parameters",
  "errors": [
    {
      "field": "server_name",
      "message": "Invalid hostname format",
      "received": "invalid name!"
    }
  ],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
# Update system settings
curl -X POST http://192.168.20.21:8043/api/v1/settings/system \
  -H "Content-Type: application/json" \
  -d '{
    "description": "Updated description",
    "server_name": "Cube"
  }'
```

---

### GET /settings/docker

Get Docker settings.

**Response**:

```json
{
  "enabled": true,
  "image_path": "/mnt/cache/system/docker.img",
  "custom_networks": ["eth1"],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

---

### GET /settings/vm

Get VM Manager settings.

**Response**:

```json
{
  "enabled": true,
  "pci_devices": ["0000:00:02.0"],
  "usb_devices": [],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

---

### GET /settings/disks

Get disk settings including spindown delay.

**Response**:

```json
{
  "spindown_delay_minutes": 30,
  "start_array": true,
  "spinup_groups": false,
  "shutdown_timeout_seconds": 90,
  "default_filesystem": "xfs",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Use Case**: Home Assistant can use `spindown_delay_minutes` to avoid waking disks with SMART queries.

---

### GET /settings/disk-thresholds

Get global disk temperature warning and critical thresholds.

**Response**:

```json
{
  "hot_threshold": 45,
  "max_threshold": 55,
  "hot_ssd_threshold": 50,
  "max_ssd_threshold": 60,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Fields**:

| Field               | Type | Description                   |
| ------------------- | ---- | ----------------------------- |
| `hot_threshold`     | int  | HDD warning temperature (°C)  |
| `max_threshold`     | int  | HDD critical temperature (°C) |
| `hot_ssd_threshold` | int  | SSD warning temperature (°C)  |
| `max_ssd_threshold` | int  | SSD critical temperature (°C) |

**Use Case**: Monitoring tools (Grafana, Home Assistant) can use these thresholds to set appropriate alert levels for disk temperature monitoring.

---

### GET /settings/mover

Get mover schedule, thresholds, and current running status.

**Response**:

```json
{
  "schedule": "0 3 * * *",
  "enabled": true,
  "running": false,
  "fill_up_threshold": 70,
  "age_days": 0,
  "action_on_share_fill": "move_all",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Fields**:

| Field                  | Type   | Description                                          |
| ---------------------- | ------ | ---------------------------------------------------- |
| `schedule`             | string | Cron-style schedule expression                       |
| `enabled`              | bool   | Whether scheduled mover runs are enabled             |
| `running`              | bool   | Whether mover is running                             |
| `fill_up_threshold`    | int    | Percentage threshold to trigger cache->array moves   |
| `age_days`             | int    | Move files older than this many days (0 = all files) |
| `action_on_share_fill` | string | Action when share fills up                           |

---

### GET /settings/services

Get Docker and VM Manager service status.

**Response**:

```json
{
  "docker_enabled": true,
  "vm_enabled": true,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Use Case**: Determine whether to display Docker or VM-related UI elements, or to skip queries for disabled services.

---

### GET /settings/network-services

Get comprehensive status of all Unraid network services.

**Response**:

```json
{
  "smb": {
    "name": "SMB",
    "enabled": true,
    "running": true,
    "port": 445,
    "description": "Windows/SMB file sharing"
  },
  "nfs": {
    "name": "NFS",
    "enabled": false,
    "running": false,
    "port": 2049,
    "description": "NFS file sharing"
  },
  "afp": {
    "name": "AFP",
    "enabled": false,
    "running": false,
    "port": 548,
    "description": "Apple Filing Protocol (legacy)"
  },
  "ftp": {
    "name": "FTP",
    "enabled": false,
    "running": false,
    "port": 21,
    "description": "FTP file transfer"
  },
  "ssh": {
    "name": "SSH",
    "enabled": true,
    "running": true,
    "port": 22,
    "description": "Secure Shell remote access"
  },
  "telnet": {
    "name": "Telnet",
    "enabled": false,
    "running": false,
    "port": 23,
    "description": "Telnet remote access (insecure)"
  },
  "avahi": {
    "name": "Avahi",
    "enabled": true,
    "running": true,
    "port": 5353,
    "description": "mDNS/DNS-SD service discovery"
  },
  "netbios": {
    "name": "NetBIOS",
    "enabled": true,
    "running": true,
    "port": 137,
    "description": "NetBIOS name service"
  },
  "wsd": {
    "name": "WSD",
    "enabled": true,
    "running": false,
    "port": 3702,
    "description": "Web Services Discovery for Windows"
  },
  "wireguard": {
    "name": "WireGuard",
    "enabled": false,
    "running": false,
    "port": 51820,
    "description": "WireGuard VPN"
  },
  "upnp": {
    "name": "UPnP",
    "enabled": false,
    "running": false,
    "port": 1900,
    "description": "UPnP/IGD port forwarding"
  },
  "ntp": {
    "name": "NTP",
    "enabled": true,
    "running": false,
    "port": 123,
    "description": "Network Time Protocol"
  },
  "syslog_server": {
    "name": "Syslog",
    "enabled": false,
    "running": true,
    "port": 514,
    "description": "Syslog daemon"
  },
  "total_services": 13,
  "enabled_services": 6,
  "running_services": 5,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Fields (per service)**:

| Field         | Type   | Description                          |
| ------------- | ------ | ------------------------------------ |
| `name`        | string | Service display name                 |
| `enabled`     | bool   | Whether service is enabled in config |
| `running`     | bool   | Whether service is running           |
| `port`        | int    | Primary network port (if necessary)  |
| `description` | string | Human-readable service description   |

**Summary Fields**:

| Field              | Type | Description                          |
| ------------------ | ---- | ------------------------------------ |
| `total_services`   | int  | Total number of monitored services   |
| `enabled_services` | int  | Number of services enabled in config |
| `running_services` | int  | Number of services running           |

**Use Case**: Monitor network service availability, build status dashboards, detect service outages.

---

### GET /settings/ups

Read Unraid's built-in `apcupsd` UPS configuration by merging `/boot/config/plugins/dynamix.apcupsd/dynamix.apcupsd.cfg`, `/etc/apcupsd/apcupsd.conf`, Unraid defaults, and live `rc.apcupsd` running state. Returns `503 Service Unavailable` when neither config file exists.

**Response**:

```json
{
  "enabled": true,
  "running": true,
  "ups_cable": "usb",
  "custom_ups_cable": "",
  "ups_type": "usb",
  "device": "",
  "override_ups_capacity": 1000,
  "battery_level": 10,
  "minutes": 10,
  "timeout": 0,
  "kill_ups": false,
  "nis_ip": "0.0.0.0",
  "net_server": "on",
  "ups_name": "",
  "model_name": "",
  "timestamp": "2026-01-01T00:00:00Z"
}
```

### PUT /settings/ups

Apply a partial persistent update to Unraid's built-in `apcupsd` configuration (`/etc/apcupsd/apcupsd.conf`, `/boot/config/plugins/dynamix.apcupsd/dynamix.apcupsd.cfg`, `/etc/rc.d/rc.6` killpower hook, and `/etc/rc.d/rc.apcupsd` daemon lifecycle) with automatic transactional rollback on any write or daemon start failure.

- Requires `Authorization: Bearer <API_TOKEN>` (when `API_TOKEN` is set) and enforces ADR 0005 write lock (`403 Forbidden` when network writes are locked).
- Rejects empty `{}` payloads, unknown JSON fields, cross-field violations (`custom_ups_cable` required when `ups_cable == "custom"`, `device` required unless `ups_type` is `usb` or `modbus`), and directive injection with `400 Bad Request`.
- Supports tri-state `override_ups_capacity`: omit to preserve current value, pass an integer `>= 0` to set, or pass explicit `null` to clear.
- Returns `503 Service Unavailable` if `/etc/apcupsd/apcupsd.conf` or `/etc/rc.d/rc.apcupsd` is absent.

**Request Example**:

```bash
curl -X PUT http://192.168.20.21:8043/api/v1/settings/ups \
  -H "Authorization: Bearer $API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"battery_level":20,"minutes":15,"kill_ups":true,"override_ups_capacity":null}'
```

---

### GET /array/parity-check/schedule

Get parity check schedule configuration.

**Response (Custom Mode - Second Friday Example)**:

```json
{
  "mode": "custom",
  "day": 5,
  "hour": 22,
  "day_of_month": 0,
  "week_of_month": "W2",
  "month": 0,
  "frequency": 1,
  "duration_hours": 6,
  "cumulative": true,
  "correcting": true,
  "check_cron": "0 22 * * 5",
  "pause_hour": 6,
  "timestamp": "2026-10-20T14:30:00+10:00"
}
```

**Alternative Schedules**:

_Custom - Every Friday (`dotm="*"`)_:

```json
{
  "mode": "custom",
  "day": 5,
  "hour": 22,
  "day_of_month": 0,
  "week_of_month": "*",
  "frequency": 1,
  "duration_hours": 6,
  "cumulative": true,
  "correcting": true,
  "check_cron": "0 22 * * 5",
  "timestamp": "2026-10-20T14:30:00+10:00"
}
```

_Monthly - Last Day of Month (`dotm="28-31"`)_:

```json
{
  "mode": "monthly",
  "day": 0,
  "hour": 22,
  "day_of_month": 0,
  "last_day_of_month": true,
  "month": 0,
  "frequency": 1,
  "duration_hours": 6,
  "cumulative": true,
  "correcting": true,
  "check_cron": "0 22 28-31 * *",
  "timestamp": "2026-10-20T14:30:00+10:00"
}
```

**Fields**:

| Field               | Type   | Description                                                                                                                                                                                                                                      |
| ------------------- | ------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `mode`              | string | Schedule mode: `"manual"`, `"disabled"`, `"daily"`, `"weekly"`, `"monthly"`, `"yearly"`, or `"custom"`                                                                                                                                           |
| `day`               | int    | Cron day of week (0 = Sunday .. 6 = Saturday) for weekly and custom modes                                                                                                                                                                        |
| `hour`              | int    | Hour to run (0–23). Unraid stores `"minute hour"`; only the hour part is exposed here — use `check_cron` for the exact time                                                                                                                      |
| `day_of_month`      | int    | Day of month (1–31) for monthly/yearly schedules; `0` when `week_of_month` or `last_day_of_month` applies                                                                                                                                        |
| `week_of_month`     | string | _(Optional)_ Week selector for weekday-based schedules: `"W1"` (days 1–7), `"W2"` (8–14), `"W3"` (15–21), `"W4"` (22–28), `"WL"` (last 7 days of month), or `"*"` (every week in custom mode). Omitted when not applicable or for stale settings |
| `last_day_of_month` | bool   | _(Optional, Monthly/Yearly modes only)_ True when configured to run on the actual last calendar day (`dotm="28-31"`). `day_of_month` is `0` when this is true. Omitted when false or for other modes                                             |
| `month`             | int    | Month of year (1–12) for yearly schedules                                                                                                                                                                                                        |
| `frequency`         | int    | Frequency multiplier                                                                                                                                                                                                                             |
| `duration_hours`    | int    | Max duration in hours (0 = unlimited)                                                                                                                                                                                                            |
| `cumulative`        | bool   | Resume paused checks                                                                                                                                                                                                                             |
| `correcting`        | bool   | Correcting (`true`) vs non-correcting (`false`) check                                                                                                                                                                                            |
| `cron`              | string | _(Optional, Custom mode only)_ Raw cron expression configured in `dynamix.cfg` for custom mode; cleared and omitted for other modes                                                                                                              |
| `check_cron`        | string | _(Optional)_ Authoritative five-field cron spec from `parity-check.cron`. Note: excludes Unraid shell date guards (e.g. `[[ $(date +%e) ... ]]`); combine with `week_of_month` or `last_day_of_month` for exact run                              |
| `pause_hour`        | int    | _(Optional)_ Hour to pause check if scheduled                                                                                                                                                                                                    |
| `resume_hour`       | int    | _(Optional)_ Hour to resume check if scheduled                                                                                                                                                                                                   |
| `timestamp`         | string | ISO 8601 collection timestamp                                                                                                                                                                                                                    |

> **Note on Custom Mode Multi-Selects**: In Custom mode, Unraid webGui allows
> multi-selecting days of week or months (stored in `dynamix.cfg` as
> comma-separated lists). `check_cron` preserves the full multi-value lists
> (e.g. `"0 22 * 2,4,6,8,10,12 2"`), while the integer `day` and `month` fields
> represent single values or `0` when multi-selected.

---

### GET /plugins

List installed user plugins and their cached update states. A plugin is installed when it has a valid
runtime manifest link. Built-in OS entries and boot-only declarations are excluded. The native
manager caches update manifests under the filename from each plugin's update URL.

`update_status` is one of the following.

| State                 | Meaning                                                                                               |
| --------------------- | ----------------------------------------------------------------------------------------------------- |
| `update_available`    | A newer, compatible candidate is available.                                                           |
| `update_incompatible` | A newer candidate cannot run on the current Unraid release.                                           |
| `validation_failed`   | The native manager rejected a newer candidate. `validation_message` carries the reason when recorded. |
| `up_to_date`          | A fresh cached check found no newer version.                                                          |
| `need_check`          | The cached check is stale.                                                                            |
| `not_available`       | No candidate is cached.                                                                               |

Only `update_available` sets the existing boolean of the same name. The inventory uses
`total_count` for installed plugins and `updates_available` for installable updates.
`latest_version` records the candidate version when available.

### GET /plugins/check-updates

Return the cached list of installable updates. Both counts describe the number of entries in the
updates-only list. Before the first check, `plugins` is null and the counts are zero.

### POST /plugins/updates/refresh

Force an immediate plugin update check for all installed plugins and publish the result
to the event hub and WebSocket subscribers. Returns the refreshed plugin list including
all plugins that have updates available. Use this to get a fresh result without waiting
for the next scheduled `plugin_update` collector run.

**Response** (same shape as `GET /plugins`):

```json
{
  "plugins": [
    {
      "name": "unassigned.devices",
      "version": "2024.08.09",
      "update_available": true,
      "update_status": "update_available",
      "latest_version": "2024.10.15"
    }
  ],
  "total_count": 1,
  "updates_available": 1,
  "timestamp": "2026-05-30T12:00:00Z"
}
```

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/plugins/updates/refresh
```

### Plugin Lifecycle Operations (Async)

> **Authentication & Self-Protection (ADR 0007):** All plugin lifecycle mutation endpoints below require a verified `Authorization: Bearer <token>` header (`401 Unauthorized` with `WWW-Authenticate` even when `ALLOW_UNAUTHENTICATED_WRITES=true`) and return `403 Forbidden` in read-only mode. Mutations serialize against a single plugin-manager slot shared with native update checks (`409 Conflict` with active `operation_id` if another mutation is running) and refuse protected plugins (`unraid-management-agent`, `unRAIDServer`, `unRAIDServer-`, `dynamix`) with `409 Conflict` directing the operator to Unraid's native Plugin Manager. Progress and completion events broadcast over WebSocket on `plugin_operation_update`, followed by an automatic plugin inventory refresh on `plugin_updates_update`.

#### POST /plugins/install

Validate an HTTPS `.plg` URL (rejecting non-HTTPS, embedded credentials, path traversal, and loopback/link-local/unspecified/multicast literal or DNS-resolved hosts) and start an asynchronous plugin installation. Up to 5 redirects are followed to any public HTTPS URL, so GitHub release download URLs work. Returns `409 Conflict` if the plugin is already installed unless `"forced": true` is provided.

**Request Body**:

```json
{
  "url": "https://raw.githubusercontent.com/org/repo/main/example.plg",
  "forced": false
}
```

**Response (`202 Accepted`, `Location: /api/v1/plugins/operations/{id}`)**:

```json
{
  "success": true,
  "operation_id": "plgop_0123456789abcdef",
  "message": "Plugin install started",
  "operation": {
    "id": "plgop_0123456789abcdef",
    "action": "install",
    "target": "example",
    "filename": "example.plg",
    "url": "https://raw.githubusercontent.com/org/repo/main/example.plg",
    "status": "running",
    "output": [],
    "started_at": "2026-12-28T12:00:00Z",
    "updated_at": "2026-12-28T12:00:00Z"
  },
  "timestamp": "2026-12-28T12:00:00Z"
}
```

#### POST /plugins/{name}/update

Resolve an installed user plugin by manifest name, runtime `.plg` symlink filename, or stem and start an asynchronous update (`202 Accepted` + `Location`). Refuses plugins with `update_incompatible` status, and plugins with `validation_failed` status unless optional JSON body `{"force": true}` is supplied (`409 Conflict`, code `plugin_update_blocked`). When no newer version is cached, the operation runs `plugin check` first; if the plugin is already up to date, it finishes as `succeeded` and says so in the last output line.

#### POST /plugins/update-all

Inspect installed plugins and sequentially update all non-protected plugins with `update_available` status in one tracked async operation (`202 Accepted` + `Location`), automatically skipping protected, incompatible, and validation-failed plugins with recorded reasons in `results`. When zero plugins are eligible, returns `200 OK` with a `PluginUpdateAllResponse` summary without starting a background operation.

#### DELETE /plugins/{name}

Resolve an installed user plugin by manifest name, runtime `.plg` symlink filename, or stem and start an asynchronous removal (`202 Accepted` + `Location`). A removal cannot be cancelled once it is running and is allowed up to 30 minutes. Returns `404 Not Found` if not installed and `409 Conflict` for protected plugins.

#### GET /plugins/operations

List active and recently completed in-memory plugin lifecycle operations, sorted newest-first (bounded to 50 completed operations with a 1-hour TTL; accessible in read-only mode).

#### GET /plugins/operations/{id}

Return status, timestamps, bounded output lines (max 500 lines at 4096 bytes per line), and any batch `results` for one tracked plugin operation (`404 Not Found` if unknown or expired; accessible in read-only mode).

#### POST /plugins/operations/{id}/cancel

Cancel a running plugin lifecycle operation and terminate its child Unix process group (`200 OK` on cancellation request, `404 Not Found` if unknown, `409 Conflict` if not running). A removal can only be cancelled while it is queued; once it is running, the request returns `409 Conflict` with code `operation_not_cancellable`. Package files that an interrupted install or update created in `/boot/config/plugins/<plugin>/` are deleted, so a retry downloads them again.

---

### GET /updates

Get OS and plugin update availability.

**Response**:

```json
{
  "os_update_available": true,
  "current_version": "6.12.10",
  "available_version": "6.12.11",
  "plugin_updates_count": 3,
  "plugins_with_updates": ["unassigned.devices", "dynamix.docker.manager", "user.scripts"],
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

---

### GET /system/boot

Read-only system boot device details, Unraid 7.3+ internal-boot eligibility flags parsed from `var.ini`, detection of booting from USB flash while an internal-boot GPT layout is already present on another non-USB drive, and non-USB assignable candidate drives with human-readable capacity and partition-erasure warnings. Degrades gracefully on older Unraid 6.12/7.2 releases by omitting 7.3+ keys when absent.

**Response (200 OK — Unraid 7.3+)**:

```json
{
  "device_type": "usb",
  "device": "sda1",
  "filesystem": "vfat",
  "boot_eligible": true,
  "enable_boot_transfer": true,
  "boot_size_default_mib": 16384,
  "array_stopped": true,
  "reserved_names": ["flash", "user", "boot", "disk0"],
  "booted_from_flash_with_internal_boot_setup": true,
  "candidate_drives": [
    {
      "id": "Samsung_SSD_980_PRO_2TB_S5GXNX0R999999",
      "name": "dev1",
      "device": "nvme1n1",
      "model": "Samsung SSD 980 PRO 2TB",
      "serial_number": "S5GXNX0R999999",
      "size_bytes": 2000398934016,
      "interface_type": "nvme",
      "eligible": true,
      "warnings": ["Drive has 1 existing partition (nvme1n1p1); existing data will be erased if used for internal boot"]
    }
  ],
  "drive_warnings": [
    "nvme1n1: Drive has 1 existing partition (nvme1n1p1); existing data will be erased if used for internal boot"
  ],
  "timestamp": "2026-01-01T00:00:00Z"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/system/boot
```

---

### GET /system/flash

Get USB flash boot drive health information.

**Response**:

```json
{
  "device": "/dev/sda1",
  "mount_point": "/boot",
  "filesystem": "vfat",
  "total_bytes": 32019734528,
  "used_bytes": 1073741824,
  "free_bytes": 30945992704,
  "used_percent": 3.4,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Use Case**: Monitor flash drive space usage to prevent boot issues from a full flash drive.

---

### GET /system/flash/backup

Stream a freshly built pure-Go ZIP archive of the Unraid USB flash drive (`/boot`) directly to the caller without staging temporary files in RAM or on disk. Works even while the array is stopped.

> **Security:** Because `/boot` contains unredacted host secrets (`shadow`, SSH/SSL/WireGuard private keys, API tokens, and license `.key` files), this endpoint **strictly requires a verified bearer `API_TOKEN`**. When no API token is configured, it returns `403 Forbidden` with `Cache-Control: no-store` even if `ALLOW_UNAUTHENTICATED_WRITES=true`. Authenticated reads remain permitted when `READ_ONLY=true`.

**Query Parameters**:

| Parameter | Type    | Required | Description                                               | Default |
| --------- | ------- | -------- | --------------------------------------------------------- | ------- |
| `level`   | integer | No       | ZIP compression level (`0` = store only, `1–9` = deflate) | `6`     |

**Excluded Entries**:

- Top-level entries matching Unraid's native `flash_backup` skip list (`prev`, `previous`, `System Volume Information`, `.Trash-0`, `.Trashes`, `.Spotlight-V100`, `.fseventsd`, `.TemporaryItems`, case-insensitive) and top-level `*-boot-backup-*.zip` files.
- All symlinks and non-regular files (FIFOs, sockets, device nodes).

**Response Headers (200 OK)**:

- `Content-Type: application/zip`
- `Content-Disposition: attachment; filename="<server>-v<version>-boot-backup-<YYYYMMDD-HHMMSS>.zip"`
- `X-Content-Type-Options: nosniff`
- `Cache-Control: no-store`
- `X-Accel-Buffering: no`

**Status Codes**:

| Code  | Meaning                                                        |
| ----- | -------------------------------------------------------------- |
| `200` | Binary ZIP stream of `/boot`                                   |
| `400` | Invalid `level` query parameter                                |
| `401` | Missing or invalid bearer token when `API_TOKEN` is configured |
| `403` | No verified bearer `API_TOKEN` configured                      |
| `409` | Another flash backup is already in progress                    |
| `503` | `/boot` is missing or unreadable (returned before ZIP headers) |

**Example**:

```bash
curl -H "Authorization: Bearer $API_TOKEN" \
  -J -O "http://192.168.20.21:8043/api/v1/system/flash/backup?level=6"
```

---

### POST /system/flash/backup

Create a pure-Go ZIP archive of `/boot` and atomically save it with `0600` permissions inside a validated existing directory strictly under `/mnt/`, returning archive metadata and a SHA-256 digest.

> **Security:** Strictly requires a verified bearer `API_TOKEN` (returns `403 Forbidden` with `Cache-Control: no-store` when no token is configured, even if `ALLOW_UNAUTHENTICATED_WRITES=true`) and is disabled when `READ_ONLY=true`.

**Request Body**:

```json
{
  "destination_dir": "/mnt/user/backups/flash",
  "compression_level": 6
}
```

| Field               | Type    | Required | Description                                                                                                                                                    |
| ------------------- | ------- | -------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `destination_dir`   | string  | Yes      | Existing directory whose symlink-resolved canonical path lies strictly inside `/mnt/` on a mounted, persistent filesystem (not `tmpfs`, `ramfs`, or `overlay`) |
| `compression_level` | integer | No       | ZIP compression level (`0` = store only, `1–9` = deflate; defaults to `6`)                                                                                     |

**Response (200 OK)**:

```json
{
  "filename": "tower-v7-2-0-boot-backup-20260101-000000.zip",
  "path": "/mnt/user/backups/flash/tower-v7-2-0-boot-backup-20260101-000000.zip",
  "size_bytes": 177,
  "sha256": "0000000000000000000000000000000000000000000000000000000000000000",
  "duration_ms": 142,
  "timestamp": "2026-01-01T00:00:00Z"
}
```

**Status Codes**:

| Code  | Meaning                                                                                                           |
| ----- | ----------------------------------------------------------------------------------------------------------------- |
| `200` | Backup archive saved atomically and verified; returns metadata JSON                                               |
| `400` | Invalid JSON, invalid `compression_level`, or `destination_dir` outside `/mnt/` or not on a persistent filesystem |
| `401` | Missing or invalid bearer token when `API_TOKEN` is configured                                                    |
| `403` | No verified bearer `API_TOKEN` configured or agent is in read-only mode                                           |
| `409` | Another flash backup is already in progress (shared single-flight lock)                                           |
| `413` | Request body exceeds maximum size                                                                                 |
| `503` | `/boot` is missing or unreadable                                                                                  |
| `507` | Destination available space (`statfs`) is below 1.5x the included `/boot` size                                    |

**Example**:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/system/flash/backup \
  -H "Authorization: Bearer $API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"destination_dir":"/mnt/user/backups/flash","compression_level":6}'
```

---

### GET /network/{interface}/config

Get network interface configuration.

**Path Parameters**:

| Parameter   | Type   | Required | Description            | Examples                       |
| ----------- | ------ | -------- | ---------------------- | ------------------------------ |
| `interface` | string | Yes      | Network interface name | `eth0`, `eth1`, `bond0`, `br0` |

**Response (Success)**:

```json
{
  "interface": "eth0",
  "ip_address": "192.168.20.21",
  "netmask": "255.255.255.0",
  "gateway": "192.168.20.1",
  "dns_servers": ["8.8.8.8", "8.8.4.4"],
  "dhcp_enabled": false,
  "mtu": 1500,
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Response (Error - Interface Not Found)**:

```json
{
  "success": false,
  "error_code": "NETWORK_INTERFACE_NOT_FOUND",
  "message": "Network interface not found: eth99",
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/network/eth0/config
```

---

## OS & Mover

### GET /os/update

Return the cached Unraid OS update availability. All data is sourced from local files
only — no outbound network calls are made. The `os_update` background collector
refreshes this cache on its configured interval (`INTERVAL_OS_UPDATE`, default 24 h).

**Response**:

```json
{
  "current_version": "7.2.0",
  "latest_version": "7.2.1",
  "update_available": true,
  "status": "update_available",
  "timestamp": "2026-05-30T06:00:00Z"
}
```

**Status values**:

| Value              | Meaning                                               |
| ------------------ | ----------------------------------------------------- |
| `up_to_date`       | Running version matches the latest local candidate    |
| `update_available` | A newer version was found in the local candidate file |
| `unknown`          | No local latest-version data available yet            |

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/os/update
```

---

### GET /mover

Return cached Mover activity, cron schedule, available live progress, and last-run statistics
when recorded in `/var/log/mover.log`. Unraid 7.4 and later use the native status command when
available. Live fields require an active run and **Mover Progress** enabled in Unraid.
The Manual collector interval defaults to 30 seconds. Dynamic mode also watches for changes.

**Response**:

```json
{
  "active": false,
  "schedule": "40 3 * * *",
  "last_run_start": "2026-05-30T03:40:00Z",
  "last_run_finish": "2026-05-30T03:52:00Z",
  "last_run_duration_seconds": 720,
  "last_run_files_moved": 1024,
  "last_run_bytes_moved": 5368709120,
  "current_throughput_mbs": 0,
  "progress_total_bytes": null,
  "progress_remaining_bytes": null,
  "progress_moved_bytes": null,
  "progress_percent": null,
  "throughput_bytes_per_second": null,
  "eta_seconds": null,
  "status_source": "native",
  "timestamp": "2026-05-30T12:00:00Z"
}
```

**Fields**:

| Field                         | Type         | Description                                                 |
| ----------------------------- | ------------ | ----------------------------------------------------------- |
| `active`                      | bool         | Whether the mover is running                                |
| `schedule`                    | string       | Cron expression from `var.ini` (`shareMoverSchedule`)       |
| `last_run_start`              | string       | ISO-8601 timestamp when the last run began                  |
| `last_run_finish`             | string       | ISO-8601 timestamp when the last run ended                  |
| `last_run_duration_seconds`   | int          | Duration of the last run in seconds                         |
| `last_run_files_moved`        | int          | Files moved during the last run                             |
| `last_run_bytes_moved`        | int          | Bytes moved during the last run                             |
| `current_throughput_mbs`      | float        | Live decimal MB/s, or zero when unavailable                 |
| `progress_total_bytes`        | integer/null | Bytes planned for this run                                  |
| `progress_remaining_bytes`    | integer/null | Bytes remaining                                             |
| `progress_moved_bytes`        | integer/null | Planned bytes minus remaining bytes                         |
| `progress_percent`            | number/null  | Completion percentage when the total is positive            |
| `throughput_bytes_per_second` | integer/null | Live bytes per second when known                            |
| `eta_seconds`                 | integer/null | Estimated seconds remaining when known                      |
| `status_source`               | string       | `native` or `legacy`. Omitted before the first observation. |

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/mover
```

---

## Storage Topology

### GET /storage/topology

Return the cached SAS storage topology. Collected by the `storage_topology` background
collector (`INTERVAL_STORAGE_TOPOLOGY`; disabled by default, 5 min recommended when enabled) from two optional, read-only sources:

- **storcli** (Broadcom/LSI MegaRAID controllers and HBAs; `/sbin/storcli` and other common
  paths, including `/usr/local/bin/storcli` from the storcli64 plugin): controllers, PCIe link, HBA phys/ports, enclosures and per-drive paths, link
  speeds and error counters. Calls are sequential, always use `J nolog`, and each is
  bounded by a timeout; a storcli process that does not exit after being killed blocks
  further storcli calls until it is reaped.
- **sg_ses** (sg3_utils 1.48+ for `--json`) on every SCSI enclosure services device found in
  `/sys/class/scsi_generic`: power supplies, fans (RPM), temperature/voltage/current sensors,
  I/O modules (serial, firmware), SAS connectors with the attached SAS address (cable map),
  and slot status. Works without storcli, e.g. with plain HBAs.

`state` is `pending` until the first collection, `ok` afterwards, and `unsupported` when
neither storcli (with at least one controller) nor sg_ses with SES devices is available.
`errors` lists non-fatal collection problems (timeouts, parse errors).

**Response** (trimmed; lists shortened with `...`):

```json
{
  "state": "ok",
  "sources": { "storcli": true, "storcli_path": "/sbin/storcli", "ses": true, "ses_devices": 4 },
  "controllers": [
    {
      "id": "SPC0000000", "index": 0, "model": "MegaRAID 9580-8i8e",
      "firmware_version": "5.310.02-4101", "driver_name": "megaraid_sas",
      "personality": "JBOD-Mode", "status": "Optimal", "temperature_celsius": 63,
      "pci_address": "0000:02:00.0", "pcie_link_speed": "16.0 GT/s PCIe", "pcie_link_width": 8,
      "physical_drives": 43,
      "ports": [
        {
          "port": 0, "phys": [0, 1, 2, 3], "width": 4, "link_rate_gbps": 12,
          "attached_sas_address": "0x500a098000000c5d", "attached_device_type": "Edge Expander",
          "attached_enclosure_id": "50050cc100000702", "attached_iom": 1
        }
      ],
      "phys": [ { "phy": 0, "port": 0, "connected": true, "link_rate_gbps": 12, "enabled": true }, ... ],
      "throughput": {
        "read_bytes_per_sec": 8806400, "write_bytes_per_sec": 4403200, "total_bytes_per_sec": 13209600,
        "capacity_bytes_per_sec": 9600000000, "utilization_percent": 0.1, "drives": 43, "interval_seconds": 300
      }
    }
  ],
  "enclosures": [
    {
      "id": "50050cc100000702", "vendor": "NETAPP", "product": "DS424IOM12A",
      "enclosure_device_id": 242, "partner_device_id": 241, "connector_name": "C1 x4 & C2 x4",
      "port_mode": "Multipath", "status": "OK", "slots": 24, "slots_populated": 22,
      "ses_devices": [ { "device": "sg4", "revision": "0281", "reporting_iom": 1 }, ... ],
      "power_supplies": [ { "index": 0, "status": "OK", "problem": false, "firmware": "0311", "rated_watts": 580, ... } ],
      "fans": [ { "index": 0, "status": "OK", "problem": false, "rpm": 3370, "speed": "at lowest speed" }, ... ],
      "temperature_sensors": [ { "index": 0, "status": "OK", "problem": false, "value": 25 }, ... ],
      "voltage_sensors": [ { "index": 1, "status": "OK", "problem": false, "value": 12.22 }, ... ],
      "current_sensors": [ ... ],
      "ioms": [ { "index": 0, "status": "OK", "firmware": "0281", "host_visible": true, ... }, ... ],
      "connectors": [
        {
          "index": 7, "status": "OK", "installed": true, "type": "Mini SAS HD 4x receptacle (SFF-8644) [max 4 phys]",
          "attached_sas_address": "0x500062b200000000", "attached_phy": 0,
          "attached_kind": "controller", "attached_id": "SPC0000000", "attached_port": 0,
          "cable_vendor": "THE MATE COMPANY", "cable_part_number": "C5555-1M+00"
        }, ...
      ],
      "slot_details": [ { "index": 0, "status": "OK", "occupied": true, "fault": false }, ... ],
      "iom_firmware_mismatch": false,
      "iom_firmware_differs_from_peers": true,
      "redundancy": { "expected_paths": 2, "active_paths": 2, "single_path_drives": 0, "degraded": false, "reasons": [] },
      "problems": [],
      "throughput": {
        "read_bytes_per_sec": 4505600, "write_bytes_per_sec": 2252800, "total_bytes_per_sec": 6758400,
        "capacity_bytes_per_sec": 4800000000, "utilization_percent": 0.1, "drives": 22, "interval_seconds": 300
      }
    }
  ],
  "drives": [
    {
      "controller_index": 0, "enclosure_device_id": 242, "enclosure_id": "50050cc100000702",
      "slot": 0, "device": "sdy", "state": "Onln", "interface": "SAS", "model": "ST24000NM007H",
      "temperature_celsius": 37, "max_link_rate_gbps": 12, "link_rate_gbps": 6, "below_max_link_rate": true,
      "media_errors": 0, "other_errors": 0, "predictive_failures": 0, "smart_alert": false,
      "multipath": true, "controller_ports": [1, 0], "active_paths": 2,
      "ports": [ { "port": 0, "status": "Active", "link_rate_gbps": 6 }, ... ]
    }
  ],
  "summary": {
    "controllers": 1, "enclosures": 2, "drives": 43, "drives_below_max_link_rate": 26,
    "drives_with_media_errors": 0, "drives_with_other_errors": 24,
    "drives_with_predictive_failure": 0, "single_path_drives": 0, "enclosures_with_problems": 0
  },
  "collection_duration_ms": 180,
  "timestamp": "2026-10-08T22:30:00Z"
}
```

**Notes**:

| Field                                          | Description                                                                                                                                                                         |
| ---------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `enclosures[].id`                              | Enclosure logical identifier (stable across reboots and paths); `c<controller>-e<eid>` or the SES device name when unknown                                                          |
| `enclosures[].*[].problem`                     | Element status is Noncritical/Critical/Unrecoverable, or a failure/warning flag is set                                                                                              |
| `enclosures[].connectors[].attached_kind`      | `controller` or `enclosure` when the cable's far end (SES descriptor `AA=`) matches a controller or another enclosure's I/O module expander                                         |
| `enclosures[].iom_firmware_mismatch`           | The enclosure's I/O modules run different firmware                                                                                                                                  |
| `enclosures[].iom_firmware_differs_from_peers` | Another enclosure with the same vendor/product runs different I/O module firmware                                                                                                   |
| `enclosures[].redundancy`                      | `expected_paths` = installed I/O modules; `active_paths` = distinct controller ports used by the enclosure's drives (else SES paths); `degraded` when a redundant shelf lost a path |
| `enclosures[].problems`                        | Human-readable list of the enclosure's current problems                                                                                                                             |
| `drives[].device`                              | Linux block device, matched by serial number (VPD page 0x80)                                                                                                                        |
| `drives[].controller_ports`                    | Controller port used by each path, in path order                                                                                                                                    |

**Throughput**: `controllers[].throughput` and `enclosures[].throughput` report the I/O of
their drives (a controller counts its enclosure and direct-attached drives) between the
last two collections, from the sector counters of each drive's block device in
`/proc/diskstats` (kernel counters; nothing is sent to the drives). The object is omitted
on the first collection and when none of the drives maps to a block device; counter
resets count as zero. `capacity_bytes_per_sec` is the SAS payload capacity (8b/10b: link
rate in Gbps x 100 MB/s per lane) of the controller's connected phys, or for an enclosure
of the controller ports cabled directly to it. An enclosure reached only through another
enclosure has capacity 0 and no `utilization_percent`; traffic to such a daisy-chained
enclosure also crosses the links of the enclosure in front of it.

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/storage/topology
```

---

## Alerting & Trend Analysis

### GET /alerts/templates

Return curated, disabled-by-default alert rule templates that use trend/predictive
metrics. Users can review these templates and enable them by adding the desired rules
to their alert rules configuration file.

**Response** (array of `AlertRule` objects):

```json
[
  {
    "id": "tmpl-array-fill",
    "name": "Array filling soon (< 72h)",
    "expression": "ArrayFillETAHours > 0 && ArrayFillETAHours < 72",
    "severity": "warning",
    "enabled": false,
    "cooldown_minutes": 360
  },
  {
    "id": "tmpl-disk-temp-climb",
    "name": "Disk temperature climbing",
    "expression": "MaxDiskTempSlopePerMin > 1",
    "severity": "warning",
    "enabled": false,
    "cooldown_minutes": 30
  },
  {
    "id": "tmpl-container-flapping",
    "name": "Container flapping",
    "expression": "MaxContainerRestartsPerHour >= 5",
    "severity": "warning",
    "enabled": false,
    "cooldown_minutes": 30
  },
  {
    "id": "tmpl-smart-reallocated",
    "name": "Disk reallocated sectors detected",
    "expression": "MaxReallocatedSectors > 0",
    "severity": "critical",
    "enabled": false,
    "cooldown_minutes": 1440
  },
  {
    "id": "tmpl-disk-errors-rising",
    "name": "Disk errors increasing",
    "expression": "DiskErrorsIncreasing",
    "severity": "critical",
    "enabled": false,
    "cooldown_minutes": 720
  }
]
```

**Trend / predictive alerting fields available in expressions**:

| Field                         | Type  | Description                                                            |
| ----------------------------- | ----- | ---------------------------------------------------------------------- |
| `ArrayFillETAHours`           | float | Hours until the array is full at current fill rate (0 = no fill trend) |
| `MaxDiskFillETAHours`         | float | Hours until the fastest-filling disk is full                           |
| `CPUTempSlopePerMin`          | float | CPU temperature trend in °C/min                                        |
| `MaxDiskTempSlopePerMin`      | float | Steepest disk temperature rise across all disks in °C/min              |
| `MaxContainerRestartsPerHour` | float | Highest container restart rate over the sampled window (restarts/hour) |
| `MaxReallocatedSectors`       | int   | Maximum reallocated sector count across all array disks                |
| `MaxPendingSectors`           | int   | Maximum pending (uncorrectable) sector count across all array disks    |
| `DiskErrorsIncreasing`        | bool  | `true` when any disk's error count has a positive slope                |

`MotherboardTemp`, `MaxDiskTemp`, `MaxGPUTemp` and `TotalGPUPower` are nullable numbers.
They are `nil` when no valid measurement exists. Aggregates use only measured values.
Guard custom rules, for example `MaxDiskTemp != nil && MaxDiskTemp > 55`.
An unguarded comparison with `nil` fails evaluation, logs the failure once and preserves the alert's prior state;
a measured zero evaluates normally. Missing disk temperatures do not add fake zero samples to trend history.

**How to write a trend alert rule:**

1. Call `GET /alerts/templates` to review the available templates.
2. Copy the desired rule body (e.g. `tmpl-array-fill`) into your alert rules config.
3. Set `enabled: true` and adjust thresholds as desired.

**Example** — alert when array fill ETA falls below 48 hours:

```json
{
  "id": "my-array-fill-alert",
  "name": "Array nearly full (< 48h)",
  "expression": "ArrayFillETAHours > 0 && ArrayFillETAHours < 48",
  "severity": "critical",
  "enabled": true,
  "cooldown_minutes": 240
}
```

**Example** — alert when disk temperatures are rising more than 2 °C/min:

```json
{
  "id": "my-disk-temp-alert",
  "name": "Disk temperature rising fast",
  "expression": "MaxDiskTempSlopePerMin > 2",
  "severity": "warning",
  "enabled": true,
  "cooldown_minutes": 15
}
```

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/alerts/templates
```

---

### POST /alerts/templates/{id}/enable

Instantiate and enable an alert rule from a template in a single request. Idempotent —
calling this endpoint again for the same template ID updates the existing rule in-place
rather than creating a duplicate.

**Path Parameters**:

| Parameter | Type   | Required | Description                                                  |
| --------- | ------ | -------- | ------------------------------------------------------------ |
| `id`      | string | Yes      | Template ID (e.g. `tmpl-array-fill`, `tmpl-disk-temp-climb`) |

**Request Body** (optional, `application/json`):

| Field      | Type             | Required | Description                                                                             |
| ---------- | ---------------- | -------- | --------------------------------------------------------------------------------------- |
| `channels` | array of strings | No       | Notification channels (e.g. `["unraid", "email"]`). Defaults to `["unraid"]` if omitted |

**Response** — the created or updated `AlertRule` object:

```json
{
  "id": "tmpl-array-fill",
  "name": "Array filling soon (< 72h)",
  "expression": "ArrayFillETAHours > 0 && ArrayFillETAHours < 72",
  "severity": "warning",
  "enabled": true,
  "cooldown_minutes": 360,
  "channels": ["unraid"]
}
```

**Error Responses**:

| Status | Condition                          |
| ------ | ---------------------------------- |
| `400`  | Invalid request body               |
| `404`  | Unknown template ID                |
| `503`  | Alerting subsystem not initialised |

**How to enable a template** — example workflow:

1. Call `GET /alerts/templates` to list available templates and copy the `id` you want.
2. Call `POST /alerts/templates/{id}/enable` to activate it immediately (no config-file
   editing required). Optionally include a `channels` array to route notifications.

**Example** — enable the array fill template with default channel:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/alerts/templates/tmpl-array-fill/enable
```

**Example** — enable and route to a custom channel:

```bash
curl -X POST http://192.168.20.21:8043/api/v1/alerts/templates/tmpl-array-fill/enable \
  -H "Content-Type: application/json" \
  -d '{"channels": ["unraid", "email"]}'
```

---

### GET /metrics/history

Query the in-memory ring-buffer history for a named metric series. Returns all buffered
samples plus summary statistics (slope per second, min, max, average, last value).

**Query Parameters**:

| Parameter | Type   | Required | Description                                                |
| --------- | ------ | -------- | ---------------------------------------------------------- |
| `metric`  | string | Yes      | Metric name (see table below)                              |
| `entity`  | string | No       | Entity ID for per-entity metrics (disk ID or container ID) |

**Valid metric names**:

| Metric name      | Scope      | Description                                  |
| ---------------- | ---------- | -------------------------------------------- |
| `cpu_temp`       | global     | CPU temperature in °C                        |
| `array_used_pct` | global     | Array used percentage                        |
| `disk_temp`      | per-entity | Temperature of a specific disk               |
| `disk_used_pct`  | per-entity | Used percentage of a specific disk           |
| `disk_errors`    | per-entity | Read/write error count for a specific disk   |
| `reallocated`    | per-entity | Reallocated sector count for a specific disk |
| `pending`        | per-entity | Pending sector count for a specific disk     |
| `restart_count`  | per-entity | Restart count for a specific container       |

**Response**:

```json
{
  "metric": "array_used_pct",
  "entity": "",
  "samples": [
    { "time_unix": 1748563200, "value": 72.1 },
    { "time_unix": 1748566800, "value": 72.3 }
  ],
  "count": 2,
  "slope_per_sec": 0.0000000555,
  "min": 72.1,
  "max": 72.3,
  "avg": 72.2,
  "last": 72.3
}
```

**Examples**:

```bash
# Global metric — array fill percentage
curl "http://192.168.20.21:8043/api/v1/metrics/history?metric=array_used_pct"

# Per-entity metric — temperature for a specific disk
curl "http://192.168.20.21:8043/api/v1/metrics/history?metric=disk_temp&entity=disk1"

# Per-entity metric — restart count for a specific container
curl "http://192.168.20.21:8043/api/v1/metrics/history?metric=restart_count&entity=fedcb3e1ba1f"
```

---

## AI Remediation Toolkit

### GET /health/report

Aggregate health signals from the array, disks, containers, and firing alerts into a
prioritised list of findings with recommended remediation actions. Read-only — does not
execute any actions.

**Response**:

```json
{
  "findings": [
    {
      "severity": "warning",
      "title": "Container stopped",
      "detail": "Container 'jackett' is not running (state: exited)",
      "recommended_actions": [
        {
          "action": "restart_container",
          "target": "fedcb3e1ba1f",
          "reason": "Container is stopped"
        }
      ]
    }
  ],
  "critical_count": 0,
  "warning_count": 1,
  "info_count": 0,
  "generated_at": "2026-05-30T12:00:00Z"
}
```

**Severity levels**: `critical`, `warning`, `info`.

To execute actions from a report, use the MCP tool `system_health_report` with
`confirm: true` and pass the `recommended_actions` list as the `actions` argument.

**Example**:

```bash
curl http://192.168.20.21:8043/api/v1/health/report
```

---

## WebSocket

### WebSocket /ws

Real-time event stream. Set `websocket_enabled: false` to turn it off; it then returns 404. See
[Endpoint toggles](../guides/configuration.md#endpoint-toggles-rest-only-mode). For how fresh other
endpoints' data is, see [Cached REST reads](../guides/configuration.md#cached-rest-reads).

**URL**: `ws://YOUR_UNRAID_IP:8043/api/v1/ws`

**Events**:

- `system` - System metrics updates
- `array` - Array status changes
- `disk` - Disk status changes
- `docker` - Docker container events
- `vm` - VM state changes
- `ups` - UPS status updates
- `gpu` - GPU metrics updates
- `network` - Network statistics updates

**Example Event**:

```json
{
  "type": "system",
  "data": {
    "cpu_usage_percent": 15.5,
    "memory_usage_percent": 50.0
  },
  "timestamp": "2025-10-03T13:41:13+10:00"
}
```

See [WebSocket Events Documentation](websocket-events.md) for complete details.

---

## Prometheus Metrics

### GET /metrics

Prometheus exposition format endpoint for native Grafana integration.

**URL**: `http://YOUR_UNRAID_IP:8043/metrics`

**Note**: This endpoint is at the root level (`/metrics`), not under `/api/v1/`.

**Response Format**: `text/plain; version=0.0.4; charset=utf-8` (Prometheus exposition format)

#### Available Metrics

| Category     | Metric                                           | Type    | Labels                           | Description                                                                          |
| ------------ | ------------------------------------------------ | ------- | -------------------------------- | ------------------------------------------------------------------------------------ |
| **System**   | `unraid_system_info`                             | Gauge   | hostname, version, agent_version | Unraid system information (always 1)                                                 |
|              | `unraid_system_uptime_seconds`                   | Gauge   | -                                | System uptime in seconds                                                             |
|              | `unraid_cpu_usage_percent`                       | Gauge   | -                                | Current CPU usage percentage                                                         |
|              | `unraid_cpu_user_percent`                        | Gauge   | -                                | CPU user-space utilization percentage from `/proc/stat` (omitted when unknown)       |
|              | `unraid_cpu_system_percent`                      | Gauge   | -                                | CPU kernel/system utilization percentage from `/proc/stat` (omitted when unknown)    |
|              | `unraid_cpu_iowait_percent`                      | Gauge   | -                                | CPU I/O wait utilization percentage from `/proc/stat` (omitted when unknown)         |
|              | `unraid_cpu_steal_percent`                       | Gauge   | -                                | CPU hypervisor steal utilization percentage from `/proc/stat` (omitted when unknown) |
|              | `unraid_cpu_temperature_celsius`                 | Gauge   | -                                | CPU temperature                                                                      |
|              | `unraid_cpu_power_watts`                         | Gauge   | -                                | CPU package power (Intel RAPL); 0 when RAPL readings are not available               |
|              | `unraid_dram_power_watts`                        | Gauge   | -                                | DRAM power (Intel RAPL); 0 when RAPL readings are not available                      |
|              | `unraid_memory_total_bytes`                      | Gauge   | -                                | Total system memory                                                                  |
|              | `unraid_memory_used_bytes`                       | Gauge   | -                                | Used system memory                                                                   |
|              | `unraid_memory_usage_percent`                    | Gauge   | -                                | Memory usage percentage                                                              |
|              | `unraid_system_safe_mode`                        | Gauge   | -                                | System booted in safe mode (1=safe mode, 0=normal; omitted when unknown)             |
|              | `unraid_system_config_valid`                     | Gauge   | -                                | Unraid boot configuration validity (1=valid, 0=invalid; omitted when unknown)        |
| **Array**    | `unraid_array_state`                             | Gauge   | -                                | Array state (1=started, 0=stopped)                                                   |
|              | `unraid_array_total_bytes`                       | Gauge   | -                                | Total array capacity                                                                 |
|              | `unraid_array_used_bytes`                        | Gauge   | -                                | Used array space                                                                     |
|              | `unraid_array_free_bytes`                        | Gauge   | -                                | Free array space                                                                     |
|              | `unraid_array_usage_percent`                     | Gauge   | -                                | Array usage percentage                                                               |
|              | `unraid_array_capacity_sample_timestamp_seconds` | Gauge   | -                                | Unix time of the last capacity measurement; 0 when no sample is available            |
|              | `unraid_parity_valid`                            | Gauge   | -                                | Parity validity (1=valid, 0=invalid)                                                 |
|              | `unraid_parity_check_running`                    | Gauge   | -                                | 1 for a non-empty check status except `IDLE` or `idle`, else 0                       |
|              | `unraid_parity_check_progress`                   | Gauge   | -                                | Parity check progress (0-100)                                                        |
|              | `unraid_array_disabled_disks`                    | Gauge   | -                                | Number of disabled disks in the array, excluding unassigned parity slots             |
|              | `unraid_array_invalid_disks`                     | Gauge   | -                                | Number of invalid disks in the array, excluding unassigned parity slots              |
|              | `unraid_array_missing_disks`                     | Gauge   | -                                | Number of missing disks in the array                                                 |
|              | `unraid_array_unmountable_disks`                 | Gauge   | -                                | Number of unmountable disks in the array                                             |
| **Disks**    | `unraid_disk_temperature_celsius`                | Gauge   | disk, device, type               | Disk temperature; `type` is `Flash`, `SSD` (cache or pool) or `HDD`                  |
|              | `unraid_disk_size_bytes`                         | Gauge   | disk, device                     | Disk total size                                                                      |
|              | `unraid_disk_used_bytes`                         | Gauge   | disk, device                     | Disk used space                                                                      |
|              | `unraid_disk_free_bytes`                         | Gauge   | disk, device                     | Disk free space                                                                      |
|              | `unraid_disk_status`                             | Gauge   | disk, device, status             | Disk status: 1 for `DISK_OK`, `OK` or an empty status, else 0                        |
|              | `unraid_disk_standby`                            | Gauge   | disk, device                     | Disk standby state                                                                   |
|              | `unraid_disk_smart_status`                       | Gauge   | disk, device                     | SMART status: 0 only for `FAILED`, else 1                                            |
| **Docker**   | `unraid_docker_container_state`                  | Gauge   | name, id, image                  | Container state (1=running)                                                          |
|              | `unraid_docker_containers_total`                 | Gauge   | -                                | Total number of containers                                                           |
|              | `unraid_docker_containers_running`               | Gauge   | -                                | Number of running containers                                                         |
| **VMs**      | `unraid_vm_state`                                | Gauge   | name, uuid                       | VM state: 1 for `running`, 0 for all other states                                    |
|              | `unraid_vms_total`                               | Gauge   | -                                | Total number of VMs                                                                  |
|              | `unraid_vms_running`                             | Gauge   | -                                | Number of running VMs                                                                |
| **UPS**      | `unraid_ups_status`                              | Gauge   | name, model                      | UPS status (1=online)                                                                |
|              | `unraid_ups_battery_charge_percent`              | Gauge   | name                             | Battery charge percentage                                                            |
|              | `unraid_ups_load_percent`                        | Gauge   | name                             | UPS load percentage                                                                  |
|              | `unraid_ups_runtime_seconds`                     | Gauge   | name                             | Remaining runtime                                                                    |
| **Shares**   | `unraid_share_used_bytes`                        | Gauge   | name                             | Measured share content; omitted when unknown                                         |
|              | `unraid_share_storage_used_bytes`                | Gauge   | name                             | Backing-storage used space                                                           |
|              | `unraid_share_storage_free_bytes`                | Gauge   | name                             | Backing-storage free space                                                           |
|              | `unraid_share_storage_total_bytes`               | Gauge   | name                             | Backing-storage capacity                                                             |
|              | `unraid_shares_total`                            | Gauge   | -                                | Total number of shares                                                               |
| **Services** | `unraid_service_enabled`                         | Gauge   | service                          | Service enabled state                                                                |
|              | `unraid_service_running`                         | Gauge   | service                          | Service running state                                                                |
| **GPU**      | `unraid_gpu_temperature_celsius`                 | Gauge   | gpu, name                        | GPU temperature                                                                      |
|              | `unraid_gpu_memory_temperature_celsius`          | Gauge   | gpu, name                        | GPU memory (VRAM) temperature                                                        |
|              | `unraid_gpu_utilization_percent`                 | Gauge   | gpu, name                        | GPU utilization                                                                      |
|              | `unraid_gpu_memory_used_bytes`                   | Gauge   | gpu, name                        | GPU memory used                                                                      |
|              | `unraid_gpu_memory_total_bytes`                  | Gauge   | gpu, name                        | GPU memory total                                                                     |
|              | `unraid_gpu_power_watts`                         | Gauge   | gpu, name                        | GPU power draw                                                                       |
| **Fans**     | `unraid_fan_rpm`                                 | Gauge   | fan_id, name                     | Fan speed in revolutions per minute                                                  |
|              | `unraid_fan_pwm_percent`                         | Gauge   | fan_id, name                     | Fan PWM duty cycle percentage (0-100)                                                |
| **Health**   | `unraid_subsystem_status`                        | Gauge   | subsystem                        | Data-source health (0=healthy or disabled, 1=degraded, 2=unavailable)                |
|              | `unraid_degraded_subsystem_count`                | Gauge   | -                                | Number of subsystems whose data source is degraded or unavailable                    |
| **MCP**      | `mcp_connection_events_total`                    | Counter | event                            | MCP connection and handshake events by bounded category                              |
| **PSU**      | `unraid_psu_state`                               | Gauge   | state                            | PSU snapshot state (always 1); `state` carries the state                             |
|              | `unraid_psu_device_state`                        | Gauge   | device, state                    | PSU device state (always 1); `state` carries the state                               |
|              | `unraid_psu_voltage_volts`                       | Gauge   | device, sensor                   | PSU measured voltage in volts                                                        |
|              | `unraid_psu_current_amperes`                     | Gauge   | device, sensor                   | PSU measured current in amperes                                                      |
|              | `unraid_psu_power_watts`                         | Gauge   | device, sensor                   | PSU power in watts; output channels are DC, not wall power                           |
|              | `unraid_psu_temperature_celsius`                 | Gauge   | device, sensor                   | PSU temperature in Celsius                                                           |
|              | `unraid_psu_fan_rpm`                             | Gauge   | device, sensor                   | PSU fan revolutions per minute                                                       |
|              | `unraid_psu_load_percent`                        | Gauge   | device, sensor                   | PSU DC output load derived from rated capacity                                       |
|              | `unraid_psu_efficiency_percent`                  | Gauge   | device, sensor                   | PSU efficiency when a backend supplies it                                            |

The `event` label of `mcp_connection_events_total` is `initialize_ok`, `initialize_error`, `auth_rejected`,
`origin_rejected`, `not_found` or `tools_list_ok`.
Some families have no samples when the hardware or the readings are not available.
The endpoint also exposes the Go runtime (`go_*`) and process (`process_*`) families. This table does not include them.

#### Example Response

```
# HELP unraid_system_info Unraid system information (always 1)
# TYPE unraid_system_info gauge
unraid_system_info{agent_version="2026.11.06",hostname="Tower",version="7.1.0"} 1
# HELP unraid_cpu_usage_percent CPU usage percentage
# TYPE unraid_cpu_usage_percent gauge
unraid_cpu_usage_percent 12.5
# HELP unraid_array_state Array state (1=started, 0=stopped)
# TYPE unraid_array_state gauge
unraid_array_state 1
# HELP unraid_disk_temperature_celsius Disk temperature in Celsius
# TYPE unraid_disk_temperature_celsius gauge
unraid_disk_temperature_celsius{device="nvme0n1",disk="cache",type="SSD"} 41
unraid_disk_temperature_celsius{device="sda",disk="flash",type="Flash"} 30
unraid_disk_temperature_celsius{device="sdb",disk="disk1",type="HDD"} 35
unraid_disk_temperature_celsius{device="sdc",disk="parity",type="HDD"} 38
# HELP unraid_docker_container_state Container state (1=running, 0=stopped)
# TYPE unraid_docker_container_state gauge
unraid_docker_container_state{id="abc123",image="linuxserver/plex",name="plex"} 1
unraid_docker_container_state{id="def456",image="linuxserver/sonarr",name="sonarr"} 0
```

#### Grafana Integration

1. Add Prometheus data source in Grafana pointing to `http://YOUR_UNRAID_IP:9090`
2. Configure Prometheus to scrape the Unraid endpoint:

```yaml
# prometheus.yml
scrape_configs:
  - job_name: "unraid"
    static_configs:
      - targets: ["YOUR_UNRAID_IP:8043"]
    metrics_path: /metrics
    scrape_interval: 15s
```

If `API_TOKEN` is set, the scrape must send `Authorization: Bearer <token>`.
If metrics are disabled (`metrics_enabled: false`), `/metrics` returns `404 Not Found`.

1. Import or create dashboards using the available metrics

#### Example Grafana Queries

```promql
# CPU usage over time
avg_over_time(unraid_cpu_usage_percent[5m])

# Disk temperatures by disk
unraid_disk_temperature_celsius

# Container status
unraid_docker_container_state{name="plex"}

# Array usage percentage
(unraid_array_used_bytes / unraid_array_total_bytes) * 100

# Running containers count
unraid_docker_containers_running

# UPS battery level
unraid_ups_battery_charge_percent
```

---

## Security Best Practices

### Network Security

**⚠️ IMPORTANT**: Do NOT expose the API directly to the internet without proper security measures.

#### Recommended Security Options

**Option 1: VPN Access (Most Secure)**

- Use WireGuard or OpenVPN to create a secure tunnel
- Access API only through VPN connection
- No direct internet exposure
- Best for remote access scenarios

**Option 2: Reverse Proxy with SSL/TLS**

- Use nginx, Caddy, or Traefik as reverse proxy
- Terminate SSL at the proxy
- Add authentication layer
- Enable rate limiting

**Option 3: Firewall Rules**

- Restrict access to trusted IP addresses
- Use iptables or UFW
- Block all other traffic
- Good for local network with specific remote IPs

---

### SSL/TLS Setup with nginx

#### nginx Configuration

```nginx
# /etc/nginx/sites-available/unraid-api

# Redirect HTTP to HTTPS
server {
    listen 80;
    server_name unraid-api.example.com;
    return 301 https://$server_name$request_uri;
}

# HTTPS server
server {
    listen 443 ssl http2;
    server_name unraid-api.example.com;

    # SSL certificates (use Let's Encrypt)
    ssl_certificate /etc/letsencrypt/live/unraid-api.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/unraid-api.example.com/privkey.pem;

    # SSL configuration
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_ciphers HIGH:!aNULL:!MD5;
    ssl_prefer_server_ciphers on;
    ssl_session_cache shared:SSL:10m;
    ssl_session_timeout 10m;

    # Security headers
    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;
    add_header X-Frame-Options "SAMEORIGIN" always;
    add_header X-Content-Type-Options "nosniff" always;
    add_header X-XSS-Protection "1; mode=block" always;

    # API proxy
    location /api/ {
        proxy_pass http://localhost:8043/api/;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Timeouts
        proxy_connect_timeout 30s;
        proxy_send_timeout 30s;
        proxy_read_timeout 30s;
    }

    # WebSocket proxy
    location /api/v1/ws {
        proxy_pass http://localhost:8043/api/v1/ws;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # WebSocket timeouts
        proxy_connect_timeout 7d;
        proxy_send_timeout 7d;
        proxy_read_timeout 7d;
    }
}
```

#### Enable Configuration

```bash
# Create symbolic link
sudo ln -s /etc/nginx/sites-available/unraid-api /etc/nginx/sites-enabled/

# Test configuration
sudo nginx -t

# Reload nginx
sudo systemctl reload nginx
```

---

### CORS Configuration

If accessing the API from web applications, configure CORS headers:

#### nginx CORS Configuration

```nginx
location /api/ {
    # CORS headers
    if ($request_method = 'OPTIONS') {
        add_header Access-Control-Allow-Origin "https://your-app.example.com" always;
        add_header Access-Control-Allow-Methods "GET, POST, OPTIONS" always;
        add_header Access-Control-Allow-Headers "Content-Type, Authorization" always;
        add_header Access-Control-Max-Age 3600 always;
        add_header Content-Length 0;
        add_header Content-Type text/plain;
        return 204;
    }

    add_header Access-Control-Allow-Origin "https://your-app.example.com" always;
    add_header Access-Control-Allow-Methods "GET, POST, OPTIONS" always;
    add_header Access-Control-Allow-Headers "Content-Type, Authorization" always;

    proxy_pass http://localhost:8043/api/;
    # ... rest of proxy configuration
}
```

#### Application-Level CORS (JavaScript)

```javascript
// Configure axios with credentials
const api = axios.create({
  baseURL: "https://unraid-api.example.com/api/v1",
  withCredentials: true,
  headers: {
    "Content-Type": "application/json",
  },
});
```

---

### Rate Limiting Implementation

Protect your API from abuse with rate limiting:

#### nginx Rate Limiting

```nginx
# Define rate limit zone (10 requests per second per IP)
limit_req_zone $binary_remote_addr zone=api_limit:10m rate=10r/s;

# Define connection limit (max 10 concurrent connections per IP)
limit_conn_zone $binary_remote_addr zone=api_conn:10m;

server {
    # ... SSL configuration ...

    location /api/ {
        # Apply rate limiting
        limit_req zone=api_limit burst=20 nodelay;
        limit_conn api_conn 10;

        # Custom error responses
        limit_req_status 429;
        limit_conn_status 429;

        proxy_pass http://localhost:8043/api/;
        # ... rest of proxy configuration
    }
}
```

#### Rate Limit Response

When rate limit is exceeded, nginx returns:

```
HTTP/1.1 429 Too Many Requests
```

---

### Authentication Roadmap

**Current Status**: No authentication required

**Future Plans**:

- API key authentication
- JWT token-based authentication
- OAuth 2.0 support
- Role-based access control (RBAC)

**Interim Solution**: Use reverse proxy authentication:

```nginx
location /api/ {
    # Basic authentication
    auth_basic "Unraid API";
    auth_basic_user_file /etc/nginx/.htpasswd;

    proxy_pass http://localhost:8043/api/;
    # ... rest of proxy configuration
}
```

Create password file:

```bash
sudo htpasswd -c /etc/nginx/.htpasswd username
```

---

### IP Whitelisting

Restrict access to specific IP addresses:

#### nginx IP Whitelisting

```nginx
# Define allowed IPs
geo $allowed_ip {
    default 0;
    192.168.1.0/24 1;      # Local network
    10.0.0.0/8 1;          # VPN network
    203.0.113.10 1;        # Specific remote IP
}

server {
    # ... SSL configuration ...

    location /api/ {
        # Check if IP is allowed
        if ($allowed_ip = 0) {
            return 403;
        }

        proxy_pass http://localhost:8043/api/;
        # ... rest of proxy configuration
    }
}
```

#### Firewall Rules (iptables)

```bash
# Allow local network
sudo iptables -A INPUT -p tcp --dport 8043 -s 192.168.1.0/24 -j ACCEPT

# Allow specific remote IP
sudo iptables -A INPUT -p tcp --dport 8043 -s 203.0.113.10 -j ACCEPT

# Block all other traffic
sudo iptables -A INPUT -p tcp --dport 8043 -j DROP

# Save rules
sudo iptables-save > /etc/iptables/rules.v4
```

---

### Security Checklist

Before deploying to production:

- [ ] **SSL/TLS enabled** - Use valid certificates (Let's Encrypt recommended)
- [ ] **Reverse proxy configured** - nginx, Caddy, or Traefik
- [ ] **Rate limiting enabled** - Protect against abuse
- [ ] **IP whitelisting** - Restrict to known IPs if possible
- [ ] **Authentication added** - At minimum, basic authentication at a reverse proxy
- [ ] **CORS configured** - Only allow trusted origins
- [ ] **Firewall rules** - Block direct access to port 8043
- [ ] **Monitoring enabled** - Track API usage and errors
- [ ] **Logs reviewed** - Check for suspicious activity
- [ ] **Backups configured** - Regular backups of Unraid configuration

---

## Rate Limiting

### Current Implementation

Currently, there is no rate limiting implemented in the API itself. Use responsibly to avoid overloading the Unraid server.

### Recommended Limits

**For Production Use**:

- **GET requests**: 60 requests per minute per IP
- **POST requests**: 20 requests per minute per IP
- **WebSocket connections**: 5 concurrent connections per IP
- **Burst allowance**: 2x normal rate for short periods

**Implementation**: Use reverse proxy rate limiting (see [Security Best Practices](#security-best-practices))

### Client-Side Rate Limiting

Implement client-side throttling to avoid hitting limits:

#### Python Example

```python
import time
from functools import wraps

def rate_limit(calls_per_second=2):
    """Decorator to rate limit function calls."""
    min_interval = 1.0 / calls_per_second
    last_called = [0.0]

    def decorator(func):
        @wraps(func)
        def wrapper(*args, **kwargs):
            elapsed = time.time() - last_called[0]
            wait_time = min_interval - elapsed
            if wait_time > 0:
                time.sleep(wait_time)
            result = func(*args, **kwargs)
            last_called[0] = time.time()
            return result
        return wrapper
    return decorator

@rate_limit(calls_per_second=2)
def get_system_info(base_url):
    response = requests.get(f"{base_url}/system")
    return response.json()

# Usage - automatically rate limited to 2 calls per second
for i in range(10):
    info = get_system_info(BASE_URL)
    print(f"CPU: {info['cpu_usage_percent']}%")
```

#### JavaScript Example

```javascript
class RateLimiter {
  constructor(callsPerSecond = 2) {
    this.minInterval = 1000 / callsPerSecond;
    this.lastCalled = 0;
  }

  async throttle() {
    const now = Date.now();
    const elapsed = now - this.lastCalled;
    const waitTime = this.minInterval - elapsed;

    if (waitTime > 0) {
      await new Promise((resolve) => setTimeout(resolve, waitTime));
    }

    this.lastCalled = Date.now();
  }

  async execute(fn) {
    await this.throttle();
    return fn();
  }
}

// Usage
const limiter = new RateLimiter(2); // 2 calls per second

async function getSystemInfo() {
  return limiter.execute(async () => {
    const response = await fetch(`${BASE_URL}/system`);
    return response.json();
  });
}

// Automatically rate limited
for (let i = 0; i < 10; i++) {
  const info = await getSystemInfo();
  console.log(`CPU: ${info.cpu_usage_percent}%`);
}
```

---

## Best Practices

### 1. Use WebSocket for Real-Time Data

WebSocket connections are more efficient than polling for real-time updates.

**❌ Bad: Polling**

```python
import time
import requests

# Inefficient polling
while True:
    response = requests.get(f"{BASE_URL}/system")
    system_info = response.json()
    print(f"CPU: {system_info['cpu_usage_percent']}%")
    time.sleep(5)  # Poll every 5 seconds
```

**✅ Good: WebSocket**

```python
import websocket
import json

def on_message(ws, message):
    event = json.loads(message)
    if 'cpu_usage_percent' in event.get('data', {}):
        print(f"CPU: {event['data']['cpu_usage_percent']}%")

ws = websocket.WebSocketApp(
    "ws://192.168.20.21:8043/api/v1/ws",
    on_message=on_message
)
ws.run_forever()
```

---

### 2. Implement Retry Logic with Exponential Backoff

Handle transient failures gracefully with retry logic.

#### Python Example

```python
import time
import requests
from functools import wraps

def retry_with_backoff(max_retries=3, base_delay=1, max_delay=60):
    """Decorator for retry logic with exponential backoff."""
    def decorator(func):
        @wraps(func)
        def wrapper(*args, **kwargs):
            retries = 0
            while retries < max_retries:
                try:
                    return func(*args, **kwargs)
                except requests.exceptions.RequestException as e:
                    retries += 1
                    if retries >= max_retries:
                        raise

                    # Exponential backoff: 1s, 2s, 4s, 8s, ...
                    delay = min(base_delay * (2 ** (retries - 1)), max_delay)
                    print(f"Request failed: {e}. Retrying in {delay}s... ({retries}/{max_retries})")
                    time.sleep(delay)

            return None
        return wrapper
    return decorator

@retry_with_backoff(max_retries=3, base_delay=1)
def get_system_info(base_url):
    response = requests.get(f"{base_url}/system", timeout=5)
    response.raise_for_status()
    return response.json()

# Usage - automatically retries on failure
try:
    info = get_system_info(BASE_URL)
    print(f"CPU: {info['cpu_usage_percent']}%")
except Exception as e:
    print(f"Failed after retries: {e}")
```

#### JavaScript Example

```javascript
async function retryWithBackoff(fn, maxRetries = 3, baseDelay = 1000) {
  let retries = 0;

  while (retries < maxRetries) {
    try {
      return await fn();
    } catch (error) {
      retries++;

      if (retries >= maxRetries) {
        throw error;
      }

      // Exponential backoff: 1s, 2s, 4s, 8s, ...
      const delay = Math.min(baseDelay * Math.pow(2, retries - 1), 60000);
      console.log(`Request failed: ${error.message}. Retrying in ${delay}ms... (${retries}/${maxRetries})`);

      await new Promise((resolve) => setTimeout(resolve, delay));
    }
  }
}

// Usage
async function getSystemInfo() {
  return retryWithBackoff(
    async () => {
      const response = await fetch(`${BASE_URL}/system`);
      if (!response.ok) {
        throw new Error(`HTTP ${response.status}`);
      }
      return response.json();
    },
    3,
    1000,
  );
}

try {
  const info = await getSystemInfo();
  console.log(`CPU: ${info.cpu_usage_percent}%`);
} catch (error) {
  console.error("Failed after retries:", error);
}
```

---

### 3. Cache Responses Appropriately

Cache frequently accessed data to reduce API calls and improve performance.

#### Python Caching Example

```python
import time
import requests
from functools import lru_cache

class UnraidAPIClient:
    def __init__(self, base_url):
        self.base_url = base_url
        self._cache = {}
        self._cache_ttl = {}

    def _get_cached(self, key, ttl_seconds):
        """Get cached value if not expired."""
        if key in self._cache:
            if time.time() - self._cache_ttl[key] < ttl_seconds:
                return self._cache[key]
        return None

    def _set_cache(self, key, value):
        """Set cached value with timestamp."""
        self._cache[key] = value
        self._cache_ttl[key] = time.time()

    def get_system_info(self, use_cache=True, ttl=5):
        """Get system info with 5-second cache."""
        cache_key = 'system_info'

        if use_cache:
            cached = self._get_cached(cache_key, ttl)
            if cached:
                return cached

        response = requests.get(f"{self.base_url}/system")
        data = response.json()
        self._set_cache(cache_key, data)
        return data

    def get_disk_settings(self, use_cache=True, ttl=300):
        """Get disk settings with 5-minute cache (rarely changes)."""
        cache_key = 'disk_settings'

        if use_cache:
            cached = self._get_cached(cache_key, ttl)
            if cached:
                return cached

        response = requests.get(f"{self.base_url}/settings/disks")
        data = response.json()
        self._set_cache(cache_key, data)
        return data

# Usage
client = UnraidAPIClient(BASE_URL)

# First call - fetches from API
info1 = client.get_system_info()

# Second call within 5 seconds - returns cached value
info2 = client.get_system_info()

# Force fresh data
info3 = client.get_system_info(use_cache=False)
```

#### Recommended Cache TTLs

| Endpoint           | Recommended TTL | Reason                             |
| ------------------ | --------------- | ---------------------------------- |
| `/health`          | 5 seconds       | Fast-changing, health checks       |
| `/system`          | 5-10 seconds    | Frequently updated metrics         |
| `/array`           | 10 seconds      | Array state changes occasionally   |
| `/disks`           | 30 seconds      | Disk metrics update slowly         |
| `/docker`          | 10 seconds      | Container states change frequently |
| `/vm`              | 10 seconds      | VM states change frequently        |
| `/settings/disks`  | 5 minutes       | Configuration rarely changes       |
| `/settings/system` | 5 minutes       | Configuration rarely changes       |
| `/shares`          | 1 minute        | Share data updates slowly          |

---

### 4. Set Appropriate Timeouts

Different operations require different timeout values.

#### Recommended Timeouts

| Operation Type               | Timeout       | Reason                    |
| ---------------------------- | ------------- | ------------------------- |
| Health checks                | 2-5 seconds   | Should be fast            |
| GET requests                 | 5-10 seconds  | Data retrieval            |
| POST operations (start/stop) | 30-60 seconds | May take time to complete |
| Parity check operations      | 60 seconds    | Long-running operations   |
| WebSocket connection         | No timeout    | Persistent connection     |

#### Python Example

```python
import requests

# Short timeout for health checks
try:
    response = requests.get(f"{BASE_URL}/health", timeout=2)
except requests.exceptions.Timeout:
    print("Health check timed out")

# Standard timeout for GET requests
response = requests.get(f"{BASE_URL}/system", timeout=5)

# Longer timeout for POST operations
response = requests.post(f"{BASE_URL}/array/start", timeout=30)

# Very long timeout for parity check
response = requests.post(f"{BASE_URL}/array/parity-check/start", timeout=60)
```

#### JavaScript Example

```javascript
// Create axios instance with default timeout
const api = axios.create({
  baseURL: BASE_URL,
  timeout: 5000, // 5 seconds default
});

// Override timeout for specific operations
async function startArray() {
  const { data } = await api.post(
    "/array/start",
    {},
    {
      timeout: 30000, // 30 seconds for array start
    },
  );
  return data;
}
```

---

### 5. Respect Disk Spindown Delay

Avoid waking spun-down disks unnecessarily by checking spindown settings.

#### Python Example

```python
import requests

def should_query_disk_smart(base_url, disk_id):
    """Check if we should query SMART data (might wake disk)."""
    # Get disk settings
    settings = requests.get(f"{base_url}/settings/disks").json()
    spindown_delay = settings.get('spindown_delay_minutes', 0)

    if spindown_delay == 0:
        # Spindown disabled, safe to query
        return True

    # Get current disk state
    disk = requests.get(f"{base_url}/disks/{disk_id}").json()
    spin_state = disk.get('spin_state', 'active')

    if spin_state == 'standby':
        print(f"Disk {disk_id} is in standby. Skipping SMART query to avoid wake.")
        return False

    return True

# Usage
if should_query_disk_smart(BASE_URL, 'disk1'):
    # Safe to query SMART data
    disk = requests.get(f"{BASE_URL}/disks/disk1").json()
    print(f"Temperature: {disk['temperature_celsius']}°C")
else:
    print("Skipping query to preserve disk spindown")
```

---

### 6. Use Specific Endpoints

Use specific resource endpoints instead of listing all resources when possible.

**❌ Bad: List all then filter**

```python
# Inefficient - fetches all disks
disks = requests.get(f"{BASE_URL}/disks").json()
parity_disk = next(d for d in disks if d['name'] == 'parity')
```

**✅ Good: Direct access**

```python
# Efficient - fetches only the disk you need
parity_disk = requests.get(f"{BASE_URL}/disks/parity").json()
```

---

### 7. Connection Pooling

Reuse HTTP connections for better performance.

#### Python Example

```python
import requests

# Create session for connection pooling
session = requests.Session()

# Configure connection pool
adapter = requests.adapters.HTTPAdapter(
    pool_connections=10,
    pool_maxsize=20,
    max_retries=3
)
session.mount('http://', adapter)

# Reuse session for all requests
def get_system_info():
    return session.get(f"{BASE_URL}/system").json()

def get_array_status():
    return session.get(f"{BASE_URL}/array").json()

# All requests reuse connections
for i in range(100):
    info = get_system_info()
    array = get_array_status()
```

#### JavaScript Example

```javascript
// axios automatically pools connections
const api = axios.create({
  baseURL: BASE_URL,
  timeout: 5000,
  // Connection pooling is automatic
  maxRedirects: 5,
  httpAgent: new http.Agent({ keepAlive: true }),
  httpsAgent: new https.Agent({ keepAlive: true }),
});
```

---

### 8. Batch Operations

When performing multiple operations, batch them efficiently.

#### Python Example

```python
import asyncio
import aiohttp

async def fetch_all_resources(base_url):
    """Fetch multiple resources concurrently."""
    async with aiohttp.ClientSession() as session:
        # Create tasks for concurrent requests
        tasks = [
            session.get(f"{base_url}/system"),
            session.get(f"{base_url}/array"),
            session.get(f"{base_url}/disks"),
            session.get(f"{base_url}/docker"),
            session.get(f"{base_url}/vm")
        ]

        # Execute all requests concurrently
        responses = await asyncio.gather(*tasks)

        # Parse all responses
        results = {
            'system': await responses[0].json(),
            'array': await responses[1].json(),
            'disks': await responses[2].json(),
            'docker': await responses[3].json(),
            'vm': await responses[4].json()
        }

        return results

# Usage
results = asyncio.run(fetch_all_resources(BASE_URL))
print(f"CPU: {results['system']['cpu_usage_percent']}%")
print(f"Array: {results['array']['state']}")
```

---

### 9. Error Handling Best Practices

Always handle errors gracefully and provide meaningful feedback.

#### Python Example

```python
import requests

def safe_api_call(url, operation_name):
    """Make API call with comprehensive error handling."""
    try:
        response = requests.get(url, timeout=5)
        response.raise_for_status()
        return response.json()

    except requests.exceptions.Timeout:
        print(f"{operation_name}: Request timed out")
        return None

    except requests.exceptions.ConnectionError:
        print(f"{operation_name}: Could not connect to server")
        return None

    except requests.exceptions.HTTPError as e:
        if e.response.status_code == 404:
            print(f"{operation_name}: Resource not found")
        elif e.response.status_code == 409:
            error = e.response.json()
            print(f"{operation_name}: Conflict - {error.get('message')}")
        else:
            print(f"{operation_name}: HTTP error {e.response.status_code}")
        return None

    except Exception as e:
        print(f"{operation_name}: Unexpected error - {e}")
        return None

# Usage
system_info = safe_api_call(f"{BASE_URL}/system", "Get System Info")
if system_info:
    print(f"CPU: {system_info['cpu_usage_percent']}%")
```

---

### 10. Monitoring and Logging

Implement proper logging for debugging and monitoring.

#### Python Example

```python
import logging
import requests

# Configure logging
logging.basicConfig(
    level=logging.INFO,
    format='%(asctime)s - %(name)s - %(levelname)s - %(message)s'
)
logger = logging.getLogger('unraid_api')

class UnraidAPIClient:
    def __init__(self, base_url):
        self.base_url = base_url

    def get_system_info(self):
        logger.info("Fetching system information")
        try:
            response = requests.get(f"{self.base_url}/system", timeout=5)
            response.raise_for_status()
            data = response.json()
            logger.info(f"System info retrieved: CPU {data['cpu_usage_percent']}%")
            return data
        except Exception as e:
            logger.error(f"Failed to get system info: {e}")
            raise

# Usage
client = UnraidAPIClient(BASE_URL)
info = client.get_system_info()
```

---

### Summary of Best Practices

1. ✅ **Use WebSocket** for real-time data instead of polling
2. ✅ **Implement retry logic** with exponential backoff for transient failures
3. ✅ **Cache responses** with appropriate TTLs to reduce API calls
4. ✅ **Set timeouts** based on operation type (2s for health, 30s for operations)
5. ✅ **Respect spindown** - Check disk state before querying SMART data
6. ✅ **Use specific endpoints** - `/disks/{id}` instead of `/disks` when possible
7. ✅ **Connection pooling** - Reuse HTTP connections for better performance
8. ✅ **Batch operations** - Fetch multiple resources concurrently
9. ✅ **Handle errors** - Comprehensive error handling with meaningful messages
10. ✅ **Monitor and log** - Implement proper logging for debugging

---

**Last Updated**: 2025-10-03
**API Version**: 1.0.0

## PSU telemetry

`GET /api/v1/psu` returns shared PSU availability, devices and nullable sensors. See
[PSU telemetry](../guides/psu-telemetry.md) for model scope and DC/AC power semantics.
