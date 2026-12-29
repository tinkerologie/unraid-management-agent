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

// SetSystemSettingsController sets the system settings controller used by
// persistent System Time, Timezone, and SSH MCP tools (primarily for tests).
func (s *Server) SetSystemSettingsController(ctrl *controllers.SystemSettingsController) {
	s.systemSettingsMu.Lock()
	s.systemSettingsController = ctrl
	s.systemSettingsMu.Unlock()
}

// GetSystemSettingsController returns the shared system settings controller,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetSystemSettingsController() *controllers.SystemSettingsController {
	s.systemSettingsMu.RLock()
	ctrl := s.systemSettingsController
	s.systemSettingsMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.systemSettingsMu.Lock()
	defer s.systemSettingsMu.Unlock()
	if s.systemSettingsController != nil {
		return s.systemSettingsController
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiCtrl := apiServer.GetSystemSettingsController(); apiCtrl != nil {
			s.systemSettingsController = apiCtrl
			return apiCtrl
		}
	}
	port := 0
	if s.ctx != nil {
		port = s.ctx.Port
	}
	s.systemSettingsController = controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		AgentPort: port,
	})
	return s.systemSettingsController
}

type updateSystemTimeArgs struct {
	TimeZone       *string  `json:"time_zone,omitempty" jsonschema:"Target IANA timezone identifier (from list_timezones)"`
	UseNTP         *bool    `json:"use_ntp,omitempty" jsonschema:"Enable or disable NTP time synchronization"`
	NTPServers     []string `json:"ntp_servers,omitempty" jsonschema:"Up to 4 NTP server hostnames or IP addresses (empty array resets to pool.ntp.org when NTP is enabled)"`
	ManualDateTime *string  `json:"manual_date_time,omitempty" jsonschema:"Manual local date/time (YYYY-MM-DD HH:mm:ss) when use_ntp is false"`
	Confirm        bool     `json:"confirm,omitempty" jsonschema:"Required to execute this change (must be true unless tool policy is allow)"`
}

type updateSSHSettingsArgs struct {
	Enabled *bool `json:"enabled,omitempty" jsonschema:"Persistently enable or disable the SSH server"`
	Port    *int  `json:"port,omitempty" jsonschema:"Target SSH listening port (1-65535)"`
	Confirm bool  `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

func (s *Server) getOrDefaultSystemSettingsController() *controllers.SystemSettingsController {
	return s.GetSystemSettingsController()
}

func systemSettingsErrorResult(prefix string, err error) (*mcp.CallToolResult, any, error) {
	res := textResult(fmt.Sprintf("%s: %v", prefix, err))
	res.IsError = true
	return res, nil, nil
}

// registerSystemSettingsTools registers persistent System Time, Timezone, and
// SSH configuration MCP tools backed by SystemSettingsController.
func (s *Server) registerSystemSettingsTools() {
	addToolDirect(s, &mcp.Tool{
		Name:        "get_system_time",
		Description: "Read the server's current UTC time, configured Unraid timezone, NTP enabled/running status, and 4 positional NTP server slots.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		ctrl := s.getOrDefaultSystemSettingsController()
		status, err := ctrl.GetSystemTime(ctx)
		if err != nil {
			return systemSettingsErrorResult("Failed to get system time", err)
		}
		return jsonResult(status)
	})

	addToolDirect(s, &mcp.Tool{
		Name:        "list_timezones",
		Description: "List selectable Unraid timezones parsed from Unraid's timezone table as IANA identifiers and display labels.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		ctrl := s.getOrDefaultSystemSettingsController()
		list, err := ctrl.ListTimezones(ctx)
		if err != nil {
			return systemSettingsErrorResult("Failed to list timezones", err)
		}
		return jsonResult(list)
	})

	addToolDirect(s, &mcp.Tool{
		Name:        "get_ssh_settings",
		Description: "Read persistent Unraid SSH configuration (enabled state, configured port) and live sshd daemon running status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		ctrl := s.getOrDefaultSystemSettingsController()
		status, err := ctrl.GetSSHSettings(ctx)
		if err != nil {
			return systemSettingsErrorResult("Failed to get SSH settings", err)
		}
		return jsonResult(status)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "update_system_time",
		Description: "Apply a partial persistent update to Unraid timezone, NTP synchronization, up to 4 NTP servers, or manual date/time via emhttpd. " +
			"Persists across reboots and refreshes cached network service status. Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args updateSystemTimeArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("System time update requires confirm=true. This will modify persistent Unraid timezone, NTP, or clock settings via emhttpd."), nil, nil
		}

		logger.Info("MCP: update_system_time(tz_set=%v, use_ntp_set=%v, ntp_servers_set=%v, manual_set=%v)",
			args.TimeZone != nil, args.UseNTP != nil, args.NTPServers != nil, args.ManualDateTime != nil)

		req := &dto.SystemTimeUpdateRequest{
			TimeZone:       args.TimeZone,
			UseNTP:         args.UseNTP,
			ManualDateTime: args.ManualDateTime,
		}
		if args.NTPServers != nil {
			ntp := args.NTPServers
			req.NTPServers = &ntp
		}

		ctrl := s.getOrDefaultSystemSettingsController()
		updated, err := ctrl.UpdateSystemTime(ctx, req)
		if err != nil {
			logger.Error("MCP: update_system_time failed: %v", err)
			return systemSettingsErrorResult("Failed to update system time", err)
		}
		return jsonResult(updated)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "update_ssh_settings",
		Description: "Apply a partial persistent update to Unraid SSH enabled state or listening port (1-65535) via emhttpd while preserving all other Management Access settings. " +
			"Checks active Management Access and Management Agent port collisions before applying. " +
			"WARNING: Disabling SSH or changing its port can lock out remote access. Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args updateSSHSettingsArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Persistent SSH update requires confirm=true. WARNING: Disabling SSH or changing its port can lock out remote access."), nil, nil
		}

		logger.Info("MCP: update_ssh_settings(enabled_set=%v, port_set=%v)", args.Enabled != nil, args.Port != nil)

		req := &dto.SSHSettingsUpdateRequest{
			Enabled: args.Enabled,
			Port:    args.Port,
		}

		ctrl := s.getOrDefaultSystemSettingsController()
		updated, err := ctrl.UpdateSSHSettings(ctx, req)
		if err != nil {
			logger.Error("MCP: update_ssh_settings failed: %v", err)
			return systemSettingsErrorResult("Failed to update SSH settings", err)
		}
		return jsonResult(updated)
	})
}
