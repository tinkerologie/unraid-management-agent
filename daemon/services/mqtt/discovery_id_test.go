package mqtt

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

var haDiscoveryIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func TestDiskDiscoverySanitizesDisallowedIDsAndPreservesTopics(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = true
	cfg.HADiscoveryPrefix = "homeassistant"
	cfg.TopicPrefix = "unraid"

	client := NewClient(cfg, "Unraid", "2026.12.03", nil)
	capture := &capturingClient{published: make(map[string]string)}
	client.client = capture
	client.connected.Store(true)

	diskWithColon := dto.DiskInfo{
		ID:          "example_disk:0",
		Name:        "disk1",
		Status:      "DISK_OK",
		SMARTStatus: "PASSED",
	}
	diskValid := dto.DiskInfo{
		ID:          "example_disk_0",
		Name:        "disk2",
		Status:      "DISK_OK",
		SMARTStatus: "PASSED",
	}

	client.publishDiskDiscovery([]dto.DiskInfo{diskWithColon, diskValid})

	// 1. Telemetry topics remain unchanged (colon preserved via sanitizeID).
	if _, ok := capture.published["unraid/disk/example_disk:0"]; !ok {
		t.Fatalf("expected unchanged telemetry topic unraid/disk/example_disk:0; got topics: %v", mapKeys(capture.published))
	}
	if _, ok := capture.published["unraid/disk/example_disk_0"]; !ok {
		t.Fatalf("expected unchanged telemetry topic unraid/disk/example_disk_0; got topics: %v", mapKeys(capture.published))
	}

	// Collect all published discovery configs by entity suffix and disk.
	var colonTopics []string
	var validTopics []string
	colonUniqueIDs := make(map[string]string)
	validUniqueIDs := make(map[string]string)
	spinCommandTopics := make(map[string]string)

	for topic, raw := range capture.published {
		rel, ok := strings.CutPrefix(topic, "homeassistant/")
		if !ok {
			continue
		}
		parts := strings.Split(rel, "/")
		if len(parts) != 4 || parts[3] != "config" {
			t.Fatalf("unexpected discovery topic shape: %q", topic)
		}
		entityType, nodeID, objectID := parts[0], parts[1], parts[2]
		if !haDiscoveryIDPattern.MatchString(nodeID) {
			t.Errorf("discovery node_id %q in topic %q violates ^[a-zA-Z0-9_-]+$", nodeID, topic)
		}
		if !haDiscoveryIDPattern.MatchString(objectID) {
			t.Errorf("discovery object_id %q in topic %q violates ^[a-zA-Z0-9_-]+$", objectID, topic)
		}

		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("unmarshal discovery config %q: %v", topic, err)
		}
		uniqueID, _ := payload["unique_id"].(string)
		if !haDiscoveryIDPattern.MatchString(uniqueID) {
			t.Errorf("unique_id %q in topic %q violates ^[a-zA-Z0-9_-]+$", uniqueID, topic)
		}
		wantUniqueID := "unraid_" + nodeID + "_" + objectID
		if uniqueID != wantUniqueID {
			t.Errorf("topic %q unique_id = %q, want %q", topic, uniqueID, wantUniqueID)
		}

		name, _ := payload["name"].(string)
		switch {
		case strings.HasPrefix(name, "Disk: disk1 "):
			colonTopics = append(colonTopics, topic)
			colonUniqueIDs[uniqueID] = topic
			if entityType == "button" {
				cmdTopic, _ := payload["command_topic"].(string)
				spinCommandTopics[name] = cmdTopic
			} else if gotState, _ := payload["state_topic"].(string); gotState != "unraid/disk/example_disk:0" {
				t.Errorf("topic %q state_topic = %q, want %q", topic, gotState, "unraid/disk/example_disk:0")
			}
		case strings.HasPrefix(name, "Disk: disk2 "):
			validTopics = append(validTopics, topic)
			validUniqueIDs[uniqueID] = topic
			if entityType == "button" {
				cmdTopic, _ := payload["command_topic"].(string)
				spinCommandTopics[name] = cmdTopic
			} else if gotState, _ := payload["state_topic"].(string); gotState != "unraid/disk/example_disk_0" {
				t.Errorf("topic %q state_topic = %q, want %q", topic, gotState, "unraid/disk/example_disk_0")
			}
		}
	}

	// 2. All 12 entities published for each disk (9 sensors, 1 binary_sensor, 2 buttons).
	if len(colonTopics) != 12 {
		t.Fatalf("colon disk discovery entity count = %d, want 12 (%v)", len(colonTopics), colonTopics)
	}
	if len(validTopics) != 12 {
		t.Fatalf("valid disk discovery entity count = %d, want 12 (%v)", len(validTopics), validTopics)
	}

	// 3. No collisions between example_disk:0 and example_disk_0.
	for uid, topic := range colonUniqueIDs {
		if other, exists := validUniqueIDs[uid]; exists {
			t.Errorf("unique_id collision %q between %q and %q", uid, topic, other)
		}
	}

	// 4. Already-valid disk IDs remain byte-for-byte identical.
	wantValidTopics := []string{
		"homeassistant/sensor/Unraid/disk_example_disk_0_temp/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_status/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_smart_status/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_usage/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_used/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_free/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_spin_state/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_power_hours/config",
		"homeassistant/sensor/Unraid/disk_example_disk_0_io_util/config",
		"homeassistant/binary_sensor/Unraid/disk_example_disk_0_healthy/config",
		"homeassistant/button/Unraid/disk_example_disk_0_spin_up/config",
		"homeassistant/button/Unraid/disk_example_disk_0_spin_down/config",
	}
	for _, wantTopic := range wantValidTopics {
		if capture.published[wantTopic] == "" {
			t.Errorf("valid discovery topic %q missing or empty", wantTopic)
		}
	}

	// 5. Command topics for spin_up / spin_down remain unchanged (colon preserved).
	if got := spinCommandTopics["Disk: disk1 Spin Up"]; got != "unraid/cmd/disk/example_disk:0/spin_up" {
		t.Errorf("disk1 spin_up command_topic = %q, want %q", got, "unraid/cmd/disk/example_disk:0/spin_up")
	}
	if got := spinCommandTopics["Disk: disk1 Spin Down"]; got != "unraid/cmd/disk/example_disk:0/spin_down" {
		t.Errorf("disk1 spin_down command_topic = %q, want %q", got, "unraid/cmd/disk/example_disk:0/spin_down")
	}

	// 6. Deterministic across republishing: a second client produces identical topics.
	client2 := NewClient(cfg, "Unraid", "2026.12.03", nil)
	capture2 := &capturingClient{published: make(map[string]string)}
	client2.client = capture2
	client2.connected.Store(true)
	client2.publishDiskDiscovery([]dto.DiskInfo{diskWithColon})
	for _, topic := range colonTopics {
		if capture2.published[topic] == "" {
			t.Errorf("non-deterministic discovery topic: %q missing on second publish", topic)
		}
	}

	// 7. Discovery removal removes the exact sanitized topics for the removed disk
	// while keeping the remaining disk's discovery configs intact.
	client.publishDiskDiscovery([]dto.DiskInfo{diskValid})
	for _, topic := range colonTopics {
		if got, exists := capture.published[topic]; !exists || got != "" {
			t.Errorf("removed disk discovery topic %q = %q (exists=%v), want empty tombstone", topic, got, exists)
		}
	}
	for _, wantTopic := range wantValidTopics {
		if capture.published[wantTopic] == "" {
			t.Errorf("remaining valid disk discovery topic %q was unexpectedly cleared", wantTopic)
		}
	}
}

