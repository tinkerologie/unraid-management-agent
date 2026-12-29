// Package dto contains data transfer objects for the MCP (Model Context Protocol) server.
package dto

// MCPEmptyArgs represents tool arguments for tools that require no parameters.
type MCPEmptyArgs struct{}

// MCPPCIArgs represents arguments for host PCI device inventory queries.
type MCPPCIArgs struct {
	VFIOOnly bool `json:"vfio_only,omitempty" jsonschema:"When true, return only VFIO-bound or VFIO-configured PCI devices"`
}

// MCPDiskArgs represents arguments for disk-related tools.
type MCPDiskArgs struct {
	DiskID       string `json:"disk_id,omitempty" jsonschema:"The disk identifier (e.g. disk1, cache, parity)"`
	IncludeSmart bool   `json:"include_smart,omitempty" jsonschema:"Include SMART health data in the response"`
}

// MCPContainerArgs represents arguments for container-related tools.
type MCPContainerArgs struct {
	ContainerID string `json:"container_id" jsonschema:"The Docker container ID or name"`
}

// MCPContainerActionArgs represents arguments for container control actions.
type MCPContainerActionArgs struct {
	ContainerID string `json:"container_id" jsonschema:"The Docker container ID or name"`
	Action      string `json:"action" jsonschema:"The action to perform: start, stop, restart, pause, unpause, or remove"`
	// Confirm must be set to true when action is "remove" — prevents accidental removal.
	Confirm     bool `json:"confirm,omitempty" jsonschema:"Must be set to true to confirm the remove action"`
	RemoveImage bool `json:"remove_image,omitempty" jsonschema:"When true and action is remove, also removes the container image (best-effort)"`
}

// MCPContainerListArgs represents arguments for listing containers.
type MCPContainerListArgs struct {
	State          string `json:"state,omitempty" jsonschema:"Filter containers by state: running, stopped, or all (default: all)"`
	ComposeProject string `json:"compose_project,omitempty" jsonschema:"Filter containers belonging to the exact Docker Compose project name"`
	GroupByCompose bool   `json:"group_by_compose,omitempty" jsonschema:"When true, group containers by Docker Compose project and separate standalone containers"`
}

// MCPContainerConfigArgs represents arguments for get_container_config.
type MCPContainerConfigArgs struct {
	ContainerID    string `json:"container_id" jsonschema:"required,The Docker container ID or name"`
	IncludeSecrets bool   `json:"include_secrets,omitempty" jsonschema:"Set to true to return raw unredacted environment variable values instead of redacting secret-like keys"`
}

// MCPDockerComposeRecreateArgs represents arguments for docker_compose_recreate.
type MCPDockerComposeRecreateArgs struct {
	ContainerID string `json:"container_id" jsonschema:"required,The Docker container ID or name of a Compose-managed container"`
	Confirm     bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm recreating the container from its Compose definition"`
}

// MCPContainerNetworkAttachArgs represents arguments for attach_container_network.
type MCPContainerNetworkAttachArgs struct {
	ContainerID string `json:"container_id" jsonschema:"required,The Docker container ID or name"`
	Network     string `json:"network" jsonschema:"required,The existing Docker network name or ID to attach"`
	GwPriority  *int   `json:"gw_priority,omitempty" jsonschema:"Optional gateway priority (e.g. -1 for secondary networks); nonzero values require Docker Engine API >= 1.48"`
	Confirm     bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm attaching the container to the network"`
}

// MCPSetAutostartArgs represents arguments for the set_container_autostart tool.
type MCPSetAutostartArgs struct {
	ContainerID string `json:"container_id" jsonschema:"The Docker container ID or name"`
	Enabled     bool   `json:"enabled" jsonschema:"Set to true to enable autostart, false to disable"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" jsonschema:"Optional post-start wait delay in seconds (0-3600). When omitted and enabled=true, preserves any existing wait delay; passing 0 explicitly clears the wait delay."`
}

// MCPSetDockerAutostartOrderArgs represents arguments for the set_docker_autostart_order tool.
type MCPSetDockerAutostartOrderArgs struct {
	Containers []DockerAutostartEntry `json:"containers" jsonschema:"required,Ordered list of container autostart entries ({id, auto_start, wait_seconds})"`
}

