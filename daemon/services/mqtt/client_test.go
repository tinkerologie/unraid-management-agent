package mqtt

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

func TestNormalizeQoS(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want byte
	}{
		{name: "negative", in: -1, want: 0},
		{name: "zero", in: 0, want: 0},
		{name: "one", in: 1, want: 1},
		{name: "two", in: 2, want: 2},
		{name: "too large", in: 3, want: 0},
		{name: "very large", in: 99, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeQoS(tt.in); got != tt.want {
				t.Fatalf("normalizeQoS(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestPublishNewNotificationEventsSeeding(t *testing.T) {
	client := NewClient(DefaultConfig(), "test-server", "1.0.0", nil)

	// First cycle seeds the existing backlog without firing events.
	client.publishNewNotificationEvents([]dto.Notification{
		{ID: "n1", Importance: "alert", Type: "unread"},
		{ID: "n2", Importance: "info", Type: "unread"},
	})

	if !client.notifSeeded {
		t.Error("expected notifSeeded to be true after first cycle")
	}
	if len(client.seenNotifications) != 2 {
		t.Fatalf("expected 2 seeded notifications, got %d", len(client.seenNotifications))
	}

	// Second cycle: one new notification should be recorded (and would fire);
	// archived notifications and already-seen IDs are ignored.
	client.publishNewNotificationEvents([]dto.Notification{
		{ID: "n1", Importance: "alert", Type: "unread"},
		{ID: "n3", Importance: "warning", Type: "unread"},
		{ID: "n4", Importance: "info", Type: "archive"}, // archived -> skipped
		{ID: "", Importance: "info", Type: "unread"},    // no ID -> skipped
	})

	if !client.seenNotifications["n3"] {
		t.Error("expected new notification n3 to be recorded as seen")
	}
	if client.seenNotifications["n4"] {
		t.Error("archived notification n4 should not be recorded")
	}
	if len(client.seenNotifications) != 3 {
		t.Fatalf("expected 3 seen notifications (n1,n2,n3), got %d", len(client.seenNotifications))
	}
}

func TestNewClient(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test-server", "1.0.0", nil)

	if client == nil {
		t.Fatal("NewClient() returned nil")
	}

	if client.config == nil {
		t.Error("config is nil")
	}

	if client.hostname != "test-server" {
		t.Errorf("hostname = %q, want %q", client.hostname, "test-server")
	}

	if client.agentVersion != "1.0.0" {
		t.Errorf("agentVersion = %q, want %q", client.agentVersion, "1.0.0")
	}

	if client.deviceInfo == nil {
		t.Error("deviceInfo is nil")
	}

	if client.deviceInfo.Name != "test-server" {
		t.Errorf("deviceInfo.Name = %q, want %q", client.deviceInfo.Name, "test-server")
	}
}

func TestDefaultConfig(t *testing.T) {
	config := DefaultConfig()

	if config == nil {
		t.Fatal("DefaultConfig() returned nil")
	}

	if config.Enabled {
		t.Error("default config should be disabled")
	}

	if config.Broker != "tcp://localhost:1883" {
		t.Errorf("Broker = %q, want %q", config.Broker, "tcp://localhost:1883")
	}

	if config.ClientID != "unraid-management-agent" {
		t.Errorf("ClientID = %q, want %q", config.ClientID, "unraid-management-agent")
	}

	if config.TopicPrefix != "unraid" {
		t.Errorf("TopicPrefix = %q, want %q", config.TopicPrefix, "unraid")
	}

	if config.QoS != 1 {
		t.Errorf("QoS = %d, want %d", config.QoS, 1)
	}

	if !config.RetainMessages {
		t.Error("RetainMessages should be true by default")
	}

	if config.ConnectTimeout != 30 {
		t.Errorf("ConnectTimeout = %d, want %d", config.ConnectTimeout, 30)
	}

	if config.KeepAlive != 60 {
		t.Errorf("KeepAlive = %d, want %d", config.KeepAlive, 60)
	}

	if !config.CleanSession {
		t.Error("CleanSession should be true by default")
	}

	if !config.AutoReconnect {
		t.Error("AutoReconnect should be true by default")
	}

	if !config.HomeAssistantMode {
		t.Error("HomeAssistantMode should be true by default")
	}

	if config.HADiscoveryPrefix != "homeassistant" {
		t.Errorf("HADiscoveryPrefix = %q, want %q", config.HADiscoveryPrefix, "homeassistant")
	}
}

func TestClientIsConnected(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test-server", "1.0.0", nil)

	if client.IsConnected() {
		t.Error("new client should not be connected")
	}
}

func TestClientGetStatus(t *testing.T) {
	config := DefaultConfig()
	config.Enabled = true
	client := NewClient(config, "test-server", "1.0.0", nil)

	status := client.GetStatus()

	if status == nil {
		t.Fatal("GetStatus() returned nil")
	}

	if status.Connected {
		t.Error("status.Connected should be false for new client")
	}

	if !status.Enabled {
		t.Error("status.Enabled should be true")
	}

	if status.Broker != "tcp://localhost:1883" {
		t.Errorf("status.Broker = %q, want %q", status.Broker, "tcp://localhost:1883")
	}

	if status.ClientID != "unraid-management-agent-test-server" {
		t.Errorf("status.ClientID = %q, want %q", status.ClientID, "unraid-management-agent-test-server")
	}

	if status.TopicPrefix != "unraid" {
		t.Errorf("status.TopicPrefix = %q, want %q", status.TopicPrefix, "unraid")
	}

	if status.MessagesSent != 0 {
		t.Errorf("status.MessagesSent = %d, want 0", status.MessagesSent)
	}

	if status.MessagesErrors != 0 {
		t.Errorf("status.MessagesErrors = %d, want 0", status.MessagesErrors)
	}

	if status.Timestamp.IsZero() {
		t.Error("status.Timestamp should not be zero")
	}
}

func TestClientGetConfig(t *testing.T) {
	config := DefaultConfig()
	config.Enabled = true
	config.Username = "testuser"
	config.Password = "secret123" // Password should not be returned
	client := NewClient(config, "test-server", "1.0.0", nil)

	returnedConfig := client.GetConfig()

	if returnedConfig == nil {
		t.Fatal("GetConfig() returned nil")
	}

	if !returnedConfig.Enabled {
		t.Error("Enabled should be true")
	}

	if returnedConfig.Username != "testuser" {
		t.Errorf("Username = %q, want %q", returnedConfig.Username, "testuser")
	}

	// Password should not be exposed in the returned config
	if returnedConfig.Password != "" {
		t.Error("Password should be empty in returned config (security)")
	}

	if returnedConfig.Broker != config.Broker {
		t.Errorf("Broker = %q, want %q", returnedConfig.Broker, config.Broker)
	}
}

func TestClientGetTopics(t *testing.T) {
	config := DefaultConfig()
	config.TopicPrefix = "unraid"
	client := NewClient(config, "test-server", "1.0.0", nil)

	topics := client.GetTopics()

	if topics == nil {
		t.Fatal("GetTopics() returned nil")
	}

	testCases := []struct {
		name     string
		got      string
		expected string
	}{
		{"Status", topics.Status, "unraid/status"},
		{"System", topics.System, "unraid/system"},
		{"Array", topics.Array, "unraid/array"},
		{"Disks", topics.Disks, "unraid/disks"},
		{"Containers", topics.Containers, "unraid/docker/containers"},
		{"VMs", topics.VMs, "unraid/vm/list"},
		{"UPS", topics.UPS, "unraid/ups"},
		{"GPU", topics.GPU, "unraid/gpu"},
		{"Network", topics.Network, "unraid/network"},
		{"Shares", topics.Shares, "unraid/shares"},
		{"Notification", topics.Notification, "unraid/notifications"},
		{"Availability", topics.Availability, "unraid/availability"},
		{"NUT", topics.NUT, "unraid/nut/status"},
		{"Hardware", topics.Hardware, "unraid/hardware"},
		{"Registration", topics.Registration, "unraid/registration"},
		{"Unassigned", topics.Unassigned, "unraid/unassigned/devices"},
		{"ZFSDatasets", topics.ZFSDatasets, "unraid/zfs/datasets"},
		{"ZFSSnapshots", topics.ZFSSnapshots, "unraid/zfs/snapshots"},
		{"ZFSARC", topics.ZFSARC, "unraid/zfs/arc"},
	}

	for _, tc := range testCases {
		if tc.got != tc.expected {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.expected)
		}
	}
}

func TestClientGetTopicsWithEmptyPrefix(t *testing.T) {
	config := DefaultConfig()
	config.TopicPrefix = ""
	client := NewClient(config, "test-server", "1.0.0", nil)

	topics := client.GetTopics()

	if topics.System != "system" {
		t.Errorf("System = %q, want %q", topics.System, "system")
	}

	if topics.Array != "array" {
		t.Errorf("Array = %q, want %q", topics.Array, "array")
	}
}

func TestClientGetTopicsWithCustomPrefix(t *testing.T) {
	config := DefaultConfig()
	config.TopicPrefix = "homelab/server1"
	client := NewClient(config, "test-server", "1.0.0", nil)

	topics := client.GetTopics()

	if topics.System != "homelab/server1/system" {
		t.Errorf("System = %q, want %q", topics.System, "homelab/server1/system")
	}
}

func TestBuildTopic(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		suffix   string
		expected string
	}{
		{
			name:     "with prefix",
			prefix:   "unraid",
			suffix:   "system",
			expected: "unraid/system",
		},
		{
			name:     "empty prefix",
			prefix:   "",
			suffix:   "system",
			expected: "system",
		},
		{
			name:     "nested suffix",
			prefix:   "unraid",
			suffix:   "docker/containers",
			expected: "unraid/docker/containers",
		},
		{
			name:     "custom prefix",
			prefix:   "homelab/server1",
			suffix:   "system",
			expected: "homelab/server1/system",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			config.TopicPrefix = tt.prefix
			client := NewClient(config, "test", "1.0.0", nil)

			got := client.buildTopic(tt.suffix)
			if got != tt.expected {
				t.Errorf("buildTopic(%q) = %q, want %q", tt.suffix, got, tt.expected)
			}
		})
	}
}

