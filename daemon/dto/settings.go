package dto

import "time"

// DiskSettingsExtended represents extended disk configuration including temperature thresholds
// @Description Extended disk settings with temperature thresholds from Unraid configuration
type DiskSettingsExtended struct {
	// Basic disk settings (from disk.cfg)
	SpindownDelay   int    `json:"spindown_delay_minutes" example:"30"`             // Default spin down delay in minutes
	StartArray      bool   `json:"start_array" example:"true"`                      // Auto start array on boot
	SpinupGroups    bool   `json:"spinup_groups" example:"false"`                   // Enable spinup groups
	ShutdownTimeout int    `json:"shutdown_timeout_seconds,omitempty" example:"90"` // Shutdown timeout in seconds
	DefaultFsType   string `json:"default_filesystem,omitempty" example:"xfs"`      // Default filesystem type

	// Temperature thresholds from dynamix.cfg (Issue #45)
	HDDTempWarning      int `json:"hdd_temp_warning_celsius" example:"45"`     // HDD warning temperature threshold
	HDDTempCritical     int `json:"hdd_temp_critical_celsius" example:"55"`    // HDD critical temperature threshold
	SSDTempWarning      int `json:"ssd_temp_warning_celsius" example:"60"`     // SSD warning temperature threshold
	SSDTempCritical     int `json:"ssd_temp_critical_celsius" example:"70"`    // SSD critical temperature threshold
	WarningUtilization  int `json:"warning_utilization_percent" example:"70"`  // Disk utilization warning threshold
	CriticalUtilization int `json:"critical_utilization_percent" example:"90"` // Disk utilization critical threshold

	// NVME power monitoring setting
	NVMEPowerMonitoring bool `json:"nvme_power_monitoring" example:"false"` // Enable NVME power monitoring

	Timestamp time.Time `json:"timestamp"`
}

// MoverSettings represents mover configuration and status (Issue #48)
// @Description Mover configuration, schedule, and current status
type MoverSettings struct {
	// Mover status
	Active bool `json:"active" example:"false"` // Is mover currently running

	// Mover schedule (cron format)
	Schedule string `json:"schedule" example:"0 12 * * *"` // Mover schedule in cron format

	// Additional mover settings
	Logging    bool `json:"logging" example:"false"`          // Mover logging enabled
	CacheFloor int  `json:"cache_floor_kb" example:"2000000"` // Cache floor in KB

	Timestamp time.Time `json:"timestamp"`
}

// ParitySchedule represents parity check scheduling information (Issue #47)
// @Description Parity check schedule configuration
type ParitySchedule struct {
	// Schedule settings
	Mode       string `json:"mode" example:"manual"`    // Schedule mode: "manual", "disabled", "daily", "weekly", "monthly", "yearly", "custom"
	Day        int    `json:"day" example:"0"`          // Cron day of week (0=Sunday..6=Saturday) for weekly mode
	Hour       int    `json:"hour" example:"0"`         // Hour to run (0-23). dynamix.cfg stores "minute hour"; only the hour part is exposed here — use check_cron for the exact time
	DayOfMonth int    `json:"day_of_month" example:"1"` // Day of month (1-31) for monthly/yearly schedule; 0 when week_of_month or last_day_of_month is set

	// WeekOfMonth is the week selector for weekday-based parity schedules (Issue #281).
	// Values are "W1" (days 1-7), "W2" (8-14), "W3" (15-21), "W4" (22-28),
	// "WL" (last 7 days of month), or "*" (every week in custom mode).
	// Qualifies day and the weekday in check_cron. Omitted when not applicable.
	WeekOfMonth string `json:"week_of_month,omitempty" example:"W2"`

	// LastDayOfMonth is true when a monthly or yearly schedule is set to run on
	// the actual last calendar day of the month (dotm="28-31", Issue #281).
	// When true, day_of_month is 0 and check_cron specifies days 28-31.
	// Omitted for other modes and when false.
	LastDayOfMonth bool `json:"last_day_of_month,omitempty" example:"true"`

	Month      int  `json:"month" example:"1"`          // Month of year (1-12) for yearly schedule (Issue #124)
	Frequency  int  `json:"frequency" example:"1"`      // Frequency multiplier
	Duration   int  `json:"duration_hours" example:"6"` // Max duration in hours (0 = unlimited)
	Cumulative bool `json:"cumulative" example:"true"`  // Resume paused checks
	Correcting bool `json:"correcting" example:"true"`  // Correcting vs non-correcting check

	// Cron is the raw cron expression configured in dynamix.cfg for custom
	// mode (mode "custom"); empty for the other modes (Issue #124).
	Cron string `json:"cron,omitempty" example:"0 3 * * 0"`
	// CheckCron is the authoritative five-field cron spec of the scheduled
	// check entry from parity-check.cron (the line Unraid actually runs), valid
	// for every scheduled mode including custom (Issue #124, #281). The five
	// cron fields give candidate run times; week_of_month or last_day_of_month
	// can restrict actual runs via shell guards.
	CheckCron string `json:"check_cron,omitempty" example:"0 0 1 1 *"`

	// Pause/resume schedule
	PauseHour  int `json:"pause_hour,omitempty" example:"6"`  // Hour to pause (if scheduled)
	ResumeHour int `json:"resume_hour,omitempty" example:"0"` // Hour to resume (if scheduled)

	Timestamp time.Time `json:"timestamp"`
}

