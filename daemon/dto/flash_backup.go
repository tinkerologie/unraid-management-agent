package dto

import "time"

// FlashBackupRequest represents the request payload for POST /api/v1/system/flash/backup.
type FlashBackupRequest struct {
	DestinationDir   string `json:"destination_dir"`
	CompressionLevel *int   `json:"compression_level,omitempty"`
}

// FlashBackupResponse represents metadata returned after atomically saving a flash backup archive.
type FlashBackupResponse struct {
	Filename   string    `json:"filename"`
	Path       string    `json:"path"`
	SizeBytes  int64     `json:"size_bytes"`
	SHA256     string    `json:"sha256"`
	DurationMS int64     `json:"duration_ms"`
	Timestamp  time.Time `json:"timestamp"`
}
