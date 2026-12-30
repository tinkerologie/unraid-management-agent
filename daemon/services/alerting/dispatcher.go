package alerting

import (
	"fmt"
	"strings"

	"github.com/nicholas-fedor/shoutrrr"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// Dispatcher sends alert notifications via configured channels.
type Dispatcher struct{}

// NewDispatcher creates a new alert notification dispatcher.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{}
}

// Dispatch sends an alert event to all channels configured on the rule.
func (d *Dispatcher) Dispatch(rule dto.AlertRule, event dto.AlertEvent) {
	message := d.formatMessage(event)

	for _, channel := range rule.Channels {
		if err := d.sendToChannel(channel, message, event); err != nil {
			logger.Error("Alerting: Failed to dispatch to channel %s for rule %s: %v",
				channelType(channel), rule.ID, err)
		}
	}
}

// sendToChannel sends a message to a single channel.
func (d *Dispatcher) sendToChannel(channel, message string, event dto.AlertEvent) error {
	if channel == "unraid" {
		return d.sendToUnraid(event)
	}

	// Action channels trigger controller operations instead of notifications.
	// Format: action://action_type/target (e.g. action://restart_container/abc123)
	if strings.HasPrefix(channel, "action://") {
		// Only fire actions when the alert is firing, not on resolved.
		if event.State != "firing" {
			return nil
		}
		return d.executeAction(channel)
	}

	// Use shoutrrr for all other channel types (ntfy, gotify, discord, slack, webhook, etc.)
	return d.sendViaShoutrrr(channel, message)
}

// sendToUnraid sends a notification via the Unraid notification system.
func (d *Dispatcher) sendToUnraid(event dto.AlertEvent) error {
	importance := "normal"
	switch event.Severity {
	case "critical":
		importance = "alert"
	case "warning":
		importance = "warning"
	case "info":
		importance = "normal"
	}

	subject := fmt.Sprintf("Alert: %s", event.RuleName)
	if event.State == "resolved" {
		subject = fmt.Sprintf("Resolved: %s", event.RuleName)
	}

	return controllers.CreateNotification(
		"Management Agent Alert",
		subject,
		event.Message,
		importance,
		"",
	)
}

// sendViaShoutrrr sends a notification via shoutrrr URL.
func (d *Dispatcher) sendViaShoutrrr(url, message string) error {
	err := shoutrrr.Send(url, message)
	if err != nil {
		return fmt.Errorf("shoutrrr error: %w", err)
	}
	return nil
}

// formatMessage creates a human-readable notification message.
func (d *Dispatcher) formatMessage(event dto.AlertEvent) string {
	var sb strings.Builder

	if event.State == "firing" {
		_, _ = fmt.Fprintf(&sb, "🔔 ALERT [%s]: %s\n", strings.ToUpper(event.Severity), event.RuleName)
	} else {
		_, _ = fmt.Fprintf(&sb, "✅ RESOLVED: %s\n", event.RuleName)
	}

	sb.WriteString(event.Message)
	_, _ = fmt.Fprintf(&sb, "\nTime: %s", event.FiredAt.Format("2006-01-02 15:04:05"))

	if event.State == "resolved" && !event.ResolvedAt.IsZero() {
		_, _ = fmt.Fprintf(&sb, "\nResolved: %s", event.ResolvedAt.Format("2006-01-02 15:04:05"))
	}

	return sb.String()
}

// channelType returns a display-friendly name for a channel URL.
func channelType(ch string) string {
	if ch == "unraid" {
		return "unraid"
	}
	if strings.HasPrefix(ch, "action://") {
		return "action"
	}
	if before, _, ok := strings.Cut(ch, "://"); ok {
		return before
	}
	return "unknown"
}

// ActionChannelRequiredDomain returns the canonical operator domain required to
// configure or enable an alert channel. Non-action notification channels return
// ("", false, true). Action channels ("action://<type>/<target>") return the
// mapped canonical domain with isAction=true and known=true. Unknown action
// types return ("", true, false) so callers fail closed and require admin.
func ActionChannelRequiredDomain(channel string) (domainName string, isAction bool, known bool) {
	if !strings.HasPrefix(channel, "action://") {
		return "", false, true
	}
	actionType, _, _ := strings.Cut(strings.TrimPrefix(channel, "action://"), "/")
	switch actionType {
	case "restart_container", "stop_container", "start_container":
		return "docker", true, true
	case "restart_vm", "stop_vm", "start_vm", "force_stop_vm":
		return "vm", true, true
	default:
		return "", true, false
	}
}

// executeAction parses an action://type/target channel and executes the corresponding controller operation.
// Supported actions:
//
//	action://restart_container/<id>
//	action://stop_container/<id>
//	action://start_container/<id>
//	action://restart_vm/<name>
//	action://stop_vm/<name>
//	action://start_vm/<name>
//	action://force_stop_vm/<name>
func (d *Dispatcher) executeAction(channel string) error {
	// Strip "action://" prefix
	rest := strings.TrimPrefix(channel, "action://")
	actionType, target, ok := strings.Cut(rest, "/")
	if !ok || target == "" {
		return fmt.Errorf("invalid action channel format: %s (expected action://type/target)", channel)
	}

	logger.Info("Alerting: Executing action %s on %s", actionType, target)

	switch actionType {
	case "restart_container":
		dc := controllers.NewDockerController()
		defer func() { _ = dc.Close() }()
		return dc.Restart(target)
	case "stop_container":
		dc := controllers.NewDockerController()
		defer func() { _ = dc.Close() }()
		return dc.Stop(target)
	case "start_container":
		dc := controllers.NewDockerController()
		defer func() { _ = dc.Close() }()
		return dc.Start(target)
	case "restart_vm":
		vc := controllers.NewVMController()
		return vc.Restart(target)
	case "stop_vm":
		vc := controllers.NewVMController()
		return vc.Stop(target)
	case "start_vm":
		vc := controllers.NewVMController()
		return vc.Start(target)
	case "force_stop_vm":
		vc := controllers.NewVMController()
		return vc.ForceStop(target)
	default:
		return fmt.Errorf("unknown action type: %s", actionType)
	}
}
