package dto

import "time"

// ArraySlotAssignRequest represents a request to assign an assignable disk
// from devs.ini to a canonical Unraid array slot (such as disk1, parity, or parity2).
type ArraySlotAssignRequest struct {
	DiskID      string `json:"disk_id" example:"WDC_WD120EFBX-68B0EN0_WD-ABC123"`
	Force       bool   `json:"force,omitempty" example:"false"`
	AllowParity bool   `json:"allow_parity,omitempty" example:"false"`
}

// ArraySlotUnassignRequest represents an optional request payload when
// clearing a canonical Unraid array slot.
type ArraySlotUnassignRequest struct {
	AllowParity bool `json:"allow_parity,omitempty" example:"false"`
}

// ArraySlotAssignmentResponse reports the verified state of an array slot
// after emhttpd applies an assignment or unassignment.
type ArraySlotAssignmentResponse struct {
	Slot      string    `json:"slot" example:"disk1"`
	Idx       int       `json:"idx" example:"1"`
	Role      string    `json:"role" example:"data"`
	DiskID    string    `json:"disk_id" example:"WDC_WD120EFBX-68B0EN0_WD-ABC123"`
	Device    string    `json:"device" example:"sde"`
	Timestamp time.Time `json:"timestamp"`
}
