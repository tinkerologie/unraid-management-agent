package dto

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// NullableInt represents a tri-state integer field in partial update JSON payloads:
//   - Set == false: field was omitted from JSON (preserve existing value)
//   - Set == true, Value == nil: field was explicitly set to JSON null (clear value)
//   - Set == true, Value != nil: field was explicitly set to an integer value
type NullableInt struct {
	Set   bool
	Value *int
}

// UnmarshalJSON distinguishes omitted, explicit null, and strict integer JSON values.
// Non-integer values (floats, strings, booleans, objects, arrays) are rejected.
func (n *NullableInt) UnmarshalJSON(data []byte) error {
	n.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		n.Value = nil
		return nil
	}
	var v int
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return fmt.Errorf("must be an integer or null: %w", err)
	}
	n.Value = &v
	return nil
}

// MarshalJSON encodes the underlying integer value or null when Value is nil.
func (n NullableInt) MarshalJSON() ([]byte, error) {
	if !n.Set || n.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*n.Value)
}

// UPSConfig represents Unraid's built-in apcupsd UPS configuration and live daemon status.
// @Description Built-in Unraid apcupsd UPS configuration and daemon status
type UPSConfig struct {
	Enabled             bool      `json:"enabled" example:"true"`                                                 // Whether apcupsd is persistently enabled (SERVICE="enable")
	Running             bool      `json:"running" example:"true"`                                                 // Whether apcupsd daemon is currently running
	UPSCable            string    `json:"ups_cable" example:"usb" enums:"usb,simple,smart,ether,custom"`          // UPS cable type (UPSCABLE)
	CustomUPSCable      string    `json:"custom_ups_cable" example:""`                                            // Custom cable identifier when ups_cable is "custom" (CUSTOMUPSCABLE)
	UPSType             string    `json:"ups_type" example:"usb" enums:"usb,apcsmart,net,snmp,dumb,pcnet,modbus"` // UPS protocol/driver type (UPSTYPE)
	Device              string    `json:"device" example:""`                                                      // UPS device path or network target (DEVICE); empty when ups_type is "usb"; pcnet passphrases and snmp community/v3 credentials are masked as [REDACTED]
	OverrideUPSCapacity *int      `json:"override_ups_capacity" example:"1000" extensions:"x-nullable"`           // Manual nominal UPS capacity override in watts (OVERRIDE_UPS_CAPACITY); null when not overridden
	BatteryLevel        int       `json:"battery_level" example:"10"`                                             // Battery charge percentage threshold to initiate shutdown (BATTERYLEVEL, 0-100)
	Minutes             int       `json:"minutes" example:"10"`                                                   // Remaining runtime minutes threshold to initiate shutdown (MINUTES, >= 0)
	Timeout             int       `json:"timeout" example:"0"`                                                    // Seconds on battery before initiating shutdown (TIMEOUT, 0 = disabled)
	KillUPS             bool      `json:"kill_ups" example:"false"`                                               // Whether to turn off UPS after server shutdown (KILLUPS="yes" and rc.6 killpower hook)
	NISIP               string    `json:"nis_ip" example:"0.0.0.0"`                                               // Read-only NIS listen IP from apcupsd.conf (NISIP)
	NetServer           string    `json:"net_server" example:"on"`                                                // Read-only NIS network server setting from apcupsd.conf (NETSERVER)
	UPSName             string    `json:"ups_name" example:""`                                                    // Read-only UPS name from apcupsd.conf (UPSNAME)
	ModelName           string    `json:"model_name" example:""`                                                  // Read-only UPS model name from apcupsd.conf or dynamix.apcupsd.cfg (MODELNAME)
	Timestamp           time.Time `json:"timestamp"`
}

// UPSConfigUpdateRequest represents a partial update to Unraid's built-in apcupsd UPS configuration.
// @Description Partial update payload for Unraid's built-in apcupsd UPS configuration
type UPSConfigUpdateRequest struct {
	Enabled             *bool       `json:"enabled,omitempty" example:"true"`                                                            // Enable or disable apcupsd service
	UPSCable            *string     `json:"ups_cable,omitempty" example:"usb" enums:"usb,simple,smart,ether,custom"`                     // UPS cable type
	CustomUPSCable      *string     `json:"custom_ups_cable,omitempty" example:"940-0625A"`                                              // Custom cable string (required when ups_cable is "custom", max 40 chars)
	UPSType             *string     `json:"ups_type,omitempty" example:"usb" enums:"usb,apcsmart,net,snmp,dumb,pcnet,modbus"`            // UPS protocol/driver type
	Device              *string     `json:"device,omitempty" example:""`                                                                 // UPS device path or network target (required unless ups_type is "usb" or "modbus", cleared when ups_type == "usb")
	OverrideUPSCapacity NullableInt `json:"override_ups_capacity,omitzero" swaggertype:"integer" example:"1000" extensions:"x-nullable"` // Override nominal UPS capacity in watts (>= 0); explicit null clears override; omit to preserve
	BatteryLevel        *int        `json:"battery_level,omitempty" example:"10"`                                                        // Battery charge percent threshold (0-100)
	Minutes             *int        `json:"minutes,omitempty" example:"10"`                                                              // Remaining runtime minutes threshold (>= 0)
	Timeout             *int        `json:"timeout,omitempty" example:"0"`                                                               // Seconds on battery before shutdown (>= 0; 0 disables)
	KillUPS             *bool       `json:"kill_ups,omitempty" example:"false"`                                                          // Turn off UPS after server shutdown
}

// HasUpdates reports whether at least one field was supplied in the update request.
func (r *UPSConfigUpdateRequest) HasUpdates() bool {
	if r == nil {
		return false
	}
	return r.Enabled != nil ||
		r.UPSCable != nil ||
		r.CustomUPSCable != nil ||
		r.UPSType != nil ||
		r.Device != nil ||
		r.OverrideUPSCapacity.Set ||
		r.BatteryLevel != nil ||
		r.Minutes != nil ||
		r.Timeout != nil ||
		r.KillUPS != nil
}
