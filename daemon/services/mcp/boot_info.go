package mcp

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// SetBootInfoProvider sets the boot-info provider used by the get_boot_info
// MCP tool (primarily for tests).
func (s *Server) SetBootInfoProvider(provider *collectors.BootInfoProvider) {
	s.bootInfoMu.Lock()
	s.bootInfoProvider = provider
	s.bootInfoMu.Unlock()
}

// GetBootInfoProvider returns the shared system boot-info provider, lazily
// initializing a single instance if none is currently set.
func (s *Server) GetBootInfoProvider() *collectors.BootInfoProvider {
	s.bootInfoMu.RLock()
	provider := s.bootInfoProvider
	s.bootInfoMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.bootInfoMu.Lock()
	defer s.bootInfoMu.Unlock()
	if s.bootInfoProvider != nil {
		return s.bootInfoProvider
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiProvider := apiServer.GetBootInfoProvider(); apiProvider != nil {
			s.bootInfoProvider = apiProvider
			return apiProvider
		}
	}
	s.bootInfoProvider = collectors.NewBootInfoProvider(collectors.BootInfoOptions{})
	return s.bootInfoProvider
}

// registerBootInfoTools registers the read-only get_boot_info MCP tool for
// inspecting current boot device state, Unraid 7.3+ internal-boot eligibility
// flags, and candidate drive warnings.
func (s *Server) registerBootInfoTools() {
	addToolDirect(s, &mcp.Tool{
		Name: "get_boot_info",
		Description: "Get read-only system boot device details, Unraid 7.3+ internal-boot eligibility flags from var.ini, " +
			"flash-with-internal-boot-setup detection, and non-USB assignable candidate drive warnings. " +
			"Degrades gracefully on older Unraid releases without internal-boot keys.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		info, err := s.GetBootInfoProvider().Get(ctx)
		if err != nil {
			logger.Error("MCP: get_boot_info failed: %v", err)
			res := textResult("Failed to read system boot information")
			res.IsError = true
			return res, nil, nil
		}
		return jsonResult(info)
	})
}
