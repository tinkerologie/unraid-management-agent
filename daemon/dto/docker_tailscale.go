package dto

import "time"

// ContainerTailscaleStatus contains local-only Tailscale sidecar telemetry
// collected via Docker exec inside a running Tailscale-enabled container.
// Sensitive fields such as raw auth_url and outbound-only metadata such as
// relay_name or latest_version are intentionally omitted.
type ContainerTailscaleStatus struct {
	Online         bool                              `json:"online" example:"true"`
	Version        string                            `json:"version,omitempty" example:"1.80.3"`
	Hostname       string                            `json:"hostname,omitempty" example:"plex"`
	DNSName        string                            `json:"dns_name,omitempty" example:"plex.tail12345.ts.net"`
	Relay          string                            `json:"relay,omitempty" example:"nyc"`
	TailscaleIPs   []string                          `json:"tailscale_ips,omitempty"`
	PrimaryRoutes  []string                          `json:"primary_routes,omitempty"`
	IsExitNode     bool                              `json:"is_exit_node" example:"false"`
	ExitNodeStatus *ContainerTailscaleExitNodeStatus `json:"exit_node_status,omitempty"`
	WebUIURL       string                            `json:"web_ui_url,omitempty" example:"https://plex.tail12345.ts.net"`
	KeyExpiry      *time.Time                        `json:"key_expiry,omitempty"`
	KeyExpiryDays  *int                              `json:"key_expiry_days,omitempty" example:"120"`
	KeyExpired     bool                              `json:"key_expired" example:"false"`
	BackendState   string                            `json:"backend_state,omitempty" example:"Running"`
	NeedsAuth      bool                              `json:"needs_auth" example:"false"`
}

// ContainerTailscaleExitNodeStatus describes the exit node currently used by a
// Tailscale-enabled container.
type ContainerTailscaleExitNodeStatus struct {
	ID           string   `json:"id,omitempty" example:"n123456CNTRL"`
	Online       bool     `json:"online" example:"true"`
	TailscaleIPs []string `json:"tailscale_ips,omitempty"`
}
