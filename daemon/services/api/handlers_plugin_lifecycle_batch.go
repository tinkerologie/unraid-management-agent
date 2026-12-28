package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// handlePluginUpdateAll godoc
//
//	@Summary		Update all eligible Unraid plugins
//	@Description	Inspect installed plugins and sequentially update all plugins with update_available status in one tracked asynchronous operation, automatically skipping protected plugins, incompatible updates, and validation-failed candidates. Returns 200 OK without starting an operation when zero plugins are eligible. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Plugins
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	dto.PluginUpdateAllResponse			"No eligible plugin updates available"
//	@Success		202	{object}	dto.PluginOperationAccepted			"Batch plugin update operation started"
//	@Failure		401	{object}	dto.PluginOperationErrorResponse	"Verified bearer API token required"
//	@Failure		403	{object}	dto.PluginOperationErrorResponse	"Read-only mode or network write lock active"
//	@Failure		409	{object}	dto.PluginOperationErrorResponse	"Another plugin operation is already in progress"
//	@Router			/plugins/update-all [post]
func (s *Server) handlePluginUpdateAll(w http.ResponseWriter, r *http.Request) {
	if !s.requirePluginLifecycleCredential(w, r) {
		return
	}

	result, err := s.pluginLifecycleService.UpdateAllPlugins(r.Context())
	if err != nil {
		respondPluginLifecycleError(w, err)
		return
	}

	if !result.Started {
		skipped := result.Skipped
		if skipped == nil {
			skipped = []dto.PluginOperationItem{}
		}
		message := "No eligible plugin updates available"
		if len(skipped) > 0 {
			message = fmt.Sprintf("No eligible plugin updates available (%d skipped)", len(skipped))
		}
		respondJSON(w, http.StatusOK, dto.PluginUpdateAllResponse{
			Success:   true,
			Message:   message,
			Updated:   0,
			Skipped:   len(skipped),
			Results:   skipped,
			Timestamp: time.Now(),
		})
		return
	}

	w.Header().Set("Location", "/api/v1/plugins/operations/"+result.Operation.ID)
	respondJSON(w, http.StatusAccepted, dto.PluginOperationAccepted{
		Success:     true,
		OperationID: result.Operation.ID,
		Message:     "Batch plugin update started",
		Operation:   result.Operation,
		Timestamp:   time.Now(),
	})
}
