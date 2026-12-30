package api

import (
	"fmt"
	"net/http"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

type rbacLevel uint8

const (
	rbacLevelPublic rbacLevel = iota + 1
	rbacLevelAuthenticated
	rbacLevelReadOnly
	rbacLevelOperator
	rbacLevelAdmin
)

type routePolicyKey struct {
	method   string
	template string
}

type rbacPolicy struct {
	level   rbacLevel
	domains []string
}

func publicPolicy() rbacPolicy        { return rbacPolicy{level: rbacLevelPublic} }
func authenticatedPolicy() rbacPolicy { return rbacPolicy{level: rbacLevelAuthenticated} }
func readOnlyPolicy() rbacPolicy      { return rbacPolicy{level: rbacLevelReadOnly} }
func adminPolicy() rbacPolicy         { return rbacPolicy{level: rbacLevelAdmin} }
func operatorPolicy(domains ...string) rbacPolicy {
	return rbacPolicy{level: rbacLevelOperator, domains: domains}
}

// routeRBACPolicies maps every registered REST (method, path template) to its
// required RBAC tier and canonical operator domain(s). TestRBACRoutePolicyCoversAllRoutes
// enforces exhaustiveness so no route can be added without an explicit policy.
// Unknown routes fail closed as admin-only in rbacMiddleware.
var routeRBACPolicies = map[routePolicyKey]rbacPolicy{
	// Public / auth-exempt
	{http.MethodGet, "/api/v1/health"}: publicPolicy(),

	// Authenticated principal inspection (any verified token)
	{http.MethodGet, "/api/v1/auth/me"}: authenticatedPolicy(),

	// Root metrics
	{http.MethodGet, "/metrics"}: readOnlyPolicy(),

	// WebSocket (read-only live telemetry stream)
	{http.MethodGet, "/api/v1/ws"}: readOnlyPolicy(),

	// Admin-only read & write endpoints
	{http.MethodGet, "/api/v1/auth/tokens"}:                     adminPolicy(),
	{http.MethodPost, "/api/v1/auth/tokens"}:                    adminPolicy(),
	{http.MethodDelete, "/api/v1/auth/tokens/{id}"}:             adminPolicy(),
	{http.MethodGet, "/api/v1/system/flash/backup"}:             adminPolicy(),
	{http.MethodPost, "/api/v1/system/flash/backup"}:            adminPolicy(),
	{http.MethodPost, "/api/v1/plugins/install"}:                adminPolicy(),
	{http.MethodPost, "/api/v1/plugins/update-all"}:             adminPolicy(),
	{http.MethodPost, "/api/v1/plugins/operations/{id}/cancel"}: adminPolicy(),
	{http.MethodPost, "/api/v1/plugins/{name}/update"}:          adminPolicy(),
	{http.MethodDelete, "/api/v1/plugins/{name}"}:               adminPolicy(),
	{http.MethodPut, "/api/v1/array/slots/{slot}"}:              adminPolicy(),
	{http.MethodDelete, "/api/v1/array/slots/{slot}"}:           adminPolicy(),
	{http.MethodPut, "/api/v1/mcp/tool-policy"}:                 adminPolicy(),

	// Read-only monitoring GET endpoints
	{http.MethodGet, "/api/v1/health/report"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/diagnostics/self-test"}:                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/capabilities"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/diagnostics/bundle"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/system"}:                                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/array"}:                                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/disks"}:                                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/disks/assignable"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/disks/{id}"}:                                   readOnlyPolicy(),
	{http.MethodGet, "/api/v1/shares"}:                                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker"}:                                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/community-applications"}:                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/community-applications/install-attempts/{id}"}: readOnlyPolicy(),
	{http.MethodGet, "/api/v1/community-applications/{reference}"}:           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/networks"}:                              readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/port-conflicts"}:                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/updates"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}"}:                                  readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}/check-update"}:                     readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}/size"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}/logs/stream"}:                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}/logs"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/{id}/icon"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/docker/stats"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/vm"}:                                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/vm/guest"}:                                     readOnlyPolicy(),
	{http.MethodGet, "/api/v1/vm/{id}"}:                                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/vm/{id}/icon"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/vm/{name}/snapshots"}:                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/ups"}:                                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/psu"}:                                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/nut"}:                                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/gpu"}:                                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/system/boot"}:                                  readOnlyPolicy(),
	{http.MethodGet, "/api/v1/system/flash"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/network"}:                                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/network/access-urls"}:                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/network/cards"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/zfs/pools"}:                                    readOnlyPolicy(),
	{http.MethodGet, "/api/v1/zfs/pools/{name}"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/zfs/datasets"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/zfs/snapshots"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/zfs/arc"}:                                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/full"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/bios"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/baseboard"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/cpu"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/cache"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/memory-array"}:                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/memory-devices"}:                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/pci"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/hardware/usb"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/array/parity-check/history"}:                   readOnlyPolicy(),
	{http.MethodGet, "/api/v1/array/parity-check/schedule"}:                  readOnlyPolicy(),
	{http.MethodGet, "/api/v1/shares/{name}/config"}:                         readOnlyPolicy(),
	{http.MethodGet, "/api/v1/network/{interface}/config"}:                   readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/system"}:                              readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/docker"}:                              readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/vm"}:                                  readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/disks"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/disk-thresholds"}:                     readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/mover"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/services"}:                            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/network-services"}:                    readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/time"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/timezones"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/ssh"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/settings/ups"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/plugins"}:                                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/plugins/check-updates"}:                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/plugins/operations"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/plugins/operations/{id}"}:                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/updates"}:                                      readOnlyPolicy(),
	{http.MethodGet, "/api/v1/os/update"}:                                    readOnlyPolicy(),
	{http.MethodGet, "/api/v1/mover"}:                                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/storage/topology"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/user-scripts"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/registration"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/logs"}:                                         readOnlyPolicy(),
	{http.MethodGet, "/api/v1/logs/{filename:.+}/stream"}:                    readOnlyPolicy(),
	{http.MethodGet, "/api/v1/logs/{filename}"}:                              readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications/unread"}:                         readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications/archive"}:                        readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications/overview"}:                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications/warnings-and-alerts"}:            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/notifications/{id}"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/unassigned"}:                                   readOnlyPolicy(),
	{http.MethodGet, "/api/v1/unassigned/devices"}:                           readOnlyPolicy(),
	{http.MethodGet, "/api/v1/unassigned/remote-shares"}:                     readOnlyPolicy(),
	{http.MethodGet, "/api/v1/collectors/status"}:                            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/collectors/{name}"}:                            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/mqtt/status"}:                                  readOnlyPolicy(),
	{http.MethodGet, "/api/v1/services"}:                                     readOnlyPolicy(),
	{http.MethodGet, "/api/v1/processes"}:                                    readOnlyPolicy(),
	{http.MethodGet, "/api/v1/processes/io"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/healthchecks"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/healthchecks/status"}:                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/healthchecks/history"}:                         readOnlyPolicy(),
	{http.MethodGet, "/api/v1/healthchecks/{id}"}:                            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/metrics/history"}:                              readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/templates"}:                             readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/rules"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/rules/{id}"}:                            readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/status"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/history"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/alerts/firing"}:                                readOnlyPolicy(),
	{http.MethodGet, "/api/v1/agent/sessions"}:                               readOnlyPolicy(),
	{http.MethodGet, "/api/v1/agent/sessions/{id}"}:                          readOnlyPolicy(),
	{http.MethodGet, "/api/v1/agent/memory"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/fans"}:                                         readOnlyPolicy(),
	{http.MethodGet, "/api/v1/fans/sensors"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/tuning"}:                                       readOnlyPolicy(),
	{http.MethodGet, "/api/v1/temperatures"}:                                 readOnlyPolicy(),
	{http.MethodGet, "/api/v1/mcp/tool-policy"}:                              readOnlyPolicy(),

	// Operator: docker
	{http.MethodPost, "/api/v1/community-applications/install-plans"}:              operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/community-applications/install-plans/{id}/confirm"}: operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/updates/refresh"}:                            operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/update"}:                                     operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/update-all"}:                                 operatorPolicy("docker"),
	{http.MethodPut, "/api/v1/docker/autostart"}:                                   operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/update"}:                                operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/start"}:                                 operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/stop"}:                                  operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/restart"}:                               operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/pause"}:                                 operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/unpause"}:                               operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/remove"}:                                operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/autostart"}:                             operatorPolicy("docker"),
	{http.MethodPost, "/api/v1/docker/{id}/networks/attach"}:                       operatorPolicy("docker"),

	// Operator: vm
	{http.MethodPost, "/api/v1/vm/{name}/start"}:                             operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/stop"}:                              operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/restart"}:                           operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/pause"}:                             operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/resume"}:                            operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/hibernate"}:                         operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/force-stop"}:                        operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/reset"}:                             operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/clone"}:                             operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/snapshot"}:                          operatorPolicy("vm"),
	{http.MethodDelete, "/api/v1/vm/{name}/snapshots/{snapshot_name}"}:       operatorPolicy("vm"),
	{http.MethodPost, "/api/v1/vm/{name}/snapshots/{snapshot_name}/restore"}: operatorPolicy("vm"),

	// Operator: array
	{http.MethodPost, "/api/v1/array/start"}:               operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/stop"}:                operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/parity-check/start"}:  operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/parity-check/stop"}:   operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/parity-check/pause"}:  operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/parity-check/resume"}: operatorPolicy("array"),
	{http.MethodPost, "/api/v1/array/clear-disk-stats"}:    operatorPolicy("array"),

	// Operator: disks
	{http.MethodPost, "/api/v1/disks/{id}/spinup"}:   operatorPolicy("disks"),
	{http.MethodPost, "/api/v1/disks/{id}/spindown"}: operatorPolicy("disks"),

	// Operator: shares
	{http.MethodPost, "/api/v1/shares/{name}/config"}:             operatorPolicy("shares"),
	{http.MethodPost, "/api/v1/unassigned/remote-shares/mount"}:   operatorPolicy("shares"),
	{http.MethodPost, "/api/v1/unassigned/remote-shares/unmount"}: operatorPolicy("shares"),

	// Operator: services
	{http.MethodPost, "/api/v1/services/{name}/{action}"}: operatorPolicy("services"),

	// Operator: notifications
	{http.MethodPost, "/api/v1/notifications"}:                 operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/archive/all"}:     operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/unarchive/all"}:   operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/archive/batch"}:   operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/unarchive/batch"}: operatorPolicy("notifications"),
	{http.MethodDelete, "/api/v1/notifications/archive"}:       operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/{id}/archive"}:    operatorPolicy("notifications"),
	{http.MethodPost, "/api/v1/notifications/{id}/unarchive"}:  operatorPolicy("notifications"),
	{http.MethodDelete, "/api/v1/notifications/{id}"}:          operatorPolicy("notifications"),

	// Operator: settings & ups
	{http.MethodPost, "/api/v1/settings/system"}: operatorPolicy("settings"),
	{http.MethodPut, "/api/v1/settings/time"}:    operatorPolicy("settings"),
	{http.MethodPut, "/api/v1/settings/ssh"}:     operatorPolicy("settings"),
	{http.MethodPut, "/api/v1/settings/ups"}:     operatorPolicy("ups", "settings"),

	// Operator: system
	{http.MethodPost, "/api/v1/system/reboot"}:                  operatorPolicy("system"),
	{http.MethodPost, "/api/v1/system/shutdown"}:                operatorPolicy("system"),
	{http.MethodPost, "/api/v1/plugins/updates/refresh"}:        operatorPolicy("system"),
	{http.MethodPost, "/api/v1/mqtt/test"}:                      operatorPolicy("system"),
	{http.MethodPost, "/api/v1/mqtt/publish"}:                   operatorPolicy("system"),
	{http.MethodPost, "/api/v1/agent/sessions"}:                 operatorPolicy("system"),
	{http.MethodPost, "/api/v1/agent/sessions/{id}/approve"}:    operatorPolicy("system"),
	{http.MethodPost, "/api/v1/agent/sessions/{id}/cancel"}:     operatorPolicy("system"),
	{http.MethodPost, "/api/v1/agent/sessions/{id}/messages"}:   operatorPolicy("system"),
	{http.MethodPost, "/api/v1/agent/preferences/{id}/confirm"}: operatorPolicy("system"),
	{http.MethodPost, "/api/v1/fans/speed"}:                     operatorPolicy("system"),
	{http.MethodPost, "/api/v1/fans/mode"}:                      operatorPolicy("system"),
	{http.MethodPost, "/api/v1/fans/profile"}:                   operatorPolicy("system"),
	{http.MethodPost, "/api/v1/fans/profile/create"}:            operatorPolicy("system"),
	{http.MethodPost, "/api/v1/fans/defaults"}:                  operatorPolicy("system"),
	{http.MethodPut, "/api/v1/fans/config"}:                     operatorPolicy("system"),
	{http.MethodPost, "/api/v1/cpu/governor"}:                   operatorPolicy("system"),
	{http.MethodPost, "/api/v1/tuning/turbo"}:                   operatorPolicy("system"),
	{http.MethodPost, "/api/v1/tuning/disk-cache"}:              operatorPolicy("system"),
	{http.MethodPost, "/api/v1/tuning/inotify"}:                 operatorPolicy("system"),

	// Operator: scripts
	{http.MethodPost, "/api/v1/user-scripts/{name}/execute"}: operatorPolicy("scripts"),

	// Operator: alerts
	{http.MethodPost, "/api/v1/alerts/templates/{id}/enable"}: operatorPolicy("alerts"),
	{http.MethodPost, "/api/v1/alerts/rules"}:                 operatorPolicy("alerts"),
	{http.MethodPut, "/api/v1/alerts/rules/{id}"}:             operatorPolicy("alerts"),
	{http.MethodDelete, "/api/v1/alerts/rules/{id}"}:          operatorPolicy("alerts"),

	// Operator: watchdog
	{http.MethodPost, "/api/v1/healthchecks"}:          operatorPolicy("watchdog"),
	{http.MethodPut, "/api/v1/healthchecks/{id}"}:      operatorPolicy("watchdog"),
	{http.MethodDelete, "/api/v1/healthchecks/{id}"}:   operatorPolicy("watchdog"),
	{http.MethodPost, "/api/v1/healthchecks/{id}/run"}: operatorPolicy("watchdog"),

	// Operator: collectors
	{http.MethodPost, "/api/v1/collectors/{name}/enable"}:    operatorPolicy("collectors"),
	{http.MethodPost, "/api/v1/collectors/{name}/disable"}:   operatorPolicy("collectors"),
	{http.MethodPatch, "/api/v1/collectors/{name}/interval"}: operatorPolicy("collectors"),
}