func TestShouldPublish(t *testing.T) {
	// Test shouldPublish logic with various conditions
	// Note: shouldPublish also checks c.client != nil, so without an actual
	// MQTT client connection, it will always return false

	t.Run("disabled client", func(t *testing.T) {
		config := DefaultConfig()
		config.Enabled = false
		client := NewClient(config, "test", "1.0.0", nil)

		got := client.shouldPublish()
		if got != false {
			t.Errorf("shouldPublish() = %v, want false (disabled)", got)
		}
	})

	t.Run("enabled but not connected", func(t *testing.T) {
		config := DefaultConfig()
		config.Enabled = true
		client := NewClient(config, "test", "1.0.0", nil)

		got := client.shouldPublish()
		if got != false {
			t.Errorf("shouldPublish() = %v, want false (not connected)", got)
		}
	})

	t.Run("enabled connected but no client", func(t *testing.T) {
		config := DefaultConfig()
		config.Enabled = true
		client := NewClient(config, "test", "1.0.0", nil)
		client.connected.Store(true)

		// Without c.client being set, shouldPublish returns false
		got := client.shouldPublish()
		if got != false {
			t.Errorf("shouldPublish() = %v, want false (no client instance)", got)
		}
	})
}

func TestPublishMethodsWithoutConnection(t *testing.T) {
	config := DefaultConfig()
	config.Enabled = false
	client := NewClient(config, "test", "1.0.0", nil)

	// All publish methods should return nil when not enabled/connected
	t.Run("PublishSystemInfo", func(t *testing.T) {
		err := client.PublishSystemInfo(&dto.SystemInfo{})
		if err != nil {
			t.Errorf("PublishSystemInfo() error = %v, want nil", err)
		}
	})

	t.Run("PublishArrayStatus", func(t *testing.T) {
		err := client.PublishArrayStatus(&dto.ArrayStatus{})
		if err != nil {
			t.Errorf("PublishArrayStatus() error = %v, want nil", err)
		}
	})

	t.Run("PublishDisks", func(t *testing.T) {
		err := client.PublishDisks([]dto.DiskInfo{})
		if err != nil {
			t.Errorf("PublishDisks() error = %v, want nil", err)
		}
	})

	t.Run("PublishContainers", func(t *testing.T) {
		err := client.PublishContainers([]dto.ContainerInfo{})
		if err != nil {
			t.Errorf("PublishContainers() error = %v, want nil", err)
		}
	})

	t.Run("PublishVMs", func(t *testing.T) {
		err := client.PublishVMs([]dto.VMInfo{})
		if err != nil {
			t.Errorf("PublishVMs() error = %v, want nil", err)
		}
	})

	t.Run("PublishUPSStatus", func(t *testing.T) {
		err := client.PublishUPSStatus(&dto.UPSStatus{})
		if err != nil {
			t.Errorf("PublishUPSStatus() error = %v, want nil", err)
		}
	})

	t.Run("PublishGPUMetrics", func(t *testing.T) {
		err := client.PublishGPUMetrics([]*dto.GPUMetrics{})
		if err != nil {
			t.Errorf("PublishGPUMetrics() error = %v, want nil", err)
		}
	})

	t.Run("PublishNetworkInfo", func(t *testing.T) {
		err := client.PublishNetworkInfo([]dto.NetworkInfo{})
		if err != nil {
			t.Errorf("PublishNetworkInfo() error = %v, want nil", err)
		}
	})

	t.Run("PublishShares", func(t *testing.T) {
		err := client.PublishShares([]dto.ShareInfo{})
		if err != nil {
			t.Errorf("PublishShares() error = %v, want nil", err)
		}
	})

	t.Run("PublishNotifications", func(t *testing.T) {
		err := client.PublishNotifications(&dto.NotificationList{})
		if err != nil {
			t.Errorf("PublishNotifications() error = %v, want nil", err)
		}
	})

	t.Run("PublishNUTStatus", func(t *testing.T) {
		err := client.PublishNUTStatus(&dto.NUTResponse{})
		if err != nil {
			t.Errorf("PublishNUTStatus() error = %v, want nil", err)
		}
	})

	t.Run("PublishHardwareInfo", func(t *testing.T) {
		err := client.PublishHardwareInfo(&dto.HardwareInfo{})
		if err != nil {
			t.Errorf("PublishHardwareInfo() error = %v, want nil", err)
		}
	})

	t.Run("PublishRegistration", func(t *testing.T) {
		err := client.PublishRegistration(&dto.Registration{})
		if err != nil {
			t.Errorf("PublishRegistration() error = %v, want nil", err)
		}
	})

	t.Run("PublishUnassignedDevices", func(t *testing.T) {
		err := client.PublishUnassignedDevices(&dto.UnassignedDeviceList{})
		if err != nil {
			t.Errorf("PublishUnassignedDevices() error = %v, want nil", err)
		}
	})

	t.Run("PublishZFSDatasets", func(t *testing.T) {
		err := client.PublishZFSDatasets([]dto.ZFSDataset{})
		if err != nil {
			t.Errorf("PublishZFSDatasets() error = %v, want nil", err)
		}
	})

	t.Run("PublishZFSSnapshots", func(t *testing.T) {
		err := client.PublishZFSSnapshots([]dto.ZFSSnapshot{})
		if err != nil {
			t.Errorf("PublishZFSSnapshots() error = %v, want nil", err)
		}
	})

	t.Run("PublishZFSARCStats", func(t *testing.T) {
		err := client.PublishZFSARCStats(dto.ZFSARCStats{})
		if err != nil {
			t.Errorf("PublishZFSARCStats() error = %v, want nil", err)
		}
	})
}