// ParityHistoryExtended extends ParityCheckHistory with schedule info
// @Description Parity check history with schedule information
type ParityHistoryExtended struct {
	Schedule  ParitySchedule      `json:"schedule"`
	Records   []ParityCheckRecord `json:"records"`
	Timestamp time.Time           `json:"timestamp"`
}

// ServiceStatus represents Docker/VM service enabled status (Issue #49)
// @Description Docker and VM Manager service enabled status
type ServiceStatus struct {
	DockerEnabled    bool `json:"docker_enabled" example:"true"`      // Docker service enabled
	DockerAutostart  bool `json:"docker_autostart" example:"true"`    // Docker autostart on boot
	VMManagerEnabled bool `json:"vm_manager_enabled" example:"false"` // VM Manager service enabled
	VMAutostart      bool `json:"vm_autostart" example:"false"`       // VM autostart on boot

	Timestamp time.Time `json:"timestamp"`
}

// PluginInfo represents an installed plugin (Issue #52)
// @Description Information about an installed Unraid plugin
type PluginInfo struct {
	Name              string `json:"name" example:"community.applications"`         // Plugin name
	Version           string `json:"version" example:"2025.10.27"`                  // Current installed version
	Author            string `json:"author" example:"Lime Technology"`              // Plugin author
	Enabled           bool   `json:"enabled" example:"true"`                        // Is plugin enabled
	URL               string `json:"url,omitempty" example:"https://..."`           // Plugin URL
	SupportURL        string `json:"support_url,omitempty"`                         // Support forum URL
	Icon              string `json:"icon,omitempty" example:"users"`                // Plugin icon
	UpdateAvailable   bool   `json:"update_available" example:"false"`              // Is update available
	LatestVersion     string `json:"latest_version,omitempty" example:"2025.10.28"` // Latest available version
	UpdateStatus      string `json:"update_status,omitempty" example:"up_to_date"`  // Native Plugin Manager update state
	ValidationMessage string `json:"validation_message,omitempty"`                  // Reason the candidate failed validation
}

// PluginList represents the list of installed plugins
// @Description List of installed Unraid plugins
type PluginList struct {
	Plugins          []PluginInfo `json:"plugins"`
	TotalCount       int          `json:"total_count" example:"18"`
	UpdatesAvailable int          `json:"updates_available" example:"2"`

	Timestamp time.Time `json:"timestamp"`
}

// UpdateStatus represents update availability (Issue #50)
// @Description Unraid OS and plugin update availability
type UpdateStatus struct {
	// Unraid OS update status
	CurrentVersion    string `json:"current_version" example:"7.2.3"`
	LatestVersion     string `json:"latest_version,omitempty" example:"7.2.4"`
	OSUpdateAvailable bool   `json:"os_update_available" example:"false"`

	// Plugin update status
	PluginsWithUpdates []PluginInfo `json:"plugins_with_updates,omitempty"`
	TotalPlugins       int          `json:"total_plugins" example:"18"`
	PluginUpdatesCount int          `json:"plugin_updates_count" example:"2"`

	Timestamp time.Time `json:"timestamp"`
}

// FlashDriveHealth represents USB flash drive health information (Issue #51)
// @Description USB flash boot drive health information
type FlashDriveHealth struct {
	Device string `json:"device" example:"/dev/sda"`         // Device path
	Model  string `json:"model" example:"SanDisk Ultra Fit"` // Device model
	Vendor string `json:"vendor" example:"SanDisk"`          // Device vendor
	GUID   string `json:"guid" example:"0781-5583-..."`      // Flash GUID

	// Size and usage
	SizeBytes    uint64  `json:"size_bytes" example:"30752636928"` // Total size in bytes
	UsedBytes    uint64  `json:"used_bytes" example:"2000000000"`  // Used space in bytes
	FreeBytes    uint64  `json:"free_bytes" example:"28752636928"` // Free space in bytes
	UsagePercent float64 `json:"usage_percent" example:"6.5"`      // Usage percentage

	// SMART status (may be limited for USB)
	SMARTAvailable bool   `json:"smart_available" example:"false"`         // Is SMART data available
	SMARTStatus    string `json:"smart_status,omitempty" example:"PASSED"` // SMART status if available

	Timestamp time.Time `json:"timestamp"`
}

// NetworkServiceInfo represents a single network service status
// @Description Status information for a single network service
type NetworkServiceInfo struct {
	Name        string `json:"name" example:"SMB"`                                   // Service name
	Enabled     bool   `json:"enabled" example:"true"`                               // Is service enabled in configuration
	Running     bool   `json:"running" example:"true"`                               // Is service currently running
	Port        int    `json:"port,omitempty" example:"445"`                         // Primary port (if applicable)
	Description string `json:"description,omitempty" example:"Windows file sharing"` // Service description
}

