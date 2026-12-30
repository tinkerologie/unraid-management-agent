package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// handlePluginUpdate godoc
//
//	@Summary		Update an installed Unraid .plg plugin
//	@Description	Resolve an installed user plugin by manifest name, runtime .plg symlink filename, or stem and start an asynchronous update. Runs a plugin check first when no newer version is cached; a plugin that is already up to date finishes as succeeded. Protected plugins and plugins with update_incompatible status return 409 Conflict; plugins with validation_failed status return 409 Conflict unless force is true. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Plugins
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			name	path		string								true	"Installed plugin manifest name, .plg filename, or stem"
//	@Param			request	body		dto.PluginUpdateRequest				false	"Optional plugin update options"
//	@Success		202		{object}	dto.PluginOperationAccepted			"Plugin update operation started"
//	@Failure		400		{object}	dto.PluginOperationErrorResponse	"Invalid plugin name or malformed JSON body"
//	@Failure		401		{object}	dto.PluginOperationErrorResponse	"Verified bearer API token required"
//	@Failure		403		{object}	dto.PluginOperationErrorResponse	"Read-only mode or network write lock active"
//	@Failure		404		{object}	dto.PluginOperationErrorResponse	"Installed plugin not found"
//	@Failure		409		{object}	dto.PluginOperationErrorResponse	"Protected plugin, blocked update status, or another operation is running"
//	@Router			/plugins/{name}/update [post]
func (s *Server) handlePluginUpdate(w http.ResponseWriter, r *http.Request) {
	if !s.requirePluginLifecycleCredential(w, r) {
		return
	}

	var req dto.PluginUpdateRequest
	if r.Body != nil && r.Body != http.NoBody {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			respondJSON(w, http.StatusBadRequest, dto.PluginOperationErrorResponse{
				Success:   false,
				Code:      "invalid_request",
				Message:   "Invalid JSON request body",
				Error:     err.Error(),
				Timestamp: time.Now(),
			})
			return
		} else if err == nil {
			if err := dec.Decode(&struct{}{}); err != io.EOF {
				respondJSON(w, http.StatusBadRequest, dto.PluginOperationErrorResponse{
					Success:   false,
					Code:      "invalid_request",
					Message:   "Request body must contain a single JSON object",
					Timestamp: time.Now(),
				})
				return
			}
		}
	}

	op, err := s.pluginLifecycleService.UpdatePlugin(r.Context(), mux.Vars(r)["name"], req.Force)
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}

	w.Header().Set("Location", "/api/v1/plugins/operations/"+op.ID)
	respondJSON(w, http.StatusAccepted, dto.PluginOperationAccepted{
		Success:     true,
		OperationID: op.ID,
		Message:     "Plugin update started",
		Operation:   op,
		Timestamp:   time.Now(),
	})
}

// handlePluginRemove godoc
//
//	@Summary		Remove an installed Unraid .plg plugin
//	@Description	Resolve an installed user plugin by manifest name, runtime .plg symlink filename, or stem and start an asynchronous removal, which cannot be cancelled once it is running. Protected plugins return 409 Conflict directing the operator to Unraid's Plugin Manager. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Plugins
//	@Produce		json
//	@Security		BearerAuth
//	@Param			name	path		string								true	"Installed plugin manifest name, .plg filename, or stem"
//	@Success		202		{object}	dto.PluginOperationAccepted			"Plugin removal operation started"
//	@Failure		400		{object}	dto.PluginOperationErrorResponse	"Invalid plugin name"
//	@Failure		401		{object}	dto.PluginOperationErrorResponse	"Verified bearer API token required"
//	@Failure		403		{object}	dto.PluginOperationErrorResponse	"Read-only mode or network write lock active"
//	@Failure		404		{object}	dto.PluginOperationErrorResponse	"Installed plugin not found"
//	@Failure		409		{object}	dto.PluginOperationErrorResponse	"Protected plugin or another operation is running"
//	@Router			/plugins/{name} [delete]
func (s *Server) handlePluginRemove(w http.ResponseWriter, r *http.Request) {
	if !s.requirePluginLifecycleCredential(w, r) {
		return
	}

	op, err := s.pluginLifecycleService.RemovePlugin(r.Context(), mux.Vars(r)["name"])
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}

	w.Header().Set("Location", "/api/v1/plugins/operations/"+op.ID)
	respondJSON(w, http.StatusAccepted, dto.PluginOperationAccepted{
		Success:     true,
		OperationID: op.ID,
		Message:     "Plugin removal started",
		Operation:   op,
		Timestamp:   time.Now(),
	})
}
