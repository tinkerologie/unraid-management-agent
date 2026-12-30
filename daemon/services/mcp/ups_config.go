package mcp

import (
	"context"
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// SetUPSConfigController sets the built-in apcupsd UPS configuration controller
// used by get_ups_config and update_ups_config MCP tools (primarily for tests).
func (s *Server) SetUPSConfigController(ctrl *controllers.UPSConfigController) {
	s.upsConfigMu.Lock()
	s.upsConfigController = ctrl
	s.upsConfigMu.Unlock()
}

// GetUPSConfigController returns the shared apcupsd UPS configuration controller,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetUPSConfigController() *controllers.UPSConfigController {
	s.upsConfigMu.RLock()
	ctrl := s.upsConfigController
	s.upsConfigMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.upsConfigMu.Lock()
	defer s.upsConfigMu.Unlock()
	if s.upsConfigController != nil {
		return s.upsConfigController
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiCtrl := apiServer.GetUPSConfigController(); apiCtrl != nil {
			s.upsConfigController = apiCtrl
			return apiCtrl
		}
	}
	s.upsConfigController = controllers.NewUPSConfigController(controllers.UPSConfigOptions{})
	return s.upsConfigController
}

type updateUPSConfigArgs struct {
	Enabled             *bool           `json:"enabled,omitempty" jsonschema:"Enable or disable the apcupsd service (SERVICE)"`
	UPSCable            *string         `json:"ups_cable,omitempty" jsonschema:"UPS cable type: usb, simple, smart, ether, or custom"`
	CustomUPSCable      *string         `json:"custom_ups_cable,omitempty" jsonschema:"Custom cable identifier when ups_cable is custom (max 40 chars)"`
	UPSType             *string         `json:"ups_type,omitempty" jsonschema:"UPS protocol/driver type: usb, apcsmart, net, snmp, dumb, pcnet, or modbus"`
	Device              *string         `json:"device,omitempty" jsonschema:"UPS device path or network target (required unless ups_type is usb or modbus; cleared when ups_type is usb)"`
	OverrideUPSCapacity dto.NullableInt `json:"override_ups_capacity,omitzero" jsonschema:"Override nominal UPS capacity in watts (>= 0); pass null to clear override; omit to preserve"`
	BatteryLevel        *int            `json:"battery_level,omitempty" jsonschema:"Battery charge percentage threshold to initiate shutdown (0-100)"`
	Minutes             *int            `json:"minutes,omitempty" jsonschema:"Remaining runtime minutes threshold to initiate shutdown (>= 0)"`
	Timeout             *int            `json:"timeout,omitempty" jsonschema:"Seconds on battery before initiating shutdown (>= 0; 0 disables)"`
	KillUPS             *bool           `json:"kill_ups,omitempty" jsonschema:"Turn off UPS after server shutdown (KILLUPS and rc.6 killpower hook)"`
	Confirm             bool            `json:"confirm,omitempty" jsonschema:"Required to execute this destructive action (must be true unless tool policy is allow)"`
}

func updateUPSConfigInputSchema() *jsonschema.Schema {
	schema, err := jsonschema.For[updateUPSConfigArgs](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[dto.NullableInt](): {
				Types: []string{"integer", "null"},
			},
		},
	})
	if err != nil {
		panic(fmt.Sprintf("build update_ups_config input schema: %v", err))
	}
	// Ensure all partial update fields remain optional (including omitzero NullableInt).
	schema.Required = stripRequiredField(schema.Required, "override_ups_capacity")
	return schema
}

func stripRequiredField(required []string, target string) []string {
	if len(required) == 0 {
		return required
	}
	filtered := required[:0]
	for _, req := range required {
		if req != target {
			filtered = append(filtered, req)
		}
	}
	return filtered
}

func upsConfigErrorResult(prefix string, err error) (*mcp.CallToolResult, any, error) {
	res := textResult(fmt.Sprintf("%s: %v", prefix, err))
	res.IsError = true
	return res, nil, nil
}

// registerUPSConfigTools registers MCP tools for reading and persistently
// reconfiguring Unraid's built-in apcupsd UPS daemon.
func (s *Server) registerUPSConfigTools() {
	addToolDirect(s, &mcp.Tool{
		Name:        "get_ups_config",
		Description: "Read Unraid's built-in apcupsd UPS configuration (merged from dynamix.apcupsd.cfg, apcupsd.conf, and Unraid defaults) along with live apcupsd daemon running status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		ctrl := s.GetUPSConfigController()
		cfg, err := ctrl.GetUPSConfig(ctx)
		if err != nil {
			return upsConfigErrorResult("Failed to get UPS configuration", err)
		}
		return jsonResult(cfg)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "update_ups_config",
		Description: "Apply a partial persistent update to Unraid's built-in apcupsd UPS configuration (apcupsd.conf, dynamix.apcupsd.cfg, rc.6 killpower hook, and rc.apcupsd service) with automatic transactional rollback on failure. " +
			"Supports tri-state override_ups_capacity (omit to keep, integer >= 0 to set, null to clear). " +
			"WARNING: Reconfiguring or disabling apcupsd affects automated power-loss shutdown protection. Requires confirm=true.",
		InputSchema: updateUPSConfigInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args updateUPSConfigArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Built-in apcupsd UPS configuration update requires confirm=true. WARNING: Reconfiguring or disabling apcupsd modifies persistent power-loss shutdown settings and restarts the UPS daemon."), nil, nil
		}

		logger.Info("MCP: update_ups_config(enabled_set=%v, cable_set=%v, type_set=%v, override_set=%v, kill_ups_set=%v)",
			args.Enabled != nil, args.UPSCable != nil, args.UPSType != nil, args.OverrideUPSCapacity.Set, args.KillUPS != nil)

		req := &dto.UPSConfigUpdateRequest{
			Enabled:             args.Enabled,
			UPSCable:            args.UPSCable,
			CustomUPSCable:      args.CustomUPSCable,
			UPSType:             args.UPSType,
			Device:              args.Device,
			OverrideUPSCapacity: args.OverrideUPSCapacity,
			BatteryLevel:        args.BatteryLevel,
			Minutes:             args.Minutes,
			Timeout:             args.Timeout,
			KillUPS:             args.KillUPS,
		}

		ctrl := s.GetUPSConfigController()
		updated, err := ctrl.UpdateUPSConfig(ctx, req)
		if err != nil {
			logger.Error("MCP: update_ups_config failed: %v", err)
			return upsConfigErrorResult("Failed to update UPS configuration", err)
		}
		return jsonResult(updated)
	})
}
