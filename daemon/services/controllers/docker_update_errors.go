package controllers

import (
	"errors"
	"net/http"
)

// DockerUpdateError represents a stage-classified error returned from container
// update operations so HTTP and MCP layers can expose controlled status codes
// and non-sensitive diagnostic messages.
type DockerUpdateError struct {
	Stage         string
	StatusCode    int
	PublicMessage string
	Err           error
}

// Error returns the underlying error message or the public message if none.
func (e *DockerUpdateError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.PublicMessage
}

// Unwrap returns the wrapped error.
func (e *DockerUpdateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// HTTPStatusCode extracts the stage-based HTTP status code for an update error,
// defaulting to 500 Internal Server Error for unclassified errors.
func HTTPStatusCode(err error) int {
	var updateErr *DockerUpdateError
	if errors.As(err, &updateErr) && updateErr.StatusCode >= 400 && updateErr.StatusCode < 600 {
		return updateErr.StatusCode
	}
	return http.StatusInternalServerError
}

// PublicUpdateErrorMessage returns a safe, controlled message suitable for API
// responses without exposing internal or sensitive details.
func PublicUpdateErrorMessage(err error, fallback string) string {
	var updateErr *DockerUpdateError
	if errors.As(err, &updateErr) && updateErr.PublicMessage != "" {
		return updateErr.PublicMessage
	}
	return fallback
}
