// Package mqtt provides MQTT client functionality for the Unraid Management Agent.
package mqtt

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// haEntityOpts holds configuration for a single HA MQTT discovery entity.
type haEntityOpts struct {
	stateAvailabilityTemplate string
	entityType                string // sensor, binary_sensor, switch, button
	stateTopic                string
	commandTopic              string // for switch and button entity types
	id                        string
	name                      string
	unit                      string
	icon                      string
	template                  string
	deviceClass               string
	stateClass                string
	entityCategory            string
	payloadOn                 string   // for binary_sensor and switch
	payloadOff                string   // for binary_sensor and switch
	payloadPress              string   // for button
	stateOn                   string   // for switch (value that means ON)
	stateOff                  string   // for switch (value that means OFF)
	optimistic                bool     // for switch (no state feedback)
	eventTypes                []string // for event entity type
}

// discoveryTracker tracks published per-item HA discovery entities
// so that removed items can have their discovery configs cleaned up.
type discoveryTracker struct {
	mu       sync.Mutex
	entities map[string]map[string]bool // category -> set of entity IDs
}

func newDiscoveryTracker() *discoveryTracker {
	return &discoveryTracker{
		entities: make(map[string]map[string]bool),
	}
}

// update records the current set of entity IDs for a category and returns
// any IDs that were previously registered but are no longer present.
func (t *discoveryTracker) update(category string, currentIDs []string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	prev := t.entities[category]
	next := make(map[string]bool, len(currentIDs))
	for _, id := range currentIDs {
		if objectID := sanitizeHADiscoveryID(id); objectID != "" {
			next[objectID] = true
		}
	}
	t.entities[category] = next

	var removed []string
	for id := range prev {
		if !next[id] {
			removed = append(removed, id)
		}
	}
	return removed
}

// publishHAEntity publishes a single Home Assistant discovery config.
func (c *Client) publishHAEntity(opts haEntityOpts) {
	if !c.hasValidDiscoveryPrefix() {
		return
	}
	objectID := sanitizeHADiscoveryID(opts.id)
	if !c.allowDiscovery(objectID, opts.stateTopic, opts.commandTopic) {
		return
	}
	hostID := c.discoveryHost()
	if hostID == "" || objectID == "" {
		return
	}

	discoveryTopic := fmt.Sprintf("%s/%s/%s/%s/config",
		c.config.HADiscoveryPrefix,
		opts.entityType,
		hostID,
		objectID,
	)

	config := map[string]any{
		"name":                  opts.name,
		"unique_id":             fmt.Sprintf("unraid_%s_%s", hostID, objectID),
		"availability_topic":    c.buildTopic("availability"),
		"payload_available":     "online",
		"payload_not_available": "offline",
		"icon":                  opts.icon,
		"device":                c.deviceInfo,
	}

	if opts.stateAvailabilityTemplate != "" {
		delete(config, "availability_topic")
		config["availability_mode"] = "all"
		config["availability"] = []map[string]string{
			{"topic": c.buildTopic("availability"), "payload_available": "online", "payload_not_available": "offline"},
			{"topic": opts.stateTopic, "value_template": opts.stateAvailabilityTemplate, "payload_available": "online", "payload_not_available": "offline"},
		}
	}

	// state_topic is used by sensor, binary_sensor, and switch (not button)
	if opts.entityType != "button" && opts.stateTopic != "" {
		config["state_topic"] = opts.stateTopic
	}

	// value_template for sensors and binary sensors
	if opts.template != "" && (opts.entityType == "sensor" || opts.entityType == "binary_sensor") {
		config["value_template"] = opts.template
	}

	if opts.unit != "" {
		config["unit_of_measurement"] = opts.unit
	}
	if opts.deviceClass != "" {
		config["device_class"] = opts.deviceClass
	}
	if opts.stateClass != "" {
		config["state_class"] = opts.stateClass
	}
	if opts.entityCategory != "" {
		config["entity_category"] = opts.entityCategory
	}

	// binary_sensor payloads
	if opts.entityType == "binary_sensor" {
		on := opts.payloadOn
		if on == "" {
			on = "ON"
		}
		off := opts.payloadOff
		if off == "" {
			off = "OFF"
		}
		config["payload_on"] = on
		config["payload_off"] = off
	}

	// switch-specific config
	if opts.entityType == "switch" {
		config["command_topic"] = opts.commandTopic
		on := opts.payloadOn
		if on == "" {
			on = "ON"
		}
		off := opts.payloadOff
		if off == "" {
			off = "OFF"
		}
		config["payload_on"] = on
		config["payload_off"] = off

		if opts.template != "" {
			config["value_template"] = opts.template
		}
		if opts.stateOn != "" {
			config["state_on"] = opts.stateOn
		}
		if opts.stateOff != "" {
			config["state_off"] = opts.stateOff
		}
		if opts.optimistic {
			config["optimistic"] = true
		}
	}

	// button-specific config
	if opts.entityType == "button" {
		config["command_topic"] = opts.commandTopic
		press := opts.payloadPress
		if press == "" {
			press = "PRESS"
		}
		config["payload_press"] = press
	}

	// event-specific config — HA fires an event each time a JSON payload
	// containing "event_type" (one of event_types) arrives on the state topic.
	if opts.entityType == "event" {
		config["event_types"] = opts.eventTypes
	}

	if err := c.publishJSON(discoveryTopic, config); err != nil {
		logger.Warning("MQTT: Failed to publish HA discovery for %s: %v", objectID, err)
	}
}

func (c *Client) discoveryHost() string {
	return discoveryHostID(c.hostname)
}

func discoveryHostID(hostname string) string {
	if strings.TrimSpace(hostname) == "" {
		return ""
	}
	return sanitizeHADiscoveryID(strings.ReplaceAll(hostname, " ", "_"))
}

// removeHAEntity removes a Home Assistant discovery entity by publishing empty payload.
func (c *Client) removeHAEntity(entityType, id string) {
	if !c.hasValidDiscoveryPrefix() {
		return
	}
	hostID := c.discoveryHost()
	objectID := sanitizeHADiscoveryID(id)
	if hostID == "" || objectID == "" {
		return
	}
	discoveryTopic := fmt.Sprintf("%s/%s/%s/%s/config",
		c.config.HADiscoveryPrefix,
		entityType,
		hostID,
		objectID,
	)

	if err := c.publish(discoveryTopic, "", true); err != nil {
		logger.Debug("MQTT: Failed to remove HA entity %s: %v", objectID, err)
	}
}

// removeHAEntities removes HA discovery entities across all possible entity types.
func (c *Client) removeHAEntities(id string) {
	for _, t := range []string{"sensor", "binary_sensor", "switch", "button"} {
		c.removeHAEntity(t, id)
	}
}

// publishHADiscovery publishes all Home Assistant MQTT Discovery configurations.
func (c *Client) publishHADiscovery() {
	logger.Info("MQTT: Publishing Home Assistant discovery configurations...")

	c.publishSystemDiscovery()
	c.publishArrayDiscovery()
	c.publishUPSDiscovery()
	c.publishNotificationDiscovery()
	c.publishServiceDiscovery()
	c.publishSystemControlDiscovery()
	c.publishNUTDiscovery()
	c.publishHardwareDiscovery()
	c.publishRegistrationDiscovery()
	c.publishZFSSnapshotDiscovery()
	c.publishZFSARCDiscovery()

	logger.Success("MQTT: Home Assistant discovery published")
}

// ──────────────────────────────────────────────────────────────────────────────
// System
// ──────────────────────────────────────────────────────────────────────────────

