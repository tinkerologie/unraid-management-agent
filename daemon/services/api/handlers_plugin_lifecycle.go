package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// PluginLifecycle returns the shared asynchronous plugin lifecycle service.
func (s *Server) PluginLifecycle() *controllers.PluginLifecycleService {
	return s.pluginLifecycleService
}

// SetPluginLifecycleService replaces the plugin lifecycle service before the
// API starts (primarily for tests). Any previously attached service is closed.
func (s *Server) SetPluginLifecycleService(svc *controllers.PluginLifecycleService) {
	if s.pluginLifecycleService != nil && s.pluginLifecycleService != svc {
		s.pluginLifecycleService.Close()
	}
	s.pluginLifecycleService = svc
}

// requirePluginLifecycleCredential enforces ADR 0007 on every plugin lifecycle
// mutation endpoint: read-only mode is refused with 403 and unauthenticated
// requests are rejected with 401 + WWW-Authenticate even when general
// unauthenticated network writes are enabled.
func (s *Server) requirePluginLifecycleCredential(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.ctx.ReadOnly {
		respondJSON(w, http.StatusForbidden, dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "read_only",
			Message:   "Plugin lifecycle mutations are disabled in read-only mode",
			Timestamp: time.Now(),
		})
		return false
	}
	if !hasVerifiedCredential(r.Context()) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="unraid-management-agent"`)
		respondJSON(w, http.StatusUnauthorized, dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "credential_required",
			Message:   "Plugin lifecycle mutations require a verified bearer API token",
			Timestamp: time.Now(),
		})
		return false
	}
	return true
}

// respondPluginLifecycleError maps PluginLifecycleService errors to HTTP status
// codes and structured responses.
func respondPluginLifecycleError(w http.ResponseWriter, err error) {
	resp := dto.PluginOperationErrorResponse{
		Success:   false,
		Message:   err.Error(),
		Error:     err.Error(),
		Timestamp: time.Now(),
	}

	var inProgress *controllers.OperationInProgressError
	if errors.As(err, &inProgress) {
		resp.Code = "operation_in_progress"
		resp.OperationID = inProgress.ActiveOperationID
		respondJSON(w, http.StatusConflict, resp)
		return
	}

	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, controllers.ErrInvalidPluginURL):
		status = http.StatusBadRequest
		resp.Code = "invalid_url"
	case errors.Is(err, controllers.ErrInvalidPluginName):
		status = http.StatusBadRequest
		resp.Code = "invalid_plugin_name"
	case errors.Is(err, controllers.ErrPluginNotFound):
		status = http.StatusNotFound
		resp.Code = "plugin_not_found"
	case errors.Is(err, controllers.ErrOperationNotFound):
		status = http.StatusNotFound
		resp.Code = "operation_not_found"
	case errors.Is(err, controllers.ErrOperationNotRunning):
		status = http.StatusConflict
		resp.Code = "operation_not_running"
	case errors.Is(err, controllers.ErrProtectedPlugin):
		status = http.StatusConflict
		resp.Code = "protected_plugin"
	case errors.Is(err, controllers.ErrPluginAlreadyInstalled):
		status = http.StatusConflict
		resp.Code = "plugin_already_installed"
	case errors.Is(err, controllers.ErrPluginUpdateBlocked):
		status = http.StatusConflict
		resp.Code = "plugin_update_blocked"
	case errors.Is(err, controllers.ErrServiceClosed):
		status = http.StatusServiceUnavailable
		resp.Code = "service_unavailable"
	default:
		resp.Code = "plugin_operation_failed"
	}

	respondJSON(w, status, resp)
}

// handlePluginInstall godoc
//
//	@Summary		Install an Unraid .plg plugin
//	@Description	Validate an HTTPS .plg URL and start an asynchronous plugin installation. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Plugins
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body		dto.PluginInstallRequest			true	"Plugin install request"
//	@Success		202		{object}	dto.PluginOperationAccepted			"Plugin install operation started"
//	@Failure		400		{object}	dto.PluginOperationErrorResponse	"Invalid request or .plg URL"
//	@Failure		401		{object}	dto.PluginOperationErrorResponse	"Verified bearer API token required"
//	@Failure		403		{object}	dto.PluginOperationErrorResponse	"Read-only mode or network write lock active"
//	@Failure		409		{object}	dto.PluginOperationErrorResponse	"Plugin already installed, protected, or another operation is running"
//	@Router			/plugins/install [post]
func (s *Server) handlePluginInstall(w http.ResponseWriter, r *http.Request) {
	if !s.requirePluginLifecycleCredential(w, r) {
		return
	}
	var req dto.PluginInstallRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "invalid_request",
			Message:   "Invalid JSON request body",
			Error:     err.Error(),
			Timestamp: time.Now(),
		})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		respondJSON(w, http.StatusBadRequest, dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "invalid_request",
			Message:   "Request body must contain a single JSON object",
			Timestamp: time.Now(),
		})
		return
	}

	op, err := s.pluginLifecycleService.InstallPlugin(r.Context(), req.URL, req.Forced)
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}

	w.Header().Set("Location", "/api/v1/plugins/operations/"+op.ID)
	respondJSON(w, http.StatusAccepted, dto.PluginOperationAccepted{
		Success:     true,
		OperationID: op.ID,
		Message:     "Plugin install started",
		Operation:   op,
		Timestamp:   time.Now(),
	})
}

// handlePluginOperationsList godoc
//
//	@Summary		List plugin lifecycle operations
//	@Description	Return active and recently completed in-memory plugin lifecycle operations (newest first).
//	@Tags			Plugins
//	@Produce		json
//	@Success		200	{object}	dto.PluginOperationList	"Tracked plugin operations"
//	@Router			/plugins/operations [get]
func (s *Server) handlePluginOperationsList(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, http.StatusOK, s.pluginLifecycleService.ListOperations())
}

// handlePluginOperationGet godoc
//
//	@Summary		Get a plugin lifecycle operation
//	@Description	Return status, timestamps, bounded output lines, and any batch results for one tracked plugin operation.
//	@Tags			Plugins
//	@Produce		json
//	@Param			id	path		string								true	"Plugin operation ID"
//	@Success		200	{object}	dto.PluginOperation					"Plugin operation details"
//	@Failure		404	{object}	dto.PluginOperationErrorResponse	"Operation not found or expired"
//	@Router			/plugins/operations/{id} [get]
func (s *Server) handlePluginOperationGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	op, err := s.pluginLifecycleService.GetOperation(mux.Vars(r)["id"])
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, op)
}

// handlePluginOperationCancel godoc
//
//	@Summary		Cancel a running plugin lifecycle operation
//	@Description	Cancel an active plugin operation and terminate its child process group cleanly. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Plugins
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string								true	"Plugin operation ID"
//	@Success		200	{object}	dto.PluginOperation					"Cancellation requested"
//	@Failure		401	{object}	dto.PluginOperationErrorResponse	"Verified bearer API token required"
//	@Failure		403	{object}	dto.PluginOperationErrorResponse	"Read-only mode or network write lock active"
//	@Failure		404	{object}	dto.PluginOperationErrorResponse	"Operation not found or expired"
//	@Failure		409	{object}	dto.PluginOperationErrorResponse	"Operation is not running"
//	@Router			/plugins/operations/{id}/cancel [post]
func (s *Server) handlePluginOperationCancel(w http.ResponseWriter, r *http.Request) {
	if !s.requirePluginLifecycleCredential(w, r) {
		return
	}
	op, err := s.pluginLifecycleService.CancelOperation(mux.Vars(r)["id"])
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, op)
}
