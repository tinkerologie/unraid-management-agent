package dto

import "time"

// BootCandidateDrive represents a non-USB assignable drive evaluated as a
// candidate for Unraid 7.3+ internal boot setup.
type BootCandidateDrive struct {
	ID            string   `json:"id" example:"Samsung_SSD_980_PRO_2TB_S5GXNX0R999999"`
	Name          string   `json:"name,omitempty" example:"dev1"`
	Device        string   `json:"device" example:"nvme1n1"`
	Model         string   `json:"model,omitempty" example:"Samsung SSD 980 PRO 2TB"`
	SerialNumber  string   `json:"serial_number,omitempty" example:"S5GXNX0R999999"`
	SizeBytes     uint64   `json:"size_bytes" example:"2000398934016"`
	InterfaceType string   `json:"interface_type,omitempty" example:"nvme"`
	Eligible      bool     `json:"eligible" example:"true"`
	Warnings      []string `json:"warnings,omitempty"`
}

// SystemBootInfo combines current boot device details with read-only Unraid
// 7.3+ internal-boot eligibility flags, flash-with-internal-boot-setup
// detection, and non-USB candidate drive warnings.
type SystemBootInfo struct {
	// Current boot device fields (matching BootInfo).
	DeviceType   string `json:"device_type" example:"usb"`                 // "usb", "internal", or "unknown"
	Device       string `json:"device,omitempty" example:"sda1"`           // Backing device of the boot partition
	FileSystem   string `json:"filesystem,omitempty" example:"vfat"`       // Boot partition filesystem
	BootPool     string `json:"boot_pool,omitempty" example:"boot"`        // ZFS boot pool name when present
	BootPoolType string `json:"boot_pool_type,omitempty" example:"mirror"` // "single", "mirror" when on a ZFS boot pool

	// Unraid 7.3+ var.ini internal-boot eligibility flags (omitted on older releases).
	BootEligible       *bool    `json:"boot_eligible,omitempty" example:"true"`
	EnableBootTransfer *bool    `json:"enable_boot_transfer,omitempty" example:"true"`
	BootSizeDefaultMiB *int     `json:"boot_size_default_mib,omitempty" example:"16384"`
	ArrayStopped       *bool    `json:"array_stopped,omitempty" example:"false"`
	ReservedNames      []string `json:"reserved_names,omitempty"`

	// True when booted from USB flash while another non-USB disk already carries
	// an internal-boot GPT partition layout.
	BootedFromFlashWithInternalBootSetup bool `json:"booted_from_flash_with_internal_boot_setup" example:"false"`

	// Non-USB assignable candidate drives and aggregated human-readable warnings.
	CandidateDrives []BootCandidateDrive `json:"candidate_drives"`
	DriveWarnings   []string             `json:"drive_warnings,omitempty"`

	Timestamp time.Time `json:"timestamp"`
}