// MCPVMArgs represents arguments for VM-related tools.
type MCPVMArgs struct {
	VMName string `json:"vm_name" jsonschema:"The virtual machine name"`
}

// MCPVMActionArgs represents arguments for VM control actions.
type MCPVMActionArgs struct {
	VMName  string `json:"vm_name" jsonschema:"The virtual machine name"`
	Action  string `json:"action" jsonschema:"The action to perform: start, stop, restart, pause, resume, hibernate, force-stop, or reset"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"Must be set to true to confirm the reset action"`
}

// MCPVMListArgs represents arguments for listing VMs.
type MCPVMListArgs struct {
	State string `json:"state,omitempty" jsonschema:"Filter VMs by state: running, stopped, or all (default: all)"`
}

// MCPNotificationArgs represents arguments for notification-related tools.
type MCPNotificationArgs struct {
	Type     string `json:"type,omitempty" jsonschema:"Filter notifications by type: alert, warning, normal, or all (default: all)"`
	Archived bool   `json:"archived,omitempty" jsonschema:"Include archived notifications"`
}

// MCPParityCheckArgs represents arguments for parity check operations.
type MCPParityCheckArgs struct {
	Correcting bool `json:"correcting,omitempty" jsonschema:"Whether to perform a correcting parity check (writes corrections)"`
}

// MCPSystemActionArgs represents arguments for system control actions.
type MCPSystemActionArgs struct {
	Confirm bool `json:"confirm" jsonschema:"Must be set to true to confirm the action - prevents accidental execution"`
}

// MCPArrayActionArgs represents arguments for array control actions.
type MCPArrayActionArgs struct {
	Action  string `json:"action" jsonschema:"The action to perform on the array: start or stop"`
	Confirm bool   `json:"confirm" jsonschema:"Must be set to true to confirm the action"`
}

// MCPShareArgs represents arguments for share-related tools.
type MCPShareArgs struct {
	ShareName string `json:"share_name,omitempty" jsonschema:"The name of a specific share to retrieve"`
}

// MCPLogArgs represents arguments for log retrieval tools.
type MCPLogArgs struct {
	LogFile string `json:"log_file,omitempty" jsonschema:"Specific log file to retrieve (e.g. syslog, docker.log)"`
	Lines   int    `json:"lines,omitempty" jsonschema:"Number of recent lines to retrieve (default: 100, max: 1000)"`
}

// MCPZFSPoolArgs represents arguments for ZFS pool operations.
type MCPZFSPoolArgs struct {
	PoolName string `json:"pool_name,omitempty" jsonschema:"The name of a specific ZFS pool"`
}

// MCPUserScriptGetArgs represents arguments for reading a user script's contents and metadata.
type MCPUserScriptGetArgs struct {
	ScriptName string `json:"script_name" jsonschema:"required,The name of the user script to inspect"`
}

// MCPUserScriptArgs represents arguments for user script execution.
type MCPUserScriptArgs struct {
	ScriptName string   `json:"script_name" jsonschema:"The name of the user script to execute"`
	Args       []string `json:"args,omitempty" jsonschema:"Optional ordered positional arguments ($1, $2, ...) passed verbatim without shell interpolation"`
	Confirm    bool     `json:"confirm" jsonschema:"Must be set to true to confirm script execution"`
}

// MCPCollectorArgs represents arguments for collector-related tools.
type MCPCollectorArgs struct {
	CollectorName string `json:"collector_name,omitempty" jsonschema:"The name of a specific collector (e.g. system, docker, vm, array, disk)"`
}

// MCPCollectorControlArgs represents arguments for collector control actions.
type MCPCollectorControlArgs struct {
	CollectorName string `json:"collector_name" jsonschema:"The name of the collector to control"`
	Action        string `json:"action" jsonschema:"The action to perform on the collector: enable or disable"`
}

// MCPCollectorIntervalArgs represents arguments for updating collector intervals.
type MCPCollectorIntervalArgs struct {
	CollectorName string `json:"collector_name" jsonschema:"The name of the collector to update"`
	Interval      int    `json:"interval" jsonschema:"The new collection interval in seconds (5-3600)"`
}

