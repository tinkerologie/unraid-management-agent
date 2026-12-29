package dto

import "time"

// SystemInfo contains system-level metrics
type SystemInfo struct {
	Hostname     string `json:"hostname" example:"tower"`
	Version      string `json:"version" example:"6.12.6"`
	AgentVersion string `json:"agent_version" example:"2025.12.1"`
	Uptime       int64  `json:"uptime_seconds" example:"86400"`

	// CPU Information

	// CPUUsage is usage since the previous successful collection.
	// The first value after collector start is the average since boot.
	CPUUsage   float64 `json:"cpu_usage_percent" example:"45.2"`
	CPUModel   string  `json:"cpu_model" example:"Intel(R) Core(TM) i7-9700K CPU @ 3.60GHz"`
	CPUCores   int     `json:"cpu_cores" example:"8"`
	CPUThreads int     `json:"cpu_threads" example:"8"`
	CPUMHz     float64 `json:"cpu_mhz" example:"4900.0"`
	// CPUPerCore uses the same snapshot as CPUUsage; first readings and new cores use the average since boot.
	// Zero deltas retain the previous reading and baseline.
	CPUPerCore map[string]float64 `json:"cpu_per_core_usage,omitempty"`
	// CPUBreakdown is the /proc/stat CPU time state breakdown over the same
	// collection window as CPUUsage (omitted when unavailable).
	CPUBreakdown *CPUBreakdown `json:"cpu_breakdown,omitempty"`
	// CPUPackages holds per-socket CPU package power and temperature readings
	// merged from Intel RAPL and hwmon/sensors (omitted when unavailable).
	CPUPackages    []CPUPackageInfo `json:"cpu_packages,omitempty"`
	CPUTemp        float64          `json:"cpu_temp_celsius" example:"45.0"`
	CPUPowerWatts  *float64         `json:"cpu_power_watts,omitempty" example:"65.5"` // CPU package power in watts (only present when Intel RAPL is available)
	DRAMPowerWatts *float64         `json:"dram_power_watts,omitempty" example:"5.2"` // DRAM power in watts (only present when Intel RAPL is available)

	// Memory Information
	RAMUsage   float64 `json:"ram_usage_percent" example:"65.5"`
	RAMTotal   uint64  `json:"ram_total_bytes" example:"34359738368"`
	RAMUsed    uint64  `json:"ram_used_bytes" example:"22548578304"`
	RAMFree    uint64  `json:"ram_free_bytes" example:"11811160064"`
	RAMBuffers uint64  `json:"ram_buffers_bytes" example:"1073741824"`
	RAMCached  uint64  `json:"ram_cached_bytes" example:"8589934592"`

	// Swap Information
	SwapUsage float64 `json:"swap_usage_percent" example:"12.5"`
	SwapTotal uint64  `json:"swap_total_bytes" example:"8589934592"`
	SwapUsed  uint64  `json:"swap_used_bytes" example:"1073741824"`
	SwapFree  uint64  `json:"swap_free_bytes" example:"7516192768"`
	// Swappiness is the kernel vm.swappiness tunable (0-200); -1 means unavailable.
	Swappiness int `json:"swappiness" example:"60"`

	// System Information
	ServerModel     string   `json:"server_model" example:"Supermicro X11SCL-F"`
	BIOSVersion     string   `json:"bios_version" example:"1.4"`
	BIOSDate        string   `json:"bios_date" example:"12/25/2023"`
	MotherboardTemp *float64 `json:"motherboard_temp_celsius" example:"35.0" extensions:"x-nullable"` // Null when not measured.

	// Virtualization Features
	HVMEnabled   bool `json:"hvm_enabled" example:"true"`
	IOMMUEnabled bool `json:"iommu_enabled" example:"true"`

	// Additional System Information
	OpenSSLVersion   string `json:"openssl_version,omitempty" example:"3.0.2"`
	ParityCheckSpeed string `json:"parity_check_speed,omitempty" example:"100 MB/s"`
	KernelVersion    string `json:"kernel_version,omitempty" example:"6.1.64-Unraid"`

	// Boot & Configuration Health (from var.ini; omitted when unavailable)
	SafeMode    *bool  `json:"safe_mode,omitempty" example:"false"`
	StartMode   string `json:"start_mode,omitempty" example:"Normal"`
	ConfigValid *bool  `json:"config_valid,omitempty" example:"true"`
	ConfigError string `json:"config_error,omitempty" example:""`

	// CPU Power State (scaling governor)
	CPUPowerState *CPUPowerState `json:"cpu_power_state,omitempty"`

	// All Temperature Sensors
	Temperatures []TemperatureReading `json:"temperatures,omitempty"`

	// Convenience Memory Fields (MB)
	RAMUsedMB  float64 `json:"ram_used_mb" example:"21504.0"`
	RAMTotalMB float64 `json:"ram_total_mb" example:"32768.0"`

	// Additional Metrics
	Fans      []FanInfo `json:"fans"`
	Timestamp time.Time `json:"timestamp"`

	// SourceStatus is non-nil when the data source is degraded or unavailable.
	SourceStatus *SourceStatus `json:"source_status,omitempty"`
}

