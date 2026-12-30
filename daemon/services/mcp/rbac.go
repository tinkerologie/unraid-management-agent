package mcp

import (
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

type mcpRBACLevel uint8

const (
	mcpRBACReadOnly mcpRBACLevel = iota + 1
	mcpRBACDualMode
	mcpRBACOperator
	mcpRBACAdmin
)

type mcpToolRBACPolicy struct {
	level   mcpRBACLevel
	domains []string
}

func mcpReadOnlyPolicy() mcpToolRBACPolicy { return mcpToolRBACPolicy{level: mcpRBACReadOnly} }
func mcpDualModePolicy() mcpToolRBACPolicy { return mcpToolRBACPolicy{level: mcpRBACDualMode} }
func mcpAdminPolicy() mcpToolRBACPolicy    { return mcpToolRBACPolicy{level: mcpRBACAdmin} }
func mcpOperatorPolicy(domains ...string) mcpToolRBACPolicy {
	return mcpToolRBACPolicy{level: mcpRBACOperator, domains: domains}
}

// mcpToolRBACPolicies maps every registered MCP tool to its required RBAC tier
// and canonical operator domain(s), aligning with daemon/services/api/rbac.go
// and ADR 0009. TestMCPToolRBACPolicyCoversAllTools enforces exhaustiveness so
// no tool can be added unmapped. Unmapped tools fail closed as admin-only.
var mcpToolRBACPolicies = map[string]mcpToolRBACPolicy{
	// Admin-only tools (6)
	"install_plugin":          mcpAdminPolicy(),
	"update_plugin":           mcpAdminPolicy(),
	"update_all_plugins":      mcpAdminPolicy(),
	"remove_plugin":           mcpAdminPolicy(),
	"cancel_plugin_operation": mcpAdminPolicy(),
	"backup_flash_drive":      mcpAdminPolicy(),

	// Dual-mode tools (2): read/dry-run permitted for read_only; execution gated on operator domain(s)
	"system_health_report": mcpDualModePolicy(),
	"run_runbook":          mcpDualModePolicy(),

	// Read-only monitoring & inspection tools (97)
	"agent_get_memory":                  mcpReadOnlyPolicy(),
	"agent_get_session":                 mcpReadOnlyPolicy(),
	"agent_list_sessions":               mcpReadOnlyPolicy(),
	"check_container_update":            mcpReadOnlyPolicy(),
	"check_container_updates":           mcpReadOnlyPolicy(),
	"check_plugin_updates":              mcpReadOnlyPolicy(),
	"find_root_cause":                   mcpReadOnlyPolicy(),
	"get_alert_history":                 mcpReadOnlyPolicy(),
	"get_alert_rule":                    mcpReadOnlyPolicy(),
	"get_alert_status":                  mcpReadOnlyPolicy(),
	"get_array_status":                  mcpReadOnlyPolicy(),
	"get_assignable_disks":              mcpReadOnlyPolicy(),
	"get_boot_info":                     mcpReadOnlyPolicy(),
	"get_collector_status":              mcpReadOnlyPolicy(),
	"get_community_app_install_attempt": mcpReadOnlyPolicy(),
	"get_container_config":              mcpReadOnlyPolicy(),
	"get_container_info":                mcpReadOnlyPolicy(),
	"get_container_logs":                mcpReadOnlyPolicy(),
	"get_container_size":                mcpReadOnlyPolicy(),
	"get_diagnostic_summary":            mcpReadOnlyPolicy(),
	"get_disk_info":                     mcpReadOnlyPolicy(),
	"get_disk_settings":                 mcpReadOnlyPolicy(),
	"get_docker_log":                    mcpReadOnlyPolicy(),
	"get_docker_settings":               mcpReadOnlyPolicy(),
	"get_docker_stats":                  mcpReadOnlyPolicy(),
	"get_fan_sensors":                   mcpReadOnlyPolicy(),
	"get_fan_status":                    mcpReadOnlyPolicy(),
	"get_firing_alerts":                 mcpReadOnlyPolicy(),
	"get_gpu_metrics":                   mcpReadOnlyPolicy(),
	"get_hardware_info":                 mcpReadOnlyPolicy(),
	"get_health_check":                  mcpReadOnlyPolicy(),
	"get_health_check_history":          mcpReadOnlyPolicy(),
	"get_health_check_status":           mcpReadOnlyPolicy(),
	"get_health_status":                 mcpReadOnlyPolicy(),
	"get_log_content":                   mcpReadOnlyPolicy(),
	"get_mover_status":                  mcpReadOnlyPolicy(),
	"get_network_access_urls":           mcpReadOnlyPolicy(),
	"get_network_cards":                 mcpReadOnlyPolicy(),
	"get_network_info":                  mcpReadOnlyPolicy(),
	"get_notifications":                 mcpReadOnlyPolicy(),
	"get_notifications_overview":        mcpReadOnlyPolicy(),
	"get_nut_status":                    mcpReadOnlyPolicy(),
	"get_os_update":                     mcpReadOnlyPolicy(),
	"get_parity_history":                mcpReadOnlyPolicy(),
	"get_pci_devices":                   mcpReadOnlyPolicy(),
	"get_plugin_operation":              mcpReadOnlyPolicy(),
	"get_port_conflicts":                mcpReadOnlyPolicy(),
	"get_psu_status":                    mcpReadOnlyPolicy(),
	"get_registration":                  mcpReadOnlyPolicy(),
	"get_remote_shares":                 mcpReadOnlyPolicy(),
	"get_service_status":                mcpReadOnlyPolicy(),
	"get_share_config":                  mcpReadOnlyPolicy(),
	"get_ssh_settings":                  mcpReadOnlyPolicy(),
	"get_storage_topology":              mcpReadOnlyPolicy(),
	"get_syslog":                        mcpReadOnlyPolicy(),
	"get_system_info":                   mcpReadOnlyPolicy(),
	"get_system_settings":               mcpReadOnlyPolicy(),
	"get_system_time":                   mcpReadOnlyPolicy(),
	"get_temperatures":                  mcpReadOnlyPolicy(),
	"get_tuning_status":                 mcpReadOnlyPolicy(),
	"get_unassigned_devices":            mcpReadOnlyPolicy(),
	"get_ups_config":                    mcpReadOnlyPolicy(),
	"get_ups_status":                    mcpReadOnlyPolicy(),
	"get_usb_devices":                   mcpReadOnlyPolicy(),
	"get_user_script":                   mcpOperatorPolicy("scripts"), // bodies often hold credentials
	"get_vm_info":                       mcpReadOnlyPolicy(),
	"get_vm_settings":                   mcpReadOnlyPolicy(),
	"get_warnings_and_alerts":           mcpReadOnlyPolicy(),
	"get_zfs_arc_stats":                 mcpReadOnlyPolicy(),
	"get_zfs_datasets":                  mcpReadOnlyPolicy(),
	"get_zfs_pools":                     mcpReadOnlyPolicy(),
	"get_zfs_snapshots":                 mcpReadOnlyPolicy(),
	"inspect_community_application":     mcpReadOnlyPolicy(),
	"list_alert_rules":                  mcpReadOnlyPolicy(),
	"list_alert_templates":              mcpReadOnlyPolicy(),
	"list_collectors":                   mcpReadOnlyPolicy(),
	"list_compose_projects":             mcpReadOnlyPolicy(),
	"list_containers":                   mcpReadOnlyPolicy(),
	"list_disks":                        mcpReadOnlyPolicy(),
	"list_docker_networks":              mcpReadOnlyPolicy(),
	"list_health_checks":                mcpReadOnlyPolicy(),
	"list_log_files":                    mcpReadOnlyPolicy(),
	"list_plugin_operations":            mcpReadOnlyPolicy(),
	"list_process_io":                   mcpReadOnlyPolicy(),
	"list_processes":                    mcpReadOnlyPolicy(),
	"list_runbooks":                     mcpReadOnlyPolicy(),
	"list_services":                     mcpReadOnlyPolicy(),
	"list_shares":                       mcpReadOnlyPolicy(),
	"list_timezones":                    mcpReadOnlyPolicy(),
	"list_user_scripts":                 mcpReadOnlyPolicy(),
	"list_vm_snapshots":                 mcpReadOnlyPolicy(),
	"list_vms":                          mcpReadOnlyPolicy(),
	"query_metric_history":              mcpReadOnlyPolicy(),
	"run_self_test":                     mcpReadOnlyPolicy(),
	"search_community_applications":     mcpReadOnlyPolicy(),
	"search_containers":                 mcpReadOnlyPolicy(),
	"search_vms":                        mcpReadOnlyPolicy(),

	// Operator: docker (11)
	"attach_container_network":      mcpOperatorPolicy("docker"),
	"confirm_community_app_install": mcpOperatorPolicy("docker"),
	"container_action":              mcpOperatorPolicy("docker"),
	"docker_compose_recreate":       mcpOperatorPolicy("docker"),
	"prepare_community_app_install": mcpOperatorPolicy("docker"),
	"refresh_container_updates":     mcpOperatorPolicy("docker"),
	"set_container_autostart":       mcpOperatorPolicy("docker"),
	"set_docker_autostart_order":    mcpOperatorPolicy("docker"),
	"update_all_containers":         mcpOperatorPolicy("docker"),
	"update_container":              mcpOperatorPolicy("docker"),
	"update_containers":             mcpOperatorPolicy("docker"),

	// Operator: vm (5)
	"clone_vm":            mcpOperatorPolicy("vm"),
	"create_vm_snapshot":  mcpOperatorPolicy("vm"),
	"delete_vm_snapshot":  mcpOperatorPolicy("vm"),
	"restore_vm_snapshot": mcpOperatorPolicy("vm"),
	"vm_action":           mcpOperatorPolicy("vm"),

	// Operator: array (6)
	"array_action":        mcpOperatorPolicy("array"),
	"clear_disk_stats":    mcpOperatorPolicy("array"),
	"parity_check_action": mcpOperatorPolicy("array"),
	"parity_check_pause":  mcpOperatorPolicy("array"),
	"parity_check_resume": mcpOperatorPolicy("array"),
	"parity_check_stop":   mcpOperatorPolicy("array"),

	// Operator: disks (2)
	"disk_spin_down": mcpOperatorPolicy("disks"),
	"disk_spin_up":   mcpOperatorPolicy("disks"),

	// Operator: shares (1)
	"remote_share_action": mcpOperatorPolicy("shares"),

	// Operator: services (1)
	"service_action": mcpOperatorPolicy("services"),

	// Operator: notifications (4)
	"archive_notifications":         mcpOperatorPolicy("notifications"),
	"create_notification":           mcpOperatorPolicy("notifications"),
	"delete_archived_notifications": mcpOperatorPolicy("notifications"),
	"unarchive_notifications":       mcpOperatorPolicy("notifications"),

	// Operator: settings & ups (3)
	"update_ssh_settings": mcpOperatorPolicy("settings"),
	"update_system_time":  mcpOperatorPolicy("settings"),
	"update_ups_config":   mcpOperatorPolicy("ups", "settings"),

	// Operator: system (16)
	"agent_approve_action":     mcpOperatorPolicy("system"),
	"agent_confirm_preference": mcpOperatorPolicy("system"),
	"agent_send_message":       mcpOperatorPolicy("system"),
	"agent_start_session":      mcpOperatorPolicy("system"),
	"create_fan_profile":       mcpOperatorPolicy("system"),
	"refresh_plugin_updates":   mcpOperatorPolicy("system"),
	"restore_fan_defaults":     mcpOperatorPolicy("system"),
	"set_cpu_governor":         mcpOperatorPolicy("system"),
	"set_disk_cache":           mcpOperatorPolicy("system"),
	"set_fan_mode":             mcpOperatorPolicy("system"),
	"set_fan_profile":          mcpOperatorPolicy("system"),
	"set_fan_speed":            mcpOperatorPolicy("system"),
	"set_inotify_limits":       mcpOperatorPolicy("system"),
	"set_turbo_boost":          mcpOperatorPolicy("system"),
	"system_reboot":            mcpOperatorPolicy("system"),
	"system_shutdown":          mcpOperatorPolicy("system"),

	// Operator: scripts (1)
	"execute_user_script": mcpOperatorPolicy("scripts"),

	// Operator: alerts (3)
	"create_alert_rule":     mcpOperatorPolicy("alerts"),
	"delete_alert_rule":     mcpOperatorPolicy("alerts"),
	"enable_alert_template": mcpOperatorPolicy("alerts"),

	// Operator: watchdog (3)
	"create_health_check": mcpOperatorPolicy("watchdog"),
	"delete_health_check": mcpOperatorPolicy("watchdog"),
	"run_health_check":    mcpOperatorPolicy("watchdog"),

	// Operator: collectors (2)
	"collector_action":          mcpOperatorPolicy("collectors"),
	"update_collector_interval": mcpOperatorPolicy("collectors"),
}

func mcpRequestPrincipal(req mcp.Request) *domain.AuthPrincipal {
	if req == nil {
		return nil
	}
	extra := req.GetExtra()
	if extra == nil || extra.Header == nil {
		return nil
	}
	return api.MCPRequestPrincipal(extra.TokenInfo)
}

// mcpToolAllowedForPrincipal reports whether an authenticated HTTP principal
// may list or invoke toolName. Unauthenticated requests (STDIO or ADR 0005
// tokenless HTTP) return true here and rely on existing write-lock and
// per-tool credential checks. Unmapped tools fail closed as admin-only.
func mcpToolAllowedForPrincipal(toolName string, principal *domain.AuthPrincipal) bool {
	if principal == nil || !principal.IsAuthenticated() {
		return true
	}
	if principal.IsAdmin() {
		return true
	}
	policy, ok := mcpToolRBACPolicies[toolName]
	if !ok {
		return false
	}
	switch policy.level {
	case mcpRBACReadOnly, mcpRBACDualMode:
		return true
	case mcpRBACOperator:
		return principal.CanAccessOperatorDomain(policy.domains...)
	case mcpRBACAdmin:
		return false
	default:
		return false
	}
}

func mcpPermissionDeniedResult(toolName string, principal *domain.AuthPrincipal) *mcp.CallToolResult {
	policy, ok := mcpToolRBACPolicies[toolName]
	var msg string
	switch {
	case !ok || policy.level == mcpRBACAdmin:
		msg = fmt.Sprintf("Permission denied: tool %q requires the admin role (current token role: %s)", toolName, principal.Role)
	case principal.Role == domain.AuthRoleReadOnly:
		msg = fmt.Sprintf("Permission denied: tool %q is not permitted for read_only API tokens", toolName)
	case policy.level == mcpRBACOperator && len(policy.domains) > 0:
		msg = fmt.Sprintf("Permission denied: tool %q requires operator domain %s (or admin role)", toolName, strings.Join(policy.domains, " or "))
	default:
		msg = fmt.Sprintf("Permission denied: insufficient token permissions for tool %q", toolName)
	}
	res := textResult(msg)
	res.IsError = true
	return res
}

func remediationActionDomain(action string) string {
	switch action {
	case "start_container", "stop_container", "restart_container", "update_container":
		return "docker"
	case "start_vm", "stop_vm", "restart_vm", "force_stop_vm":
		return "vm"
	default:
		return ""
	}
}

func checkHealthReportExecutionRBAC(req *mcp.CallToolRequest, actions []dto.ActionRef) *mcp.CallToolResult {
	if req == nil {
		return nil
	}
	principal := mcpRequestPrincipal(req)
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return nil
	}
	if principal.Role == domain.AuthRoleReadOnly {
		res := textResult("Permission denied: executing remediation actions via system_health_report is not permitted for read_only API tokens")
		res.IsError = true
		return res
	}
	for _, a := range actions {
		need := remediationActionDomain(a.Action)
		if need == "" {
			need = "system"
		}
		if !principal.CanAccessOperatorDomain(need) {
			res := textResult(fmt.Sprintf("Permission denied: executing system_health_report action %q requires operator domain %s (or admin role)", a.Action, need))
			res.IsError = true
			return res
		}
	}
	return nil
}

