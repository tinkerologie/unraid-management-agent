package mqtt

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func (c *Client) hasValidDiscoveryPrefix() bool {
	return strings.TrimSpace(c.config.HADiscoveryPrefix) != "" &&
		!strings.ContainsAny(c.config.HADiscoveryPrefix, "+#\x00")
}

func (c *Client) legacyDiscoveryHost() string {
	if strings.TrimSpace(c.hostname) == "" {
		return ""
	}
	return strings.ReplaceAll(c.hostname, " ", "_")
}

func (c *Client) discoveryReconcileFilters() []string {
	if !c.hasValidDiscoveryPrefix() {
		return nil
	}
	host := c.discoveryHost()
	if host == "" || !isValidHADiscoveryID(host) {
		return nil
	}
	filters := []string{c.config.HADiscoveryPrefix + "/+/" + host + "/+/config"}
	if legacyHost := c.legacyDiscoveryHost(); legacyHost != "" && legacyHost != host &&
		!strings.ContainsAny(legacyHost, "/+#\x00") {
		filters = append(filters, c.config.HADiscoveryPrefix+"/+/"+legacyHost+"/+/config")
	}
	return filters
}

func (c *Client) shouldReconcileRetained() bool {
	if strings.ContainsAny(c.config.TopicPrefix, "+#\x00") {
		return false
	}
	if c.config.DisableCommands || len(c.config.DisabledTopics) != 0 {
		return true
	}
	return len(c.discoveryReconcileFilters()) > 0
}

func (c *Client) matchesDiscoveryHost(host string) bool {
	if host == "" {
		return false
	}
	if host == c.discoveryHost() {
		return true
	}
	legacy := c.legacyDiscoveryHost()
	return legacy != "" && host == legacy
}

// reconcileRetained subscribes to the affected namespaces so a restart can
// clean up records produced before this process (including older releases).
// MQTT delivers retained records on subscribe and does not signal the end of
// that replay. Ignore live traffic and let the clean session expire the filters.
func (c *Client) reconcileRetained(ctx context.Context) {
	if strings.ContainsAny(c.config.TopicPrefix, "+#\x00") {
		logger.Warning("MQTT: Cannot reconcile retained records with an invalid topic prefix")
		return
	}

	filters := make(map[string]byte)
	for _, group := range c.config.DisabledTopics {
		resources, known := telemetryTopics[group]
		if !known {
			continue
		}
		filters[c.buildTopic(group)] = 1
		for _, resource := range resources {
			filters[c.buildTopic(resource+"/+")] = 1
		}
	}
	for _, filter := range c.discoveryReconcileFilters() {
		filters[filter] = 1
	}
	if len(filters) == 0 {
		return
	}

	c.clientMu.RLock()
	pahoClient := c.client
	c.clientMu.RUnlock()
	if pahoClient == nil {
		return
	}

	var mu sync.Mutex
	pending := make(map[string]struct{})
	wake := make(chan struct{}, 1)
	token := pahoClient.SubscribeMultiple(filters, func(_ pahomqtt.Client, msg pahomqtt.Message) {
		if ctx.Err() != nil || !c.shouldClearRetained(msg) {
			return
		}
		mu.Lock()
		pending[msg.Topic()] = struct{}{}
		mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	})

	// Keep broker publication off Paho's ordered callback so it can deliver ACKs.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			mu.Lock()
			batch := pending
			pending = make(map[string]struct{})
			mu.Unlock()
			for topic := range batch {
				if ctx.Err() != nil {
					return
				}
				if !c.clearRetained(ctx, topic) && ctx.Err() == nil {
					logger.Warning("MQTT: Could not clear retained record for %q", topic)
				}
			}
		}
	}()
	if !waitForCleanupToken(ctx, token) {
		if ctx.Err() == nil {
			logger.Warning("MQTT: Could not subscribe to reconcile retained records")
		}
		return
	}
	if sub, ok := token.(*pahomqtt.SubscribeToken); ok {
		for filter, qos := range sub.Result() {
			if qos == 0x80 {
				logger.Warning("MQTT: Broker denied the retained cleanup subscription to %q", filter)
			}
		}
	}
}

func (c *Client) clearRetained(ctx context.Context, topic string) bool {
	c.clientMu.RLock()
	pahoClient := c.client
	c.clientMu.RUnlock()
	if pahoClient == nil {
		return false
	}
	suffix := strings.TrimPrefix(topic, c.buildTopic(""))
	qos := byte(1)
	if _, shared := sharedZFSPoolID(suffix); shared && c.TelemetryEnabled(suffix) {
		c.zfsPublishMu.Lock()
		defer c.zfsPublishMu.Unlock()
		if c.zfsPublished[topic] {
			return true // The enabled aggregate already replaced the legacy state.
		}
		// Do not replay a shared-path deletion after reconnect, where it
		// could erase a fresh aggregate. The new session checks it again.
		qos = 0
	}
	return ctx.Err() == nil && waitForCleanupToken(ctx, pahoClient.Publish(topic, qos, true, ""))
}

func waitForCleanupToken(ctx context.Context, token pahomqtt.Token) bool {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case <-token.Done():
		return token.Error() == nil
	}
}