func TestHADiscoveryIDSanitizationCases(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		unchanged bool
	}{
		{"valid lowercase and digits", "disk_nvme0n1_temp", true},
		{"valid mixed case and hyphen", "Unraid-Server_01", true},
		{"colon in disk id", "disk_example_disk:0_temp", false},
		{"dot in host", "tower.local", false},
		{"path traversal", "../etc/passwd", false},
		{"null byte", "disk\x00evil", false},
		{"mqtt wildcards", "disk+foo#bar", false},
		{"command injection chars", "disk; rm -rf /", false},
		{"spaces", "my disk 1", false},
		{"unicode rune", "disk_café:0", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeHADiscoveryID(tt.input)
			if !haDiscoveryIDPattern.MatchString(got) {
				t.Fatalf("sanitizeHADiscoveryID(%q) = %q, violates ^[a-zA-Z0-9_-]+$", tt.input, got)
			}
			if tt.unchanged && got != tt.input {
				t.Errorf("valid input changed: sanitizeHADiscoveryID(%q) = %q", tt.input, got)
			}
			if !tt.unchanged && got == tt.input {
				t.Errorf("invalid input unchanged: sanitizeHADiscoveryID(%q) = %q", tt.input, got)
			}
			// Idempotent and deterministic.
			if again := sanitizeHADiscoveryID(got); again != got {
				t.Errorf("sanitizeHADiscoveryID not idempotent: %q -> %q", got, again)
			}
			if repeat := sanitizeHADiscoveryID(tt.input); repeat != got {
				t.Errorf("sanitizeHADiscoveryID not deterministic: %q != %q", repeat, got)
			}
		})
	}

	// Colliding inputs must produce distinct outputs.
	pairs := [][2]string{
		{"example_disk:0", "example_disk_0"},
		{"example_disk:0", "example_disk@0"},
		{"tower.local", "tower_local"},
		{"host:1", "host_1"},
	}
	for _, pair := range pairs {
		a := sanitizeHADiscoveryID(pair[0])
		b := sanitizeHADiscoveryID(pair[1])
		if a == b {
			t.Errorf("collision between %q and %q: both mapped to %q", pair[0], pair[1], a)
		}
	}
}

