package dto

import (
	"encoding/json"
	"time"
)

// ProcessListOptions controls server-side filtering, sorting, pagination, and
// field projection for process listings.
type ProcessListOptions struct {
	SortBy  string
	Name    string
	Command string
	PID     *int
	User    string
	Offset  int
	Limit   int
	Compact *bool
}

// ProcessInfo contains information about a running process
type ProcessInfo struct {
	PID           int     `json:"pid" example:"1234"`
	User          string  `json:"user" example:"root"`
	CPUPercent    float64 `json:"cpu_percent" example:"5.2"`
	MemoryPercent float64 `json:"memory_percent" example:"2.1"`
	VSZBytes      uint64  `json:"vsz_bytes" example:"1073741824"`
	RSSBytes      uint64  `json:"rss_bytes" example:"536870912"`
	TTY           string  `json:"tty" example:"?"`
	State         string  `json:"state" example:"S"`
	Started       string  `json:"started" example:"Jan01"`
	Time          string  `json:"time" example:"0:05"`
	Command       string  `json:"command" example:"/usr/bin/docker"`

	// DiskReadBytesPerSec is the per-process disk read rate (bytes/sec), populated by
	// the /processes/io endpoint from /proc/<pid>/io. Omitted from the standard process list.
	DiskReadBytesPerSec uint64 `json:"disk_read_bytes_per_sec,omitempty" example:"1048576"`
	// DiskWriteBytesPerSec is the per-process disk write rate (bytes/sec), populated by
	// the /processes/io endpoint from /proc/<pid>/io. Omitted from the standard process list.
	DiskWriteBytesPerSec uint64 `json:"disk_write_bytes_per_sec,omitempty" example:"524288"`

	compact bool
}

// SetCompact toggles compact JSON projection (pid, user, cpu_percent, memory_percent, command).
func (p *ProcessInfo) SetCompact(compact bool) {
	p.compact = compact
}

// MarshalJSON emits the reduced field set when compact mode is active, and the
// full ProcessInfo payload otherwise.
func (p ProcessInfo) MarshalJSON() ([]byte, error) {
	if p.compact {
		return json.Marshal(struct {
			PID           int     `json:"pid"`
			User          string  `json:"user"`
			CPUPercent    float64 `json:"cpu_percent"`
			MemoryPercent float64 `json:"memory_percent"`
			Command       string  `json:"command"`
		}{
			PID:           p.PID,
			User:          p.User,
			CPUPercent:    p.CPUPercent,
			MemoryPercent: p.MemoryPercent,
			Command:       p.Command,
		})
	}
	type processInfoAlias ProcessInfo
	return json.Marshal(processInfoAlias(p))
}

// ProcessList contains the list of running processes
type ProcessList struct {
	Processes  []ProcessInfo `json:"processes"`
	TotalCount int           `json:"total_count" example:"150"`
	Offset     int           `json:"offset,omitempty" example:"0"`
	Limit      int           `json:"limit,omitempty" example:"50"`
	HasMore    bool          `json:"has_more,omitempty" example:"false"`
	Compact    bool          `json:"compact,omitempty" example:"false"`
	Timestamp  time.Time     `json:"timestamp"`
}
