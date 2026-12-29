package dto

// ContainerBatchUpdateRequest is the request body for POST /api/v1/docker/update.
type ContainerBatchUpdateRequest struct {
	// Containers is the ordered list of 1..100 container IDs or names to update.
	// Duplicate references are deduplicated while preserving their first-seen order.
	Containers []string `json:"containers"`
	// Force recreates each requested container even if its image did not change.
	Force bool `json:"force,omitempty" example:"false"`
}
