package dto

import "time"

// LogFile represents metadata about a log file
type LogFile struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Size       int64     `json:"size_bytes"`
	ModifiedAt time.Time `json:"modified_at"`
}

// LogFileContent represents the content of a log file with pagination support
type LogFileContent struct {
	Path          string   `json:"path"`
	Content       string   `json:"content"`
	Lines         []string `json:"lines"`
	TotalLines    int      `json:"total_lines"`
	LinesReturned int      `json:"lines_returned"`
	StartLine     int      `json:"start_line"`
	EndLine       int      `json:"end_line"`
}

// LogStreamEvent represents a single log line emitted over an SSE log stream.
type LogStreamEvent struct {
	Line      string `json:"line"`
	Stream    string `json:"stream,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// LogStreamHeartbeat represents a periodic keepalive event on an SSE log stream.
type LogStreamHeartbeat struct {
	Timestamp time.Time `json:"timestamp"`
}

// LogStreamRotated notifies SSE clients that a system log file was truncated or rotated.
type LogStreamRotated struct {
	Filename  string    `json:"filename"`
	Reason    string    `json:"reason"`
	Timestamp time.Time `json:"timestamp"`
}

// LogStreamEOF notifies SSE clients that the underlying log stream ended cleanly.
type LogStreamEOF struct {
	Reason    string    `json:"reason"`
	Timestamp time.Time `json:"timestamp"`
}

// LogStreamError notifies SSE clients of an error encountered after streaming started.
type LogStreamError struct {
	Error     string    `json:"error"`
	Timestamp time.Time `json:"timestamp"`
}
