// Package dto provides data transfer objects for the Unraid Management Agent API.
package dto

import (
	"strings"
	"time"
)

// ArrayStatus contains Unraid array status information
type ArrayStatus struct {
	State               string    `json:"state" example:"Started"`
	UsedPercent         float64   `json:"used_percent" example:"45.5"`
	FreeBytes           uint64    `json:"free_bytes" example:"54975581388800"`
	TotalBytes          uint64    `json:"total_bytes" example:"100862164623360"`
	ParityValid         bool      `json:"parity_valid" example:"true"`
	ParityCheckStatus   string    `json:"parity_check_status" example:"idle"`
	ParityCheckProgress float64   `json:"parity_check_progress" example:"0"`
	NumDisks            int       `json:"num_disks" example:"10"`
	NumDataDisks        int       `json:"num_data_disks" example:"8"`
	NumParityDisks      int       `json:"num_parity_disks" example:"2"`
	NumDisabledDisks    int       `json:"num_disabled_disks" example:"0"`
	NumInvalidDisks     int       `json:"num_invalid_disks" example:"0"`
	NumMissingDisks     int       `json:"num_missing_disks" example:"0"`
	NumNewDisks         int       `json:"num_new_disks" example:"0"`
	NumMountedDisks     int       `json:"num_mounted_disks" example:"8"`
	NumUnmountableDisks int       `json:"num_unmountable_disks" example:"0"`
	FSState             string    `json:"fs_state,omitempty" example:"Started"`
	Timestamp           time.Time `json:"timestamp"`

	// CapacitySampledAt is the timestamp of the last successful capacity probe.
	// It is absent before the first probe and after the array stops.
	CapacitySampledAt *time.Time `json:"capacity_sampled_at,omitempty" example:"2025-11-17T04:39:17Z"`

	// SourceStatus is non-nil when the data source is degraded or unavailable.
	SourceStatus *SourceStatus `json:"source_status,omitempty"`
}

// IsStarted reports whether the array is started. Unraid's mdState is upper
// case ("STARTED"), so compare case-insensitively.
func (a *ArrayStatus) IsStarted() bool {
	return a != nil && strings.EqualFold(a.State, "STARTED")
}
