package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const maxStrictJSONBodyBytes = 1 << 20 // 1 MiB

// decodeStrictJSON decodes a single bounded JSON value from r.Body into dst,
// disallowing unknown fields and trailing data. On failure it writes a 400
// Bad Request JSON response and returns false.
func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r == nil || r.Body == nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: request body is empty",
			Timestamp: time.Now(),
		})
		return false
	}

	dec := json.NewDecoder(io.LimitReader(r.Body, maxStrictJSONBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return false
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return false
	}

	return true
}
