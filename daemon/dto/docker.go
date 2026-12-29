package dto

import "time"

// Container update status values for ContainerInfo.UpdateStatus.
const (
	UpdateStatusUpToDate  = "up_to_date"
	UpdateStatusAvailable = "update_available"
	UpdateStatusUnknown   = "unknown"
)

// Container management origin values for ContainerInfo.ManagedBy.
const (
	ContainerManagedByDockerMan = "dockerman"
	ContainerManagedByCompose   = "compose"
	ContainerManagedByOther     = "other"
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
	// Compose metadata — populated exclusively from com.docker.compose.* labels.
	ComposeProject     string   `json:"compose_project,omitempty" example:"media"`
	ComposeService     string   `json:"compose_service,omitempty" example:"plex"`
	ComposeWorkingDir  string   `json:"compose_working_dir,omitempty" example:"/boot/config/plugins/compose.manager/projects/media"`
	ComposeConfigFiles []string `json:"compose_config_files,omitempty"`
	// Resource icon — optional Unraid icon metadata; the local icon is served by /docker/{id}/icon.
	ResourceIcon
	// Update status — populated by merging the DockerUpdate collector's cache at read time.
	UpdateStatus    string     `json:"update_status" example:"up_to_date"` // see UpdateStatus* constants
	UpdateAvailable *bool      `json:"update_available,omitempty"`         // null when not yet checked / registry unreachable (field omitted in JSON)
	UpdateChecked   *time.Time `json:"update_checked,omitempty"`
	// Tailscale-in-Docker telemetry — local-only status from Unraid 7.x Tailscale integration (#417).
	TailscaleEnabled bool                      `json:"tailscale_enabled"`
	Tailscale        *ContainerTailscaleStatus `json:"tailscale,omitempty"`
	// Autostart metadata — parsed from Unraid's /var/lib/docker/unraid-autostart file (#416).
	AutoStart      bool `json:"auto_start" example:"true"`
	AutoStartOrder int  `json:"auto_start_order,omitempty" example:"1"`
	AutoStartWait  int  `json:"auto_start_wait,omitempty" example:"15"`
	// Native DockerMan template metadata and management origin (#418).
	ManagedBy    string    `json:"managed_by,omitempty" example:"dockerman"`
	IsOrphaned   bool      `json:"is_orphaned"`
	TemplatePath string    `json:"template_path,omitempty" example:"/boot/config/plugins/dockerMan/templates-user/my-plex.xml"`
	WebUIURL     string    `json:"web_ui_url,omitempty" example:"http://192.168.1.100:32400/web"`
	SupportURL   string    `json:"support_url,omitempty" example:"https://forums.unraid.net/topic/12345"`
	ProjectURL   string    `json:"project_url,omitempty" example:"https://www.plex.tv/"`
	RegistryURL  string    `json:"registry_url,omitempty" example:"https://hub.docker.com/r/plexinc/pms-docker"`
	Shell        string    `json:"shell,omitempty" example:"bash"`
	Timestamp    time.Time `json:"timestamp"`

	SourceStatus *SourceStatus `json:"source_status,omitempty"`
}

// ContainerDetail describes an individual container after resolving its live identity.
type ContainerDetail struct {
	ContainerInfo
	// CatalogLink comes from the native Unraid user template. Omitted means unknown.
	CatalogLink string `json:"catalog_link,omitempty" example:"https://example.com/templates/plex.xml"`
	// Health describes the live runtime health state of the container when inspected.
	Health *ContainerHealthStatus `json:"health,omitempty"`
}

// ContainerNetworkAttachment describes one Docker network endpoint.
type ContainerNetworkAttachment struct {
	Network     string `json:"network" example:"bridge"`
	NetworkID   string `json:"network_id" example:"abc123"`
	IPAddress   string `json:"ip_address" example:"172.17.0.2"`
	IPv6Address string `json:"ipv6_address,omitempty" example:"2001:db8::2"`
	MACAddress  string `json:"mac_address,omitempty" example:"02:42:ac:11:00:02"`
	GwPriority  int    `json:"gw_priority,omitempty" example:"-1"`
}

