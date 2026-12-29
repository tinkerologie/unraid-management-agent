package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleDockerBatchUpdate godoc
//
//	@Summary		Update a selected subset of containers
//	@Description	Validate 1-100 container references up front, deduplicate repeated entries while preserving order, clear HTTP read/write deadlines for long image pulls, and sequentially update each container with continue-on-error semantics. Triggers one coalesced Docker and update-status refresh at completion.
//	@Tags			Docker
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.ContainerBatchUpdateRequest	true	"Selected containers to update and optional force flag"
//	@Success		200		{object}	dto.ContainerBulkUpdateResult	"Selective batch update results"
//	@Failure		400		{object}	dto.Response					"Invalid JSON body, empty or >100 container list, or invalid container reference"
//	@Failure		401		{object}	dto.Response					"Unauthorized"
//	@Failure		403		{object}	dto.Response					"Write access disabled by network write lock"
//	@Failure		500		{object}	dto.Response					"Failed to update containers"
//	@Router			/docker/update [post]
func (s *Server) handleDockerBatchUpdate(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	var req dto.ContainerBatchUpdateRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return
	}

	if _, err := controllers.ValidateBatchUpdateContainerRefs(req.Containers); err != nil {
		respondJSON(w, controllers.HTTPStatusCode(err), dto.Response{
			Success:   false,
			Message:   controllers.PublicUpdateErrorMessage(err, "Invalid containers list"),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("API: POST /docker/update (%d requested containers, force=%v)", len(req.Containers), req.Force)

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.UpdateContainers(r.Context(), req.Containers, req.Force)
	if err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to update containers")
		logger.Error("API: Failed to batch update containers (status=%d): %v", status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	if result != nil && (result.Succeeded > 0 || slices.ContainsFunc(result.Results, func(r dto.ContainerUpdateResult) bool {
		return r.Pulled || r.Recreated || r.Updated
	})) {
		s.TriggerDockerRefresh()
		s.TriggerDockerUpdatesRefresh()
	}

	respondJSON(w, http.StatusOK, result)
}