// publishSystemDiscovery publishes HA discovery for system metrics.
func (c *Client) publishSystemDiscovery() {
	topic := c.buildTopic("system")

	// CPU sensors
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_usage", name: "System: CPU Usage", unit: "%",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.cpu_usage_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_temp", name: "System: CPU Temperature", unit: "°C",
		icon: "mdi:thermometer", template: "{{ value_json.cpu_temp_celsius }}",
		deviceClass: "temperature", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_mhz", name: "System: CPU Frequency", unit: "MHz",
		icon: "mdi:speedometer", template: "{{ value_json.cpu_mhz | round(0) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_power", name: "System: CPU Power", unit: "W",
		icon: "mdi:lightning-bolt", template: "{{ value_json.cpu_power_watts | default(0) | round(1) }}",
		deviceClass: "power", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "dram_power", name: "System: DRAM Power", unit: "W",
		icon: "mdi:lightning-bolt", template: "{{ value_json.dram_power_watts | default(0) | round(1) }}",
		deviceClass: "power", stateClass: "measurement",
	})

	// RAM sensors
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ram_usage", name: "System: RAM Usage", unit: "%",
		icon: "mdi:memory", template: "{{ value_json.ram_usage_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ram_used", name: "System: RAM Used", unit: "B",
		icon: "mdi:memory", template: "{{ value_json.ram_used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ram_free", name: "System: RAM Free", unit: "B",
		icon: "mdi:memory", template: "{{ value_json.ram_free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ram_total", name: "System: RAM Total", unit: "B",
		icon: "mdi:memory", template: "{{ value_json.ram_total_bytes }}",
		deviceClass: "data_size", stateClass: "measurement", entityCategory: "diagnostic",
	})

	// Swap sensors
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "swap_usage", name: "System: Swap Usage", unit: "%",
		icon: "mdi:harddisk", template: "{{ value_json.swap_usage_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "swap_used", name: "System: Swap Used", unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.swap_used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "swap_free", name: "System: Swap Free", unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.swap_free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "swap_total", name: "System: Swap Total", unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.swap_total_bytes }}",
		deviceClass: "data_size", stateClass: "measurement", entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "swappiness", name: "System: Swappiness",
		icon: "mdi:tune-variant", template: "{{ value_json.swappiness }}",
		stateClass: "measurement", entityCategory: "diagnostic",
	})

	// Motherboard temperature
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "motherboard_temp", name: "System: Motherboard Temperature", unit: "°C",
		icon: "mdi:thermometer", template: optionalNumberTemplate("value_json", "motherboard_temp_celsius", -1),
		deviceClass: "temperature", stateClass: "measurement",
	})

	// Uptime
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "uptime", name: "System: Uptime", unit: "s",
		icon: "mdi:clock-outline", template: "{{ value_json.uptime_seconds }}",
		deviceClass: "duration", stateClass: "measurement",
	})

	// Version info (diagnostic)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "unraid_version", name: "System: Unraid Version",
		icon: "mdi:information-outline", template: "{{ value_json.version }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "agent_version", name: "System: Agent Version",
		icon: "mdi:information-outline", template: "{{ value_json.agent_version }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "kernel_version", name: "System: Kernel Version",
		icon: "mdi:linux", template: "{{ value_json.kernel_version }}",
		entityCategory: "diagnostic",
	})

	// CPU info (diagnostic)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_model", name: "System: CPU Model",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.cpu_model }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_cores", name: "System: CPU Cores",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.cpu_cores }}",
		entityCategory: "diagnostic",
	})

	// Binary sensors
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "hvm_support", name: "System: HVM Support",
		icon: "mdi:chip", template: "{{ 'ON' if value_json.hvm_enabled else 'OFF' }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "iommu_support", name: "System: IOMMU Support",
		icon: "mdi:chip", template: "{{ 'ON' if value_json.iommu_enabled else 'OFF' }}",
		entityCategory: "diagnostic",
	})
}

// publishFanDiscovery publishes per-fan HA discovery entities.
// Fans are embedded in the system JSON payload; each entity uses a Jinja2 selectattr
// template to extract the RPM for its specific fan by name.
func (c *Client) publishFanDiscovery(fans []dto.FanInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	topic := c.buildTopic("system")
	var currentIDs []string

	for _, fan := range fans {
		fanID := "fan_" + sanitizeID(fan.Name)
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id: fanID, name: fmt.Sprintf("System: %s", fan.Name), unit: "RPM",
			icon:       "mdi:fan",
			template:   fmt.Sprintf(`{{ (value_json.fans | selectattr('name', 'eq', '%s') | map(attribute='rpm') | first | default(0)) }}`, fan.Name),
			stateClass: "measurement",
		})
		currentIDs = append(currentIDs, fanID)
	}

	removed := c.tracker.update("fans", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Array
// ──────────────────────────────────────────────────────────────────────────────

// publishArrayDiscovery publishes HA discovery for array metrics.
func (c *Client) publishArrayDiscovery() {
	topic := c.buildTopic("array")

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "array_state", name: "Array: State",
		icon: "mdi:server", template: "{{ value_json.state }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "array_usage", name: "Array: Usage", unit: "%",
		icon: "mdi:chart-pie", template: "{{ value_json.used_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "array_free", name: "Array: Free Space", unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "array_total", name: "Array: Total Space", unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.total_bytes }}",
		deviceClass: "data_size", stateClass: "measurement", entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "array_num_disks", name: "Array: Disk Count",
		icon: "mdi:harddisk", template: "{{ value_json.num_disks }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "parity_status", name: "Array: Parity Status",
		icon: "mdi:shield-check", template: "{{ value_json.parity_check_status | default('idle') }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "parity_progress", name: "Array: Parity Progress", unit: "%",
		icon: "mdi:progress-check", template: "{{ value_json.parity_check_progress | default(0) | round(1) }}",
		stateClass: "measurement",
	})

	// Binary sensors
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "parity_valid", name: "Array: Parity Valid",
		icon: "mdi:shield-check", template: "{{ 'ON' if value_json.parity_valid else 'OFF' }}",
		deviceClass: "safety",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "array_started", name: "Array: Started",
		icon: "mdi:server", template: "{{ 'ON' if value_json.state == 'Started' else 'OFF' }}",
		deviceClass: "running",
	})

	// Array switch (start/stop)
	c.publishHAEntity(haEntityOpts{
		entityType: "switch", stateTopic: topic,
		commandTopic: c.buildCommandTopic("array", "set"),
		id:           "array_switch", name: "Array: Power",
		icon: "mdi:server", template: "{{ value_json.state }}",
		stateOn: "STARTED", stateOff: "STOPPED",
	})

	// Parity buttons
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("array", "parity", "start"),
		id:           "parity_start", name: "Array: Start Parity Check",
		icon: "mdi:shield-sync",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("array", "parity", "stop"),
		id:           "parity_stop", name: "Array: Stop Parity Check",
		icon: "mdi:shield-off",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("array", "parity", "pause"),
		id:           "parity_pause", name: "Array: Pause Parity Check",
		icon: "mdi:pause-circle",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("array", "parity", "resume"),
		id:           "parity_resume", name: "Array: Resume Parity Check",
		icon: "mdi:play-circle",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// UPS
// ──────────────────────────────────────────────────────────────────────────────

// optionalNumberTemplate returns a value template for the numeric field of the
// JSON object at parent ("value_json" or a nested path such as
// "value_json.status"). The number is rounded to precision decimals (precision
// < 0 leaves it as is). When the field is null or absent, or a nested parent is
// missing, the template renders None, which Home Assistant's MQTT sensor treats
// as unknown, so a reading the UPS does not report is never published as 0.
func optionalNumberTemplate(parent, field string, precision int) string {
	value := parent + "." + field
	condition := value + " is number"
	if parent != "value_json" {
		condition = parent + " is mapping and " + condition
	}
	rendered := value
	if precision >= 0 {
		rendered = fmt.Sprintf("%s | round(%d)", value, precision)
	}
	return fmt.Sprintf("{{ %s if %s else None }}", rendered, condition)
}