// ComposeMetadata holds Docker Compose labels for a Compose-managed container.
type ComposeMetadata struct {
	Project     string   `json:"project" example:"media"`
	Service     string   `json:"service,omitempty" example:"plex"`
	WorkingDir  string   `json:"working_dir,omitempty" example:"/boot/config/plugins/compose.manager/projects/media"`
	ConfigFiles []string `json:"config_files,omitempty"`
}

// ComposeProjectSummary aggregates containers belonging to a single Compose project.
type ComposeProjectSummary struct {
	Project      string          `json:"project" example:"media"`
	WorkingDir   string          `json:"working_dir,omitempty"`
	ConfigFiles  []string        `json:"config_files,omitempty"`
	Services     []string        `json:"services"`
	Containers   []ContainerInfo `json:"containers"`
	RunningCount int             `json:"running_count" example:"2"`
	TotalCount   int             `json:"total_count" example:"2"`
}

// ComposeProjectListResponse is returned by list_containers when group_by_compose=true.
type ComposeProjectListResponse struct {
	Projects   []ComposeProjectSummary `json:"projects"`
	Standalone []ContainerInfo         `json:"standalone"`
}

// ComposeProjectsResponse is returned by the list_compose_projects tool.
type ComposeProjectsResponse struct {
	Projects        []ComposeProjectSummary `json:"projects"`
	ProjectCount    int                     `json:"project_count" example:"2"`
	StandaloneCount int                     `json:"standalone_count" example:"3"`
}

// ComposeRecreateResult contains the outcome of a guarded docker compose recreate operation.
type ComposeRecreateResult struct {
	ContainerID    string    `json:"container_id"`
	ContainerName  string    `json:"container_name"`
	NewContainerID string    `json:"new_container_id,omitempty"`
	Project        string    `json:"project"`
	Service        string    `json:"service"`
	WorkingDir     string    `json:"working_dir,omitempty"`
	ConfigFiles    []string  `json:"config_files"`
	Recreated      bool      `json:"recreated"`
	Message        string    `json:"message"`
	Timestamp      time.Time `json:"timestamp"`
}

// ContainerEnvEntry represents a single inspected container environment entry.
// Value is nil when Unset is true (no "=" present in container Env); an empty
// string value (KEY=) has a non-nil pointer to "" so callers can distinguish empty vs unset.
type ContainerEnvEntry struct {
	Key      string  `json:"key"`
	Value    *string `json:"value,omitempty"`
	Unset    bool    `json:"unset,omitempty"`
	Redacted bool    `json:"redacted,omitempty"`
}

// ContainerMountConfig describes an effective mount inspected on a container.
type ContainerMountConfig struct {
	Type        string `json:"type"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source,omitempty"`
	Destination string `json:"destination"`
	Driver      string `json:"driver,omitempty"`
	Mode        string `json:"mode"`
	RW          bool   `json:"rw"`
	Propagation string `json:"propagation,omitempty"`
}