// rbacMiddleware enforces role- and domain-based access control for
// authenticated requests on REST routes. Unauthenticated requests only reach
// this middleware when auth is inactive (ADR 0005) or the route is auth-exempt,
// and are passed through so existing write-lock and per-handler credential gates
// retain their exact status codes. MCP endpoints enforce per-tool RBAC inside
// the MCP server.
func rbacMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAuthExempt(r.URL) || isMCPPath(r.URL) {
			next.ServeHTTP(w, r)
			return
		}

		principal := AuthPrincipalFromContext(r.Context())
		if principal == nil || !principal.IsAuthenticated() {
			next.ServeHTTP(w, r)
			return
		}

		// Defense-in-depth: MCP_CONNECT_SECRET must never authorize REST routes.
		if principal.Source == domain.AuthSourceMCPConnectSecret {
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: MCP connect secret is not valid for REST endpoints"})
			return
		}

		if principal.IsAdmin() {
			next.ServeHTTP(w, r)
			return
		}

		tmpl := ""
		if route := mux.CurrentRoute(r); route != nil {
			tmpl, _ = route.GetPathTemplate()
		}
		policy, ok := routeRBACPolicies[routePolicyKey{method: r.Method, template: tmpl}]
		if !ok {
			// Fail closed: unmapped routes require admin privileges.
			logger.Debug("RBAC denied unmapped route for role=%s: %s %s", principal.Role, r.Method, redactLogPath(r.URL.Path))
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: admin role required"})
			return
		}

		switch policy.level {
		case rbacLevelPublic, rbacLevelAuthenticated, rbacLevelReadOnly:
			next.ServeHTTP(w, r)
			return
		case rbacLevelOperator:
			if principal.CanAccessOperatorDomain(policy.domains...) {
				next.ServeHTTP(w, r)
				return
			}
			logger.Debug("RBAC denied operator route for role=%s domains=%v: %s %s", principal.Role, principal.Domains, r.Method, redactLogPath(r.URL.Path))
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: insufficient token permissions"})
			return
		case rbacLevelAdmin:
			logger.Debug("RBAC denied admin route for role=%s: %s %s", principal.Role, r.Method, redactLogPath(r.URL.Path))
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: admin role required"})
			return
		default:
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden"})
			return
		}
	})
}