// MCPCreateNotificationArgs represents arguments for creating a notification.
type MCPCreateNotificationArgs struct {
	Title       string `json:"title" jsonschema:"Notification title/event name"`
	Subject     string `json:"subject" jsonschema:"Notification subject line"`
	Description string `json:"description" jsonschema:"Notification description/body text"`
	Importance  string `json:"importance" jsonschema:"Notification importance level: alert, warning, or info"`
	Link        string `json:"link,omitempty" jsonschema:"Optional link URL for the notification"`
}

// MCPNotificationActionArgs represents arguments for notification actions.
type MCPNotificationActionArgs struct {
	NotificationID string `json:"notification_id" jsonschema:"The notification ID (filename)"`
	Action         string `json:"action" jsonschema:"The action to perform: archive, unarchive, or delete"`
	IsArchived     bool   `json:"is_archived,omitempty" jsonschema:"Set to true if the notification is in the archive (for delete action)"`
}

// MCPSettingsArgs represents arguments for settings-related tools.
type MCPSettingsArgs struct {
	Category string `json:"category,omitempty" jsonschema:"Settings category to retrieve: system, docker, vm, or disk"`
}

// MCPSearchArgs represents arguments for search/filter operations.
type MCPSearchArgs struct {
	Query string `json:"query" jsonschema:"Search query or filter text"`
	Type  string `json:"type,omitempty" jsonschema:"Type of items to search: containers, vms, shares, disks, or logs"`
}

// MCPContainerUpdateArgs represents arguments for bulk container update operations.
type MCPContainerUpdateArgs struct {
	ContainerID string `json:"container_id,omitempty" jsonschema:"The Docker container ID or name (omit to check/update all containers)"`
	Force       bool   `json:"force,omitempty" jsonschema:"Force update even if no update is detected"`
	Confirm     bool   `json:"confirm" jsonschema:"Must be set to true to confirm the update operation"`
}

// MCPContainersBatchUpdateArgs represents arguments for selective multi-container update operations.
type MCPContainersBatchUpdateArgs struct {
	Containers []string `json:"containers" jsonschema:"Ordered list of 1-100 Docker container IDs or names to update"`
	Force      bool     `json:"force,omitempty" jsonschema:"Recreate each requested container even if its image did not change"`
	Confirm    bool     `json:"confirm,omitempty" jsonschema:"Must be set to true to confirm the selective batch update operation"`
}

// MCPContainerSingleUpdateArgs represents arguments for updating a single Docker container.
type MCPContainerSingleUpdateArgs struct {
	ContainerID    string `json:"container_id" jsonschema:"The Docker container ID or name"`
	Pull           *bool  `json:"pull,omitempty" jsonschema:"Pull the latest image before checking whether to recreate (default: true)"`
	Recreate       bool   `json:"recreate,omitempty" jsonschema:"Recreate the container even if the image ID did not change"`
	Force          bool   `json:"force,omitempty" jsonschema:"Deprecated alias for recreate=true"`
	DryRun         bool   `json:"dry_run,omitempty" jsonschema:"Inspect and report the planned update decision without pulling or recreating"`
	ExpectedDigest string `json:"expected_digest,omitempty" jsonschema:"Optional expected manifest digest (sha256:...) that the registry reference must resolve to before pulling"`
	Confirm        bool   `json:"confirm,omitempty" jsonschema:"Must be set to true to confirm the update operation (not required when dry_run=true)"`
}

// MCPContainerSizeArgs represents arguments for container size operations.
type MCPContainerSizeArgs struct {
	ContainerID string `json:"container_id" jsonschema:"The Docker container ID or name"`
}

// MCPVMSnapshotArgs represents arguments for VM snapshot operations.
type MCPVMSnapshotArgs struct {
	VMName       string `json:"vm_name" jsonschema:"The virtual machine name"`
	SnapshotName string `json:"snapshot_name,omitempty" jsonschema:"Name for the snapshot (auto-generated if empty)"`
	Description  string `json:"description,omitempty" jsonschema:"Optional description for the snapshot"`
}

