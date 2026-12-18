package dto

import "time"

// VMInfo contains virtual machine information
type VMInfo struct {
	ID       string `json:"id" example:"1"`
	Name     string `json:"name" example:"Windows 11"`
	State    string `json:"state" example:"running"`
	CPUCount int    `json:"cpu_count" example:"4"`
	// GuestCPUPercent is the VM's CPU time relative to its allocated vCPUs
	// (0–100; 0 on the first sample after the VM starts).
	GuestCPUPercent float64 `json:"guest_cpu_percent" example:"25.5"`
	// HostCPUPercent is the VM's CPU time relative to the host's logical CPUs:
	// its share of the whole server (0–100; 0 on the first sample).
	HostCPUPercent float64 `json:"host_cpu_percent" example:"12.3"`
	// MemoryAllocated is the maximum configured memory in bytes.
	MemoryAllocated uint64 `json:"memory_allocated_bytes" example:"8589934592"`
	// MemoryUsed is 0 when not running. When running, use guest available minus unused
	// from balloon stats, else host QEMU RSS (including overhead), else 0 if unavailable.
	// Guest stats require a balloon driver providing stats; allocated memory is never usage.
	MemoryUsed    uint64 `json:"memory_used_bytes" example:"4294967296"`
	MemoryDisplay string `json:"memory_display" example:"4 GiB / 8 GiB"`
	// DiskPath is the source path or identifier of the first device=disk entry with a source,
	// resolving storage volumes to paths. Empty when libvirt cannot provide it.
	DiskPath string `json:"disk_path" example:"/mnt/user/domains/Windows 11/vdisk1.img"`
	// DiskSize is the primary disk's guest-visible virtual capacity in bytes,
	// collected best effort in every VM state; 0 when libvirt cannot provide it.
	DiskSize        uint64    `json:"disk_size_bytes" example:"107374182400"`
	DiskReadBytes   uint64    `json:"disk_read_bytes" example:"1073741824"`
	DiskWriteBytes  uint64    `json:"disk_write_bytes" example:"536870912"`
	NetworkRXBytes  uint64    `json:"network_rx_bytes" example:"104857600"`
	NetworkTXBytes  uint64    `json:"network_tx_bytes" example:"52428800"`
	Autostart       bool      `json:"autostart" example:"false"`
	PersistentState bool      `json:"persistent" example:"true"`
	Timestamp       time.Time `json:"timestamp"`

	// Resource icon — optional Unraid icon metadata; the local icon is served by /vm/{id}/icon.
	ResourceIcon

	SourceStatus *SourceStatus `json:"source_status,omitempty"`
}

// VMSnapshot contains information about a VM snapshot
type VMSnapshot struct {
	Name        string `json:"name" example:"pre-update"`
	VMName      string `json:"vm_name" example:"Windows 11"`
	Description string `json:"description,omitempty" example:"Snapshot before Windows update"`
	State       string `json:"state" example:"shutoff"`
	CreatedAt   string `json:"created_at,omitempty" example:"2025-02-16T10:30:00Z"`
	Parent      string `json:"parent,omitempty" example:"base"`
	IsCurrent   bool   `json:"is_current" example:"true"`
}

// VMResetRequest is the request body for POST /vm/{name}/reset.
// Confirm must be explicitly set to true to authorise the hard-reset operation.
type VMResetRequest struct {
	// Confirm must be set to true to authorise the destructive hard-reset operation.
	Confirm bool `json:"confirm"`
}

// VMSnapshotList contains a list of VM snapshots
type VMSnapshotList struct {
	VMName    string       `json:"vm_name" example:"Windows 11"`
	Snapshots []VMSnapshot `json:"snapshots"`
	Count     int          `json:"count" example:"3"`
	Timestamp time.Time    `json:"timestamp"`
}
