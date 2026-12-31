package mcp

import (
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

// ToolPolicyStore aliases domain.ToolPolicyStore.
type ToolPolicyStore = domain.ToolPolicyStore

// NewToolPolicyStore creates a new ToolPolicyStore using the domain constructor.
var NewToolPolicyStore = domain.NewToolPolicyStore

// actionPolicyTool names the control tool whose access policy governs each
// automated-action domain.
var actionPolicyTool = map[string]string{"docker": "container_action", "vm": "vm_action"}

// automatedActionDenied refuses an alert action or watchdog remediation in a
// domain whose control tool is hidden, read-only or set to ask: the action
// would do later, with nobody there to confirm, what the policy guards now.
func (s *Server) automatedActionDenied(actionDomain string) *mcp.CallToolResult {
	tool, ok := actionPolicyTool[actionDomain]
	if !ok {
		return nil
	}
	if p := s.effectivePolicy(tool); p == domain.PolicyHidden || p == domain.PolicyReadOnly || p == domain.PolicyAsk {
		return textResult(fmt.Sprintf("Blocked by tool access policy: this automated action needs '%s', which is set to %s", tool, p))
	}
	return nil
}

// alertActionsDenied applies automatedActionDenied to every action channel.
func (s *Server) alertActionsDenied(channels []string) *mcp.CallToolResult {
	for _, ch := range channels {
		dom, _, _ := alerting.ActionChannelRequiredDomain(ch)
		if denied := s.automatedActionDenied(dom); denied != nil {
			return denied
		}
	}
	return nil
}

// onFailActionDenied applies automatedActionDenied to a health check's on_fail action.
func (s *Server) onFailActionDenied(onFail string) *mcp.CallToolResult {
	dom, _, _ := watchdog.OnFailRequiredDomain(onFail)
	return s.automatedActionDenied(dom)
}