func runbookRequiredDomains(runbookName string) []string {
	switch runbookName {
	case "restart_unhealthy_containers", "update_outdated_containers":
		return []string{"docker"}
	default:
		return []string{"system"}
	}
}

func checkRunbookExecutionRBAC(req *mcp.CallToolRequest, runbookName string) *mcp.CallToolResult {
	if req == nil {
		return nil
	}
	principal := mcpRequestPrincipal(req)
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return nil
	}
	if principal.Role == domain.AuthRoleReadOnly {
		res := textResult("Permission denied: executing run_runbook with confirm=true is not permitted for read_only API tokens")
		res.IsError = true
		return res
	}
	domains := runbookRequiredDomains(runbookName)
	if !principal.CanAccessOperatorDomain(domains...) {
		res := textResult(fmt.Sprintf("Permission denied: executing runbook %q requires operator domain %s (or admin role)", runbookName, strings.Join(domains, " or ")))
		res.IsError = true
		return res
	}
	return nil
}

func checkAlertChannelsMCP(req *mcp.CallToolRequest, channels []string) *mcp.CallToolResult {
	if req == nil {
		return nil
	}
	principal := mcpRequestPrincipal(req)
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return nil
	}
	for _, ch := range channels {
		dom, isAction, known := alerting.ActionChannelRequiredDomain(ch)
		if !isAction {
			continue
		}
		if !known {
			res := textResult("Permission denied: unknown alert action channel requires the admin role")
			res.IsError = true
			return res
		}
		if !principal.CanAccessOperatorDomain(dom) {
			res := textResult(fmt.Sprintf("Permission denied: alert action channel requires operator domain %q (or admin role)", dom))
			res.IsError = true
			return res
		}
	}
	return nil
}

func checkWatchdogOnFailMCP(req *mcp.CallToolRequest, onFail string) *mcp.CallToolResult {
	if req == nil {
		return nil
	}
	principal := mcpRequestPrincipal(req)
	if principal == nil || !principal.IsAuthenticated() || principal.IsAdmin() {
		return nil
	}
	dom, requiresExtra, known := watchdog.OnFailRequiredDomain(onFail)
	if !requiresExtra {
		return nil
	}
	if !known {
		res := textResult("Permission denied: unknown watchdog remediation action requires the admin role")
		res.IsError = true
		return res
	}
	if !principal.CanAccessOperatorDomain(dom) {
		res := textResult(fmt.Sprintf("Permission denied: watchdog remediation action requires operator domain %q (or admin role)", dom))
		res.IsError = true
		return res
	}
	return nil
}
