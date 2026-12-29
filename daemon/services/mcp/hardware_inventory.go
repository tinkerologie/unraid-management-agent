package mcp

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// SetHardwareInventoryProvider sets the hardware-inventory provider used by the
// get_pci_devices and get_usb_devices MCP tools (primarily for tests).
func (s *Server) SetHardwareInventoryProvider(provider *collectors.HardwareInventoryProvider) {
	s.hardwareInventoryMu.Lock()
	s.hardwareInventoryProvider = provider
	s.hardwareInventoryMu.Unlock()
}

// GetHardwareInventoryProvider returns the shared hardware-inventory provider,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetHardwareInventoryProvider() *collectors.HardwareInventoryProvider {
	s.hardwareInventoryMu.RLock()
	provider := s.hardwareInventoryProvider
	s.hardwareInventoryMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.hardwareInventoryMu.Lock()
	defer s.hardwareInventoryMu.Unlock()
	if s.hardwareInventoryProvider != nil {
		return s.hardwareInventoryProvider
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiProvider := apiServer.GetHardwareInventoryProvider(); apiProvider != nil {
			s.hardwareInventoryProvider = apiProvider
			return apiProvider
		}
	}
	s.hardwareInventoryProvider = collectors.NewHardwareInventoryProvider(collectors.HardwareInventoryOptions{})
	return s.hardwareInventoryProvider
}

// registerHardwareInventoryTools registers read-only MCP tools for inspecting
// host PCI devices (including IOMMU groups and VFIO passthrough status) and
// privacy-safe host USB devices directly from sysfs.
func (s *Server) registerHardwareInventoryTools() {
	addToolDirect(s, &mcp.Tool{
		Name: "get_pci_devices",
		Description: "List host PCI devices read directly from sysfs including IOMMU group, active kernel driver, " +
			"live VFIO binding status (vfio-pci), and Unraid vfio-pci.cfg configuration, optionally enriched with lspci friendly names. " +
			"Set vfio_only=true to return only VFIO-bound or VFIO-configured devices.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPPCIArgs) (*mcp.CallToolResult, any, error) {
		list, err := s.GetHardwareInventoryProvider().ListPCI(ctx, args.VFIOOnly)
		if err != nil {
			if errors.Is(err, collectors.ErrPCIInventoryUnavailable) {
				res := textResult("PCI inventory source unavailable")
				res.IsError = true
				return res, nil, nil
			}
			logger.Error("MCP: get_pci_devices failed: %v", err)
			res := textResult("Failed to list PCI devices")
			res.IsError = true
			return res, nil, nil
		}
		return jsonResult(list)
	})

	addToolDirect(s, &mcp.Tool{
		Name: "get_usb_devices",
		Description: "List attached host USB devices read directly from sysfs (excluding interface sub-entries), " +
			"optionally enriched with lsusb descriptions. USB serial numbers are excluded for privacy.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		list, err := s.GetHardwareInventoryProvider().ListUSB(ctx)
		if err != nil {
			if errors.Is(err, collectors.ErrUSBInventoryUnavailable) {
				res := textResult("USB inventory source unavailable")
				res.IsError = true
				return res, nil, nil
			}
			logger.Error("MCP: get_usb_devices failed: %v", err)
			res := textResult("Failed to list USB devices")
			res.IsError = true
			return res, nil, nil
		}
		return jsonResult(list)
	})
}