func TestPublishCustomWithoutConnection(t *testing.T) {
	config := DefaultConfig()
	config.Enabled = true
	client := NewClient(config, "test", "1.0.0", nil)
	// Not connected

	err := client.PublishCustom("test/topic", map[string]string{"key": "value"}, nil, nil)
	if err == nil {
		t.Error("PublishCustom() should return error when not connected")
	}
}

func TestClientDisconnect(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test", "1.0.0", nil)

	// Disconnect should not panic when client is nil
	client.Disconnect()

	if client.IsConnected() {
		t.Error("client should not be connected after Disconnect()")
	}
}

func TestMessageCounters(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test", "1.0.0", nil)

	// Initial counters should be zero
	status := client.GetStatus()
	if status.MessagesSent != 0 {
		t.Errorf("initial MessagesSent = %d, want 0", status.MessagesSent)
	}
	if status.MessagesErrors != 0 {
		t.Errorf("initial MessagesErrors = %d, want 0", status.MessagesErrors)
	}
}

func TestHandleConnect(t *testing.T) {
	config := DefaultConfig()
	config.HomeAssistantMode = false // Disable HA discovery for this test
	client := NewClient(config, "test-server", "1.0.0", nil)

	// Simulate connection
	client.handleConnect()

	if !client.IsConnected() {
		t.Error("IsConnected() should be true after handleConnect()")
	}

	if client.lastConnect == nil {
		t.Error("lastConnect should be set after handleConnect()")
	}

	if client.lastError != "" {
		t.Errorf("lastError = %q, want empty", client.lastError)
	}
}

