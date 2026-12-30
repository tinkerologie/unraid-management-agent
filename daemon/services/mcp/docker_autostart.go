package mcp

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// registerDockerAutostartTools registers the Docker autostart control tools
// (single-container toggle/wait and atomic batch ordering).
func (s *Server) registerDockerAutostartTools() {
	// Container autostart tool
	addWriteTool(s, &mcp.Tool{
		Name: "set_container_autostart",
		Description: "Enable or disable autostart for a Docker container with an optional post-start wait delay (0-3600 seconds). " +
			"Writes to the Unraid autostart file (/var/lib/docker/unraid-autostart). " +
			"When enabled=true and wait_seconds is omitted, preserves any existing wait delay; passing wait_seconds=0 clears it. " +
			"The change persists across reboots and is reversible.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPSetAutostartArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: set_container_autostart(%s, enabled=%v, wait_set=%v)", args.ContainerID, args.Enabled, args.WaitSeconds != nil)

		if err := controllers.ValidateAutostartWaitSeconds(args.WaitSeconds); err != nil {
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to set autostart for container %q: %s", args.ContainerID, msg)), nil, nil
		}

		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck

		if err := dockerCtrl.SetAutostartWithWait(ctx, args.ContainerID, args.Enabled, args.WaitSeconds); err != nil {
			logger.Error("MCP: set_container_autostart failed: %v", err)
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to set autostart for container %q: %s", args.ContainerID, msg)), nil, nil
		}

		if apiServer, ok := s.cacheProvider.(*api.Server); ok {
			apiServer.TriggerDockerRefresh()
		}

		action := "disabled"
		if args.Enabled {
			action = "enabled"
		}
		if args.Enabled && args.WaitSeconds != nil {
			if *args.WaitSeconds == 0 {
				return textResult(fmt.Sprintf("Autostart %s for container %q (wait delay cleared)", action, args.ContainerID)), nil, nil
			}
			return textResult(fmt.Sprintf("Autostart %s for container %q with wait_seconds=%d", action, args.ContainerID, *args.WaitSeconds)), nil, nil
		}
		return textResult(fmt.Sprintf("Autostart %s for container %q", action, args.ContainerID)), nil, nil
	})

	// Batch ordered Docker autostart configuration tool
	addWriteTool(s, &mcp.Tool{
		Name: "set_docker_autostart_order",
		Description: "Atomically configure Unraid Docker autostart order and per-container wait delays (0-3600 seconds) " +
			"from an ordered list of {id, auto_start, wait_seconds} entries. Validates all entries up front, resolves every " +
			"reference via Docker Engine, writes /var/lib/docker/unraid-autostart in exact requested order (removing the file " +
			"cleanly when zero entries have auto_start=true). The list replaces the whole autostart configuration: include every " +
			"container that must keep autostarting, because unlisted ones are removed and returned in removed. An omitted " +
			"wait_seconds preserves the existing delay; 0 clears it. Does not touch userprefs.cfg, and triggers a Docker refresh.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPSetDockerAutostartOrderArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: set_docker_autostart_order(%d entries)", len(args.Containers))

		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck

		result, err := dockerCtrl.SetAutostartOrder(ctx, args.Containers)
		if err != nil {
			logger.Error("MCP: set_docker_autostart_order failed: %v", err)
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to set Docker autostart order: %s", msg)), nil, nil
		}

		if apiServer, ok := s.cacheProvider.(*api.Server); ok {
			apiServer.TriggerDockerRefresh()
		}

		return jsonResult(result)
	})
}
