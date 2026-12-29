package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// SetAssignableDisksProvider injects the provider used to read Unraid's native
// devs.ini and enrich assignable drives with kernel-only lsblk metadata.
func (s *Server) SetAssignableDisksProvider(provider *collectors.AssignableDisksProvider) {
	s.assignableDisksMu.Lock()
	s.assignableDisksProvider = provider
	s.assignableDisksMu.Unlock()
}

// GetAssignableDisksProvider returns the shared assignable-disks provider,
// lazily initializing a single default instance if none is currently set.
func (s *Server) GetAssignableDisksProvider() *collectors.AssignableDisksProvider {
	s.assignableDisksMu.RLock()
	provider := s.assignableDisksProvider
	s.assignableDisksMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.assignableDisksMu.Lock()
	defer s.assignableDisksMu.Unlock()
	if s.assignableDisksProvider == nil {
		s.assignableDisksProvider = collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{})
	}
	return s.assignableDisksProvider
}

// handleAssignableDisks godoc
//
//	@Summary		List assignable disks
//	@Description	Read Unraid's native devs.ini to list unassigned physical drives eligible for array or pool slot assignment, enriched with kernel-only lsblk metadata without waking standby disks
//	@Tags			Disks
//	@Produce		json
//	@Success		200	{object}	dto.AssignableDiskList	"List of assignable disks"
//	@Failure		401	{object}	dto.Response			"Unauthorized"
//	@Failure		500	{object}	dto.Response			"Internal error reading assignable disks"
//	@Failure		503	{object}	dto.Response			"Assignable disks source (devs.ini) unavailable"
//	@Router			/disks/assignable [get]
func (s *Server) handleAssignableDisks(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting assignable disks")

	list, err := s.GetAssignableDisksProvider().List(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Debug("API: GET /disks/assignable canceled by client")
			respondWithError(w, http.StatusRequestTimeout, "Request canceled")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Warning("API: GET /disks/assignable timed out: %v", err)
			respondWithError(w, http.StatusGatewayTimeout, "Request timed out")
			return
		}
		if errors.Is(err, collectors.ErrAssignableDisksUnavailable) {
			respondWithError(w, http.StatusServiceUnavailable, "Assignable disks source unavailable")
			return
		}
		logger.Error("API: Failed to list assignable disks: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to list assignable disks")
		return
	}
	respondJSON(w, http.StatusOK, list)
}