func TestHostIDSanitizationMatchesDeviceIdentifiers(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = true

	client1 := NewClient(cfg, "server.local", "2026.12.03", nil)
	client2 := NewClient(cfg, "server_local", "2026.12.03", nil)

	host1 := client1.discoveryHost()
	host2 := client2.discoveryHost()
	if !haDiscoveryIDPattern.MatchString(host1) {
		t.Fatalf("host1 %q violates ^[a-zA-Z0-9_-]+$", host1)
	}
	if host2 != "server_local" {
		t.Fatalf("valid host2 = %q, want %q", host2, "server_local")
	}
	if host1 == host2 {
		t.Fatalf("host collision between server.local and server_local: both %q", host1)
	}

	capture1 := &capturingClient{published: make(map[string]string)}
	client1.client = capture1
	client1.publishHAEntity(haEntityOpts{
		entityType: "sensor",
		stateTopic: client1.buildTopic("system"),
		id:         "cpu_usage",
		name:       "System: CPU Usage",
	})

	wantTopic := "homeassistant/sensor/" + host1 + "/cpu_usage/config"
	raw, ok := capture1.published[wantTopic]
	if !ok {
		t.Fatalf("missing discovery topic %q; got %v", wantTopic, mapKeys(capture1.published))
	}
	var payload dto.HADiscoveryConfig
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("unmarshal discovery config: %v", err)
	}
	wantDeviceID := "unraid_" + host1
	if payload.Device == nil || len(payload.Device.Identifiers) != 1 || payload.Device.Identifiers[0] != wantDeviceID {
		t.Fatalf("device.identifiers = %+v, want [%q]", payload.Device, wantDeviceID)
	}
	if payload.UniqueID != wantDeviceID+"_cpu_usage" {
		t.Errorf("unique_id = %q, want %q", payload.UniqueID, wantDeviceID+"_cpu_usage")
	}
}

