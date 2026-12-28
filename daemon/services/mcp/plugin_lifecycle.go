package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// SetPluginLifecycleService wires the asynchronous plugin lifecycle service
// shared by REST and MCP (primarily for tests using MockCacheProvider).
func (s *Server) SetPluginLifecycleService(service *controllers.PluginLifecycleService) {
	s.pluginLifecycleService = service
}

type pluginOperationIDArgs struct {
	ID          string `json:"id,omitempty" jsonschema:"Plugin operation ID (e.g. plgop_...)"`
	OperationID string `json:"operation_id,omitempty" jsonschema:"Alias for id: plugin operation ID (e.g. plgop_...)"`
}

type installPluginArgs struct {
	URL     string `json:"url" jsonschema:"HTTPS URL of the Unraid .plg plugin manifest to install"`
	Forced  bool   `json:"forced,omitempty" jsonschema:"Set true to reinstall an already-installed plugin (protected plugins are still rejected)"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

type updatePluginArgs struct {
	Name    string `json:"name" jsonschema:"Installed plugin manifest name, runtime .plg symlink filename, or stem"`
	Force   bool   `json:"force,omitempty" jsonschema:"Set true to override update_incompatible or validation_failed checks (protected plugins are still rejected)"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

type updateAllPluginsArgs struct {
	Confirm bool `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

type removePluginArgs struct {
	Name    string `json:"name" jsonschema:"Installed plugin manifest name, runtime .plg symlink filename, or stem to remove"`
	Confirm bool   `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

type cancelPluginOperationArgs struct {
	ID          string `json:"id,omitempty" jsonschema:"Running plugin operation ID to cancel (e.g. plgop_...)"`
	OperationID string `json:"operation_id,omitempty" jsonschema:"Alias for id: running plugin operation ID to cancel"`
	Confirm     bool   `json:"confirm,omitempty" jsonschema:"Required when the MCP tool access policy is set to ask"`
}

func (s *Server) registerPluginLifecycleTools() {
	addToolDirect(s, &mcp.Tool{
		Name:        "list_plugin_operations",
		Description: "List active and recently completed in-memory plugin lifecycle operations (newest first).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		return jsonResult(s.pluginLifecycleService.ListOperations())
	})

	addToolDirect(s, &mcp.Tool{
		Name:        "get_plugin_operation",
		Description: "Get status, bounded output lines, timestamps, and any batch results for one tracked plugin lifecycle operation by id or operation_id.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args pluginOperationIDArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		opID, problem := resolvePluginOperationID(args.ID, args.OperationID)
		if problem != nil {
			return pluginLifecycleProblemResult(*problem)
		}
		op, err := s.pluginLifecycleService.GetOperation(opID)
		if err != nil {
			return pluginLifecycleToolError(err)
		}
		return jsonResult(op)
	})

	addPluginLifecycleWriteTool(s, &mcp.Tool{
		Name:        "install_plugin",
		Description: "Validate an HTTPS .plg URL and start an asynchronous Unraid plugin installation. Requires a verified HTTP bearer API token and confirm=true (unless tool policy is allow). Protected plugins are rejected.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, func(ctx context.Context, args installPluginArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		op, err := s.pluginLifecycleService.InstallPlugin(ctx, args.URL, args.Forced)
		if err != nil {
			return pluginLifecycleToolError(err)
		}
		return jsonResult(dto.PluginOperationAccepted{
			Success:     true,
			OperationID: op.ID,
			Message:     "Plugin install started",
			Operation:   op,
			Timestamp:   time.Now(),
		})
	})

	addPluginLifecycleWriteTool(s, &mcp.Tool{
		Name:        "update_plugin",
		Description: "Resolve an installed Unraid user plugin by manifest name, runtime .plg symlink filename, or stem and start an asynchronous update. Refuses incompatible or validation-failed candidates unless force=true. Requires a verified HTTP bearer API token and confirm=true (unless tool policy is allow). Protected plugins are rejected.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, func(ctx context.Context, args updatePluginArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		op, err := s.pluginLifecycleService.UpdatePlugin(ctx, args.Name, args.Force)
		if err != nil {
			return pluginLifecycleToolError(err)
		}
		return jsonResult(dto.PluginOperationAccepted{
			Success:     true,
			OperationID: op.ID,
			Message:     "Plugin update started",
			Operation:   op,
			Timestamp:   time.Now(),
		})
	})

	addPluginLifecycleWriteTool(s, &mcp.Tool{
		Name:        "update_all_plugins",
		Description: "Sequentially update all installed Unraid plugins with update_available status in one tracked asynchronous operation, automatically skipping protected, incompatible, and validation-failed plugins. Returns a synchronous summary without starting an operation when zero plugins are eligible. Requires a verified HTTP bearer API token and confirm=true (unless tool policy is allow).",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, func(ctx context.Context, _ updateAllPluginsArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		result, err := s.pluginLifecycleService.UpdateAllPlugins(ctx)
		if err != nil {
			return pluginLifecycleToolError(err)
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
			return jsonResult(dto.PluginUpdateAllResponse{
				Success:   true,
				Message:   message,
				Updated:   0,
				Skipped:   len(skipped),
				Results:   skipped,
				Timestamp: time.Now(),
			})
		}
		return jsonResult(dto.PluginOperationAccepted{
			Success:     true,
			OperationID: result.Operation.ID,
			Message:     "Batch plugin update started",
			Operation:   result.Operation,
			Timestamp:   time.Now(),
		})
	})

	addPluginLifecycleWriteTool(s, &mcp.Tool{
		Name:        "remove_plugin",
		Description: "Resolve an installed Unraid user plugin by manifest name, runtime .plg symlink filename, or stem and start an asynchronous removal. Requires a verified HTTP bearer API token and confirm=true (unless tool policy is allow). Protected plugins are rejected.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, func(ctx context.Context, args removePluginArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		op, err := s.pluginLifecycleService.RemovePlugin(ctx, args.Name)
		if err != nil {
			return pluginLifecycleToolError(err)
		}
		return jsonResult(dto.PluginOperationAccepted{
			Success:     true,
			OperationID: op.ID,
			Message:     "Plugin removal started",
			Operation:   op,
			Timestamp:   time.Now(),
		})
	})

	addPluginLifecycleWriteTool(s, &mcp.Tool{
		Name:        "cancel_plugin_operation",
		Description: "Cancel a running plugin lifecycle operation by id or operation_id and terminate its child process group cleanly. Requires a verified HTTP bearer API token.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, func(_ context.Context, args cancelPluginOperationArgs) (*mcp.CallToolResult, any, error) {
		if s.pluginLifecycleService == nil {
			return pluginLifecycleToolError(controllers.ErrServiceClosed)
		}
		opID, problem := resolvePluginOperationID(args.ID, args.OperationID)
		if problem != nil {
			return pluginLifecycleProblemResult(*problem)
		}
		op, err := s.pluginLifecycleService.CancelOperation(opID)
		if err != nil {
			return pluginLifecycleToolError(err)
		}
		return jsonResult(op)
	})
}

func resolvePluginOperationID(id, operationID string) (string, *dto.PluginOperationErrorResponse) {
	id = strings.TrimSpace(id)
	operationID = strings.TrimSpace(operationID)
	if id != "" && operationID != "" && id != operationID {
		return "", &dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "invalid_request",
			Message:   "Conflicting 'id' and 'operation_id' arguments provided",
			Timestamp: time.Now(),
		}
	}
	if id != "" {
		return id, nil
	}
	if operationID != "" {
		return operationID, nil
	}
	return "", &dto.PluginOperationErrorResponse{
		Success:   false,
		Code:      "invalid_request",
		Message:   "Plugin operation ID is required (provide 'id' or 'operation_id')",
		Timestamp: time.Now(),
	}
}

func requirePluginLifecycleCredential(req *mcp.CallToolRequest) *dto.PluginOperationErrorResponse {
	if req == nil || req.Extra == nil || req.Extra.Header == nil {
		return &dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "credential_required",
			Message:   "Use Streamable HTTP MCP with a configured bearer API token for plugin lifecycle mutations.",
			Timestamp: time.Now(),
		}
	}
	if !api.HasMCPRequestCredential(req.Extra.TokenInfo) {
		return &dto.PluginOperationErrorResponse{
			Success:   false,
			Code:      "credential_required",
			Message:   "Plugin lifecycle mutations require a verified bearer API token",
			Timestamp: time.Now(),
		}
	}
	return nil
}

// addPluginLifecycleWriteTool registers a plugin lifecycle control tool with
// read-only / policy checks, ADR 0007 verified HTTP credential enforcement,
// and per-tool confirmation gating.
func addPluginLifecycleWriteTool[In any](
	s *Server,
	tool *mcp.Tool,
	handler func(context.Context, In) (*mcp.CallToolResult, any, error),
) {
	destructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
	addToolDirect(s, tool, func(ctx context.Context, req *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		policy := s.effectivePolicy(tool.Name)
		if policy == domain.PolicyReadOnly {
			msg := s.blockedMessage(tool.Name)
			logger.Warning("MCP: blocked plugin lifecycle tool '%s': %s", tool.Name, msg)
			return textResult(msg), nil, nil
		}

		if problem := requirePluginLifecycleCredential(req); problem != nil {
			logger.Warning("MCP: rejected unauthenticated plugin lifecycle tool '%s'", tool.Name)
			return pluginLifecycleProblemResult(*problem)
		}

		var raw json.RawMessage
		if req != nil && req.Params != nil {
			raw = req.Params.Arguments
		}

		switch policy {
		case domain.PolicyAsk:
			if !isConfirmed(raw, &args) {
				return textResult(fmt.Sprintf("Confirmation required: tool '%s' has access policy 'ask'. Set confirm=true to execute.", tool.Name)), nil, nil
			}
			setConfirmField(&args, true)
		case domain.PolicyAllow:
			setConfirmField(&args, true)
		default:
			if destructive && !isConfirmed(raw, &args) {
				return textResult(fmt.Sprintf("Confirmation required: '%s' is a destructive plugin lifecycle operation. Set confirm=true to execute.", tool.Name)), nil, nil
			}
		}

		return handler(ctx, args)
	})
}

func pluginLifecycleToolError(err error) (*mcp.CallToolResult, any, error) {
	resp := dto.PluginOperationErrorResponse{
		Success:   false,
		Message:   err.Error(),
		Error:     err.Error(),
		Timestamp: time.Now(),
	}

	var inProgress *controllers.OperationInProgressError
	if errors.As(err, &inProgress) {
		resp.Code = "operation_in_progress"
		resp.OperationID = inProgress.ActiveOperationID
		return pluginLifecycleProblemResult(resp)
	}

	switch {
	case errors.Is(err, controllers.ErrInvalidPluginURL):
		resp.Code = "invalid_url"
	case errors.Is(err, controllers.ErrInvalidPluginName):
		resp.Code = "invalid_plugin_name"
	case errors.Is(err, controllers.ErrPluginNotFound):
		resp.Code = "plugin_not_found"
	case errors.Is(err, controllers.ErrOperationNotFound):
		resp.Code = "operation_not_found"
	case errors.Is(err, controllers.ErrOperationNotRunning):
		resp.Code = "operation_not_running"
	case errors.Is(err, controllers.ErrProtectedPlugin):
		resp.Code = "protected_plugin"
	case errors.Is(err, controllers.ErrPluginAlreadyInstalled):
		resp.Code = "plugin_already_installed"
	case errors.Is(err, controllers.ErrPluginUpdateBlocked):
		resp.Code = "plugin_update_blocked"
	case errors.Is(err, controllers.ErrServiceClosed):
		resp.Code = "service_unavailable"
	default:
		resp.Code = "plugin_operation_failed"
	}

	return pluginLifecycleProblemResult(resp)
}

func pluginLifecycleProblemResult(resp dto.PluginOperationErrorResponse) (*mcp.CallToolResult, any, error) {
	result, data, marshalErr := jsonResult(resp)
	result.IsError = true
	return result, data, marshalErr
}
