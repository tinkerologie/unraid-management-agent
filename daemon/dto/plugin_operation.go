package dto

import "time"

// Plugin lifecycle operation actions.
const (
	PluginOperationActionInstall   = "install"
	PluginOperationActionUpdate    = "update"
	PluginOperationActionUpdateAll = "update_all"
	PluginOperationActionRemove    = "remove"
)

// Plugin lifecycle operation statuses.
const (
	PluginOperationStatusRunning   = "running"
	PluginOperationStatusSucceeded = "succeeded"
	PluginOperationStatusFailed    = "failed"
	PluginOperationStatusCancelled = "cancelled"
)

// Per-plugin outcome statuses for batch plugin update operations.
const (
	PluginBatchItemStatusSucceeded = "succeeded"
	PluginBatchItemStatusFailed    = "failed"
	PluginBatchItemStatusSkipped   = "skipped"
	PluginBatchItemStatusCancelled = "cancelled"
)

// PluginInstallRequest is the request payload for POST /api/v1/plugins/install.
type PluginInstallRequest struct {
	URL    string `json:"url" example:"https://raw.githubusercontent.com/org/repo/main/example.plg"`
	Forced bool   `json:"forced,omitempty" example:"false"`
}

// PluginUpdateRequest is the optional request payload for POST /api/v1/plugins/{name}/update.
type PluginUpdateRequest struct {
	Force bool `json:"force,omitempty" example:"false"`
}

// PluginOperationItem records one plugin's outcome within a batch update_all operation.
type PluginOperationItem struct {
	Name     string `json:"name" example:"example"`
	Filename string `json:"filename,omitempty" example:"example.plg"`
	// Status is one of "succeeded", "failed", "skipped", or "cancelled".
	Status          string `json:"status" example:"succeeded"`
	PreviousVersion string `json:"previous_version,omitempty" example:"2026.01.01"`
	TargetVersion   string `json:"target_version,omitempty" example:"2026.02.01"`
	Reason          string `json:"reason,omitempty"`
	Error           string `json:"error,omitempty"`
}

// PluginOperation represents an asynchronous Unraid .plg plugin lifecycle operation.
type PluginOperation struct {
	ID              string                `json:"id" example:"plgop_0123456789abcdef"`
	Action          string                `json:"action" example:"install"`
	Target          string                `json:"target,omitempty" example:"example"`
	Filename        string                `json:"filename,omitempty" example:"example.plg"`
	URL             string                `json:"url,omitempty" example:"https://raw.githubusercontent.com/org/repo/main/example.plg"`
	Forced          bool                  `json:"forced,omitempty"`
	Status          string                `json:"status" example:"running"`
	Output          []string              `json:"output"`
	OutputTruncated bool                  `json:"output_truncated,omitempty"`
	Error           string                `json:"error,omitempty"`
	Results         []PluginOperationItem `json:"results,omitempty"`
	StartedAt       time.Time             `json:"started_at"`
	UpdatedAt       time.Time             `json:"updated_at"`
	CompletedAt     *time.Time            `json:"completed_at,omitempty"`
}

// Clone returns a deep copy of the operation safe to expose across goroutines.
func (op PluginOperation) Clone() PluginOperation {
	out := op
	if op.Output != nil {
		out.Output = make([]string, len(op.Output))
		copy(out.Output, op.Output)
	} else {
		out.Output = []string{}
	}
	if op.Results != nil {
		out.Results = make([]PluginOperationItem, len(op.Results))
		copy(out.Results, op.Results)
	}
	if op.CompletedAt != nil {
		t := *op.CompletedAt
		out.CompletedAt = &t
	}
	return out
}

// PluginOperationList lists tracked in-memory plugin lifecycle operations.
type PluginOperationList struct {
	Operations []PluginOperation `json:"operations"`
	TotalCount int               `json:"total_count"`
	Timestamp  time.Time         `json:"timestamp"`
}

// PluginOperationAccepted is returned with HTTP 202 Accepted when an async
// plugin lifecycle mutation begins.
type PluginOperationAccepted struct {
	Success     bool            `json:"success" example:"true"`
	OperationID string          `json:"operation_id" example:"plgop_0123456789abcdef"`
	Message     string          `json:"message,omitempty" example:"Plugin install started"`
	Operation   PluginOperation `json:"operation"`
	Timestamp   time.Time       `json:"timestamp"`
}

// PluginOperationErrorResponse is a structured error response for plugin
// lifecycle endpoints, including operation_id when a concurrent mutation conflicts.
type PluginOperationErrorResponse struct {
	Success     bool      `json:"success" example:"false"`
	Code        string    `json:"code,omitempty" example:"operation_in_progress"`
	Message     string    `json:"message" example:"Another plugin operation is already in progress"`
	Error       string    `json:"error,omitempty"`
	OperationID string    `json:"operation_id,omitempty" example:"plgop_0123456789abcdef"`
	Timestamp   time.Time `json:"timestamp"`
}
