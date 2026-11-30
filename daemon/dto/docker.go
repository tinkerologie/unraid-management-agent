package dto

import "time"

// Container update status values for ContainerInfo.UpdateStatus.
const (
	UpdateStatusUpToDate  = "up_to_date"
	UpdateStatusAvailable = "update_available"
	UpdateStatusUnknown   = "unknown"
)

// ContainerInfo contains Docker container information
type ContainerInfo struct {
	// FullID identifies the collected container across replacements. Public responses use ID.
	FullID      string `json:"-"`
	ID          string `json:"id" example:"abc123def456"`
	Name        string `json:"name" example:"plex"`
	Image       string `json:"image" example:"plexinc/pms-docker:latest"`
	Version     string `json:"version" example:"1.40.1"`
	State       string `json:"state" example:"running"`
	Status      string `json:"status" example:"Up 2 days"`
	NetworkMode string `json:"network_mode" example:"bridge"`
	IPAddress   string `json:"ip_address" example:"172.17.0.2"`
	MACAddress  string `json:"mac_address,omitempty" example:"02:42:ac:11:00:02"` // Container MAC (Docker 29 / Unraid 7.3 fixed-MAC support)
	// Networks lists running-container attachments in network-name order.
	Networks      []ContainerNetworkAttachment `json:"networks,omitempty"`
	CPUPercent    float64                      `json:"cpu_percent" example:"5.2"`
	MemoryUsage   uint64                       `json:"memory_usage_bytes" example:"1073741824"`
	MemoryUsageMB float64                      `json:"memory_usage_mb" example:"1024.0"`
	MemoryLimit   uint64                       `json:"memory_limit_bytes" example:"8589934592"`
	// ConfiguredMemoryLimit is the Docker hard cap in bytes. Zero means unlimited.
	// Omitted means unavailable. MemoryLimit remains the live statistics denominator.
	ConfiguredMemoryLimit *uint64         `json:"configured_memory_limit_bytes,omitempty" example:"536870912"`
	MemoryPercent         float64         `json:"memory_percent" example:"12.5"`
	MemoryDisplay         string          `json:"memory_display" example:"1 GiB / 8 GiB"`
	NetworkRX             uint64          `json:"network_rx_bytes" example:"104857600"`
	NetworkTX             uint64          `json:"network_tx_bytes" example:"52428800"`
	NetworkRXBytesPerSec  float64         `json:"network_rx_bytes_per_sec" example:"1024.0"`
	NetworkTXBytesPerSec  float64         `json:"network_tx_bytes_per_sec" example:"512.0"`
	Ports                 []PortMapping   `json:"ports"`
	PortMappings          []string        `json:"port_mappings"`
	VolumeMappings        []VolumeMapping `json:"volume_mappings"`
	RestartPolicy         string          `json:"restart_policy" example:"unless-stopped"`
	Uptime                string          `json:"uptime" example:"2 days"`
	RestartCount          int             `json:"restart_count" example:"0"`
	// Update status — populated by merging the DockerUpdate collector's cache at read time.
	UpdateStatus    string     `json:"update_status" example:"up_to_date"` // see UpdateStatus* constants
	UpdateAvailable *bool      `json:"update_available,omitempty"`         // null when not yet checked / registry unreachable (field omitted in JSON)
	UpdateChecked   *time.Time `json:"update_checked,omitempty"`
	Timestamp       time.Time  `json:"timestamp"`

	SourceStatus *SourceStatus `json:"source_status,omitempty"`
}

// ContainerDetail describes an individual container after resolving its live identity.
type ContainerDetail struct {
	ContainerInfo
	// CatalogLink comes from the native Unraid user template. Omitted means unknown.
	CatalogLink string `json:"catalog_link,omitempty" example:"https://example.com/templates/plex.xml"`
}

// ContainerNetworkAttachment describes one Docker network endpoint.
type ContainerNetworkAttachment struct {
	Network     string `json:"network" example:"bridge"`
	NetworkID   string `json:"network_id" example:"abc123"`
	IPAddress   string `json:"ip_address" example:"172.17.0.2"`
	IPv6Address string `json:"ipv6_address,omitempty" example:"2001:db8::2"`
	MACAddress  string `json:"mac_address,omitempty" example:"02:42:ac:11:00:02"`
}

// PortMapping represents a port mapping
type PortMapping struct {
	PrivatePort int    `json:"private_port" example:"32400"`
	PublicPort  int    `json:"public_port" example:"32400"`
	Type        string `json:"type" example:"tcp"`
}

// VolumeMapping represents a volume mapping
type VolumeMapping struct {
	ContainerPath string `json:"container_path" example:"/config"`
	HostPath      string `json:"host_path" example:"/mnt/user/appdata/plex"`
	Mode          string `json:"mode" example:"rw"`
}

// ContainerUpdateInfo contains update status for a Docker container
type ContainerUpdateInfo struct {
	ContainerID     string    `json:"container_id" example:"abc123def456"`
	ContainerName   string    `json:"container_name" example:"plex"`
	Image           string    `json:"image" example:"plexinc/pms-docker:latest"`
	CurrentDigest   string    `json:"current_digest,omitempty"`
	LatestDigest    string    `json:"latest_digest,omitempty"`
	UpdateAvailable bool      `json:"update_available" example:"true"`
	Timestamp       time.Time `json:"timestamp"`
}

