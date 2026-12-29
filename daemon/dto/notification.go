package dto

import "time"

// Notification represents a system notification
type Notification struct {
	ID                 string    `json:"id" example:"notification_1234567890"`
	Title              string    `json:"title,omitempty" example:"Array Started"`
	Subject            string    `json:"subject,omitempty" example:"Array Status"`
	Description        string    `json:"description,omitempty" example:"The array has been successfully started"`
	Importance         string    `json:"importance" example:"info"` // "alert", "warning", "info"
	Link               string    `json:"link,omitempty" example:"/Dashboard"`
	Timestamp          time.Time `json:"timestamp"`
	FormattedTimestamp string    `json:"formatted_timestamp" example:"2025-01-15 10:30:00"`
	Type               string    `json:"type" example:"unread"` // "unread", "archive"
}

// NotificationOverview provides notification counts by type and importance
type NotificationOverview struct {
	Unread  NotificationCounts `json:"unread"`
	Archive NotificationCounts `json:"archive"`
}

// NotificationCounts contains counts by importance level
type NotificationCounts struct {
	Info    int `json:"info" example:"5"`
	Warning int `json:"warning" example:"2"`
	Alert   int `json:"alert" example:"0"`
	Total   int `json:"total" example:"7"`
}

// NotificationList groups notifications with overview
type NotificationList struct {
	Overview      NotificationOverview `json:"overview"`
	Notifications []Notification       `json:"notifications"`
	Timestamp     time.Time            `json:"timestamp"`
}

// NotificationCreateRequest represents a request to create a notification.
type NotificationCreateRequest struct {
	Title       string `json:"title" example:"Array Started"`
	Subject     string `json:"subject,omitempty" example:"Array Status"`
	Description string `json:"description,omitempty" example:"The array has been successfully started"`
	Importance  string `json:"importance,omitempty" example:"info"` // "alert", "warning", "info", "normal"
	Link        string `json:"link,omitempty" example:"/Dashboard"`
	IfUnique    bool   `json:"if_unique,omitempty" example:"false"`
}

// NotificationCreateResponse represents the result of creating a notification.
type NotificationCreateResponse struct {
	Created      bool              `json:"created" example:"true"`
	Deduplicated bool              `json:"deduplicated,omitempty" example:"false"`
	ID           string            `json:"id,omitempty" example:"Array_Started_1751500000.notify"`
	ExistingID   string            `json:"existing_id,omitempty" example:"Array_Started_1751500000.notify"`
	Message      string            `json:"message" example:"Notification created successfully"`
	Snapshot     *NotificationList `json:"-"`
}

// NotificationBulkFilterRequest represents an optional importance filter for bulk operations.
type NotificationBulkFilterRequest struct {
	Importance string `json:"importance,omitempty" example:"info"`
}

// NotificationBulkResponse represents the result of a bulk notification operation or archive purge.
type NotificationBulkResponse struct {
	Message       string               `json:"message" example:"All notifications archived successfully"`
	AffectedCount int                  `json:"affected_count" example:"5"`
	SkippedCount  int                  `json:"skipped_count" example:"0"`
	Overview      NotificationOverview `json:"overview"`
	Timestamp     time.Time            `json:"timestamp"`
	Snapshot      *NotificationList    `json:"-"`
}

// NotificationBatchRequest represents a batch notification archive or unarchive request.
type NotificationBatchRequest struct {
	IDs []string `json:"ids"`
}

// NotificationBatchItemResult represents the per-ID outcome in a batch notification operation.
type NotificationBatchItemResult struct {
	ID      string `json:"id" example:"Array_Started_1751500000.notify"`
	Status  string `json:"status" example:"succeeded"` // "succeeded", "failed", "skipped"
	Message string `json:"message,omitempty" example:"notification not found"`
}

// NotificationBatchResponse represents the aggregate outcome of a batch notification operation.
type NotificationBatchResponse struct {
	Succeeded int                           `json:"succeeded" example:"2"`
	Failed    int                           `json:"failed" example:"1"`
	Skipped   int                           `json:"skipped" example:"0"`
	Results   []NotificationBatchItemResult `json:"results"`
	Overview  NotificationOverview          `json:"overview"`
	Timestamp time.Time                     `json:"timestamp"`
	Snapshot  *NotificationList             `json:"-"`
}

// WarningsAndAlertsResponse represents the deduplicated unread warnings and alerts view.
type WarningsAndAlertsResponse struct {
	Notifications []Notification `json:"notifications"`
	Count         int            `json:"count" example:"3"`
	TotalUnique   int            `json:"total_unique" example:"3"`
	Timestamp     time.Time      `json:"timestamp"`
}
