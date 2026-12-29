package dto

import "time"

// AssignableDisk represents an unassigned physical drive reported by Unraid's
// native devs.ini as eligible for array or pool slot assignment, independent
// of the Unassigned Devices plugin.
type AssignableDisk struct {
	ID               string          `json:"id" example:"WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456"`
	Name             string          `json:"name,omitempty" example:"dev1"`
	Device           string          `json:"device" example:"sde"`
	Model            string          `json:"model,omitempty" example:"WDC WD120EFBX-68B0EN0"`
	SerialNumber     string          `json:"serial_number,omitempty" example:"WD-WMC4N0123456"`
	Size             uint64          `json:"size_bytes" example:"12000138625024"`
	InterfaceType    string          `json:"interface_type,omitempty" example:"sata"`
	BytesPerSector   int             `json:"bytes_per_sector,omitempty" example:"512"`
	FirmwareRevision string          `json:"firmware_revision,omitempty" example:"83.00A83"`
	Partitions       []DiskPartition `json:"partitions,omitempty"`
}

// AssignableDiskList is the response envelope for GET /api/v1/disks/assignable.
type AssignableDiskList struct {
	Disks     []AssignableDisk `json:"disks"`
	Count     int              `json:"count" example:"1"`
	Timestamp time.Time        `json:"timestamp"`
}