// NetworkServicesStatus represents the status of all network services
// @Description Status of all Unraid network services (SMB, NFS, FTP, SSH, etc.)
type NetworkServicesStatus struct {
	// File Sharing Services
	SMB NetworkServiceInfo `json:"smb"` // Samba/Windows file sharing
	NFS NetworkServiceInfo `json:"nfs"` // NFS file sharing
	AFP NetworkServiceInfo `json:"afp"` // Apple Filing Protocol (via Avahi)
	FTP NetworkServiceInfo `json:"ftp"` // FTP server

	// Remote Access Services
	SSH    NetworkServiceInfo `json:"ssh"`    // SSH server
	Telnet NetworkServiceInfo `json:"telnet"` // Telnet server

	// Discovery Services
	Avahi   NetworkServiceInfo `json:"avahi"`   // mDNS/DNS-SD service discovery
	NetBIOS NetworkServiceInfo `json:"netbios"` // NetBIOS name service
	WSD     NetworkServiceInfo `json:"wsd"`     // Web Services Discovery

	// VPN Services
	WireGuard NetworkServiceInfo `json:"wireguard"` // WireGuard VPN

	// System Services
	UPNP         NetworkServiceInfo `json:"upnp"`          // UPnP/IGD
	NTP          NetworkServiceInfo `json:"ntp"`           // NTP time sync
	SyslogServer NetworkServiceInfo `json:"syslog_server"` // Syslog remote server

	// Summary
	TotalServices   int `json:"total_services" example:"13"`  // Total services monitored
	EnabledServices int `json:"enabled_services" example:"8"` // Services enabled
	RunningServices int `json:"running_services" example:"6"` // Services currently running

	Timestamp time.Time `json:"timestamp"`
}

// SystemTime represents the server's current time, timezone, and NTP synchronization settings.
// @Description System time, timezone, and NTP synchronization status
type SystemTime struct {
	CurrentTime string    `json:"current_time" example:"2026-04-12T10:30:00Z"` // Current server time in UTC RFC 3339 format
	TimeZone    string    `json:"time_zone" example:"UTC"`                     // Configured Unraid timezone (IANA identifier or "custom")
	UseNTP      bool      `json:"use_ntp" example:"true"`                      // Whether NTP synchronization is enabled
	NTPRunning  bool      `json:"ntp_running" example:"true"`                  // Whether ntpd or chronyd is currently running
	NTPServers  []string  `json:"ntp_servers"`                                 // Configured NTP servers (4 positional slots; "" for unused slots)
	Timestamp   time.Time `json:"timestamp"`
}

// SystemTimeUpdateRequest represents a partial update to persistent system time and NTP configuration.
// @Description Partial update payload for persistent system time and NTP configuration
type SystemTimeUpdateRequest struct {
	TimeZone       *string   `json:"time_zone,omitempty" example:"America/New_York"`           // Target IANA timezone identifier
	UseNTP         *bool     `json:"use_ntp,omitempty" example:"true"`                         // Enable or disable NTP synchronization
	NTPServers     *[]string `json:"ntp_servers,omitempty"`                                    // Up to 4 NTP server hostnames or IP addresses
	ManualDateTime *string   `json:"manual_date_time,omitempty" example:"2026-04-12 10:30:00"` // Manual local date/time (YYYY-MM-DD HH:mm:ss) when use_ntp is false
}

// TimezoneOption represents a single selectable timezone from Unraid's timezone table.
// @Description Selectable Unraid timezone option
type TimezoneOption struct {
	Value string `json:"value" example:"America/New_York"`         // IANA timezone identifier
	Label string `json:"label" example:"(UTC-05:00) Eastern Time"` // Human-readable display label
}

// TimezoneList represents the list of selectable Unraid timezones.
// @Description List of selectable Unraid timezones
type TimezoneList struct {
	Timezones []TimezoneOption `json:"timezones"`
	Count     int              `json:"count" example:"418"`
	Timestamp time.Time        `json:"timestamp"`
}

// SSHSettings represents persistent SSH configuration and runtime daemon status.
// @Description Persistent SSH configuration and runtime sshd status
type SSHSettings struct {
	Enabled   bool      `json:"enabled" example:"true"` // Whether SSH is persistently enabled (USE_SSH="yes")
	Running   bool      `json:"running" example:"true"` // Whether sshd is currently running
	Port      int       `json:"port" example:"22"`      // Configured SSH listening port (PORTSSH, defaults to 22)
	Timestamp time.Time `json:"timestamp"`
}

// SSHSettingsUpdateRequest represents a partial update to persistent SSH configuration.
// @Description Partial update payload for persistent SSH configuration
type SSHSettingsUpdateRequest struct {
	Enabled *bool `json:"enabled,omitempty" example:"true"` // Persistently enable or disable SSH
	Port    *int  `json:"port,omitempty" example:"2222"`    // Target SSH port (1..65535)
}
