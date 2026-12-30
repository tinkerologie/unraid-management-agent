// Package domain provides core domain models and configuration structures for the Unraid Management Agent.
package domain

import (
	"fmt"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// MQTTConfig holds MQTT broker connection and publishing settings.
type MQTTConfig struct {
	// Connection settings
	Enabled  bool   `json:"enabled"`
	Broker   string `json:"broker"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"-"` // Never serialize password
	ClientID string `json:"client_id"`

	// TLS settings
	UseTLS             bool `json:"use_tls"`
	InsecureSkipVerify bool `json:"insecure_skip_verify"`

	// Publishing settings
	TopicPrefix     string   `json:"topic_prefix"`
	QoS             int      `json:"qos"`
	RetainMessages  bool     `json:"retain_messages"`
	DisableCommands bool     `json:"disable_commands"`
	DisabledTopics  []string `json:"disabled_topics,omitempty"`

	// Home Assistant integration
	HomeAssistantMode   bool   `json:"home_assistant_mode"`
	HomeAssistantPrefix string `json:"home_assistant_prefix"`
	DiscoveryEnabled    bool   `json:"discovery_enabled"`
}

// Config holds the application configuration settings.
type Config struct {
	Version string `json:"version"`
	Port    int    `json:"port"`
	// BindAddress is the IP address the HTTP server binds to.
	// Empty means all interfaces (the default).
	BindAddress string `json:"bind_address,omitempty"`
	CORSOrigin  string `json:"cors_origin,omitempty"`
	// APIToken, when non-empty, requires HTTP requests to present
	// "Authorization: Bearer <token>". The health endpoint and the Swagger UI
	// are exempt so uptime monitoring and the docs page keep working. Empty
	// (the default) leaves reads unauthenticated and refuses network writes
	// unless AllowUnauthenticatedWrites is set (see WritesLocked).
	// The field name contains "token", so lib.RedactStruct masks it in
	// diagnostics output automatically.
	APIToken string `json:"api_token,omitempty"`
	// MCPConnectSecret, when non-empty, enables a secret-bearing MCP connect URL
	// (/mcp/<secret>) that bypasses the bearer token check on an exact constant-time
	// match. This provides ha-mcp style zero-config onboarding for URL-only MCP clients
	// without exposing full REST API access. The field name contains "secret", so
	// lib.RedactStruct masks it in diagnostics output automatically.
	MCPConnectSecret string `json:"mcp_connect_secret,omitempty"`
	// ReadOnly blocks all state-changing MCP tools so AI agents can only
	// consume data. The REST API is unaffected.
	ReadOnly bool `json:"read_only,omitempty"`
	// AllowUnauthenticatedWrites restores tokenless network write access. When
	// it is false and APIToken is empty, REST and HTTP MCP are read-only.
	AllowUnauthenticatedWrites bool `json:"allow_unauthenticated_writes,omitempty"`
	// WANIPLookup lets network access discovery ask api.ipify.org,
	// ifconfig.me and icanhazip.com for the public IP. When false only
	// Unraid's configured WANIP is used (#252).
	WANIPLookup bool `json:"wan_ip_lookup,omitempty"`
	// MCPDisabled, MetricsDisabled and WebSocketDisabled turn off /mcp, /metrics
	// and /api/v1/ws (#273). They are negative so the zero value keeps every
	// endpoint on.
	MCPDisabled       bool `json:"mcp_disabled,omitempty"`
	MetricsDisabled   bool `json:"metrics_disabled,omitempty"`
	WebSocketDisabled bool `json:"websocket_disabled,omitempty"`
	// TLSCertFile and TLSKeyFile point at a PEM certificate/key pair. When both
	// are set the HTTP server (including the /mcp endpoint) is served over HTTPS;
	// when either is empty the server stays on plain HTTP.
	TLSCertFile string `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string `json:"tls_key_file,omitempty"`
	// ToolPolicy configures per-tool access controls for MCP tools.
	ToolPolicy map[string]ToolPolicyValue `json:"tool_policy,omitempty"`
	// VMGuest lists the VMs read through the QEMU guest agent and the custom
	// commands run inside them. Empty (the default) turns guest reads off.
	VMGuest VMGuestConfig `json:"vm_guest,omitempty"`
}

// VMGuestConfig configures reading data from inside VMs through the QEMU
// guest agent.
type VMGuestConfig struct {
	// VMs are the libvirt domain names to query.
	VMs []string `json:"vms,omitempty"`
	// Interval is the number of seconds between full guest updates (GPUs,
	// disks, filesystems).
	Interval int `json:"interval,omitempty"`
	// Sensors are custom commands run inside the listed VMs.
	Sensors []VMGuestSensorConfig `json:"sensors,omitempty"`
}

// VMGuestSensorConfig is a custom command run inside a VM on its own interval.
// Its trimmed standard output becomes the sensor value.
type VMGuestSensorConfig struct {
	VM       string   `json:"vm"`
	Name     string   `json:"name"`
	Command  []string `json:"command"`
	Interval int      `json:"interval"`
	// JSON expands a flat JSON object on standard output into one sensor per
	// key, named <Name>_<key>.
	JSON bool `json:"json,omitempty"`
	// Attributes turns keys of the JSON object into attributes of another key's
	// sensor instead of sensors of their own: the map key is the JSON key, the
	// value is the key whose sensor gets the attribute. Only valid with JSON.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// ToolPolicyValue defines the access policy for an individual MCP tool.
type ToolPolicyValue string

const (
	// PolicyDefault keeps the default behavior: reads work, destructive tools require confirm, other writes proceed.
	PolicyDefault ToolPolicyValue = "default"
	// PolicyHidden omits the tool from tools/list and rejects invocations as unknown.
	PolicyHidden ToolPolicyValue = "hidden"
	// PolicyReadOnly allows tool in tools/list but blocks state-changing invocations. Read tools are unaffected.
	PolicyReadOnly ToolPolicyValue = "read_only"
	// PolicyAllow executes state-changing tools without requiring the confirmation gate.
	PolicyAllow ToolPolicyValue = "allow"
	// PolicyAsk requires explicit confirmation (confirm: true) before executing state-changing tools.
	PolicyAsk ToolPolicyValue = "ask"
)

// TLSEnabled reports whether HTTPS should be served. TLS is considered enabled
// only when both a certificate and key file are configured. Whitespace-only
// values are treated as unset so they don't mislead the HTTPS branch before
// validation runs.
func (c Config) TLSEnabled() bool {
	return strings.TrimSpace(c.TLSCertFile) != "" && strings.TrimSpace(c.TLSKeyFile) != ""
}

// AuthEnabled reports whether network bearer authentication is active, either
// via the legacy API_TOKEN or at least one non-revoked managed token.
func (c Config) AuthEnabled(managedTokensRequireAuth bool) bool {
	return strings.TrimSpace(c.APIToken) != "" || managedTokensRequireAuth
}

// WritesLockedWithManagedTokens reports whether network write access is refused
// given whether managed tokens require authentication.
func (c Config) WritesLockedWithManagedTokens(managedTokensRequireAuth bool) bool {
	return !c.AuthEnabled(managedTokensRequireAuth) && !c.AllowUnauthenticatedWrites
}

// WritesLocked reports whether network write access is refused: no API token is
// configured and the AllowUnauthenticatedWrites opt-out is off (#245).
func (c Config) WritesLocked() bool {
	return c.WritesLockedWithManagedTokens(false)
}

// DiscoveryConfig holds zeroconf (mDNS/DNS-SD) auto-discovery settings.
// When enabled, the agent advertises itself on the local network so that
// integrations (e.g. the Home Assistant integration) can auto-discover it.
type DiscoveryConfig struct {
	// Enabled controls whether the agent advertises itself via mDNS.
	Enabled bool `json:"enabled"`
	// ServiceName optionally overrides the advertised instance name.
	// When empty, the system hostname is used.
	ServiceName string `json:"service_name,omitempty"`
}

// DefaultDiscoveryConfig returns the default zeroconf discovery configuration.
func DefaultDiscoveryConfig() DiscoveryConfig {
	return DiscoveryConfig{
		Enabled:     true,
		ServiceName: "",
	}
}

// DefaultMQTTConfig returns the default MQTT configuration.
func DefaultMQTTConfig() MQTTConfig {
	return MQTTConfig{
		Enabled:             false,
		Broker:              "",
		Port:                1883,
		Username:            "",
		Password:            "",
		ClientID:            "unraid-management-agent",
		UseTLS:              false,
		InsecureSkipVerify:  false,
		TopicPrefix:         "unraid",
		QoS:                 0,
		RetainMessages:      true,
		HomeAssistantMode:   false,
		HomeAssistantPrefix: "homeassistant",
		DiscoveryEnabled:    true,
	}
}

// ToDTOConfig converts domain.MQTTConfig to dto.MQTTConfig for use with the MQTT client.
func (c *MQTTConfig) ToDTOConfig() *dto.MQTTConfig {
	// Build broker URL with protocol and port
	broker := c.Broker
	if broker != "" && c.Port > 0 {
		protocol := "tcp"
		if c.UseTLS {
			protocol = "ssl"
		}
		broker = fmt.Sprintf("%s://%s:%d", protocol, c.Broker, c.Port)
	}

	return &dto.MQTTConfig{
		Enabled:           c.Enabled,
		Broker:            broker,
		ClientID:          c.ClientID,
		Username:          c.Username,
		Password:          c.Password,
		TopicPrefix:       c.TopicPrefix,
		QoS:               c.QoS,
		RetainMessages:    c.RetainMessages,
		DisableCommands:   c.DisableCommands,
		DisabledTopics:    c.DisabledTopics,
		ConnectTimeout:    30,
		KeepAlive:         60,
		CleanSession:      true,
		AutoReconnect:     true,
		HomeAssistantMode: c.HomeAssistantMode,
		HADiscoveryPrefix: c.HomeAssistantPrefix,
	}
}