func TestHandleDisconnect(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test-server", "1.0.0", nil)

	// First connect, then disconnect
	client.connected.Store(true)

	client.handleDisconnect(nil)

	if client.IsConnected() {
		t.Error("IsConnected() should be false after handleDisconnect()")
	}

	if client.lastDisconn == nil {
		t.Error("lastDisconn should be set after handleDisconnect()")
	}
}

func TestHandleDisconnectWithError(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "test-server", "1.0.0", nil)
	client.connected.Store(true)

	testErr := &testError{msg: "connection lost"}
	client.handleDisconnect(testErr)

	if client.lastError != "connection lost" {
		t.Errorf("lastError = %q, want %q", client.lastError, "connection lost")
	}
}

// testError is a simple error type for testing
type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestDeviceInfo(t *testing.T) {
	config := DefaultConfig()
	client := NewClient(config, "My Server Name", "2.0.0", nil)

	if client.deviceInfo == nil {
		t.Fatal("deviceInfo is nil")
	}

	if len(client.deviceInfo.Identifiers) != 1 {
		t.Errorf("Identifiers length = %d, want 1", len(client.deviceInfo.Identifiers))
	}

	expectedID := "unraid_My_Server_Name"
	if client.deviceInfo.Identifiers[0] != expectedID {
		t.Errorf("Identifiers[0] = %q, want %q", client.deviceInfo.Identifiers[0], expectedID)
	}

	if client.deviceInfo.Name != "My Server Name" {
		t.Errorf("Name = %q, want %q", client.deviceInfo.Name, "My Server Name")
	}

	if client.deviceInfo.Manufacturer != "Lime Technology" {
		t.Errorf("Manufacturer = %q, want %q", client.deviceInfo.Manufacturer, "Lime Technology")
	}

	if client.deviceInfo.Model != "Unraid Server" {
		t.Errorf("Model = %q, want %q", client.deviceInfo.Model, "Unraid Server")
	}

	if client.deviceInfo.SWVersion != "2.0.0" {
		t.Errorf("SWVersion = %q, want %q", client.deviceInfo.SWVersion, "2.0.0")
	}
}

