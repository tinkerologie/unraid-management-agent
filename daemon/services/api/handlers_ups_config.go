package api

import (
	"errors"
	"net/http"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleGetUPSConfig godoc
//
//	@Summary		Get built-in apcupsd UPS configuration
//	@Description	Read Unraid's built-in apcupsd UPS configuration by merging dynamix.apcupsd.cfg, apcupsd.conf, Unraid defaults, and live daemon status
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.UPSConfig	"Built-in apcupsd UPS configuration and live status"
//	@Failure		500	{object}	dto.Response	"Internal error reading UPS configuration"
//	@Failure		503	{object}	dto.Response	"apcupsd configuration unavailable"
//	@Router			/settings/ups [get]
func (s *Server) handleGetUPSConfig(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting apcupsd UPS configuration")

	cfg, err := s.GetUPSConfigController().GetUPSConfig(r.Context())
	if err != nil {
		respondUPSConfigError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, cfg)
}

// handleUpdateUPSConfig godoc
//
//	@Summary		Update built-in apcupsd UPS configuration
//	@Description	Apply a partial persistent update to Unraid's built-in apcupsd configuration (apcupsd.conf, dynamix.apcupsd.cfg, rc.6 killpower hook, and rc.apcupsd service) with automatic transactional rollback on failure
//	@Tags			Configuration
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.UPSConfigUpdateRequest	true	"Partial apcupsd UPS configuration update payload"
//	@Success		200		{object}	dto.UPSConfig				"Updated apcupsd UPS configuration and live status"
//	@Failure		400		{object}	dto.Response				"Invalid request payload or validation failure"
//	@Failure		401		{object}	dto.Response				"Unauthorized"
//	@Failure		403		{object}	dto.Response				"Network writes locked"
//	@Failure		500		{object}	dto.Response				"Failed to apply configuration (includes rollback outcome)"
//	@Failure		503		{object}	dto.Response				"apcupsd configuration or init script unavailable"
//	@Security		BearerAuth
//	@Router			/settings/ups [put]
func (s *Server) handleUpdateUPSConfig(w http.ResponseWriter, r *http.Request) {
	logger.Info("API: Updating apcupsd UPS configuration")

	var req dto.UPSConfigUpdateRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	updated, err := s.GetUPSConfigController().UpdateUPSConfig(r.Context(), &req)
	if err != nil {
		respondUPSConfigError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, updated)
}

func respondUPSConfigError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, controllers.ErrInvalidRequest):
		respondWithError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, controllers.ErrUnavailable):
		respondWithError(w, http.StatusServiceUnavailable, err.Error())
	default:
		logger.Error("API: UPS configuration operation failed: %v", err)
		respondWithError(w, http.StatusInternalServerError, err.Error())
	}
}
