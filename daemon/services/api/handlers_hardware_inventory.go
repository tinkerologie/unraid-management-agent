package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// SetHardwareInventoryProvider injects the provider used to read host PCI
// (with IOMMU/VFIO status) and USB device inventories from sysfs.
func (s *Server) SetHardwareInventoryProvider(provider *collectors.HardwareInventoryProvider) {
	s.hardwareInventoryMu.Lock()
	s.hardwareInventoryProvider = provider
	s.hardwareInventoryMu.Unlock()
}

// GetHardwareInventoryProvider returns the shared hardware-inventory provider,
// lazily initializing a single default instance if none is currently set.
func (s *Server) GetHardwareInventoryProvider() *collectors.HardwareInventoryProvider {
	s.hardwareInventoryMu.RLock()
	provider := s.hardwareInventoryProvider
	s.hardwareInventoryMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.hardwareInventoryMu.Lock()
	defer s.hardwareInventoryMu.Unlock()
	if s.hardwareInventoryProvider == nil {
		s.hardwareInventoryProvider = collectors.NewHardwareInventoryProvider(collectors.HardwareInventoryOptions{})
	}
	return s.hardwareInventoryProvider
}

// handleHardwarePCI godoc
//
//	@Summary		List host PCI devices
//	@Description	Read host PCI devices directly from sysfs including IOMMU group, active kernel driver, live VFIO binding state, and Unraid vfio-pci.cfg configuration, optionally enriched with lspci friendly names
//	@Tags			Hardware
//	@Produce		json
//	@Param			vfio_only	query		bool				false	"When true, return only VFIO-bound or VFIO-configured PCI devices"
//	@Success		200			{object}	dto.PCIDeviceList	"List of host PCI devices"
//	@Failure		400			{object}	dto.Response		"Invalid vfio_only query parameter"
//	@Failure		401			{object}	dto.Response		"Unauthorized"
//	@Failure		408			{object}	dto.Response		"Request canceled"
//	@Failure		500			{object}	dto.Response		"Internal error reading PCI devices"
//	@Failure		503			{object}	dto.Response		"PCI sysfs inventory source unavailable"
//	@Failure		504			{object}	dto.Response		"Request timed out"
//	@Router			/hardware/pci [get]
func (s *Server) handleHardwarePCI(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting host PCI devices")

	vfioOnly := false
	if raw := r.URL.Query().Get("vfio_only"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			respondWithError(w, http.StatusBadRequest, "vfio_only must be true or false")
			return
		}
		vfioOnly = parsed
	}

	list, err := s.GetHardwareInventoryProvider().ListPCI(r.Context(), vfioOnly)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Debug("API: GET /hardware/pci canceled by client")
			respondWithError(w, http.StatusRequestTimeout, "Request canceled")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Warning("API: GET /hardware/pci timed out: %v", err)
			respondWithError(w, http.StatusGatewayTimeout, "Request timed out")
			return
		}
		if errors.Is(err, collectors.ErrPCIInventoryUnavailable) {
			respondWithError(w, http.StatusServiceUnavailable, "PCI inventory source unavailable")
			return
		}
		logger.Error("API: Failed to list PCI devices: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to list PCI devices")
		return
	}
	respondJSON(w, http.StatusOK, list)
}

// handleHardwareUSB godoc
//
//	@Summary		List host USB devices
//	@Description	Read attached host USB devices directly from sysfs (excluding interface sub-entries and omitting USB serial numbers for privacy), optionally enriched with lsusb descriptions
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.USBDeviceList	"List of attached host USB devices"
//	@Failure		401	{object}	dto.Response		"Unauthorized"
//	@Failure		408	{object}	dto.Response		"Request canceled"
//	@Failure		500	{object}	dto.Response		"Internal error reading USB devices"
//	@Failure		503	{object}	dto.Response		"USB sysfs inventory source unavailable"
//	@Failure		504	{object}	dto.Response		"Request timed out"
//	@Router			/hardware/usb [get]
func (s *Server) handleHardwareUSB(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting host USB devices")

	list, err := s.GetHardwareInventoryProvider().ListUSB(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Debug("API: GET /hardware/usb canceled by client")
			respondWithError(w, http.StatusRequestTimeout, "Request canceled")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Warning("API: GET /hardware/usb timed out: %v", err)
			respondWithError(w, http.StatusGatewayTimeout, "Request timed out")
			return
		}
		if errors.Is(err, collectors.ErrUSBInventoryUnavailable) {
			respondWithError(w, http.StatusServiceUnavailable, "USB inventory source unavailable")
			return
		}
		logger.Error("API: Failed to list USB devices: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to list USB devices")
		return
	}
	respondJSON(w, http.StatusOK, list)
}
