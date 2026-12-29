package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// SetBootInfoProvider injects the on-demand provider used to read current boot
// device details, Unraid 7.3+ internal-boot var.ini flags, and candidate drive
// warnings.
func (s *Server) SetBootInfoProvider(provider *collectors.BootInfoProvider) {
	s.bootInfoMu.Lock()
	s.bootInfoProvider = provider
	s.bootInfoMu.Unlock()
}

// GetBootInfoProvider returns the shared system boot info provider, lazily
// initializing a single default instance if none is currently set.
func (s *Server) GetBootInfoProvider() *collectors.BootInfoProvider {
	s.bootInfoMu.RLock()
	provider := s.bootInfoProvider
	s.bootInfoMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.bootInfoMu.Lock()
	defer s.bootInfoMu.Unlock()
	if s.bootInfoProvider == nil {
		s.bootInfoProvider = collectors.NewBootInfoProvider(collectors.BootInfoOptions{})
	}
	return s.bootInfoProvider
}

// handleSystemBoot godoc
//
//	@Summary		Get system boot and internal-boot eligibility info
//	@Description	Read current boot device details, Unraid 7.3+ internal-boot eligibility flags from var.ini, flash-with-internal-boot-setup detection, and non-USB assignable candidate drive warnings. Strictly read-only and degrades gracefully on older Unraid releases.
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.SystemBootInfo	"System boot and internal-boot eligibility information"
//	@Failure		401	{object}	dto.Response		"Unauthorized"
//	@Failure		408	{object}	dto.Response		"Request canceled"
//	@Failure		500	{object}	dto.Response		"Internal error reading system boot information"
//	@Failure		504	{object}	dto.Response		"Request timed out"
//	@Router			/system/boot [get]
func (s *Server) handleSystemBoot(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting system boot info")

	info, err := s.GetBootInfoProvider().Get(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Debug("API: GET /system/boot canceled by client")
			respondWithError(w, http.StatusRequestTimeout, "Request canceled")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Warning("API: GET /system/boot timed out: %v", err)
			respondWithError(w, http.StatusGatewayTimeout, "Request timed out")
			return
		}
		logger.Error("API: Failed to read system boot info: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to read system boot information")
		return
	}
	respondJSON(w, http.StatusOK, info)
}