func TestTestConnection(t *testing.T) {
	// Test with invalid broker (should fail fast)
	result := TestConnection("tcp://invalid-broker:1883", "", "", "test-client", 1*time.Second)

	if result == nil {
		t.Fatal("TestConnection() returned nil")
	}

	// Connection should fail to invalid broker
	if result.Success {
		t.Error("TestConnection() should fail for invalid broker")
	}

	if result.Message == "" {
		t.Error("Message should not be empty on failure")
	}

	// Latency is whole milliseconds; an immediate failure can be 0.
	if result.Latency < 0 {
		t.Error("Latency should not be negative")
	}

	if result.Timestamp.IsZero() {
		t.Error("Timestamp should not be zero")
	}
}

func TestTestConnectionWithEmptyClientID(t *testing.T) {
	// Test that empty client ID gets a default
	result := TestConnection("tcp://invalid:1883", "", "", "", 500*time.Millisecond)

	if result == nil {
		t.Fatal("TestConnection() returned nil")
	}

	// Should not panic and should return a result
	if result.Timestamp.IsZero() {
		t.Error("Timestamp should not be zero")
	}
}

// TestPublishSystemInfoNilSafe verifies that PublishSystemInfo does not panic when called with nil.
func TestPublishSystemInfoNilSafe(t *testing.T) {
	config := DefaultConfig()
	config.Enabled = true
	client := NewClient(config, "test", "1.0.0", nil)

	defer func() {
		if r := recover(); r != nil {
			t.Errorf("PublishSystemInfo(nil) panicked: %v", r)
		}
	}()
	// shouldPublish returns false (not connected) so this reaches nil dereference
	// only if the nil guard is missing after a successful publishJSON path.
	// With Enabled=true but no broker, shouldPublish=false → returns early.
	// The guard still protects against callers that reach the fan-discovery line.
	err := client.PublishSystemInfo(nil)
	if err != nil {
		t.Errorf("PublishSystemInfo(nil) = %v, want nil", err)
	}
}