// publishUPSDiscovery publishes HA discovery for UPS metrics.
func (c *Client) publishUPSDiscovery() {
	topic := c.buildTopic("ups")

	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "ups_connected", name: "UPS: Connected",
		icon: "mdi:battery-charging", template: "{{ 'ON' if value_json.connected else 'OFF' }}",
		deviceClass: "connectivity",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_status", name: "UPS: Status",
		icon: "mdi:battery-charging", template: "{{ value_json.status }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_load", name: "UPS: Load", unit: "%",
		icon: "mdi:gauge", template: optionalNumberTemplate("value_json", "load_percent", 1),
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_battery", name: "UPS: Battery Level", unit: "%",
		icon: "mdi:battery", template: optionalNumberTemplate("value_json", "battery_charge_percent", 0),
		deviceClass: "battery", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_runtime", name: "UPS: Runtime Remaining", unit: "s",
		icon: "mdi:clock-outline", template: optionalNumberTemplate("value_json", "runtime_left_seconds", -1),
		deviceClass: "duration", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_power", name: "UPS: Power Draw", unit: "W",
		icon: "mdi:lightning-bolt", template: optionalNumberTemplate("value_json", "power_watts", 0),
		deviceClass: "power", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "ups_model", name: "UPS: Model",
		icon: "mdi:battery-charging", template: "{{ value_json.model }}",
		entityCategory: "diagnostic",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Notifications
// ──────────────────────────────────────────────────────────────────────────────

// publishNotificationDiscovery publishes HA discovery for notification counts.
func (c *Client) publishNotificationDiscovery() {
	topic := c.buildTopic("notifications")

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "notif_unread", name: "Notifications: Unread",
		icon: "mdi:bell-badge", template: "{{ value_json.overview.unread.total | default(0) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "notif_alerts", name: "Notifications: Alerts",
		icon: "mdi:alert-circle", template: "{{ value_json.overview.unread.alert | default(0) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "notif_warnings", name: "Notifications: Warnings",
		icon: "mdi:alert", template: "{{ value_json.overview.unread.warning | default(0) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "notif_info", name: "Notifications: Info",
		icon: "mdi:information", template: "{{ value_json.overview.unread.info | default(0) }}",
		stateClass: "measurement",
	})

	// Archive all notifications button
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("notifications", "archive_all"),
		id:           "notif_archive_all", name: "Notifications: Archive All",
		icon: "mdi:archive-arrow-down",
	})

	// Notification event entity — fires an HA event for each new Unraid
	// notification, carrying its title/subject/description/importance as
	// event attributes so automations can react to individual notifications.
	c.publishHAEntity(haEntityOpts{
		entityType: "event", stateTopic: c.buildTopic("notifications/event"),
		id: "notif_event", name: "Notifications: Event",
		icon:       "mdi:bell-ring",
		eventTypes: []string{"alert", "warning", "info"},
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Services
// ──────────────────────────────────────────────────────────────────────────────

// publishServiceDiscovery publishes service switches or read-only status sensors.
func (c *Client) publishServiceDiscovery() {
	if !c.TelemetryEnabled(TopicServices) {
		return
	}
	services := controllers.ValidServiceNames()
	servicesTopic := c.buildTopic(TopicServices)

	for _, svc := range services {
		svcID := sanitizeID(svc)
		displayName := serviceDisplayName(svc)

		opts := haEntityOpts{
			stateTopic: servicesTopic,
			name:       fmt.Sprintf("Service: %s", displayName),
			icon:       serviceIcon(svc),
			template:   fmt.Sprintf("{{ 'ON' if value_json.%s else 'OFF' }}", svc),
		}
		statusID := fmt.Sprintf("service_%s_running", svcID)
		if c.config.DisableCommands {
			opts.entityType = "binary_sensor"
			opts.id = statusID
		} else {
			opts.entityType = "switch"
			opts.id = fmt.Sprintf("service_%s_switch", svcID)
			opts.commandTopic = c.buildCommandTopic("service", svcID, "set")
		}
		c.publishHAEntity(opts)
	}
}

// refreshReadOnlyServiceStates keeps service sensors current when there is no
// MQTT command path to refresh them. It runs only while this session is open.
func (c *Client) refreshReadOnlyServiceStates(ctx context.Context, interval time.Duration) {
	if !c.config.DisableCommands || !c.TelemetryEnabled(TopicServices) {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.publishServiceStates(ctx)
		}
	}
}

// publishServiceStates publishes running states for HA sensors and switches.
func (c *Client) publishServiceStates(ctx context.Context) {
	if ctx.Err() != nil || !c.TelemetryEnabled(TopicServices) {
		return
	}
	c.publishServiceSnapshot(ctx, controllers.NewServiceController().ListServiceStatuses())
}

func (c *Client) publishServiceSnapshot(ctx context.Context, statuses []controllers.ServiceStatus) {
	states := make(map[string]bool, len(statuses))
	for _, svc := range statuses {
		states[svc.Name] = svc.Running
	}

	// Keep the final cancellation check and publish ordered against the
	// reconnect handler. A previous session's sample must not overwrite a
	// freshly published snapshot after its service checks finish late.
	c.mu.RLock()
	defer c.mu.RUnlock()
	if ctx.Err() != nil {
		return
	}
	topic := c.buildTopic(TopicServices)
	if err := c.publishJSON(topic, states); err != nil {
		logger.Warning("MQTT: Failed to publish service states: %v", err)
	}
}

// serviceDisplayName returns a human-friendly display name for a service.
func serviceDisplayName(svc string) string {
	names := map[string]string{
		"docker":    "Docker",
		"libvirt":   "Libvirt",
		"smb":       "Samba (SMB)",
		"nfs":       "NFS",
		"ftp":       "FTP",
		"sshd":      "SSH",
		"nginx":     "Nginx",
		"syslog":    "Syslog",
		"ntpd":      "NTP",
		"avahi":     "Avahi",
		"wireguard": "WireGuard",
	}
	if name, ok := names[svc]; ok {
		return name
	}
	return svc
}

// serviceIcon returns an MDI icon for a service.
func serviceIcon(svc string) string {
	icons := map[string]string{
		"docker":    "mdi:docker",
		"libvirt":   "mdi:desktop-classic",
		"smb":       "mdi:folder-network",
		"nfs":       "mdi:folder-network-outline",
		"ftp":       "mdi:file-upload",
		"sshd":      "mdi:console",
		"nginx":     "mdi:web",
		"syslog":    "mdi:math-log",
		"ntpd":      "mdi:clock-outline",
		"avahi":     "mdi:access-point",
		"wireguard": "mdi:vpn",
	}
	if icon, ok := icons[svc]; ok {
		return icon
	}
	return "mdi:cog"
}

// ──────────────────────────────────────────────────────────────────────────────
// System Controls (Reboot/Shutdown)
// ──────────────────────────────────────────────────────────────────────────────

// publishSystemControlDiscovery publishes HA discovery for system control buttons.
func (c *Client) publishSystemControlDiscovery() {
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("system", "reboot"),
		id:           "system_reboot", name: "System: Reboot",
		icon:        "mdi:restart",
		deviceClass: "restart",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("system", "shutdown"),
		id:           "system_shutdown", name: "System: Shutdown",
		icon: "mdi:power",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Disks (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishDiskDiscovery publishes per-disk HA discovery entities.
func (c *Client) publishDiskDiscovery(disks []dto.DiskInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	for _, disk := range disks {
		if disk.ID == "" {
			continue
		}
		diskID := sanitizeID(disk.ID)
		diskTopic := c.buildTopic(fmt.Sprintf("disk/%s", diskID))

		if err := c.publishJSON(diskTopic, disk); err != nil {
			logger.Debug("MQTT: Failed to publish disk %s: %v", diskID, err)
			continue
		}

		prefix := fmt.Sprintf("disk_%s", diskID)
		displayName := disk.Name
		if displayName == "" {
			displayName = disk.ID
		}

		ids := c.publishDiskEntities(diskTopic, prefix, displayName, diskID)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("disks", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishDiskEntities publishes HA discovery entities for a single disk.
func (c *Client) publishDiskEntities(topic, prefix, displayName, diskID string) []string {
	ids := []string{
		prefix + "_temp",
		prefix + "_status",
		prefix + "_smart_status",
		prefix + "_usage",
		prefix + "_used",
		prefix + "_free",
		prefix + "_spin_state",
		prefix + "_power_hours",
		prefix + "_io_util",
		prefix + "_healthy",
		prefix + "_spin_up",
		prefix + "_spin_down",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_temp", name: fmt.Sprintf("Disk: %s Temperature", displayName), unit: "°C",
		icon: "mdi:thermometer", template: optionalNumberTemplate("value_json", "temperature_celsius", -1),
		deviceClass: "temperature", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_status", name: fmt.Sprintf("Disk: %s Status", displayName),
		icon: "mdi:harddisk", template: "{{ value_json.status }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_smart_status", name: fmt.Sprintf("Disk: %s SMART Status", displayName),
		icon: "mdi:harddisk", template: "{{ value_json.smart_status }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_usage", name: fmt.Sprintf("Disk: %s Usage", displayName), unit: "%",
		icon: "mdi:chart-pie", template: "{{ value_json.usage_percent | default(0) | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_used", name: fmt.Sprintf("Disk: %s Used", displayName), unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_free", name: fmt.Sprintf("Disk: %s Free", displayName), unit: "B",
		icon: "mdi:harddisk", template: "{{ value_json.free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_spin_state", name: fmt.Sprintf("Disk: %s Spin State", displayName),
		icon: "mdi:rotate-3d-variant", template: "{{ value_json.spin_state | default('unknown') }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_power_hours", name: fmt.Sprintf("Disk: %s Power On Hours", displayName), unit: "h",
		icon: "mdi:clock-outline", template: "{{ value_json.power_on_hours | default(0) }}",
		deviceClass: "duration", stateClass: "total_increasing",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_io_util", name: fmt.Sprintf("Disk: %s I/O Utilization", displayName), unit: "%",
		icon: "mdi:speedometer", template: "{{ value_json.io_utilization_percent | default(0) | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_healthy", name: fmt.Sprintf("Disk: %s Healthy", displayName),
		icon: "mdi:check-circle", template: "{{ 'ON' if value_json.smart_status == 'PASSED' else 'OFF' }}",
		deviceClass: "safety",
	})

	// Disk spin buttons
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("disk", diskID, "spin_up"),
		id:           prefix + "_spin_up", name: fmt.Sprintf("Disk: %s Spin Up", displayName),
		icon: "mdi:rotate-right",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("disk", diskID, "spin_down"),
		id:           prefix + "_spin_down", name: fmt.Sprintf("Disk: %s Spin Down", displayName),
		icon: "mdi:stop-circle",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// Docker Containers (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishContainerDiscovery publishes per-container HA discovery entities.
func (c *Client) publishContainerDiscovery(containers []dto.ContainerInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	containersTopic := c.buildTopic("docker/containers")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: containersTopic,
		id: "docker_total", name: "Docker: Total Containers",
		icon: "mdi:docker", template: "{{ value_json | length }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: containersTopic,
		id: "docker_running", name: "Docker: Running Containers",
		icon: "mdi:docker", template: "{{ value_json | selectattr('state', 'eq', 'running') | list | length }}",
		stateClass: "measurement",
	})
	currentIDs = append(currentIDs, "docker_total", "docker_running")

	for _, container := range containers {
		nameID := sanitizeID(container.Name)
		containerTopic := c.buildTopic(fmt.Sprintf("docker/%s", nameID))

		if err := c.publishJSON(containerTopic, container); err != nil {
			logger.Debug("MQTT: Failed to publish container %s: %v", nameID, err)
			continue
		}

		prefix := fmt.Sprintf("container_%s", nameID)

		ids := c.publishContainerEntities(containerTopic, prefix, container.Name, nameID)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("containers", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishContainerEntities publishes HA discovery entities for a single container.
func (c *Client) publishContainerEntities(topic, prefix, displayName, nameID string) []string {
	ids := []string{
		prefix + "_state",
		prefix + "_cpu",
		prefix + "_memory",
		prefix + "_net_rx",
		prefix + "_net_tx",
		prefix + "_mac",
		prefix + "_switch",
		prefix + "_restart",
		prefix + "_pause",
		prefix + "_unpause",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_state", name: fmt.Sprintf("Docker: %s Running", displayName),
		icon: "mdi:docker", template: "{{ 'ON' if value_json.state == 'running' else 'OFF' }}",
		deviceClass: "running",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_cpu", name: fmt.Sprintf("Docker: %s CPU", displayName), unit: "%",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.cpu_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_memory", name: fmt.Sprintf("Docker: %s Memory", displayName), unit: "B",
		icon: "mdi:memory", template: "{{ value_json.memory_usage_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_net_rx", name: fmt.Sprintf("Docker: %s Network RX", displayName), unit: "B",
		icon: "mdi:download", template: "{{ value_json.network_rx_bytes }}",
		deviceClass: "data_size", stateClass: "total_increasing",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_net_tx", name: fmt.Sprintf("Docker: %s Network TX", displayName), unit: "B",
		icon: "mdi:upload", template: "{{ value_json.network_tx_bytes }}",
		deviceClass: "data_size", stateClass: "total_increasing",
	})
	// MAC address (Docker 29 / Unraid 7.3 fixed-MAC support)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_mac", name: fmt.Sprintf("Docker: %s MAC Address", displayName),
		icon:           "mdi:ethernet",
		template:       "{{ value_json.mac_address | default('') }}",
		entityCategory: "diagnostic",
	})

	// Power switch (start/stop)
	c.publishHAEntity(haEntityOpts{
		entityType: "switch", stateTopic: topic,
		commandTopic: c.buildCommandTopic("docker", nameID, "set"),
		id:           prefix + "_switch", name: fmt.Sprintf("Docker: %s Power", displayName),
		icon: "mdi:docker", template: "{{ value_json.state }}",
		stateOn: "running", stateOff: "exited",
	})

	// Action buttons
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("docker", nameID, "restart"),
		id:           prefix + "_restart", name: fmt.Sprintf("Docker: %s Restart", displayName),
		icon:        "mdi:restart",
		deviceClass: "restart",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("docker", nameID, "pause"),
		id:           prefix + "_pause", name: fmt.Sprintf("Docker: %s Pause", displayName),
		icon: "mdi:pause-circle",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("docker", nameID, "unpause"),
		id:           prefix + "_unpause", name: fmt.Sprintf("Docker: %s Unpause", displayName),
		icon: "mdi:play-circle",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// VMs (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishVMDiscovery publishes per-VM HA discovery entities.
func (c *Client) publishVMDiscovery(vms []dto.VMInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	vmsTopic := c.buildTopic("vm/list")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: vmsTopic,
		id: "vm_total", name: "VM: Total",
		icon: "mdi:desktop-classic", template: "{{ value_json | length }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: vmsTopic,
		id: "vm_running", name: "VM: Running",
		icon: "mdi:desktop-classic", template: "{{ value_json | selectattr('state', 'eq', 'running') | list | length }}",
		stateClass: "measurement",
	})
	currentIDs = append(currentIDs, "vm_total", "vm_running")

	for _, vm := range vms {
		nameID := sanitizeID(vm.Name)
		vmTopic := c.buildTopic(fmt.Sprintf("vm/%s", nameID))

		if err := c.publishJSON(vmTopic, vm); err != nil {
			logger.Debug("MQTT: Failed to publish VM %s: %v", nameID, err)
			continue
		}

		prefix := fmt.Sprintf("vm_%s", nameID)

		ids := c.publishVMEntities(vmTopic, prefix, vm.Name, nameID)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("vms", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishVMEntities publishes HA discovery entities for a single VM.
func (c *Client) publishVMEntities(topic, prefix, displayName, nameID string) []string {
	ids := []string{
		prefix + "_state",
		prefix + "_guest_cpu",
		prefix + "_host_cpu",
		prefix + "_memory_used",
		prefix + "_memory_allocated",
		prefix + "_switch",
		prefix + "_restart",
		prefix + "_pause",
		prefix + "_resume",
		prefix + "_hibernate",
		prefix + "_force_stop",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_state", name: fmt.Sprintf("VM: %s Running", displayName),
		icon: "mdi:desktop-classic", template: "{{ 'ON' if value_json.state == 'running' else 'OFF' }}",
		deviceClass: "running",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_guest_cpu", name: fmt.Sprintf("VM: %s Guest CPU", displayName), unit: "%",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.guest_cpu_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_host_cpu", name: fmt.Sprintf("VM: %s Host CPU", displayName), unit: "%",
		icon: "mdi:cpu-64-bit", template: "{{ value_json.host_cpu_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_memory_used", name: fmt.Sprintf("VM: %s Memory Used", displayName), unit: "B",
		icon: "mdi:memory", template: "{{ value_json.memory_used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_memory_allocated", name: fmt.Sprintf("VM: %s Memory Allocated", displayName), unit: "B",
		icon: "mdi:memory", template: "{{ value_json.memory_allocated_bytes }}",
		deviceClass: "data_size", entityCategory: "diagnostic",
	})

	// Power switch (start/stop)
	c.publishHAEntity(haEntityOpts{
		entityType: "switch", stateTopic: topic,
		commandTopic: c.buildCommandTopic("vm", nameID, "set"),
		id:           prefix + "_switch", name: fmt.Sprintf("VM: %s Power", displayName),
		icon: "mdi:desktop-classic", template: "{{ value_json.state }}",
		stateOn: "running", stateOff: "shut off",
	})

	// Action buttons
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("vm", nameID, "restart"),
		id:           prefix + "_restart", name: fmt.Sprintf("VM: %s Restart", displayName),
		icon:        "mdi:restart",
		deviceClass: "restart",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("vm", nameID, "pause"),
		id:           prefix + "_pause", name: fmt.Sprintf("VM: %s Pause", displayName),
		icon: "mdi:pause-circle",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("vm", nameID, "resume"),
		id:           prefix + "_resume", name: fmt.Sprintf("VM: %s Resume", displayName),
		icon: "mdi:play-circle",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("vm", nameID, "hibernate"),
		id:           prefix + "_hibernate", name: fmt.Sprintf("VM: %s Hibernate", displayName),
		icon: "mdi:power-sleep",
	})
	c.publishHAEntity(haEntityOpts{
		entityType:   "button",
		commandTopic: c.buildCommandTopic("vm", nameID, "force_stop"),
		id:           prefix + "_force_stop", name: fmt.Sprintf("VM: %s Force Stop", displayName),
		icon: "mdi:power-off",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// GPU (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishGPUDiscovery publishes per-GPU HA discovery entities.
func (c *Client) publishGPUDiscovery(gpus []*dto.GPUMetrics) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	for _, gpu := range gpus {
		if gpu == nil || !gpu.Available {
			continue
		}
		gpuID := sanitizeID(fmt.Sprintf("%d", gpu.Index))
		gpuTopic := c.buildTopic(fmt.Sprintf("gpu/%s", gpuID))

		if err := c.publishJSON(gpuTopic, gpu); err != nil {
			logger.Debug("MQTT: Failed to publish GPU %s: %v", gpuID, err)
			continue
		}

		prefix := fmt.Sprintf("gpu_%s", gpuID)
		displayName := gpu.Name
		if displayName == "" {
			displayName = fmt.Sprintf("GPU %d", gpu.Index)
		}

		ids := c.publishGPUEntities(gpuTopic, prefix, displayName)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("gpus", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishGPUEntities publishes HA discovery entities for a single GPU.
func (c *Client) publishGPUEntities(topic, prefix, displayName string) []string {
	ids := []string{
		prefix + "_temp",
		prefix + "_memory_temp",
		prefix + "_util",
		prefix + "_mem_util",
		prefix + "_mem_used",
		prefix + "_power",
		prefix + "_fan",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_temp", name: fmt.Sprintf("GPU: %s Temperature", displayName), unit: "°C",
		icon: "mdi:thermometer", template: optionalNumberTemplate("value_json", "temperature_celsius", -1),
		deviceClass: "temperature", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_memory_temp", name: fmt.Sprintf("GPU: %s Memory Temperature", displayName), unit: "°C",
		icon: "mdi:thermometer", template: optionalNumberTemplate("value_json", "memory_temperature_celsius", -1),
		deviceClass: "temperature", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_util", name: fmt.Sprintf("GPU: %s Utilization", displayName), unit: "%",
		icon: "mdi:expansion-card", template: "{{ value_json.utilization_gpu_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_mem_util", name: fmt.Sprintf("GPU: %s Memory Utilization", displayName), unit: "%",
		icon: "mdi:expansion-card", template: optionalNumberTemplate("value_json", "utilization_memory_percent", 1),
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_mem_used", name: fmt.Sprintf("GPU: %s Memory Used", displayName), unit: "B",
		icon: "mdi:memory", template: optionalNumberTemplate("value_json", "memory_used_bytes", -1),
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_power", name: fmt.Sprintf("GPU: %s Power Draw", displayName), unit: "W",
		icon: "mdi:lightning-bolt", template: optionalNumberTemplate("value_json", "power_draw_watts", 1),
		deviceClass: "power", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_fan", name: fmt.Sprintf("GPU: %s Fan Speed", displayName), unit: "%",
		icon: "mdi:fan", template: "{{ value_json.fan_speed_percent | default(0) | round(0) }}",
		stateClass: "measurement",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// Network (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// isPhysicalInterface returns true if the interface is a physical or meaningful
// network interface that should be exposed as an HA entity.
func isPhysicalInterface(name string) bool {
	if strings.HasPrefix(name, "veth") {
		return false
	}
	if strings.HasPrefix(name, "tunl") || strings.HasPrefix(name, "tun") {
		return false
	}
	if strings.HasPrefix(name, "virbr") {
		return false
	}
	if name == "docker0" {
		return false
	}
	if strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "br_") {
		return false
	}
	if strings.HasPrefix(name, "shim-") || strings.HasPrefix(name, "shim_") {
		return false
	}
	if strings.HasPrefix(name, "vhost") {
		return false
	}
	return true
}

// publishNetworkDiscovery publishes per-network-interface HA discovery entities.
func (c *Client) publishNetworkDiscovery(interfaces []dto.NetworkInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	for _, iface := range interfaces {
		if !isPhysicalInterface(iface.Name) {
			continue
		}

		ifaceID := sanitizeID(iface.Name)
		ifaceTopic := c.buildTopic(fmt.Sprintf("network/%s", ifaceID))

		if err := c.publishJSON(ifaceTopic, iface); err != nil {
			logger.Debug("MQTT: Failed to publish network %s: %v", ifaceID, err)
			continue
		}

		prefix := fmt.Sprintf("net_%s", ifaceID)
		displayName := iface.Name

		ids := c.publishNetworkEntities(ifaceTopic, prefix, displayName)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("network", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishNetworkEntities publishes HA discovery entities for a single network interface.
func (c *Client) publishNetworkEntities(topic, prefix, displayName string) []string {
	ids := []string{
		prefix + "_state",
		prefix + "_speed",
		prefix + "_rx",
		prefix + "_tx",
		prefix + "_errors_rx",
		prefix + "_errors_tx",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_state", name: fmt.Sprintf("Network: %s Link", displayName),
		icon: "mdi:ethernet", template: "{{ 'ON' if value_json.state == 'up' else 'OFF' }}",
		deviceClass: "connectivity",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_speed", name: fmt.Sprintf("Network: %s Speed", displayName), unit: "Mbit/s",
		icon: "mdi:speedometer", template: "{{ value_json.speed_mbps }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_rx", name: fmt.Sprintf("Network: %s Throughput In", displayName), unit: "B/s",
		icon: "mdi:download", template: "{{ value_json.rx_bytes_per_sec | round(1) }}",
		deviceClass: "data_rate", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_tx", name: fmt.Sprintf("Network: %s Throughput Out", displayName), unit: "B/s",
		icon: "mdi:upload", template: "{{ value_json.tx_bytes_per_sec | round(1) }}",
		deviceClass: "data_rate", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_errors_rx", name: fmt.Sprintf("Network: %s RX Errors", displayName),
		icon: "mdi:alert-circle", template: "{{ value_json.errors_received }}",
		stateClass: "total_increasing", entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_errors_tx", name: fmt.Sprintf("Network: %s TX Errors", displayName),
		icon: "mdi:alert-circle", template: "{{ value_json.errors_sent }}",
		stateClass: "total_increasing", entityCategory: "diagnostic",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// Shares (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishShareDiscovery publishes per-share HA discovery entities.
func (c *Client) publishShareDiscovery(shares []dto.ShareInfo) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	for _, share := range shares {
		shareID := sanitizeID(share.Name)
		shareTopic := c.buildTopic(fmt.Sprintf("shares/%s", shareID))

		if err := c.publishJSON(shareTopic, share); err != nil {
			logger.Debug("MQTT: Failed to publish share %s: %v", shareID, err)
			continue
		}

		prefix := fmt.Sprintf("share_%s", shareID)
		displayName := share.Name

		ids := c.publishShareEntities(shareTopic, prefix, displayName)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("shares", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishShareEntities publishes HA discovery entities for a single share.
func (c *Client) publishShareEntities(topic, prefix, displayName string) []string {
	ids := []string{
		prefix + "_usage",
		prefix + "_used",
		prefix + "_free",
		prefix + "_storage_used",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_usage", name: fmt.Sprintf("Share: %s Storage Usage", displayName), unit: "%",
		icon: "mdi:folder", template: "{{ value_json.storage_usage_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_used", name: fmt.Sprintf("Share: %s Used", displayName), unit: "B",
		icon: "mdi:folder", template: optionalNumberTemplate("value_json", "used_bytes", -1),
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_free", name: fmt.Sprintf("Share: %s Storage Free", displayName), unit: "B",
		icon: "mdi:folder", template: "{{ value_json.storage_free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_storage_used", name: fmt.Sprintf("Share: %s Storage Used", displayName), unit: "B",
		icon: "mdi:folder", template: "{{ value_json.storage_used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// ZFS (per-item)
// ──────────────────────────────────────────────────────────────────────────────

// publishZFSDiscovery publishes per-pool HA discovery entities.
func (c *Client) publishZFSDiscovery(pools []dto.ZFSPool) {
	if !c.config.HomeAssistantMode {
		return
	}

	var currentIDs []string

	for _, pool := range pools {
		poolID := sanitizeID(pool.Name)
		suffix := "zfs/" + poolID
		if _, shared := sharedZFSPoolID(suffix); shared {
			// Keep the entity IDs and use a distinct state topic for a pool
			// whose name would otherwise alias an aggregate topic.
			suffix = TopicZFSPools + "/" + poolID
		}
		poolTopic := c.buildTopic(suffix)

		if err := c.publishJSON(poolTopic, pool); err != nil {
			logger.Debug("MQTT: Failed to publish ZFS pool %s: %v", poolID, err)
			continue
		}

		prefix := fmt.Sprintf("zfs_%s", poolID)
		displayName := pool.Name

		ids := c.publishZFSEntities(poolTopic, prefix, displayName)
		currentIDs = append(currentIDs, ids...)
	}

	removed := c.tracker.update("zfs", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishZFSEntities publishes HA discovery entities for a single ZFS pool.
func (c *Client) publishZFSEntities(topic, prefix, displayName string) []string {
	ids := []string{
		prefix + "_health",
		prefix + "_capacity",
		prefix + "_free",
		prefix + "_fragmentation",
		prefix + "_errors",
		prefix + "_healthy",
		prefix + "_corrupted_files",
	}

	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_health", name: fmt.Sprintf("ZFS: %s Health", displayName),
		icon: "mdi:database", template: "{{ value_json.health }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_capacity", name: fmt.Sprintf("ZFS: %s Usage", displayName), unit: "%",
		icon: "mdi:database", template: "{{ value_json.capacity_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_free", name: fmt.Sprintf("ZFS: %s Free", displayName), unit: "B",
		icon: "mdi:database", template: "{{ value_json.free_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_fragmentation", name: fmt.Sprintf("ZFS: %s Fragmentation", displayName), unit: "%",
		icon: "mdi:chart-scatter-plot", template: "{{ value_json.fragmentation_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_errors", name: fmt.Sprintf("ZFS: %s Errors", displayName),
		icon:       "mdi:alert-circle",
		template:   "{{ (value_json.read_errors | default(0)) + (value_json.write_errors | default(0)) + (value_json.checksum_errors | default(0)) }}",
		stateClass: "total_increasing",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_healthy", name: fmt.Sprintf("ZFS: %s Healthy", displayName),
		icon: "mdi:check-circle", template: "{{ 'ON' if value_json.health == 'ONLINE' else 'OFF' }}",
		deviceClass: "safety",
	})
	// Corrupted file count (Unraid 7.3 / ZFS 2.4.1 surfaces these without a scrub)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_corrupted_files", name: fmt.Sprintf("ZFS: %s Corrupted Files", displayName),
		icon:       "mdi:file-alert",
		template:   "{{ (value_json.corrupted_files or []) | count }}",
		stateClass: "measurement",
	})

	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// NUT UPS
// ──────────────────────────────────────────────────────────────────────────────

// publishNUTDiscovery publishes HA discovery for NUT UPS metrics.
// NUTResponse.Status is a pointer — templates use | default() guards for nil safety,
// and numeric readings use optionalNumberTemplate, which also checks Status exists.
func (c *Client) publishNUTDiscovery() {
	topic := c.buildTopic("nut/status")
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "nut_connected", name: "NUT: UPS Connected",
		icon:        "mdi:battery-charging",
		template:    "{{ 'ON' if value_json.status.connected | default(false) else 'OFF' }}",
		deviceClass: "connectivity",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_status", name: "NUT: UPS Status",
		icon:     "mdi:battery-charging",
		template: "{{ value_json.status.status | default('unknown') }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_battery_charge", name: "NUT: Battery Charge", unit: "%",
		icon:        "mdi:battery",
		template:    optionalNumberTemplate("value_json.status", "battery_charge_percent", 0),
		deviceClass: "battery", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_battery_runtime", name: "NUT: Battery Runtime", unit: "s",
		icon:        "mdi:clock-outline",
		template:    optionalNumberTemplate("value_json.status", "battery_runtime_seconds", -1),
		deviceClass: "duration", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_load", name: "NUT: Load", unit: "%",
		icon:       "mdi:gauge",
		template:   optionalNumberTemplate("value_json.status", "load_percent", 1),
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_realpower", name: "NUT: Real Power", unit: "W",
		icon:        "mdi:lightning-bolt",
		template:    optionalNumberTemplate("value_json.status", "realpower_watts", 0),
		deviceClass: "power", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_input_voltage", name: "NUT: Input Voltage", unit: "V",
		icon:        "mdi:sine-wave",
		template:    optionalNumberTemplate("value_json.status", "input_voltage", 1),
		deviceClass: "voltage", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_output_voltage", name: "NUT: Output Voltage", unit: "V",
		icon:        "mdi:sine-wave",
		template:    optionalNumberTemplate("value_json.status", "output_voltage", 1),
		deviceClass: "voltage", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "nut_model", name: "NUT: UPS Model",
		icon:           "mdi:battery-charging",
		template:       "{{ value_json.status.model | default('') }}",
		entityCategory: "diagnostic",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Hardware Info
// ──────────────────────────────────────────────────────────────────────────────

// publishHardwareDiscovery publishes HA discovery for hardware information.
func (c *Client) publishHardwareDiscovery() {
	topic := c.buildTopic("hardware")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "bios_version", name: "Hardware: BIOS Version",
		icon:           "mdi:chip",
		template:       "{{ value_json.bios.version | default('') }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "bios_date", name: "Hardware: BIOS Release Date",
		icon:           "mdi:calendar",
		template:       "{{ value_json.bios.release_date | default('') }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "board_manufacturer", name: "Hardware: Board Manufacturer",
		icon:           "mdi:factory",
		template:       "{{ value_json.baseboard.manufacturer | default('') }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "board_model", name: "Hardware: Board Model",
		icon:           "mdi:circuit-board",
		template:       "{{ value_json.baseboard.product_name | default('') }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "cpu_max_speed", name: "Hardware: CPU Max Speed", unit: "MHz",
		icon:           "mdi:cpu-64-bit",
		template:       "{{ value_json.cpu.max_speed_mhz | default(0) }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "memory_slots_total", name: "Hardware: Memory Slots",
		icon:           "mdi:memory",
		template:       "{{ value_json.memory_array.number_of_devices | default(0) }}",
		entityCategory: "diagnostic",
	})
	// Chassis serial (new in Unraid 7.3)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "chassis_serial", name: "Hardware: Chassis Serial",
		icon:           "mdi:barcode",
		template:       "{{ value_json.chassis.serial_number | default('') }}",
		entityCategory: "diagnostic",
	})
	// TPM presence (Unraid 7.3 TPM-based licensing)
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "tpm_present", name: "Hardware: TPM Present",
		icon:           "mdi:shield-key",
		template:       "{{ 'ON' if value_json.tpm.present | default(false) else 'OFF' }}",
		entityCategory: "diagnostic",
	})
	// Boot device type (Unraid 7.3 internal boot)
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "boot_device_type", name: "Hardware: Boot Device Type",
		icon:           "mdi:usb-flash-drive",
		template:       "{{ value_json.boot.device_type | default('unknown') }}",
		entityCategory: "diagnostic",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Registration / License
// ──────────────────────────────────────────────────────────────────────────────

// publishRegistrationDiscovery publishes HA discovery for Unraid license/registration info.
func (c *Client) publishRegistrationDiscovery() {
	topic := c.buildTopic("registration")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "registration_state", name: "Registration: State",
		icon:     "mdi:license",
		template: "{{ value_json.state }}",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "registration_type", name: "Registration: Type",
		icon:           "mdi:tag",
		template:       "{{ value_json.type }}",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: "registration_valid", name: "Registration: Valid",
		icon:        "mdi:check-decagram",
		template:    "{{ 'ON' if value_json.state == 'valid' else 'OFF' }}",
		deviceClass: "safety",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "registration_expiry", name: "Registration: Expiry",
		icon:        "mdi:calendar-clock",
		template:    "{{ value_json.expiration }}",
		deviceClass: "timestamp",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Unassigned Devices
// ──────────────────────────────────────────────────────────────────────────────

// publishUnassignedDiscovery publishes per-device HA discovery for unassigned devices.
func (c *Client) publishUnassignedDiscovery(list *dto.UnassignedDeviceList) {
	if !c.config.HomeAssistantMode {
		return
	}
	if list == nil {
		return
	}
	var currentIDs []string
	for _, dev := range list.Devices {
		if dev.Device == "" {
			continue
		}
		devID := sanitizeID(dev.Device)
		devTopic := c.buildTopic(fmt.Sprintf("unassigned/%s", devID))
		if err := c.publishJSON(devTopic, dev); err != nil {
			logger.Debug("MQTT: Failed to publish unassigned device %s: %v", devID, err)
		}
		displayName := dev.Model
		if displayName == "" {
			displayName = dev.Device
		}
		ids := c.publishUnassignedEntities(devTopic, fmt.Sprintf("unassigned_%s", devID), displayName, dev)
		currentIDs = append(currentIDs, ids...)
	}
	c.setRemoteShareSources(indexRemoteShareSources(list.RemoteShares))
	for _, share := range list.RemoteShares {
		if share.MountPoint == "" {
			continue
		}
		shareID := sanitizeID(share.MountPoint)
		shareTopic := c.buildTopic(fmt.Sprintf("unassigned/remote/%s", shareID))
		if err := c.publishJSON(shareTopic, share); err != nil {
			logger.Debug("MQTT: Failed to publish remote share %s: %v", shareID, err)
		}
		ids := c.publishRemoteShareEntities(shareTopic, fmt.Sprintf("remote_share_%s", shareID), remoteShareDisplayName(share), shareID, share.Type)
		currentIDs = append(currentIDs, ids...)
	}
	removed := c.tracker.update("unassigned", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishRemoteShareStates re-collects remote share states and publishes them
// to MQTT immediately, as well as publishing the updated UnassignedDeviceList
// onto the event bus.
func (c *Client) publishRemoteShareStates() {
	if c.domainCtx == nil {
		return
	}
	unassignedCollector := collectors.NewUnassignedCollector(c.domainCtx)
	shares := unassignedCollector.CollectRemoteShares()

	// Publish to event bus first so internal subscribers (API cache, WebSocket) get immediate updates
	if c.domainCtx.Hub != nil {
		deviceList := &dto.UnassignedDeviceList{
			Devices:      unassignedCollector.CollectUnassignedDevices(),
			RemoteShares: shares,
			Timestamp:    time.Now(),
		}
		domain.Publish(c.domainCtx.Hub, constants.TopicUnassignedDevicesUpdate, deviceList)
	}

	if !c.TelemetryEnabled(TopicUnassigned) {
		return
	}
	for _, share := range shares {
		if share.MountPoint == "" {
			continue
		}
		shareID := sanitizeID(share.MountPoint)
		shareTopic := c.buildTopic(fmt.Sprintf("unassigned/remote/%s", shareID))
		_ = c.publishJSON(shareTopic, share)
	}
}

// remoteShareDisplayName builds a human-friendly label for a remote share.
func remoteShareDisplayName(share dto.UnassignedRemoteShare) string {
	if share.Source != "" {
		return share.Source
	}
	return share.MountPoint
}

// publishRemoteShareEntities publishes HA entity discovery for a single remote
// SMB/NFS/ISO share (mounted status, capacity sensors, and — for toggleable
// SMB/NFS shares — a mount/unmount switch).
func (c *Client) publishRemoteShareEntities(topic, prefix, displayName, shareID, shareType string) []string {
	ids := []string{prefix + "_mounted", prefix + "_usage", prefix + "_used", prefix + "_free"}
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_mounted", name: fmt.Sprintf("Remote Share: %s Mounted", displayName),
		icon:        "mdi:nas",
		template:    "{{ 'ON' if value_json.status == 'mounted' else 'OFF' }}",
		deviceClass: "connectivity",
	})
	// ISO mounts cannot be toggled by source, so only SMB/NFS get a switch.
	if shareType != "iso" {
		ids = append(ids, prefix+"_switch")
		c.publishHAEntity(haEntityOpts{
			entityType: "switch", stateTopic: topic,
			commandTopic: c.buildCommandTopic("unassigned", "remote", shareID, "set"),
			id:           prefix + "_switch", name: fmt.Sprintf("Remote Share: %s Mount", displayName),
			icon:     "mdi:nas",
			template: "{{ value_json.status }}",
			stateOn:  "mounted", stateOff: "unmounted",
		})
	}
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_usage", name: fmt.Sprintf("Remote Share: %s Usage", displayName), unit: "%",
		icon:       "mdi:nas",
		template:   "{{ value_json.usage_percent | default(0) | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_used", name: fmt.Sprintf("Remote Share: %s Used", displayName), unit: "B",
		icon:        "mdi:nas",
		template:    "{{ value_json.used_bytes | default(0) }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_free", name: fmt.Sprintf("Remote Share: %s Free", displayName), unit: "B",
		icon:        "mdi:nas",
		template:    "{{ value_json.free_bytes | default(0) }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	return ids
}

// publishUnassignedEntities publishes HA entity discovery for a single unassigned device.
func (c *Client) publishUnassignedEntities(topic, prefix, displayName string, dev dto.UnassignedDevice) []string {
	ids := []string{prefix + "_connected", prefix + "_temp", prefix + "_spin_state"}
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_connected", name: fmt.Sprintf("Unassigned: %s Connected", displayName),
		icon:        "mdi:harddisk",
		template:    "{{ 'ON' if value_json.status != 'error' else 'OFF' }}",
		deviceClass: "connectivity",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_temp", name: fmt.Sprintf("Unassigned: %s Temperature", displayName), unit: "°C",
		icon:        "mdi:thermometer",
		template:    "{{ value_json.temperature_celsius | default(0) }}",
		deviceClass: "temperature", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_spin_state", name: fmt.Sprintf("Unassigned: %s Spin State", displayName),
		icon:     "mdi:rotate-3d-variant",
		template: "{{ value_json.spin_state | default('unknown') }}",
	})
	for i, part := range dev.Partitions {
		partPrefix := fmt.Sprintf("%s_part%d", prefix, i+1)
		partLabel := part.Label
		if partLabel == "" {
			partLabel = fmt.Sprintf("Part %d", part.PartitionNumber)
		}
		ids = append(ids, partPrefix+"_usage", partPrefix+"_used", partPrefix+"_free")
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id:   partPrefix + "_usage",
			name: fmt.Sprintf("Unassigned: %s %s Usage", displayName, partLabel), unit: "%",
			icon:       "mdi:harddisk",
			template:   fmt.Sprintf("{{ value_json.partitions[%d].usage_percent | default(0) | round(1) }}", i),
			stateClass: "measurement",
		})
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id:   partPrefix + "_used",
			name: fmt.Sprintf("Unassigned: %s %s Used", displayName, partLabel), unit: "B",
			icon:        "mdi:harddisk",
			template:    fmt.Sprintf("{{ value_json.partitions[%d].used_bytes | default(0) }}", i),
			deviceClass: "data_size", stateClass: "measurement",
		})
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id:   partPrefix + "_free",
			name: fmt.Sprintf("Unassigned: %s %s Free", displayName, partLabel), unit: "B",
			icon:        "mdi:harddisk",
			template:    fmt.Sprintf("{{ value_json.partitions[%d].free_bytes | default(0) }}", i),
			deviceClass: "data_size", stateClass: "measurement",
		})
	}
	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// ZFS Datasets
// ──────────────────────────────────────────────────────────────────────────────

// publishZFSDatasetDiscovery publishes per-dataset HA discovery for ZFS datasets.
func (c *Client) publishZFSDatasetDiscovery(datasets []dto.ZFSDataset) {
	if !c.config.HomeAssistantMode {
		return
	}
	var currentIDs []string
	for _, ds := range datasets {
		if ds.Name == "" {
			continue
		}
		dsID := sanitizeID(ds.Name)
		dsTopic := c.buildTopic(fmt.Sprintf("zfs/datasets/%s", dsID))
		if err := c.publishJSON(dsTopic, ds); err != nil {
			logger.Debug("MQTT: Failed to publish ZFS dataset %s: %v", dsID, err)
			continue
		}
		ids := c.publishZFSDatasetEntities(dsTopic, fmt.Sprintf("zfs_ds_%s", dsID), ds.Name)
		currentIDs = append(currentIDs, ids...)
	}
	removed := c.tracker.update("zfs_datasets", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// publishZFSDatasetEntities publishes HA entity discovery for a single ZFS dataset.
func (c *Client) publishZFSDatasetEntities(topic, prefix, displayName string) []string {
	ids := []string{prefix + "_used", prefix + "_available", prefix + "_compress_ratio", prefix + "_readonly"}
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_used", name: fmt.Sprintf("ZFS Dataset: %s Used", displayName), unit: "B",
		icon:        "mdi:database",
		template:    "{{ value_json.used_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_available", name: fmt.Sprintf("ZFS Dataset: %s Available", displayName), unit: "B",
		icon:        "mdi:database",
		template:    "{{ value_json.available_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: prefix + "_compress_ratio", name: fmt.Sprintf("ZFS Dataset: %s Compression Ratio", displayName),
		icon:       "mdi:zip-box",
		template:   "{{ value_json.compress_ratio | round(2) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: prefix + "_readonly", name: fmt.Sprintf("ZFS Dataset: %s Read-Only", displayName),
		icon:     "mdi:lock",
		template: "{{ 'ON' if value_json.readonly else 'OFF' }}",
	})
	return ids
}

// ──────────────────────────────────────────────────────────────────────────────
// ZFS Snapshots
// ──────────────────────────────────────────────────────────────────────────────

// publishZFSSnapshotDiscovery publishes aggregate HA discovery for ZFS snapshots.
func (c *Client) publishZFSSnapshotDiscovery() {
	topic := c.buildTopic("zfs/snapshots")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "zfs_snapshot_count", name: "ZFS: Snapshot Count",
		icon:       "mdi:camera",
		template:   "{{ value_json | length }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "zfs_snapshot_total_size", name: "ZFS: Snapshot Total Size", unit: "B",
		icon:        "mdi:camera",
		template:    "{{ value_json | sum(attribute='used_bytes') | default(0) }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// ZFS ARC Stats
// ──────────────────────────────────────────────────────────────────────────────

// publishZFSARCDiscovery publishes HA discovery for ZFS ARC cache statistics.
func (c *Client) publishZFSARCDiscovery() {
	topic := c.buildTopic("zfs/arc")
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_size", name: "ZFS ARC: Size", unit: "B",
		icon:        "mdi:memory",
		template:    "{{ value_json.size_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_target_size", name: "ZFS ARC: Target Size", unit: "B",
		icon:        "mdi:memory",
		template:    "{{ value_json.target_size_bytes }}",
		deviceClass: "data_size", stateClass: "measurement",
		entityCategory: "diagnostic",
	})
	// Configured zfs_arc_max (0 = auto) — Unraid 7.3 first-class tunable
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_configured_max", name: "ZFS ARC: Configured Max", unit: "B",
		icon:        "mdi:memory",
		template:    "{{ value_json.configured_max_bytes | default(0) }}",
		deviceClass: "data_size", stateClass: "measurement",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_hit_ratio", name: "ZFS ARC: Hit Ratio", unit: "%",
		icon:       "mdi:chart-line",
		template:   "{{ value_json.hit_ratio_percent | round(1) }}",
		stateClass: "measurement",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_l2_size", name: "ZFS L2ARC: Size", unit: "B",
		icon:        "mdi:memory",
		template:    "{{ value_json.l2_size_bytes | default(0) }}",
		deviceClass: "data_size", stateClass: "measurement",
		entityCategory: "diagnostic",
	})
	c.publishHAEntity(haEntityOpts{
		entityType: "sensor", stateTopic: topic,
		id: "arc_l2_hit_ratio", name: "ZFS L2ARC: Hit Ratio", unit: "%",
		icon:           "mdi:chart-line",
		template:       "{{ ((value_json.l2_hits | default(0)) / ((value_json.l2_hits | default(0)) + (value_json.l2_misses | default(0))) * 100) | round(1) if ((value_json.l2_hits | default(0)) + (value_json.l2_misses | default(0))) > 0 else 0 }}",
		stateClass:     "measurement",
		entityCategory: "diagnostic",
	})
}

// ──────────────────────────────────────────────────────────────────────────────
// Fan Control Discovery
// ──────────────────────────────────────────────────────────────────────────────

// publishFanControlDiscovery publishes per-fan HA discovery entities from fan control data.
func (c *Client) publishFanControlDiscovery(status *dto.FanControlStatus) {
	if !c.config.HomeAssistantMode {
		return
	}

	topic := c.buildTopic("fancontrol")
	var currentIDs []string

	for _, fan := range status.Fans {
		fanID := "fanctrl_" + sanitizeID(fan.ID)

		// Fan RPM sensor
		rpmID := fanID + "_rpm"
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id: rpmID, name: fmt.Sprintf("Fan Control: %s RPM", fan.Name), unit: "RPM",
			icon:       "mdi:fan",
			template:   fmt.Sprintf(`{{ (value_json.fans | selectattr('id', 'eq', '%s') | map(attribute='rpm') | first | default(0)) }}`, fan.ID),
			stateClass: "measurement",
		})
		currentIDs = append(currentIDs, rpmID)

		// Fan PWM percent sensor
		pwmID := fanID + "_pwm"
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id: pwmID, name: fmt.Sprintf("Fan Control: %s PWM", fan.Name), unit: "%",
			icon:       "mdi:fan",
			template:   fmt.Sprintf(`{{ (value_json.fans | selectattr('id', 'eq', '%s') | map(attribute='pwm_percent') | first | default(0)) }}`, fan.ID),
			stateClass: "measurement",
		})
		currentIDs = append(currentIDs, pwmID)

		// Fan mode sensor
		modeID := fanID + "_mode"
		c.publishHAEntity(haEntityOpts{
			entityType: "sensor", stateTopic: topic,
			id: modeID, name: fmt.Sprintf("Fan Control: %s Mode", fan.Name),
			icon:     "mdi:fan-clock",
			template: fmt.Sprintf(`{{ (value_json.fans | selectattr('id', 'eq', '%s') | map(attribute='mode') | first | default('unknown')) }}`, fan.ID),
		})
		currentIDs = append(currentIDs, modeID)
	}

	// Fan control enabled binary sensor
	enabledID := "fanctrl_enabled"
	c.publishHAEntity(haEntityOpts{
		entityType: "binary_sensor", stateTopic: topic,
		id: enabledID, name: "Fan Control: Enabled",
		icon:       "mdi:fan-alert",
		template:   `{{ value_json.config.control_enabled }}`,
		payloadOn:  "true",
		payloadOff: "false",
	})
	currentIDs = append(currentIDs, enabledID)

	removed := c.tracker.update("fancontrol", currentIDs)
	for _, id := range removed {
		c.removeHAEntities(id)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Helpers
// ──────────────────────────────────────────────────────────────────────────────

// sanitizeID converts a string into a safe MQTT/HA entity ID.
func sanitizeID(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, " ", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, ".", "_")
	s = strings.ReplaceAll(s, "-", "_")
	return s
}

func isHADiscoveryRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '_' || r == '-'
}

// isValidHADiscoveryID reports whether s satisfies Home Assistant MQTT
// Discovery's ^[a-zA-Z0-9_-]+$ constraint for <node_id> and <object_id>.
func isValidHADiscoveryID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !isHADiscoveryRune(r) {
			return false
		}
	}
	return true
}

// sanitizeHADiscoveryID enforces Home Assistant MQTT Discovery's
// ^[a-zA-Z0-9_-]+$ constraint. Inputs that already match are returned
// byte-for-byte unchanged. Inputs with disallowed characters have each
// disallowed rune replaced with '_' and a deterministic 8-hex SHA-256 suffix
// computed from the original input appended to avoid collisions.
func sanitizeHADiscoveryID(s string) string {
	if s == "" || isValidHADiscoveryID(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 9)
	for _, r := range s {
		if isHADiscoveryRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	sum := sha256.Sum256([]byte(s))
	b.WriteByte('_')
	_, _ = fmt.Fprintf(&b, "%x", sum[:4])
	return b.String()
}
