package dto

import "time"

const (
	// MinAutostartWaitSeconds is the minimum allowed post-start wait delay in seconds.
	MinAutostartWaitSeconds = 0
	// MaxAutostartWaitSeconds is the maximum allowed post-start wait delay in seconds.
	MaxAutostartWaitSeconds = 3600
)

// DockerAutostartEntry represents one container's desired autostart setting and
// optional post-start wait delay in a batch autostart configuration request.
type DockerAutostartEntry struct {
	ID          string `json:"id" example:"plex" jsonschema:"required,Docker container ID or name"`
	AutoStart   bool   `json:"auto_start" example:"true" jsonschema:"Whether the container should start automatically on boot"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" example:"15" jsonschema:"Optional post-start wait delay in seconds (0-3600); when omitted, an existing wait delay is preserved; 0 clears it"`
}

// DockerAutostartOrderRequest is the request body for PUT /docker/autostart.
// The list replaces the whole autostart configuration: containers it does not
// name no longer start automatically.
type DockerAutostartOrderRequest struct {
	Containers []DockerAutostartEntry `json:"containers"`
}

// DockerAutostartAppliedEntry reports one container entry processed by a batch
// autostart configuration update.
type DockerAutostartAppliedEntry struct {
	ContainerID    string `json:"container_id" example:"abc123def456"`
	ContainerName  string `json:"container_name" example:"plex"`
	AutoStart      bool   `json:"auto_start" example:"true"`
	AutoStartOrder int    `json:"auto_start_order,omitempty" example:"1"`
	AutoStartWait  int    `json:"auto_start_wait,omitempty" example:"15"`
}

// DockerAutostartOrderResult is returned on successful PUT /docker/autostart
// and MCP set_docker_autostart_order calls.
type DockerAutostartOrderResult struct {
	Containers []DockerAutostartAppliedEntry `json:"containers"`
	// Removed names the containers dropped from autostart because the request did not list them.
	Removed      []string  `json:"removed,omitempty" example:"sonarr"`
	EnabledCount int       `json:"enabled_count" example:"2"`
	FileRemoved  bool      `json:"file_removed,omitempty"`
	Message      string    `json:"message" example:"Updated Docker autostart order for 2 enabled container(s)"`
	Timestamp    time.Time `json:"timestamp"`
}
