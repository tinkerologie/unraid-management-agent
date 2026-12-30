package api

import (
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleDockerAutostartOrder godoc
//
//	@Summary		Configure Docker autostart order and wait delays
//	@Description	Atomically validate and write Unraid's Docker autostart file (/var/lib/docker/unraid-autostart) in the exact requested order with optional per-container wait delays (0..3600s; an omitted wait_seconds preserves the existing delay). The list replaces the whole autostart configuration: containers it does not name stop autostarting and are returned in removed. Removes the autostart file cleanly when zero entries have auto_start=true. Does not modify WebGUI userprefs.cfg.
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
	if !decodeStrictJSON(w, r, &req) {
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