func (c *Client) shouldClearRetained(msg pahomqtt.Message) bool {
	if !msg.Retained() || len(msg.Payload()) == 0 {
		return false
	}

	if c.hasValidDiscoveryPrefix() {
		if relative, underDiscoveryPrefix := strings.CutPrefix(msg.Topic(), c.config.HADiscoveryPrefix+"/"); underDiscoveryPrefix {
			parts := strings.Split(relative, "/")
			if len(parts) == 4 && c.matchesDiscoveryHost(parts[1]) && parts[3] == "config" {
				return c.shouldClearDiscovery(parts[0], parts[1], parts[2], msg.Payload())
			}
		}
	}

	suffix, underTopicPrefix := strings.CutPrefix(msg.Topic(), c.buildTopic(""))
	if !underTopicPrefix {
		return false
	}
	if id, shared := sharedZFSPoolID(suffix); shared &&
		matchesRetainedResource("zfs", id, msg.Payload()) {
		// The pool now uses its own path. Remove the old copy if either
		// owner of the previously shared path is disabled.
		return !c.TelemetryEnabled(TopicZFSPools) || !c.TelemetryEnabled(suffix)
	}
	if _, exact := telemetryTopics[suffix]; exact {
		return !c.TelemetryEnabled(suffix) && !c.isParentResource(msg.Topic(), msg.Payload())
	}
	last := strings.LastIndexByte(suffix, '/')
	if last < 0 {
		return false
	}
	resource, id := suffix[:last], suffix[last+1:]
	group := resourceTopicGroups[resource]
	return group != "" && !c.TelemetryEnabled(group) && matchesRetainedResource(resource, id, msg.Payload())
}

// An exact aggregate can also overlap a parent agent's resource topic. At
// nested prefixes, check the parent resource shape before deleting it.
func (c *Client) isParentResource(topic string, payload []byte) bool {
	last := strings.LastIndexByte(topic, '/')
	if last < 0 {
		return false
	}
	base, id := "/"+topic[:last], topic[last+1:]
	ownPrefix := "/" + c.config.TopicPrefix
	for resource := range retainedResourceFields {
		parent, found := strings.CutSuffix(base, "/"+resource)
		if found && strings.HasPrefix(ownPrefix, parent+"/") &&
			matchesRetainedResource(resource, id, payload) {
			return true
		}
	}
	return false
}

// A wildcard can overlap another agent's nested prefix or a custom topic.
// Legacy resource JSON has no owner field, so verify both the resource ID and
// a field specific to the resource kind before deleting a wildcard match.
var retainedResourceFields = map[string]struct{ id, marker string }{
	"disk":              {"id", "smart_status"},
	"docker":            {"name", "image"},
	"vm":                {"name", "memory_allocated_bytes"},
	"gpu":               {"index", "driver_version"},
	"network":           {"name", "packets_received"},
	"shares":            {"name", "smb_export"},
	"zfs":               {"name", "capacity_percent"},
	TopicZFSPools:       {"name", "capacity_percent"},
	"unassigned":        {"device", "partitions"},
	"unassigned/remote": {"mount_point", "source"},
	TopicZFSDatasets:    {"name", "referenced_bytes"},
}

func matchesRetainedResource(resource, id string, payload []byte) bool {
	fields, ok := retainedResourceFields[resource]
	if !ok || id == "" {
		return false
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(payload, &record) != nil || record[fields.marker] == nil {
		return false
	}
	var name string
	if resource == TopicGPU {
		var index *int
		return json.Unmarshal(record[fields.id], &index) == nil && index != nil && strconv.Itoa(*index) == id
	}
	return json.Unmarshal(record[fields.id], &name) == nil && name != "" && sanitizeID(name) == id
}

func (c *Client) shouldClearDiscovery(entityType, host, id string, payload []byte) bool {
	var record struct {
		dto.HADiscoveryConfig
		Availability []struct {
			Topic string `json:"topic"`
		} `json:"availability"`
	}
	if json.Unmarshal(payload, &record) != nil || record.Device == nil {
		return false
	}
	deviceID := "unraid_" + host
	if !slices.Contains(record.Device.Identifiers, deviceID) || record.UniqueID != deviceID+"_"+id {
		return false
	}

	// Require the same telemetry prefix as well as the same HA host ID.
	availability := c.buildTopic("availability")
	ownsRecord := record.AvailabilityTopic == availability || slices.ContainsFunc(record.Availability, func(a struct {
		Topic string `json:"topic"`
	}) bool {
		return a.Topic == availability
	})
	if !ownsRecord {
		return false
	}
	if !c.config.HomeAssistantMode {
		return true
	}
	if !isValidHADiscoveryID(host) || !isValidHADiscoveryID(id) {
		return true
	}
	if !c.config.DisableCommands && entityType == "binary_sensor" &&
		record.StateTopic == c.buildTopic(TopicServices) && record.CommandTopic == "" {
		service, hasPrefix := strings.CutPrefix(id, "service_")
		service, hasSuffix := strings.CutSuffix(service, "_running")
		if hasPrefix && hasSuffix && slices.Contains(controllers.ValidServiceNames(), service) {
			return true
		}
	}
	return !c.allowDiscovery(id, record.StateTopic, record.CommandTopic)
}