// FanInfo contains fan speed information
type FanInfo struct {
	Name string `json:"name" example:"CPU Fan"`
	RPM  int    `json:"rpm" example:"1200"`
	// Source is the lm-sensors chip the fan belongs to (empty for the sysfs fallback).
	Source string `json:"source,omitempty" example:"octo-hid-3-13"`
	// DeviceID is a stable identity of the chip's physical device, set only for
	// USB HID chips (whose lm-sensors name changes on every re-enumeration):
	// the USB serial number, or "usb-<busnum>-<devpath>" when it has none.
	DeviceID string `json:"device_id,omitempty" example:"07274-50017"`
	// Label is the channel's label from lm-sensors (the driver's fanN_label
	// or a sensors.conf `label` override), e.g. "Coolant Flow (rpm)". Empty
	// when the channel has no label beyond its name (e.g. "fan1").
	Label string `json:"label,omitempty" example:"Coolant Flow (rpm)"`
	// Role is "gpu" for a fan on a display-class PCI device (a discrete GPU).
	Role string `json:"role,omitempty" example:"gpu"`
	// PCIID is the full PCI ID of the GPU when Role is "gpu".
	PCIID string `json:"pci_id,omitempty" example:"0000:04:00.0"`
}

// TemperatureReading represents a single temperature sensor reading
type TemperatureReading struct {
	Name       string  `json:"name" example:"coretemp_Core_0"`
	Value      float64 `json:"value_celsius" example:"45.0"`
	SensorType string  `json:"sensor_type" example:"cpu"` // cpu, motherboard, chipset, other
	Source     string  `json:"source" example:"coretemp"` // hwmon chip name
	// DeviceID is a stable identity of the chip's physical device, set only for
	// USB HID chips (whose lm-sensors name changes on every re-enumeration):
	// the USB serial number, or "usb-<busnum>-<devpath>" when it has none.
	DeviceID string `json:"device_id,omitempty" example:"07274-50017"`
}

// CPUPowerState represents the current CPU scaling governor configuration
type CPUPowerState struct {
	Governor           string   `json:"governor" example:"powersave"`
	AvailableGovernors []string `json:"available_governors" example:"performance,powersave"`
	Driver             string   `json:"driver,omitempty" example:"intel_pstate"`
	MinFreqMHz         int      `json:"min_freq_mhz,omitempty" example:"800"`
	MaxFreqMHz         int      `json:"max_freq_mhz,omitempty" example:"4900"`
	CurrentFreqMHz     int      `json:"current_freq_mhz,omitempty" example:"3600"`
}

// CPUBreakdown represents per-state CPU utilization percentages from /proc/stat.
type CPUBreakdown struct {
	User    float64 `json:"user" example:"25.4"`
	Nice    float64 `json:"nice" example:"0.2"`
	System  float64 `json:"system" example:"8.1"`
	Idle    float64 `json:"idle" example:"62.5"`
	IOWait  float64 `json:"iowait" example:"2.3"`
	IRQ     float64 `json:"irq" example:"0.1"`
	SoftIRQ float64 `json:"softirq" example:"1.2"`
	Steal   float64 `json:"steal" example:"0.2"`
	Guest   float64 `json:"guest" example:"0.0"`
}

// CPUPackageInfo represents per-socket CPU package power and temperature telemetry.
type CPUPackageInfo struct {
	ID          int      `json:"id" example:"0"`
	Name        string   `json:"name" example:"package-0"`
	PowerWatts  *float64 `json:"power_watts,omitempty" example:"32.5"`
	TempCelsius *float64 `json:"temp_celsius,omitempty" example:"48.0"`
}

// CPUGovernorRequest is the JSON body for setting the CPU scaling governor.
type CPUGovernorRequest struct {
	Governor string `json:"governor" validate:"required" example:"performance"`
}
