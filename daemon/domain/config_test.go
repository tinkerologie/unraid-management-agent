package domain

import (
	"testing"
)

func TestDefaultMQTTConfig(t *testing.T) {
	cfg := DefaultMQTTConfig()

	if cfg.Enabled {
		t.Error("Expected Enabled to be false")
	}
	if cfg.Broker != "" {
		t.Errorf("Expected empty broker, got %q", cfg.Broker)
	}
	if cfg.Port != 1883 {
		t.Errorf("Expected port 1883, got %d", cfg.Port)
	}
	if cfg.Username != "" {
		t.Errorf("Expected empty username, got %q", cfg.Username)
	}
	if cfg.Password != "" {
		t.Errorf("Expected empty password, got %q", cfg.Password)
	}
	if cfg.ClientID != "unraid-management-agent" {
		t.Errorf("Expected client ID 'unraid-management-agent', got %q", cfg.ClientID)
	}
	if cfg.UseTLS {
		t.Error("Expected UseTLS to be false")
	}
	if cfg.InsecureSkipVerify {
		t.Error("Expected InsecureSkipVerify to be false")
	}
	if cfg.TopicPrefix != "unraid" {
		t.Errorf("Expected topic prefix 'unraid', got %q", cfg.TopicPrefix)
	}
	if cfg.QoS != 0 {
		t.Errorf("Expected QoS 0, got %d", cfg.QoS)
	}
	if !cfg.RetainMessages {
		t.Error("Expected RetainMessages to be true")
	}
	if cfg.HomeAssistantMode {
		t.Error("Expected HomeAssistantMode to be false")
	}
	if cfg.HomeAssistantPrefix != "homeassistant" {
		t.Errorf("Expected HA prefix 'homeassistant', got %q", cfg.HomeAssistantPrefix)
	}
	if !cfg.DiscoveryEnabled {
		t.Error("Expected DiscoveryEnabled to be true")
	}
}

func TestToDTOConfig_TCP(t *testing.T) {
	cfg := MQTTConfig{
		Enabled:             true,
		Broker:              "mqtt.example.com",
		Port:                1883,
		Username:            "user",
		Password:            "pass",
		ClientID:            "test-client",
		UseTLS:              false,
		TopicPrefix:         "home/unraid",
		QoS:                 1,
		RetainMessages:      true,
		HomeAssistantMode:   true,
		HomeAssistantPrefix: "ha",
	}

	dto := cfg.ToDTOConfig()

	if dto == nil {
		t.Fatal("ToDTOConfig returned nil")
	}
	if dto.Broker != "tcp://mqtt.example.com:1883" {
		t.Errorf("Expected broker 'tcp://mqtt.example.com:1883', got %q", dto.Broker)
	}
	if !dto.Enabled {
		t.Error("Expected Enabled to be true")
	}
	if dto.ClientID != "test-client" {
		t.Errorf("Expected client ID 'test-client', got %q", dto.ClientID)
	}
	if dto.Username != "user" {
		t.Errorf("Expected username 'user', got %q", dto.Username)
	}
	if dto.Password != "pass" {
		t.Errorf("Expected password 'pass', got %q", dto.Password)
	}
	if dto.TopicPrefix != "home/unraid" {
		t.Errorf("Expected topic prefix 'home/unraid', got %q", dto.TopicPrefix)
	}
	if dto.QoS != 1 {
		t.Errorf("Expected QoS 1, got %d", dto.QoS)
	}
	if !dto.RetainMessages {
		t.Error("Expected RetainMessages to be true")
	}
	if dto.ConnectTimeout != 30 {
		t.Errorf("Expected ConnectTimeout 30, got %d", dto.ConnectTimeout)
	}
	if dto.KeepAlive != 60 {
		t.Errorf("Expected KeepAlive 60, got %d", dto.KeepAlive)
	}
	if !dto.CleanSession {
		t.Error("Expected CleanSession to be true")
	}
	if !dto.AutoReconnect {
		t.Error("Expected AutoReconnect to be true")
	}
	if !dto.HomeAssistantMode {
		t.Error("Expected HomeAssistantMode to be true")
	}
	if dto.HADiscoveryPrefix != "ha" {
		t.Errorf("Expected HA prefix 'ha', got %q", dto.HADiscoveryPrefix)
	}
}

func TestToDTOConfig_TLS(t *testing.T) {
	cfg := MQTTConfig{
		Broker: "mqtt.example.com",
		Port:   8883,
		UseTLS: true,
	}

	dto := cfg.ToDTOConfig()

	if dto.Broker != "ssl://mqtt.example.com:8883" {
		t.Errorf("Expected broker 'ssl://mqtt.example.com:8883', got %q", dto.Broker)
	}
}