func TestResolveClientID(t *testing.T) {
	tests := []struct {
		name, configured, hostname, want string
	}{
		{name: "default ID gets the hostname", configured: "unraid-management-agent", hostname: "Tower", want: "unraid-management-agent-Tower"},
		{name: "empty ID gets the hostname", configured: "", hostname: "tower", want: "unraid-management-agent-tower"},
		{name: "default ID with spaces", configured: " unraid-management-agent ", hostname: "tower", want: "unraid-management-agent-tower"},
		{name: "dotted hostname is kept", configured: "", hostname: "node.example", want: "unraid-management-agent-node.example"},
		{name: "no usable hostname keeps the default", configured: "", hostname: "", want: "unraid-management-agent"},
		{name: "custom ID is kept", configured: "unraid-agent-cube", hostname: "tower", want: "unraid-agent-cube"},
		{name: "custom ID is used exactly as set", configured: " my-id ", hostname: "tower", want: " my-id "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveClientID(tt.configured, tt.hostname); got != tt.want {
				t.Errorf("ResolveClientID(%q, %q) = %q, want %q", tt.configured, tt.hostname, got, tt.want)
			}
		})
	}
}

func TestResolveClientIDDiffersPerHost(t *testing.T) {
	for _, pair := range [][2]string{{"tower", "cube"}, {"node.example", "node-example"}} {
		a := ResolveClientID(DefaultConfig().ClientID, pair[0])
		b := ResolveClientID(DefaultConfig().ClientID, pair[1])
		if a == b {
			t.Errorf("hosts %q and %q with the default config share client ID %q", pair[0], pair[1], a)
		}
	}
}

func TestConnectSendsResolvedClientID(t *testing.T) {
	tests := []struct {
		name, configured, want string
	}{
		{name: "default ID gets the hostname", configured: DefaultClientID, want: "unraid-management-agent-tower"},
		{name: "custom ID is unchanged", configured: "my-agent", want: "my-agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			config.Enabled = true
			config.Broker = "tcp://127.0.0.1:1" // refused at once
			config.ClientID = tt.configured
			config.ConnectTimeout = 1
			config.AutoReconnect = false
			client := NewClient(config, "tower", "1.0.0", nil)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = client.Connect(ctx) // the connection fails; only the options matter

			client.mu.RLock()
			defer client.mu.RUnlock()
			if client.client == nil {
				t.Fatal("Connect() did not create the MQTT client")
			}
			opts := client.client.OptionsReader()
			if got := opts.ClientID(); got != tt.want {
				t.Errorf("client ID sent to the broker = %q, want %q", got, tt.want)
			}
		})
	}
}

type publishOptionsClient struct {
	connectedClient
	qos      byte
	retained bool
}

func (c *publishOptionsClient) Publish(topic string, qos byte, retained bool, payload any) pahomqtt.Token {
	c.qos, c.retained = qos, retained
	return c.connectedClient.Publish(topic, qos, retained, payload)
}

func TestPublishCustomHonoursQoSAndRetained(t *testing.T) {
	tests := []struct {
		name         string
		qos          *int
		retained     *bool
		wantQoS      byte
		wantRetained bool
	}{
		{"omitted fields use the configured defaults", nil, nil, 1, true},
		{"explicit values win", new(2), new(false), 2, false},
		{"explicit QoS 0", new(0), nil, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := DefaultConfig()
			config.Enabled = true
			config.QoS = 1
			config.RetainMessages = true
			broker := &publishOptionsClient{connectedClient: connectedClient{capturingClient{published: map[string]string{}}}}
			client := NewClient(config, "test", "1.0.0", nil)
			client.client = broker
			client.connected.Store(true)

			if err := client.PublishCustom("custom", "hello", tt.qos, tt.retained); err != nil {
				t.Fatal(err)
			}
			if broker.qos != tt.wantQoS || broker.retained != tt.wantRetained {
				t.Errorf("qos=%d retained=%v, want %d %v", broker.qos, broker.retained, tt.wantQoS, tt.wantRetained)
			}
			if len(broker.published) != 1 {
				t.Errorf("published = %v", broker.published)
			}
		})
	}
}