// MCPVMSnapshotDeleteArgs represents arguments for deleting a VM snapshot.
type MCPVMSnapshotDeleteArgs struct {
	VMName       string `json:"vm_name" jsonschema:"required,The virtual machine name"`
	SnapshotName string `json:"snapshot_name" jsonschema:"required,Name of the snapshot to delete"`
	Confirm      bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm deletion - this cannot be undone"`
}

// MCPVMCloneArgs represents arguments for VM clone operations.
type MCPVMCloneArgs struct {
	VMName    string `json:"vm_name" jsonschema:"The source virtual machine name to clone"`
	CloneName string `json:"clone_name" jsonschema:"Name for the cloned virtual machine"`
	Confirm   bool   `json:"confirm" jsonschema:"Must be set to true to confirm the clone operation"`
}

// MCPServiceStatusArgs represents arguments for read-only service status queries.
type MCPServiceStatusArgs struct {
	ServiceName string `json:"service_name" jsonschema:"The service name: docker, libvirt, smb, nfs, ftp, sshd, nginx, syslog, ntpd, avahi, or wireguard"`
}

// MCPServiceActionArgs represents arguments for service control actions.
type MCPServiceActionArgs struct {
	ServiceName string `json:"service_name" jsonschema:"The service name: docker, libvirt, smb, nfs, ftp, sshd, nginx, syslog, ntpd, avahi, or wireguard"`
	Action      string `json:"action" jsonschema:"The action to perform: start, stop, or restart"`
	Confirm     bool   `json:"confirm" jsonschema:"Must be set to true to confirm the action"`
}

// MCPProcessListArgs represents arguments for listing processes.
type MCPProcessListArgs struct {
	SortBy  string `json:"sort_by,omitempty" jsonschema:"Sort by: cpu, memory, pid, or name (default: cpu)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum number of processes to return (default: 50, max: 500)"`
	Offset  int    `json:"offset,omitempty" jsonschema:"Zero-based pagination offset into the sorted match set (default: 0)"`
	Name    string `json:"name,omitempty" jsonschema:"Case-insensitive substring filter matched against the process command line"`
	Command string `json:"command,omitempty" jsonschema:"Case-insensitive substring filter matched against the process command line"`
	PID     *int   `json:"pid,omitempty" jsonschema:"Exact process ID filter"`
	User    string `json:"user,omitempty" jsonschema:"Exact username filter"`
	Compact *bool  `json:"compact,omitempty" jsonschema:"Return only pid, user, cpu_percent, memory_percent, and command (defaults to true when any filter is set, false when unfiltered)"`
}

// MCPProcessIOArgs represents arguments for listing top processes by disk I/O.
type MCPProcessIOArgs struct {
	Limit int `json:"limit,omitempty" jsonschema:"Maximum number of processes to return (default: 20, max: 500)"`
}

// MCPContainerLogsArgs represents arguments for retrieving container logs.
type MCPContainerLogsArgs struct {
	ContainerID string `json:"container_id" jsonschema:"The Docker container ID or name"`
	Tail        int    `json:"tail,omitempty" jsonschema:"Number of recent log lines to retrieve in legacy tail mode (default: 100, max: 5000)"`
	Since       string `json:"since,omitempty" jsonschema:"Only return logs since this timestamp (RFC3339/RFC3339Nano format, e.g. 2026-02-17T00:00:00Z)"`
	Until       string `json:"until,omitempty" jsonschema:"Forward window end timestamp (RFC3339/RFC3339Nano); activates deterministic forward-window mode"`
	Contains    string `json:"contains,omitempty" jsonschema:"Case-sensitive substring filter applied server-side in forward-window mode before limit and pagination"`
	Cursor      string `json:"cursor,omitempty" jsonschema:"Opaque pagination cursor returned in next_cursor by a previous forward-window call"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum matching lines to return in forward-window mode (default: 100, max: 5000)"`
	Timestamps  bool   `json:"timestamps,omitempty" jsonschema:"Include timestamps in log output"`
}

// MCPVMSnapshotRestoreArgs represents arguments for restoring a VM snapshot.
type MCPVMSnapshotRestoreArgs struct {
	VMName       string `json:"vm_name" jsonschema:"The virtual machine name"`
	SnapshotName string `json:"snapshot_name" jsonschema:"Name of the snapshot to restore"`
	Confirm      bool   `json:"confirm" jsonschema:"Must be set to true to confirm the restore operation - this will revert the VM to the snapshot state"`
}