func TestToDTOConfig_EmptyBroker(t *testing.T) {
	cfg := MQTTConfig{
		Broker: "",
		Port:   1883,
	}

	dto := cfg.ToDTOConfig()

	if dto.Broker != "" {
		t.Errorf("Expected empty broker URL, got %q", dto.Broker)
	}
}

func TestToDTOConfig_ZeroPort(t *testing.T) {
	cfg := MQTTConfig{
		Broker: "mqtt.example.com",
		Port:   0,
	}

	dto := cfg.ToDTOConfig()

	// When port is 0, broker stays as raw string (no protocol/port formatting)
	if dto.Broker != "mqtt.example.com" {
		t.Errorf("Expected raw broker 'mqtt.example.com' when port is 0, got %q", dto.Broker)
	}
}

func TestConfigTLSEnabled(t *testing.T) {
	tests := []struct {
		name     string
		certFile string
		keyFile  string
		want     bool
	}{
		{name: "both set enables TLS", certFile: "/boot/cert.pem", keyFile: "/boot/key.pem", want: true},
		{name: "neither set disables TLS", certFile: "", keyFile: "", want: false},
		{name: "only cert set disables TLS", certFile: "/boot/cert.pem", keyFile: "", want: false},
		{name: "only key set disables TLS", certFile: "", keyFile: "/boot/key.pem", want: false},
		{name: "whitespace-only paths disable TLS", certFile: "  ", keyFile: "\t\n", want: false},
		{name: "whitespace cert with real key disables TLS", certFile: "   ", keyFile: "/boot/key.pem", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{TLSCertFile: tt.certFile, TLSKeyFile: tt.keyFile}
			if got := c.TLSEnabled(); got != tt.want {
				t.Errorf("TLSEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestContextFields(t *testing.T) {
	ctx := Context{
		Version: "2025.01.01",
		Port:    8043,
		Intervals: Intervals{
			System: 15,
			Array:  30,
		},
		MQTTConfig: DefaultMQTTConfig(),
	}

	if ctx.Version != "2025.01.01" {
		t.Errorf("Expected version '2025.01.01', got %q", ctx.Version)
	}
	if ctx.Port != 8043 {
		t.Errorf("Expected port 8043, got %d", ctx.Port)
	}
	if ctx.Intervals.System != 15 {
		t.Errorf("Expected system interval 15, got %d", ctx.Intervals.System)
	}
}

func TestContextEndpointTogglesDefaultOn(t *testing.T) {
	ctx := Context{}
	if ctx.MCPDisabled || ctx.MetricsDisabled || ctx.WebSocketDisabled {
		t.Errorf("zero-value context disables endpoints: %v %v %v", ctx.MCPDisabled, ctx.MetricsDisabled, ctx.WebSocketDisabled)
	}
}

func TestConfigWritesLocked(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		optOut   bool
		wantLock bool
	}{
		{name: "no token locks writes", token: "", wantLock: true},
		{name: "whitespace-only token locks writes", token: " \t", wantLock: true},
		{name: "opt-out unlocks writes without a token", token: "", optOut: true, wantLock: false},
		{name: "token unlocks writes", token: "secret-token", wantLock: false},
		{name: "token with opt-out unlocks writes", token: "secret-token", optOut: true, wantLock: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{APIToken: tt.token, AllowUnauthenticatedWrites: tt.optOut}
			if got := c.WritesLocked(); got != tt.wantLock {
				t.Errorf("WritesLocked() = %v, want %v", got, tt.wantLock)
			}
		})
	}
}

func TestConfigAuthAndWritesLockedWithManagedTokens(t *testing.T) {
	tests := []struct {
		name             string
		token            string
		optOut           bool
		hasManagedTokens bool
		wantAuth         bool
		wantLock         bool
	}{
		{name: "no legacy or managed tokens locks writes", wantAuth: false, wantLock: true},
		{name: "active managed token activates auth and unlocks writes", hasManagedTokens: true, wantAuth: true, wantLock: false},
		{name: "legacy token activates auth without managed tokens", token: "legacy", wantAuth: true, wantLock: false},
		{name: "opt-out unlocks writes when neither token exists", optOut: true, wantAuth: false, wantLock: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{APIToken: tt.token, AllowUnauthenticatedWrites: tt.optOut}
			if got := c.AuthEnabled(tt.hasManagedTokens); got != tt.wantAuth {
				t.Errorf("AuthEnabled(%v) = %v, want %v", tt.hasManagedTokens, got, tt.wantAuth)
			}
			if got := c.WritesLockedWithManagedTokens(tt.hasManagedTokens); got != tt.wantLock {
				t.Errorf("WritesLockedWithManagedTokens(%v) = %v, want %v", tt.hasManagedTokens, got, tt.wantLock)
			}
		})
	}
}
