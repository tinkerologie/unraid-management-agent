package dto

import "time"

// PluginUpdateAllResponse is returned with HTTP 200 OK by
// POST /api/v1/plugins/update-all when zero plugins are eligible for update
// and no background operation is started.
type PluginUpdateAllResponse struct {
	Success   bool                  `json:"success" example:"true"`
	Message   string                `json:"message" example:"No eligible plugin updates available"`
	Updated   int                   `json:"updated" example:"0"`
	Skipped   int                   `json:"skipped" example:"0"`
	Results   []PluginOperationItem `json:"results"`
	Timestamp time.Time             `json:"timestamp"`
}