// MCPAlertRuleIDArgs represents arguments for operations on a specific alert rule.
type MCPAlertRuleIDArgs struct {
	RuleID string `json:"rule_id" jsonschema:"The unique identifier of the alert rule"`
}

// MCPCreateAlertRuleArgs represents arguments for creating a new alert rule.
type MCPCreateAlertRuleArgs struct {
	ID              string   `json:"id" jsonschema:"Unique identifier for the alert rule (e.g. high-cpu, disk-temp-warn)"`
	Name            string   `json:"name" jsonschema:"Human-readable name for the alert rule"`
	Expression      string   `json:"expression" jsonschema:"expr-lang boolean expression evaluated against system metrics (e.g. CPU > 90, MaxDiskTemp != nil && MaxDiskTemp > 55)"`
	Severity        string   `json:"severity,omitempty" jsonschema:"Alert severity level: info, warning, or critical (default: warning)"`
	DurationSeconds int      `json:"duration_seconds,omitempty" jsonschema:"Seconds the expression must be true before firing (0 = immediate)"`
	CooldownMinutes int      `json:"cooldown_minutes,omitempty" jsonschema:"Minutes between re-fires of the same alert (default: 5)"`
	Channels        []string `json:"channels,omitempty" jsonschema:"Notification channels: shoutrrr URLs or 'unraid' for local notification"`
	Enabled         bool     `json:"enabled,omitempty" jsonschema:"Whether the rule is enabled (default: true when created)"`
}

// MCPDeleteAlertRuleArgs represents arguments for deleting an alert rule.
type MCPDeleteAlertRuleArgs struct {
	RuleID  string `json:"rule_id" jsonschema:"The unique identifier of the alert rule to delete"`
	Confirm bool   `json:"confirm" jsonschema:"Must be set to true to confirm deletion"`
}

// MCPEnableAlertTemplateArgs represents arguments for the enable_alert_template tool.
type MCPEnableAlertTemplateArgs struct {
	TemplateID string   `json:"template_id" jsonschema:"required,template id e.g. tmpl-array-fill"`
	Channels   []string `json:"channels,omitempty" jsonschema:"optional notification channels; defaults to unraid notification"`
}

// MCPHealthCheckIDArgs represents arguments for operations on a specific health check.
type MCPHealthCheckIDArgs struct {
	CheckID string `json:"check_id" jsonschema:"The unique identifier of the health check"`
}

// MCPCreateHealthCheckArgs represents arguments for creating a new health check.
type MCPCreateHealthCheckArgs struct {
	ID              string `json:"id" jsonschema:"Unique identifier for the health check (e.g. plex-http, nginx-tcp)"`
	Name            string `json:"name" jsonschema:"Human-readable name for the health check"`
	Type            string `json:"type" jsonschema:"Probe type: http, tcp, or container"`
	Target          string `json:"target" jsonschema:"Probe target: URL for http, host:port for tcp, container ID/name for container"`
	IntervalSeconds int    `json:"interval_seconds,omitempty" jsonschema:"Check interval in seconds (min 10, default 30)"`
	TimeoutSeconds  int    `json:"timeout_seconds,omitempty" jsonschema:"Probe timeout in seconds (default 5)"`
	SuccessCode     int    `json:"success_code,omitempty" jsonschema:"Expected HTTP status code for http probes (default 200)"`
	OnFail          string `json:"on_fail,omitempty" jsonschema:"Remediation action: notify, restart_container:<id>, or webhook:<url>"`
	Enabled         bool   `json:"enabled,omitempty" jsonschema:"Whether the health check is enabled (default: true when created)"`
}

// MCPDeleteHealthCheckArgs represents arguments for deleting a health check.
type MCPDeleteHealthCheckArgs struct {
	CheckID string `json:"check_id" jsonschema:"The unique identifier of the health check to delete"`
	Confirm bool   `json:"confirm" jsonschema:"Must be set to true to confirm deletion"`
}