// ContainerNetworkConfig describes an inspected container network attachment.
type ContainerNetworkConfig struct {
	Network     string   `json:"network"`
	NetworkID   string   `json:"network_id"`
	IPAddress   string   `json:"ip_address,omitempty"`
	IPv6Address string   `json:"ipv6_address,omitempty"`
	MACAddress  string   `json:"mac_address,omitempty"`
	Gateway     string   `json:"gateway,omitempty"`
	GwPriority  int      `json:"gw_priority,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
}

// ContainerRestartPolicyConfig describes a container's restart policy.
type ContainerRestartPolicyConfig struct {
	Name              string `json:"name"`
	MaximumRetryCount int    `json:"maximum_retry_count,omitempty"`
}

// ContainerHealthcheckConfig describes a container's configured healthcheck.
type ContainerHealthcheckConfig struct {
	Test          []string `json:"test,omitempty"`
	Interval      string   `json:"interval,omitempty"`
	Timeout       string   `json:"timeout,omitempty"`
	StartPeriod   string   `json:"start_period,omitempty"`
	StartInterval string   `json:"start_interval,omitempty"`
	Retries       int      `json:"retries,omitempty"`
}

// ContainerSecurityConfig describes the live runtime security and filesystem controls
// applied to a Docker container from HostConfig / Config / AppArmorProfile.
type ContainerSecurityConfig struct {
	ReadOnly        bool     `json:"read_only"`
	Privileged      bool     `json:"privileged"`
	User            string   `json:"user"`
	GroupAdd        []string `json:"group_add"`
	CapAdd          []string `json:"cap_add"`
	CapDrop         []string `json:"cap_drop"`
	SecurityOpt     []string `json:"security_opt"`
	NoNewPrivileges bool     `json:"no_new_privileges"`
	Seccomp         string   `json:"seccomp"`
	AppArmor        string   `json:"apparmor"`
}

// ContainerImageInfo describes the resolved image identity and platform of a container.
type ContainerImageInfo struct {
	Ref          string `json:"ref"`
	ImageID      string `json:"image_id,omitempty"`
	Digest       string `json:"digest,omitempty"`
	Architecture string `json:"architecture,omitempty"`
	OS           string `json:"os,omitempty"`
}

// ContainerHealthStatus describes the live runtime health state of a container.
// Status is "starting", "healthy", "unhealthy", or "none" when no healthcheck is active.
type ContainerHealthStatus struct {
	Status        string     `json:"status"`
	FailingStreak int        `json:"failing_streak"`
	LastCheck     *time.Time `json:"last_check,omitempty"`
}

// ContainerConfigInfo holds the live inspected effective configuration of a container.
type ContainerConfigInfo struct {
	ContainerID   string                       `json:"container_id"`
	FullID        string                       `json:"full_id"`
	ContainerName string                       `json:"container_name"`
	Image         string                       `json:"image"`
	ImageInfo     *ContainerImageInfo          `json:"image_info,omitempty"`
	State         string                       `json:"state"`
	Health        ContainerHealthStatus        `json:"health"`
	Security      ContainerSecurityConfig      `json:"security"`
	Env           []ContainerEnvEntry          `json:"env"`
	EnvRedacted   bool                         `json:"env_redacted"`
	Labels        map[string]string            `json:"labels"`
	Cmd           []string                     `json:"cmd"`
	Entrypoint    []string                     `json:"entrypoint"`
	User          string                       `json:"user,omitempty"`
	WorkingDir    string                       `json:"working_dir,omitempty"`
	Mounts        []ContainerMountConfig       `json:"mounts"`
	Networks      []ContainerNetworkConfig     `json:"networks"`
	RestartPolicy ContainerRestartPolicyConfig `json:"restart_policy"`
	Healthcheck   *ContainerHealthcheckConfig  `json:"healthcheck,omitempty"`
	Compose       *ComposeMetadata             `json:"compose,omitempty"`
	Timestamp     time.Time                    `json:"timestamp"`
}

// ContainerNetworkAttachRequest is the request body for POST /docker/{id}/networks/attach.
type ContainerNetworkAttachRequest struct {
	Network    string `json:"network"`
	GwPriority *int   `json:"gw_priority,omitempty"`
	Confirm    bool   `json:"confirm"`
}

// ContainerNetworkAttachResult describes the verified result of attaching a container to a Docker network.
type ContainerNetworkAttachResult struct {
	ContainerID       string    `json:"container_id"`
	ContainerName     string    `json:"container_name"`
	NetworkID         string    `json:"network_id"`
	NetworkName       string    `json:"network_name"`
	IPAddress         string    `json:"ip_address,omitempty"`
	IPv6Address       string    `json:"ipv6_address,omitempty"`
	MACAddress        string    `json:"mac_address,omitempty"`
	GwPriority        int       `json:"gw_priority,omitempty"`
	StartedAt         string    `json:"started_at,omitempty"`
	PreservedNetworks []string  `json:"preserved_networks,omitempty"`
	EngineAPIVersion  string    `json:"engine_api_version,omitempty"`
	Message           string    `json:"message"`
	Timestamp         time.Time `json:"timestamp"`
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
	SizeLog       *int64    `json:"size_log_bytes,omitempty" example:"1048576"`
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
	// WaitSeconds optionally sets the post-start wait delay in seconds (0..3600).
	// When omitted and Enabled is true, any existing wait delay is preserved.
	// Passing 0 explicitly clears the wait delay.
	WaitSeconds *int `json:"wait_seconds,omitempty" example:"15"`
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
	Until         string    `json:"until,omitempty" example:"2026-02-17T01:00:00Z"`
	Contains      string    `json:"contains,omitempty"`
	NextCursor    string    `json:"next_cursor,omitempty"`
	Truncated     bool      `json:"truncated,omitempty"`
	Timestamp     time.Time `json:"timestamp"`
}