func TestPSUDiscoverySanitizesDisallowedDeviceIDAndRemoves(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = true
	client := NewClient(cfg, "Unraid", "2026.12.03", nil)
	capture := &psuCaptureClient{published: make(map[string]string)}
	client.client = capture
	client.connected.Store(true)

	val := 42.5
	status := &dto.PSUStatus{
		State: dto.PSUStateOK,
		Devices: []dto.PSUDevice{{
			ID:    "usb:001:004",
			Model: "HX1000i",
			State: dto.PSUStateOK,
			Sensors: []dto.PSUSensor{{
				Name:  "output:power",
				Label: "DC output",
				Kind:  "power",
				Unit:  "W",
				Value: &val,
			}},
		}},
	}
	client.publishPSUDiscovery(t.Context(), status)

	var discTopic string
	for topic, raw := range capture.snapshot() {
		if strings.HasPrefix(topic, "homeassistant/sensor/Unraid/") && raw != "" {
			discTopic = topic
			parts := strings.Split(strings.TrimPrefix(topic, "homeassistant/"), "/")
			if len(parts) != 4 || !haDiscoveryIDPattern.MatchString(parts[2]) {
				t.Fatalf("invalid PSU discovery topic %q", topic)
			}
		}
	}
	if discTopic == "" {
		t.Fatalf("expected sanitized PSU discovery topic, got %v", capture.snapshot())
	}

	// Removing PSU clears the exact sanitized discovery topic.
	client.publishPSUDiscovery(t.Context(), &dto.PSUStatus{State: dto.PSUStateNotDetected})
	if got := capture.snapshot()[discTopic]; got != "" {
		t.Errorf("removed PSU discovery topic %q = %q, want empty tombstone", discTopic, got)
	}
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

type multiRetainedFixtureClient struct {
	pahomqtt.Client
	mu           sync.Mutex
	filters      map[string]byte
	messages     []retainedFixtureMessage
	deleted      []string
	subscribedCh chan struct{}
	deletedCh    chan string
}

func (b *multiRetainedFixtureClient) IsConnected() bool      { return true }
func (b *multiRetainedFixtureClient) IsConnectionOpen() bool { return true }
func (b *multiRetainedFixtureClient) Disconnect(uint)        {}

func (b *multiRetainedFixtureClient) SubscribeMultiple(filters map[string]byte, handle pahomqtt.MessageHandler) pahomqtt.Token {
	b.mu.Lock()
	b.filters = make(map[string]byte, len(filters))
	for k, v := range filters {
		b.filters[k] = v
	}
	msgs := slices.Clone(b.messages)
	subCh := b.subscribedCh
	b.mu.Unlock()
	if subCh != nil {
		select {
		case subCh <- struct{}{}:
		default:
		}
	}
	for _, msg := range msgs {
		handle(b, msg)
	}
	return doneToken{}
}

func (b *multiRetainedFixtureClient) Publish(topic string, qos byte, retained bool, payload any) pahomqtt.Token {
	if retained && payload == "" {
		b.mu.Lock()
		b.deleted = append(b.deleted, topic)
		ch := b.deletedCh
		b.mu.Unlock()
		if ch != nil && qos == 1 {
			ch <- topic
		}
	}
	return doneToken{}
}

func makeDiscoveryPayload(hostID, objectID, availabilityTopic, stateTopic, commandTopic string) string {
	doc := map[string]any{
		"name":               "Fixture",
		"unique_id":          "unraid_" + hostID + "_" + objectID,
		"availability_topic": availabilityTopic,
		"device": map[string]any{
			"identifiers": []string{"unraid_" + hostID},
		},
	}
	if stateTopic != "" {
		doc["state_topic"] = stateTopic
	}
	if commandTopic != "" {
		doc["command_topic"] = commandTopic
	}
	data, _ := json.Marshal(doc)
	return string(data)
}

func TestReconcileRetainedSubscribesAllComponentsAndClearsMalformedOwnedConfigs(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = true
	cfg.HADiscoveryPrefix = "homeassistant"
	cfg.TopicPrefix = "unraid"
	client := NewClient(cfg, "Unraid", "2026.12.03", nil)

	ownedMalformed := []struct {
		component, id, stateTopic, commandTopic string
	}{
		{"sensor", "disk_example_disk:0_temp", "unraid/disk/example_disk:0", ""},
		{"binary_sensor", "disk_example_disk:0_healthy", "unraid/disk/example_disk:0", ""},
		{"switch", "container_app:1_switch", "unraid/docker/app:1", "unraid/cmd/docker/app:1/set"},
		{"button", "disk_example_disk:0_spin_up", "", "unraid/cmd/disk/example_disk:0/spin_up"},
		{"event", "notif_event:1", "unraid/notifications/event", ""},
	}

	var msgs []retainedFixtureMessage
	wantCleared := make(map[string]bool)
	for _, item := range ownedMalformed {
		topic := "homeassistant/" + item.component + "/Unraid/" + item.id + "/config"
		wantCleared[topic] = true
		msgs = append(msgs, retainedFixtureMessage{
			topic:    topic,
			payload:  makeDiscoveryPayload("Unraid", item.id, "unraid/availability", item.stateTopic, item.commandTopic),
			retained: true,
		})
	}

	// Owned valid config must NOT be cleared.
	validTopic := "homeassistant/sensor/Unraid/disk_example_disk_0_temp/config"
	msgs = append(msgs, retainedFixtureMessage{
		topic:    validTopic,
		payload:  makeDiscoveryPayload("Unraid", "disk_example_disk_0_temp", "unraid/availability", "unraid/disk/example_disk_0", ""),
		retained: true,
	})

	// Unowned malformed configs (foreign availability prefix, foreign device identifier, mismatched unique_id) must NOT be cleared.
	unownedForeignAvail := "homeassistant/sensor/Unraid/disk_other:0_temp/config"
	msgs = append(msgs, retainedFixtureMessage{
		topic:    unownedForeignAvail,
		payload:  makeDiscoveryPayload("Unraid", "disk_other:0_temp", "other/availability", "other/disk/other:0", ""),
		retained: true,
	})
	unownedForeignDev := "homeassistant/button/Unraid/disk_foreign:0_spin_up/config"
	msgs = append(msgs, retainedFixtureMessage{
		topic:    unownedForeignDev,
		payload:  `{"unique_id":"unraid_Unraid_disk_foreign:0_spin_up","availability_topic":"unraid/availability","device":{"identifiers":["other_device"]}}`,
		retained: true,
	})
	unownedNoDevice := "homeassistant/switch/Unraid/disk_nodev:0_switch/config"
	msgs = append(msgs, retainedFixtureMessage{
		topic:    unownedNoDevice,
		payload:  `{"unique_id":"unraid_Unraid_disk_nodev:0_switch","availability_topic":"unraid/availability"}`,
		retained: true,
	})

	broker := &multiRetainedFixtureClient{
		messages:  msgs,
		deletedCh: make(chan string, 16),
	}
	client.client = broker

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.reconcileRetained(ctx)

	// Subscription filter must cover all component types (+).
	wantFilter := "homeassistant/+/Unraid/+/config"
	broker.mu.Lock()
	gotFilters := broker.filters
	broker.mu.Unlock()
	if len(gotFilters) != 1 || gotFilters[wantFilter] != 1 {
		t.Fatalf("reconcile filters = %v, want {%q: 1}", gotFilters, wantFilter)
	}

	gotCleared := make(map[string]bool)
	deadline := time.After(2 * time.Second)
	for len(gotCleared) < len(wantCleared) {
		select {
		case topic := <-broker.deletedCh:
			gotCleared[topic] = true
		case <-deadline:
			t.Fatalf("timed out waiting for cleared topics: got %v, want %v", gotCleared, wantCleared)
		}
	}
	// Give the async worker a short moment to ensure no unexpected extra deletions arrive.
	time.Sleep(50 * time.Millisecond)
closeCheck:
	for {
		select {
		case extra := <-broker.deletedCh:
			gotCleared[extra] = true
		default:
			break closeCheck
		}
	}

	for want := range wantCleared {
		if !gotCleared[want] {
			t.Errorf("expected malformed owned topic %q to be cleared", want)
		}
	}
	for _, keep := range []string{validTopic, unownedForeignAvail, unownedForeignDev, unownedNoDevice} {
		if gotCleared[keep] {
			t.Errorf("topic %q must NOT be cleared", keep)
		}
	}
}

func TestReconcileRetainedWhenAutoDiscoveryDisabledClearsOwnedConfigsOnly(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = false
	cfg.HADiscoveryPrefix = "homeassistant"
	cfg.TopicPrefix = "unraid"
	client := NewClient(cfg, "Unraid", "2026.12.03", nil)

	ownedValidSensor := "homeassistant/sensor/Unraid/cpu_usage/config"
	ownedMalformedDisk := "homeassistant/sensor/Unraid/disk_example_disk:0_temp/config"
	ownedMalformedButton := "homeassistant/button/Unraid/disk_example_disk:0_spin_up/config"
	ownedPSU := "homeassistant/sensor/Unraid/psu_psu_a_output_power/config"
	unownedValid := "homeassistant/sensor/Unraid/foreign_sensor/config"
	telemetrySystem := "unraid/system"
	telemetryDisk := "unraid/disk/example_disk:0"
	availability := "unraid/availability"

	psuPayload := `{"unique_id":"unraid_Unraid_psu_psu_a_output_power","state_topic":"unraid/psu","device":{"identifiers":["unraid_Unraid"]},"availability":[{"topic":"unraid/availability"},{"topic":"unraid/psu"}]}`

	broker := &multiRetainedFixtureClient{
		messages: []retainedFixtureMessage{
			{topic: ownedValidSensor, payload: makeDiscoveryPayload("Unraid", "cpu_usage", "unraid/availability", "unraid/system", ""), retained: true},
			{topic: ownedMalformedDisk, payload: makeDiscoveryPayload("Unraid", "disk_example_disk:0_temp", "unraid/availability", "unraid/disk/example_disk:0", ""), retained: true},
			{topic: ownedMalformedButton, payload: makeDiscoveryPayload("Unraid", "disk_example_disk:0_spin_up", "unraid/availability", "", "unraid/cmd/disk/example_disk:0/spin_up"), retained: true},
			{topic: ownedPSU, payload: psuPayload, retained: true},
			{topic: unownedValid, payload: makeDiscoveryPayload("Unraid", "foreign_sensor", "other/availability", "other/system", ""), retained: true},
			{topic: telemetrySystem, payload: `{"hostname":"Unraid"}`, retained: true},
			{topic: telemetryDisk, payload: `{"id":"example_disk:0","smart_status":"PASSED"}`, retained: true},
			{topic: availability, payload: "online", retained: true},
		},
		subscribedCh: make(chan struct{}, 1),
		deletedCh:    make(chan string, 16),
	}
	client.client = broker

	// Exercise the full handleConnect() path with HomeAssistantMode=false.
	client.handleConnect()
	defer client.Disconnect()

	select {
	case <-broker.subscribedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("handleConnect with HomeAssistantMode=false did not run retained discovery reconciliation")
	}

	wantCleared := map[string]bool{
		ownedValidSensor:     true,
		ownedMalformedDisk:   true,
		ownedMalformedButton: true,
		ownedPSU:             true,
	}
	gotCleared := make(map[string]bool)
	deadline := time.After(2 * time.Second)
	for len(gotCleared) < len(wantCleared) {
		select {
		case topic := <-broker.deletedCh:
			gotCleared[topic] = true
		case <-deadline:
			t.Fatalf("timed out waiting for cleared topics: got %v, want %v", gotCleared, wantCleared)
		}
	}
	time.Sleep(50 * time.Millisecond)
drain:
	for {
		select {
		case extra := <-broker.deletedCh:
			gotCleared[extra] = true
		default:
			break drain
		}
	}

	for want := range wantCleared {
		if !gotCleared[want] {
			t.Errorf("expected owned discovery topic %q to be cleared when auto-discovery is disabled", want)
		}
	}
	for _, keep := range []string{unownedValid, telemetrySystem, telemetryDisk, availability} {
		if gotCleared[keep] {
			t.Errorf("topic %q must NOT be cleared when auto-discovery is disabled", keep)
		}
	}
}

func TestReconcileRetainedClearsLegacyInvalidHostDiscoveryConfigs(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.HomeAssistantMode = true
	cfg.HADiscoveryPrefix = "homeassistant"
	cfg.TopicPrefix = "unraid"
	client := NewClient(cfg, "tower.local", "2026.12.03", nil)

	legacyTopic := "homeassistant/sensor/tower.local/cpu_usage/config"
	unownedLegacyTopic := "homeassistant/sensor/tower.local/foreign/config"
	newHost := client.discoveryHost()
	newValidTopic := "homeassistant/sensor/" + newHost + "/cpu_usage/config"

	broker := &multiRetainedFixtureClient{
		messages: []retainedFixtureMessage{
			{topic: legacyTopic, payload: makeDiscoveryPayload("tower.local", "cpu_usage", "unraid/availability", "unraid/system", ""), retained: true},
			{topic: unownedLegacyTopic, payload: makeDiscoveryPayload("tower.local", "foreign", "other/availability", "other/system", ""), retained: true},
			{topic: newValidTopic, payload: makeDiscoveryPayload(newHost, "cpu_usage", "unraid/availability", "unraid/system", ""), retained: true},
		},
		deletedCh: make(chan string, 8),
	}
	client.client = broker

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.reconcileRetained(ctx)

	broker.mu.Lock()
	gotFilters := broker.filters
	broker.mu.Unlock()
	if gotFilters["homeassistant/+/"+newHost+"/+/config"] != 1 || gotFilters["homeassistant/+/tower.local/+/config"] != 1 {
		t.Fatalf("expected filters for both sanitized and legacy host, got %v", gotFilters)
	}

	select {
	case got := <-broker.deletedCh:
		if got != legacyTopic {
			t.Errorf("cleared topic = %q, want %q", got, legacyTopic)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("legacy invalid-host discovery topic was not cleared")
	}

	time.Sleep(50 * time.Millisecond)
	select {
	case extra := <-broker.deletedCh:
		t.Errorf("unexpected extra topic cleared: %q", extra)
	default:
	}
}

func TestInvalidDiscoveryPrefixSkipsPublishAndRemove(t *testing.T) {
	prefixes := []struct {
		name   string
		prefix string
	}{
		{"empty", ""},
		{"whitespace", "   \t "},
		{"plus wildcard", "homeassistant/+"},
		{"hash wildcard", "homeassistant/#"},
		{"null byte", "homeassistant\x00evil"},
	}

	for _, tt := range prefixes {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Enabled = true
			cfg.HomeAssistantMode = true
			cfg.HADiscoveryPrefix = tt.prefix
			cfg.TopicPrefix = "unraid"

			client := NewClient(cfg, "Unraid", "2026.12.03", nil)
			capture := &capturingClient{published: make(map[string]string)}
			client.client = capture
			client.connected.Store(true)

			client.publishHAEntity(haEntityOpts{
				entityType: "sensor",
				stateTopic: client.buildTopic("system"),
				id:         "cpu_usage",
				name:       "System: CPU Usage",
			})
			client.removeHAEntity("sensor", "cpu_usage")
			client.removeHAEntities("cpu_usage")
			client.publishHADiscovery()

			if len(capture.published) != 0 {
				t.Errorf("expected zero discovery publish/remove calls for prefix %q, got %v", tt.prefix, mapKeys(capture.published))
			}
		})
	}
}

