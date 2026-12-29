package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const maxStrictJSONBodyBytes int64 = 1 << 20 // 1 MiB

// decodeStrictJSON decodes a single bounded JSON value from r.Body into dst,
// disallowing unknown fields and trailing data. On failure it writes a 400
// Bad Request (or 413 Request Entity Too Large when the body exceeds the size
// cap) JSON response and returns false.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r == nil || r.Body == nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: request body is empty",
			Timestamp: time.Now(),
		})
		return false
	}

	limited := http.MaxBytesReader(w, r.Body, maxStrictJSONBodyBytes)
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			respondJSON(w, http.StatusRequestEntityTooLarge, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Request body too large: exceeds %d bytes", maxBytesErr.Limit),
				Timestamp: time.Now(),
			})
			return false
		}
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return false
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			respondJSON(w, http.StatusRequestEntityTooLarge, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Request body too large: exceeds %d bytes", maxBytesErr.Limit),
				Timestamp: time.Now(),
			})
			return false
		}
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return false
	}

	return true
}