// Status derives the tri-state update status from the digests.
// Returns "unknown" when the latest (remote) digest could not be determined,
// so callers never report "up to date" when the check actually failed.
func (u ContainerUpdateInfo) Status() string {
	if u.LatestDigest == "" {
		return UpdateStatusUnknown
	}
	if u.UpdateAvailable {
		return UpdateStatusAvailable
	}
	return UpdateStatusUpToDate
}

// ContainerUpdateResult contains the result of a container update operation
type ContainerUpdateResult struct {
	ContainerID    string    `json:"container_id" example:"abc123def456"`
	ContainerName  string    `json:"container_name" example:"plex"`
	Image          string    `json:"image" example:"plexinc/pms-docker:latest"`
	PreviousDigest string    `json:"previous_digest,omitempty"`
	NewDigest      string    `json:"new_digest,omitempty"`
	CurrentImageID string    `json:"current_image_id,omitempty"`
	TargetImageID  string    `json:"target_image_id,omitempty"`
	ResolvedDigest string    `json:"resolved_digest,omitempty"`
	ExpectedDigest string    `json:"expected_digest,omitempty"`
	Platform       string    `json:"platform,omitempty"`
	Pulled         bool      `json:"pulled"`
	ImageChanged   *bool     `json:"image_changed,omitempty"`
	Updated        bool      `json:"updated" example:"true"`
	Recreated      bool      `json:"recreated" example:"true"`
	DryRun         bool      `json:"dry_run,omitempty"`
	Decision       string    `json:"decision,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	Message        string    `json:"message" example:"Container updated successfully"`
	Timestamp      time.Time `json:"timestamp"`
}

// ContainerSizeInfo contains size information for a Docker container
type ContainerSizeInfo struct {
	ContainerID   string    `json:"container_id" example:"abc123def456"`
	ContainerName string    `json:"container_name" example:"plex"`
	SizeRw        int64     `json:"size_rw_bytes" example:"104857600"`
	SizeRootFs    int64     `json:"size_root_fs_bytes" example:"1073741824"`
	ImageSize     int64     `json:"image_size_bytes" example:"536870912"`
	SizeDisplay   string    `json:"size_display" example:"1.0 GiB"`
	Timestamp     time.Time `json:"timestamp"`
}

// ContainerUpdatesResult contains update status for multiple containers
type ContainerUpdatesResult struct {
	Containers       []ContainerUpdateInfo `json:"containers"`
	TotalCount       int                   `json:"total_count" example:"10"`
	UpdatesAvailable int                   `json:"updates_available" example:"2"`
	Timestamp        time.Time             `json:"timestamp"`
}

// DockerAggregateStats contains aggregate Docker resource usage statistics
type DockerAggregateStats struct {
	TotalCPUPercent    float64   `json:"total_cpu_percent" example:"12.5"`
	TotalMemoryUsage   uint64    `json:"total_memory_usage_bytes" example:"8589934592"`
	TotalMemoryUsageMB float64   `json:"total_memory_usage_mb" example:"8192.0"`
	TotalMemoryLimit   uint64    `json:"total_memory_limit_bytes" example:"34359738368"`
	MemoryUsagePercent float64   `json:"memory_usage_percent" example:"25.0"`
	RunningContainers  int       `json:"running_containers" example:"10"`
	TotalContainers    int       `json:"total_containers" example:"15"`
	Timestamp          time.Time `json:"timestamp"`
}

// ContainerBulkUpdateResult contains results of updating multiple containers
type ContainerBulkUpdateResult struct {
	Results   []ContainerUpdateResult `json:"results"`
	Succeeded int                     `json:"succeeded" example:"8"`
	Failed    int                     `json:"failed" example:"1"`
	Skipped   int                     `json:"skipped" example:"1"`
	Timestamp time.Time               `json:"timestamp"`
}

// ContainerRemoveRequest is the request body for POST /docker/{id}/remove.
type ContainerRemoveRequest struct {
	// Confirm must be set to true to authorise the destructive remove operation.
	Confirm     bool `json:"confirm"`
	RemoveImage bool `json:"remove_image,omitempty"`
}

// ContainerAutostartRequest is the request body for POST /docker/{id}/autostart.
type ContainerAutostartRequest struct {
	// Enabled controls whether autostart is turned on (true) or off (false).
	Enabled bool `json:"enabled"`
}

// PortConflict reports a host port bound by more than one container.
type PortConflict struct {
	HostPort   int      `json:"host_port"`
	Protocol   string   `json:"protocol"`
	Containers []string `json:"containers"`
}

// ContainerLogs contains log output from a Docker container
type ContainerLogs struct {
	ContainerID   string    `json:"container_id" example:"abc123def456"`
	ContainerName string    `json:"container_name" example:"plex"`
	Logs          string    `json:"logs"`
	LineCount     int       `json:"line_count" example:"100"`
	Since         string    `json:"since,omitempty" example:"2026-02-17T00:00:00Z"`
	Timestamp     time.Time `json:"timestamp"`
}
