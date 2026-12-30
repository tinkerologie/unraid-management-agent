package mcp

import (
	"context"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// registerDockerBatchUpdateTools registers the selective multi-container update MCP tool.
func (s *Server) registerDockerBatchUpdateTools() {
	addWriteTool(s, &mcp.Tool{
		Name: "update_containers",
		Description: "Update a selected subset of 1-100 Docker containers sequentially with continue-on-error reporting. " +
			"Validates all container references up front, deduplicates repeated entries while preserving order, pulls latest images, " +
			"recreates updated containers (or all requested containers when force=true), and triggers one coalesced Docker and " +
			"update-status refresh on completion. Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainersBatchUpdateArgs) (*mcp.CallToolResult, any, error) {
		if _, err := controllers.ValidateBatchUpdateContainerRefs(args.Containers); err != nil {
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Invalid containers list: %s", msg)), nil, nil
		}
		if !args.Confirm {
			return textResult("Selective container update requires confirm=true. This will pull images and recreate the requested containers."), nil, nil
		}

		clearHTTPWriteDeadline(ctx)
		logger.Info("MCP: update_containers(%d requested containers, force=%v)", len(args.Containers), args.Force)

		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck

		result, err := dockerCtrl.UpdateContainers(ctx, args.Containers, args.Force)
		if result != nil && (result.Succeeded > 0 || result.Failed > 0 || slices.ContainsFunc(result.Results, func(r dto.ContainerUpdateResult) bool {
			return r.Pulled || r.Recreated || r.Updated
		})) {
			if apiServer, ok := s.cacheProvider.(*api.Server); ok {
				apiServer.TriggerDockerRefresh()
				apiServer.TriggerDockerUpdatesRefresh()
			}
		}

		if err != nil {
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to update containers: %s", msg)), nil, nil
		}

		return jsonResult(result)
	})
}