// MCPRunHealthCheckArgs represents arguments for manually running a health check.
type MCPRunHealthCheckArgs struct {
	CheckID string `json:"check_id" jsonschema:"The unique identifier of the health check to run"`
}

// MCPFanSpeedArgs represents arguments for setting a fan's PWM speed.
type MCPFanSpeedArgs struct {
	FanID      string `json:"fan_id" jsonschema:"required,The fan device identifier (e.g. hwmon0_fan1)"`
	PWMPercent int    `json:"pwm_percent" jsonschema:"required,Target speed as a percentage (0-100)"`
	Confirm    bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm setting fan speed"`
}

// MCPFanModeArgs represents arguments for setting a fan's control mode.
type MCPFanModeArgs struct {
	FanID   string `json:"fan_id" jsonschema:"required,The fan device identifier (e.g. hwmon0_fan1)"`
	Mode    string `json:"mode" jsonschema:"required,Control mode: automatic or manual"`
	Confirm bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm setting fan mode"`
}

// MCPFanProfileArgs represents arguments for assigning a profile to a fan.
type MCPFanProfileArgs struct {
	FanID              string   `json:"fan_id" jsonschema:"required,The fan device identifier (e.g. hwmon0_fan1)"`
	ProfileName        string   `json:"profile_name" jsonschema:"required,Name of the profile to apply (quiet, balanced, performance, or a custom name)"`
	TempSensorPath     string   `json:"temp_sensor_path,omitempty" jsonschema:"Sysfs path to the temperature sensor to link (e.g. /sys/class/hwmon/hwmon0/temp1_input)"`
	SourceType         string   `json:"source_type,omitempty" jsonschema:"Temperature source type: 'hwmon' (single sensor) or 'drives' (max of selected drives)"`
	DriveIDs           []string `json:"drive_ids,omitempty" jsonschema:"Drive IDs (e.g. disk1, cache) when source_type=drives; engine uses the max temp of active drives"`
	FallbackSensorPath string   `json:"fallback_sensor_path,omitempty" jsonschema:"Hwmon sensor path used when source_type=drives and all selected drives are spun down"`
	Confirm            bool     `json:"confirm" jsonschema:"required,Must be set to true to confirm setting fan profile"`
}

// MCPCreateFanProfileArgs represents arguments for creating a custom fan profile.
type MCPCreateFanProfileArgs struct {
	Name        string `json:"name" jsonschema:"required,Unique profile name (alphanumeric, underscores, hyphens)"`
	Description string `json:"description,omitempty" jsonschema:"Human-readable description of the profile"`
	CurvePoints string `json:"curve_points" jsonschema:"required,JSON array of {temp_celsius, speed_percent} objects defining the fan curve"`
	Confirm     bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm creating fan profile"`
}

// MCPRestoreFanDefaultsArgs represents arguments for restoring fan defaults.
type MCPRestoreFanDefaultsArgs struct {
	Confirm bool `json:"confirm" jsonschema:"required,Must be set to true to confirm restoring all fans to automatic (BIOS-controlled) mode"`
}

// MCPSetCPUGovernorArgs represents arguments for setting the CPU scaling governor.
type MCPSetCPUGovernorArgs struct {
	Governor string `json:"governor" jsonschema:"The CPU scaling governor to set (e.g. performance, powersave, ondemand, conservative, schedutil)"`
	Confirm  bool   `json:"confirm" jsonschema:"Must be set to true to confirm the governor change"`
}

// MCPSetTurboBoostArgs represents arguments for enabling/disabling turbo boost.
type MCPSetTurboBoostArgs struct {
	Enabled bool `json:"enabled" jsonschema:"Set to true to enable turbo boost, false to disable"`
	Confirm bool `json:"confirm" jsonschema:"Must be set to true to confirm the turbo boost change"`
}

// MCPSetDiskCacheArgs represents arguments for setting disk cache parameters.
type MCPSetDiskCacheArgs struct {
	DirtyBackgroundRatio int  `json:"dirty_background_ratio" jsonschema:"Background dirty page writeback threshold (0-100 percent of RAM)"`
	DirtyRatio           int  `json:"dirty_ratio" jsonschema:"Maximum dirty page ratio before forced writeback (0-100 percent of RAM)"`
	DirtyWritebackCenti  int  `json:"dirty_writeback_centisecs" jsonschema:"Interval between writeback daemon wakeups in centiseconds (e.g. 500 = 5 seconds)"`
	DirtyExpireCenti     int  `json:"dirty_expire_centisecs" jsonschema:"Age at which dirty pages are eligible for writeback in centiseconds (e.g. 3000 = 30 seconds)"`
	Confirm              bool `json:"confirm" jsonschema:"Must be set to true to confirm the disk cache change"`
}