// checkAlertChannelsRBAC enforces token domain scopes for action:// alert channels.
// Non-admin principals must hold the canonical domain corresponding to every action
// channel; unknown action channels fail closed and require admin.
func checkAlertChannelsRBAC(w http.ResponseWriter, r *http.Request, channels []string) bool {
	principal := AuthPrincipalFromContext(r.Context())
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return true
	}
	for _, ch := range channels {
		dom, isAction, known := alerting.ActionChannelRequiredDomain(ch)
		if !isAction {
			continue
		}
		if !known {
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: unknown alert action channel requires admin role"})
			return false
		}
		if !principal.CanAccessOperatorDomain(dom) {
			setAuthNoCacheHeaders(w)
			respondJSON(w, http.StatusForbidden, map[string]string{
				"error": fmt.Sprintf("Forbidden: alert action channel requires operator domain %q (or admin role)", dom),
			})
			return false
		}
	}
	return true
}

// checkWatchdogOnFailRBAC enforces token domain scopes for health check remediation
// actions beyond the base "watchdog" domain. Unknown actions fail closed (admin-only).
func checkWatchdogOnFailRBAC(w http.ResponseWriter, r *http.Request, onFail string) bool {
	principal := AuthPrincipalFromContext(r.Context())
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return true
	}
	dom, requiresExtra, known := watchdog.OnFailRequiredDomain(onFail)
	if !requiresExtra {
		return true
	}
	if !known {
		setAuthNoCacheHeaders(w)
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: unknown watchdog remediation action requires admin role"})
		return false
	}
	if !principal.CanAccessOperatorDomain(dom) {
		setAuthNoCacheHeaders(w)
		respondJSON(w, http.StatusForbidden, map[string]string{
			"error": fmt.Sprintf("Forbidden: watchdog remediation action requires operator domain %q (or admin role)", dom),
		})
		return false
	}
	return true
}