func TestConnectLogsCleanSessionOverrideForRetainedReconciliation(t *testing.T) {
	tests := []struct {
		name             string
		cleanSession     bool
		discoveryPrefix  string
		wantCleanSession bool
		wantLog          bool
	}{
		{
			name:             "clean_session false overridden when retained reconciliation is active",
			cleanSession:     false,
			discoveryPrefix:  "homeassistant",
			wantCleanSession: true,
			wantLog:          true,
		},
		{
			name:             "clean_session false preserved when retained reconciliation is inactive",
			cleanSession:     false,
			discoveryPrefix:  "",
			wantCleanSession: false,
			wantLog:          false,
		},
		{
			name:             "clean_session true does not log override",
			cleanSession:     true,
			discoveryPrefix:  "homeassistant",
			wantCleanSession: true,
			wantLog:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			origWriter := log.Writer()
			origLevel := logger.GetLevel()
			log.SetOutput(&logBuf)
			logger.SetLevel(logger.LevelInfo)
			t.Cleanup(func() {
				log.SetOutput(origWriter)
				logger.SetLevel(origLevel)
			})

			addr := reserveClosedTCPAddr(t)
			cfg := DefaultConfig()
			cfg.Enabled = true
			cfg.Broker = "tcp://" + addr
			cfg.AutoReconnect = false
			cfg.ConnectTimeout = 1
			cfg.CleanSession = tt.cleanSession
			cfg.HADiscoveryPrefix = tt.discoveryPrefix
			cfg.HomeAssistantMode = false
			cfg.DisableCommands = false
			cfg.DisabledTopics = nil

			client := NewClient(cfg, "Unraid", "2026.12.03", nil)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = client.Connect(ctx)
			defer client.Disconnect()

			client.clientMu.RLock()
			pahoClient := client.client
			client.clientMu.RUnlock()
			if pahoClient == nil {
				t.Fatal("expected paho client to be initialized")
			}

			optsReader := pahoClient.OptionsReader()
			if got := optsReader.CleanSession(); got != tt.wantCleanSession {
				t.Errorf("CleanSession option = %v, want %v", got, tt.wantCleanSession)
			}

			logged := strings.Contains(logBuf.String(), "clean_session") || strings.Contains(strings.ToLower(logBuf.String()), "clean session")
			if logged != tt.wantLog {
				t.Errorf("clean session override log present = %v, want %v; log output:\n%s", logged, tt.wantLog, logBuf.String())
			}
		})
	}
}
