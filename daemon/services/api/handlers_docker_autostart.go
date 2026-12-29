package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleDockerAutostartOrder godoc
//
//	@Summary		Configure Docker autostart order and wait delays
//	@Description	Atomically validate and write Unraid's Docker autostart file (/var/lib/docker/unraid-autostart) in the exact requested order with optional per-container wait delays (0..3600s). Removes the autostart file cleanly when zero entries have auto_start=true. Does not modify WebGUI userprefs.cfg.
//	@Tags			Docker
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.DockerAutostartOrderRequest	true	"Ordered list of container autostart entries"
//	@Success		200		{object}	dto.Response					"Autostart order updated (data contains DockerAutostartOrderResult)"
//	@Failure		400		{object}	dto.Response					"Invalid request body, empty/invalid/duplicate container ref, or wait_seconds out of range"
//	@Failure		404		{object}	dto.Response					"One or more containers not found"
//	@Failure		500		{object}	dto.Response					"Failed to update autostart order"
//	@Router			/docker/autostart [put]
func (s *Server) handleDockerAutostartOrder(w http.ResponseWriter, r *http.Request) {
	var req dto.DockerAutostartOrderRequest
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
	if req.Containers == nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "containers list is required",
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("API: PUT /docker/autostart (%d entries)", len(req.Containers))

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.SetAutostartOrder(r.Context(), req.Containers)
	if err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to update Docker autostart order")
		logger.Error("API: Failed to update Docker autostart order (status=%d): %v", status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	s.TriggerDockerRefresh()
	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   result.Message,
		Data:      result,
		Timestamp: result.Timestamp,
	})
}
