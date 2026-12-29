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

// SetAssignableDisksProvider sets the assignable-disks provider used by the
// get_assignable_disks MCP tool (primarily for tests).
func (s *Server) SetAssignableDisksProvider(provider *collectors.AssignableDisksProvider) {
	s.assignableDisksMu.Lock()
	s.assignableDisksProvider = provider
	s.assignableDisksMu.Unlock()
}

// GetAssignableDisksProvider returns the shared assignable-disks provider,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetAssignableDisksProvider() *collectors.AssignableDisksProvider {
	s.assignableDisksMu.RLock()
	provider := s.assignableDisksProvider
	s.assignableDisksMu.RUnlock()
	if provider != nil {
		return provider
	}

	s.assignableDisksMu.Lock()
	defer s.assignableDisksMu.Unlock()
	if s.assignableDisksProvider != nil {
		return s.assignableDisksProvider
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiProvider := apiServer.GetAssignableDisksProvider(); apiProvider != nil {
			s.assignableDisksProvider = apiProvider
			return apiProvider
		}
	}
	s.assignableDisksProvider = collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{})
	return s.assignableDisksProvider
}

// registerAssignableDisksTools registers read-only MCP tools for inspecting
// Unraid's native assignable disks (devs.ini). Array slot assignment mutations
// are intentionally excluded from MCP and remain guarded REST-only operations.
func (s *Server) registerAssignableDisksTools() {
	addToolDirect(s, &mcp.Tool{
		Name: "get_assignable_disks",
		Description: "List physical drives reported in Unraid's native devs.ini as unassigned and eligible for array or pool slot assignment, " +
			"enriched with kernel-only lsblk hardware and partition metadata without waking standby disks. " +
			"Works independently of whether the Unassigned Devices plugin is installed.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		list, err := s.GetAssignableDisksProvider().List(ctx)
		if err != nil {
			if errors.Is(err, collectors.ErrAssignableDisksUnavailable) {
				res := textResult("Assignable disks source unavailable (devs.ini not found or unreadable)")
				res.IsError = true
				return res, nil, nil
			}
			logger.Error("MCP: get_assignable_disks failed: %v", err)
			res := textResult("Failed to list assignable disks")
			res.IsError = true
			return res, nil, nil
		}
		return jsonResult(list)
	})
}
