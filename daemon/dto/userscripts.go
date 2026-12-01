package dto

import "time"

// UserScriptInfo represents metadata about a user script
type UserScriptInfo struct {
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	Path         string    `json:"path"`
	Executable   bool      `json:"executable"`
	LastModified time.Time `json:"last_modified"`
}

// UserScriptDetail contains bounded script contents and metadata for read-only inspection.
type UserScriptDetail struct {
	Name         string     `json:"name"`
	Description  string     `json:"description,omitempty"`
	Path         string     `json:"path"`
	Body         string     `json:"body"`
	Size         int64      `json:"size"`
	SHA256       string     `json:"sha256"`
	Truncated    bool       `json:"truncated,omitempty"`
	Executable   bool       `json:"executable"`
	LastModified time.Time  `json:"last_modified"`
	LastRun      *time.Time `json:"last_run,omitempty"`
}

// UserScriptExecuteRequest represents a request to execute a user script
type UserScriptExecuteRequest struct {
	Background bool     `json:"background"`
	Wait       bool     `json:"wait"`
	Args       []string `json:"args,omitempty"`
}

// UserScriptExecuteResponse represents the response from executing a user script
type UserScriptExecuteResponse struct {
	Success    bool     `json:"success"`
	ScriptName string   `json:"script_name,omitempty"`
	Args       []string `json:"args,omitempty"`
	Message    string   `json:"message"`
	PID        int      `json:"pid,omitempty"`
	ExitCode   *int     `json:"exit_code,omitempty"`
	Output     string   `json:"output,omitempty"`
	Error      string   `json:"error,omitempty"`
}
