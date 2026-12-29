package api

import (
	"errors"
	"net/http"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleGetSystemTime godoc
//
//	@Summary		Get system time and NTP configuration
//	@Description	Read current UTC time, configured Unraid timezone, NTP enabled/running state, and four positional NTP server slots
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.SystemTime	"System time and NTP settings"
//	@Failure		503	{object}	dto.Response	"System time state unavailable"
//	@Router			/settings/time [get]
func (s *Server) handleGetSystemTime(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting system time settings")

	ctrl := s.getOrDefaultSystemSettingsController()
	status, err := ctrl.GetSystemTime(r.Context())
	if err != nil {
		respondSystemSettingsError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, status)
}

// handleListTimezones godoc
//
//	@Summary		List selectable Unraid timezones
//	@Description	Parse Unraid's system timezone table into IANA identifiers and display labels
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.TimezoneList	"Selectable Unraid timezones"
//	@Failure		503	{object}	dto.Response		"Timezone table unavailable"
//	@Router			/settings/timezones [get]
func (s *Server) handleListTimezones(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Listing selectable Unraid timezones")

	ctrl := s.getOrDefaultSystemSettingsController()
	list, err := ctrl.ListTimezones(r.Context())
	if err != nil {
		respondSystemSettingsError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, list)
}

// handleUpdateSystemTime godoc
//
//	@Summary		Update persistent system time and NTP configuration
//	@Description	Apply a partial persistent update to timezone, NTP synchronization, NTP server slots, or manual date/time via emhttpd
//	@Tags			Configuration
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.SystemTimeUpdateRequest	true	"Partial system time update payload"
//	@Success		200		{object}	dto.SystemTime				"Updated system time and NTP settings"
//	@Failure		400		{object}	dto.Response				"Invalid request payload"
//	@Failure		401		{object}	dto.Response				"Unauthorized"
//	@Failure		403		{object}	dto.Response				"Network writes locked"
//	@Failure		502		{object}	dto.Response				"emhttpd rejected or failed to confirm update"
//	@Failure		503		{object}	dto.Response				"emhttpd or runtime state unavailable"
//	@Security		BearerAuth
//	@Router			/settings/time [put]
func (s *Server) handleUpdateSystemTime(w http.ResponseWriter, r *http.Request) {
	logger.Info("API: Updating persistent system time settings")

	var req dto.SystemTimeUpdateRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	ctrl := s.getOrDefaultSystemSettingsController()
	updated, err := ctrl.UpdateSystemTime(r.Context(), &req)
	if err != nil {
		respondSystemSettingsError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, updated)
}

// handleGetSSHSettings godoc
//
//	@Summary		Get persistent SSH configuration
//	@Description	Read persistent SSH enabled state, configured port, and live sshd daemon status from runtime state with boot config fallback
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.SSHSettings	"Persistent SSH configuration and sshd status"
//	@Failure		503	{object}	dto.Response	"SSH configuration unavailable"
//	@Router			/settings/ssh [get]
func (s *Server) handleGetSSHSettings(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting persistent SSH settings")

	ctrl := s.getOrDefaultSystemSettingsController()
	status, err := ctrl.GetSSHSettings(r.Context())
	if err != nil {
		respondSystemSettingsError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, status)
}

// handleUpdateSSHSettings godoc
//
//	@Summary		Update persistent SSH configuration
//	@Description	Apply a partial persistent update to SSH enabled state or listening port via emhttpd while preserving Management Access settings
//	@Tags			Configuration
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.SSHSettingsUpdateRequest	true	"Partial SSH configuration update payload"
//	@Success		200		{object}	dto.SSHSettings					"Updated SSH configuration and sshd status"
//	@Failure		400		{object}	dto.Response					"Invalid request payload"
//	@Failure		401		{object}	dto.Response					"Unauthorized"
//	@Failure		403		{object}	dto.Response					"Network writes locked"
//	@Failure		409		{object}	dto.Response					"SSH port collides with active Management Access or Management Agent port"
//	@Failure		502		{object}	dto.Response					"emhttpd rejected or failed to confirm update"
//	@Failure		503		{object}	dto.Response					"emhttpd or Management Access runtime baseline unavailable"
//	@Security		BearerAuth
//	@Router			/settings/ssh [put]
func (s *Server) handleUpdateSSHSettings(w http.ResponseWriter, r *http.Request) {
	logger.Info("API: Updating persistent SSH settings")

	var req dto.SSHSettingsUpdateRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	ctrl := s.getOrDefaultSystemSettingsController()
	updated, err := ctrl.UpdateSSHSettings(r.Context(), &req)
	if err != nil {
		respondSystemSettingsError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, updated)
}

func (s *Server) getOrDefaultSystemSettingsController() *controllers.SystemSettingsController {
	if s.systemSettingsController != nil {
		return s.systemSettingsController
	}
	port := 0
	if s.ctx != nil {
		port = s.ctx.Port
	}
	return controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		AgentPort:         port,
		OnSettingsUpdated: s.refreshNetworkServicesCache,
	})
}

func respondSystemSettingsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, controllers.ErrInvalidRequest):
		respondWithError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, controllers.ErrConflict):
		respondWithError(w, http.StatusConflict, err.Error())
	case errors.Is(err, controllers.ErrUnavailable):
		respondWithError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, controllers.ErrUpstream):
		respondWithError(w, http.StatusBadGateway, err.Error())
	default:
		logger.Error("API: System settings operation failed: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Internal system settings error")
	}
}