// MCPSetInotifyLimitsArgs represents arguments for setting inotify kernel limits.
type MCPSetInotifyLimitsArgs struct {
	MaxUserWatches   int  `json:"max_user_watches" jsonschema:"Maximum number of inotify watches per user (e.g. 524288)"`
	MaxUserInstances int  `json:"max_user_instances" jsonschema:"Maximum number of inotify instances per user (e.g. 512)"`
	MaxQueuedEvents  int  `json:"max_queued_events" jsonschema:"Maximum number of queued inotify events (e.g. 16384)"`
	Confirm          bool `json:"confirm" jsonschema:"Must be set to true to confirm the inotify limits change"`
}

// MCPHealthReportArgs represents arguments for the system_health_report tool.
// When Confirm is false (or Actions is empty) the tool returns a recommend-only report.
// When Confirm is true AND Actions is non-empty the executor runs each listed action.
type MCPHealthReportArgs struct {
	Confirm bool        `json:"confirm,omitempty" jsonschema:"Set to true together with a non-empty actions list to execute remediation actions"`
	Actions []ActionRef `json:"actions,omitempty" jsonschema:"List of recommended actions to execute (from a previous report). Leave empty to receive a report only."`
}

// MCPMetricHistoryArgs represents arguments for the query_metric_history tool.
type MCPMetricHistoryArgs struct {
	Metric string `json:"metric" jsonschema:"required,metric name e.g. cpu_temp,array_used_pct,disk_temp"`
	Entity string `json:"entity,omitempty" jsonschema:"optional entity id e.g. a disk or container id"`
}

// MCPRemoteShareActionArgs represents arguments for mounting/unmounting an
// Unassigned Devices SMB/NFS remote share.
type MCPRemoteShareActionArgs struct {
	Source  string `json:"source" jsonschema:"required,The remote share source as reported in remote_shares: //server/share for SMB or server:/export for NFS"`
	Action  string `json:"action" jsonschema:"required,The action to perform: mount or unmount"`
	Confirm bool   `json:"confirm" jsonschema:"required,Must be set to true to confirm the action"`
}

// MCPRunRunbookArgs represents arguments for the run_runbook tool.
// When Confirm is false the tool is a dry-run: it returns planned steps without executing anything.
// When Confirm is true supported-action steps are executed via the executor.
type MCPRunRunbookArgs struct {
	Name    string   `json:"name" jsonschema:"required,runbook name e.g. restart_unhealthy_containers"`
	Confirm bool     `json:"confirm" jsonschema:"required,Set to true to execute the runbook steps; false returns a dry-run plan only"`
	Targets []string `json:"targets,omitempty" jsonschema:"container IDs for restart_unhealthy_containers; leave empty to auto-resolve from cache"`
}

// MCPToolCatalogItem represents a single tool's metadata and effective policy.
type MCPToolCatalogItem struct {
	Name             string `json:"name"`
	Category         string `json:"category"`
	Description      string `json:"description"`
	ReadOnly         bool   `json:"read_only"`
	Destructive      bool   `json:"destructive"`
	ConfiguredPolicy string `json:"configured_policy"`
	EffectivePolicy  string `json:"effective_policy"`
}

// MCPToolPolicyResponse represents the response payload for GET /api/v1/mcp/tool-policy.
type MCPToolPolicyResponse struct {
	GlobalReadOnly bool                 `json:"global_read_only"`
	Tools          []MCPToolCatalogItem `json:"tools"`
	Policies       map[string]string    `json:"policies"`
}

// MCPToolPolicyUpdateRequest represents the request payload for PUT /api/v1/mcp/tool-policy.
type MCPToolPolicyUpdateRequest struct {
	Policies map[string]string `json:"policies" binding:"required"`
}
