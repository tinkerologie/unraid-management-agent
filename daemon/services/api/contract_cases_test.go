package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/platform"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func restContract(id, path, model, description string, status int, configure func(*Server), semantics ...string) contractCapture {
	return contractCapture{
		contractCase: contractCase{ID: id, Transport: "rest", Method: http.MethodGet,
			Path: "/api/v1" + path, Status: status, Model: model, Case: description,
			Semantics: semantics, Origin: "producer-reachable"},
		configure: configure,
	}
}

func eventContract[T any](id, event, model, description string, topic domain.Topic[T], data T, semantics ...string) contractCapture {
	return contractCapture{
		contractCase: contractCase{ID: id, Transport: "websocket", Event: event, Envelope: "dto.WSEvent",
			Model: model, Case: description, Semantics: semantics, Origin: "producer-reachable"},
		publish: func(hub *domain.EventBus) { domain.Publish(hub, topic, data) },
	}
}

func normalizeTimestamp(c contractCapture) contractCapture {
	c.NormalizedFields = []string{"/timestamp"}
	return c
}

func syntheticContract(c contractCapture) contractCapture {
	c.Origin = "dto-constructed"
	return c
}

func restMethodContract(id, method, path, body, model, description string, status int, configure func(*testing.T, *Server), semantics ...string) contractCapture {
	return contractCapture{
		contractCase: contractCase{ID: id, Transport: "rest", Method: method,
			Path: "/api/v1" + path, Status: status, Model: model, Case: description,
			Semantics: semantics, Origin: "producer-reachable"},
		body:           body,
		configureWithT: configure,
	}
}

func producerContractCases() []contractCapture {
	return slices.Concat(networkAndPoolContracts(), powerContracts(), notificationContracts(), shareAndHealthContracts(), unraidCompatibilityContracts(), systemSettingsContracts())
}

func systemSettingsContracts() []contractCapture {
	timeVarIni := "csrf_token=\"CONTRACT_CSRF\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
	tzTable := "UTC|(UTC+00:00) Coordinated Universal Time\nAmerica/New_York|(UTC-05:00) Eastern Time (US & Canada)\n"

	configureTime := func(t *testing.T, s *Server) {
		t.Helper()
		h := newAPIFakeEmhttpd(t, timeVarIni, "", tzTable)
		s.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			IdentCfgPath:      h.identCfgPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			Now:               func() time.Time { return contractTime },
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"ntpd": {}} },
			ResetTZ:           func(context.Context) error { return nil },
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			OnSettingsUpdated: func() {},
		}))
	}

	configureSSH := func(t *testing.T, s *Server) {
		t.Helper()
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		s.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			IdentCfgPath:      h.identCfgPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			Now:               func() time.Time { return contractTime },
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			OnSettingsUpdated: func() {},
		}))
	}

	return []contractCapture{
		restMethodContract("settings-time", http.MethodGet, "/settings/time", "", "dto.SystemTime",
			"Current UTC time, configured timezone, NTP status, and 4-slot NTP servers", 200, configureTime, "object", "list"),
		restMethodContract("settings-time-update", http.MethodPut, "/settings/time",
			`{"time_zone":"America/New_York","use_ntp":true,"ntp_servers":["time1.google.com","time2.google.com"]}`,
			"dto.SystemTime", "Partial persistent system time and NTP update via emhttpd", 200, configureTime, "object", "list"),
		restMethodContract("settings-timezones", http.MethodGet, "/settings/timezones", "", "dto.TimezoneList",
			"Selectable Unraid timezones parsed from timezones.key", 200, configureTime, "object", "list"),
		restMethodContract("settings-ssh", http.MethodGet, "/settings/ssh", "", "dto.SSHSettings",
			"Persistent SSH configuration and live sshd daemon status", 200, configureSSH, "object"),
		restMethodContract("settings-ssh-update", http.MethodPut, "/settings/ssh",
			`{"enabled":true,"port":2222}`,
			"dto.SSHSettings", "Partial persistent SSH port update via emhttpd", 200, configureSSH, "object"),
	}
}

func unraidCompatibilityContracts() []contractCapture {
	tsKeyExpiry := contractTime.Add(120 * 24 * time.Hour)
	containers := []dto.ContainerInfo{
		{ID: "samplecapped", Name: "capped", State: "exited", ConfiguredMemoryLimit: new(uint64(268435456)),
			ComposeProject: "media", ManagedBy: dto.ContainerManagedByCompose, IsOrphaned: false, Timestamp: contractTime},
		{ID: "samplenocap", Name: "unlimited", State: "running", ConfiguredMemoryLimit: new(uint64(0)), Timestamp: contractTime,
			NetworkMode: "zulu", IPAddress: "198.51.100.2",
			ResourceIcon: dto.ResourceIcon{IconURL: "https://example.com/icons/unlimited.png", HasLocalIcon: true,
				IconHash: "0123456789abcdef", LocalIconPath: "/var/lib/docker/unraid/images/unlimited-icon.png"},
			Networks: []dto.ContainerNetworkAttachment{
				{Network: "alpha", NetworkID: "net-a", IPAddress: "192.0.2.2"},
				{Network: "zulu", NetworkID: "net-z", IPAddress: "198.51.100.2", IPv6Address: "2001:db8::2"},
			},
			TailscaleEnabled: true,
			Tailscale: &dto.ContainerTailscaleStatus{
				Online:        true,
				Version:       "1.80.3",
				Hostname:      "unlimited",
				DNSName:       "unlimited.tail12345.ts.net",
				Relay:         "nyc",
				TailscaleIPs:  []string{"100.64.0.10"},
				IsExitNode:    false,
				WebUIURL:      "https://unlimited.tail12345.ts.net",
				KeyExpiry:     &tsKeyExpiry,
				KeyExpiryDays: new(120),
				KeyExpired:    false,
				BackendState:  "Running",
				NeedsAuth:     false,
			},
			AutoStart:      true,
			AutoStartOrder: 1,
			AutoStartWait:  15,
			ManagedBy:      dto.ContainerManagedByDockerMan,
			IsOrphaned:     false,
			TemplatePath:   "/boot/config/plugins/dockerMan/templates-user/my-unlimited.xml",
			WebUIURL:       "http://198.51.100.2:8080",
			SupportURL:     "https://example.com/support",
			ProjectURL:     "https://example.com/project",
			RegistryURL:    "https://example.com/registry",
			Shell:          "bash"},
		{ID: "sampleunknown", Name: "unavailable", State: "exited",
			ManagedBy: dto.ContainerManagedByOther, IsOrphaned: true, Timestamp: contractTime},
	}
	containerEvent := make([]*dto.ContainerInfo, 0, len(containers))
	for i := range containers {
		containerEvent = append(containerEvent, &containers[i])
	}
	vms := []dto.VMInfo{
		{ID: "sample-vm-icon", Name: "Windows 11", State: "running", Timestamp: contractTime,
			ResourceIcon: dto.ResourceIcon{HasLocalIcon: true, IconHash: "c0ffee00c0ffee00",
				LocalIconPath: "/usr/local/emhttp/plugins/dynamix.vm.manager/templates/images/windows.png"}},
		{ID: "sample-vm-plain", Name: "Appliance", State: "shut off", Timestamp: contractTime},
	}
	vmEvent := []*dto.VMInfo{&vms[0], &vms[1]}
	networks := &dto.DockerNetworkList{Networks: []dto.DockerNetworkInfo{
		{ID: "net-a", Name: "alpha", Driver: "bridge", ContainerNames: []string{"unlimited"}, Timestamp: contractTime},
		{ID: "net-z", Name: "zulu", Driver: "bridge", ContainerNames: []string{"unlimited"}, Timestamp: contractTime},
		{ID: "net-u", Name: "unavailable", Driver: "bridge", MembershipUnavailable: true, ContainerNames: []string{}, Timestamp: contractTime},
	}, Count: 3, Timestamp: contractTime}
	plugins := &dto.PluginList{Plugins: []dto.PluginInfo{{
		Name: "sample.plugin", Version: "2026.11.01", LatestVersion: "2026.11.02",
		Enabled: true, UpdateAvailable: true, UpdateStatus: "update_available",
	}}, TotalCount: 1, UpdatesAvailable: 1, Timestamp: contractTime}
	pluginOpCompleted := contractTime.Add(5 * time.Second)
	pluginOp := &dto.PluginOperation{
		ID:     "plgop_0123456789abcdef",
		Action: dto.PluginOperationActionUpdateAll,
		Status: dto.PluginOperationStatusSucceeded,
		Output: []string{"plugin: updating: sample.plugin.plg"},
		Results: []dto.PluginOperationItem{
			{
				Name:            "sample.plugin",
				Filename:        "sample.plugin.plg",
				Status:          dto.PluginBatchItemStatusSucceeded,
				PreviousVersion: "2026.11.01",
				TargetVersion:   "2026.11.02",
			},
			{
				Name:     "unraid-management-agent",
				Filename: "unraid-management-agent.plg",
				Status:   dto.PluginBatchItemStatusSkipped,
				Reason:   "protected plugin; update via Unraid's native Plugin Manager",
			},
		},
		StartedAt:   contractTime,
		UpdatedAt:   pluginOpCompleted,
		CompletedAt: &pluginOpCompleted,
	}
	progress := &dto.MoverStatus{Active: true, StatusSource: "native", Timestamp: contractTime,
		ProgressTotalBytes: new(uint64(20000000)), ProgressRemainingBytes: new(uint64(5000000)),
		ProgressMovedBytes: new(uint64(15000000)), ProgressPercent: new(float64(75)),
		ThroughputBytesPerSecond: new(uint64(2500000)), ETASeconds: new(uint64(2)), CurrentThroughputMBs: 2.5}
	cases := []contractCapture{
		syntheticContract(restContract("docker-configuration", "/docker", "[]dto.ContainerInfo", "Configured limits and sorted attachments", 200,
			func(s *Server) { s.dockerCache.Store(&containers) }, "list", "zero", "omitted")),
		syntheticContract(eventContract("docker-configuration-event", "container_list_update", "[]*dto.ContainerInfo", "Container configuration update",
			constants.TopicContainerListUpdate, containerEvent, "list", "zero", "omitted")),
		syntheticContract(restContract("vm-icons", "/vm", "[]dto.VMInfo", "Local resource icon and no icon", 200,
			func(s *Server) { s.vmsCache.Store(&vms) }, "list", "zero", "omitted")),
		syntheticContract(eventContract("vm-icons-event", "vm_list_update", "[]*dto.VMInfo", "VM list update with resource icons",
			constants.TopicVMListUpdate, vmEvent, "list", "zero", "omitted")),
		syntheticContract(restContract("docker-networks", "/docker/networks", "dto.DockerNetworkList", "Known and unavailable network membership", 200,
			func(s *Server) { s.dockerNetworksCache.Store(networks) }, "list")),
		syntheticContract(eventContract("docker-networks-event", "docker_networks_update", "*dto.DockerNetworkList", "Network membership update",
			constants.TopicDockerNetworksUpdate, networks, "list")),
		restContract("plugin-updates-pending", "/plugins/check-updates", "dto.PluginList", "No check completed", 200, nil, "null", "zero"),
		syntheticContract(restContract("plugin-updates", "/plugins/check-updates", "dto.PluginList", "Installable cached update", 200,
			func(s *Server) { s.pluginUpdatesCache.Store(plugins) }, "list")),
		syntheticContract(eventContract("plugin-updates-event", "plugin_updates_update", "*dto.PluginList", "Installable update event",
			constants.TopicPluginUpdatesUpdate, plugins, "list")),
		normalizeTimestamp(restContract("plugin-operations-empty", "/plugins/operations", "dto.PluginOperationList", "No tracked plugin lifecycle operations", 200, nil, "list", "zero")),
		normalizeTimestamp(restContract("plugin-operation-missing", "/plugins/operations/missing", "dto.PluginOperationErrorResponse", "Unknown or expired plugin lifecycle operation", 404, nil, "object")),
		syntheticContract(eventContract("plugin-operation-event", "plugin_operation_update", "*dto.PluginOperation", "Completed batch plugin update operation event",
			constants.TopicPluginOperationUpdate, pluginOp, "object", "list")),
		normalizeTimestamp(restContract("mover-empty", "/mover", "dto.MoverStatus", "No cached Mover observation", 200, nil, "null")),
		syntheticContract(eventContract("mover-event", "mover_update", "*dto.MoverStatus", "Native progress event", constants.TopicMoverUpdate, progress, "object")),
	}
	for _, item := range []struct {
		id, description string
		data            *dto.MoverStatus
	}{
		{"mover-idle", "Idle with no live progress", &dto.MoverStatus{StatusSource: "native", Timestamp: contractTime}},
		{"mover-active-progress", "Active with progress", progress},
		{"mover-active-no-progress", "Active with progress unavailable", &dto.MoverStatus{Active: true, StatusSource: "native", Timestamp: contractTime}},
		{"mover-completed", "Completed with legacy history", &dto.MoverStatus{StatusSource: "native", LastRunFilesMoved: 12,
			LastRunBytesMoved: 20000000, LastRunFinish: "2026-01-02T03:04:05Z", Timestamp: contractTime}},
	} {
		cases = append(cases, syntheticContract(restContract(item.id, "/mover", "dto.MoverStatus", item.description, 200,
			func(s *Server) { s.moverCache.Store(item.data) }, "object")))
	}
	return cases
}

func networkAndPoolContracts() []contractCapture {
	status := dto.NetworkServicesStatus{
		SMB:           dto.NetworkServiceInfo{Name: "SMB", Port: 445, Running: true, Enabled: true},
		NFS:           dto.NetworkServiceInfo{Name: "NFS", Port: 2049},
		AFP:           dto.NetworkServiceInfo{Name: "AFP", Port: 548},
		FTP:           dto.NetworkServiceInfo{Name: "FTP", Port: 21},
		SSH:           dto.NetworkServiceInfo{Name: "SSH", Port: 22},
		Telnet:        dto.NetworkServiceInfo{Name: "Telnet", Port: 23},
		Avahi:         dto.NetworkServiceInfo{Name: "Avahi", Port: 5353},
		NetBIOS:       dto.NetworkServiceInfo{Name: "NetBIOS", Port: 137},
		WSD:           dto.NetworkServiceInfo{Name: "WSD", Port: 3702},
		WireGuard:     dto.NetworkServiceInfo{Name: "WireGuard"},
		UPNP:          dto.NetworkServiceInfo{Name: "UPnP"},
		NTP:           dto.NetworkServiceInfo{Name: "NTP", Port: 123},
		SyslogServer:  dto.NetworkServiceInfo{Name: "Syslog", Port: 514, Running: true, Enabled: true},
		TotalServices: 13, EnabledServices: 2, RunningServices: 2, Timestamp: contractTime,
	}
	pools := []dto.ZFSPool{
		{Name: "sample", Health: "DEGRADED", Timestamp: contractTime, CorruptedFiles: []string{"/mnt/sample/example.bin"}},
		{Name: "empty", Health: "ONLINE", Timestamp: contractTime, CorruptedFiles: []string{}},
		{Name: "unknown", Health: "ONLINE", Timestamp: contractTime},
	}
	setPools := func(s *Server) { s.zfsPoolsCache.Store(&pools) }
	setManager := func(s *Server) {
		s.collectorManager = &fixtureCollectorManager{mockCollectorManager{statuses: map[string]*dto.CollectorStatus{
			"disk": {Name: "disk", Enabled: true, Interval: 30, Status: "running", LastRun: &contractTime,
				Mode: "dynamic", EffectiveInterval: 30, Reason: "active", PublishCount: 2},
		}}}
	}
	return []contractCapture{
		syntheticContract(restContract("network-services", "/settings/network-services", "dto.NetworkServicesStatus", "Syslog wire key, counts and omitted port", 200,
			func(s *Server) {
				s.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) { return &status, nil }
			}, "object", "alias", "omitted")),
		normalizeTimestamp(restContract("network-services-error", "/settings/network-services", "dto.Response", "Provider failure", 500,
			func(s *Server) {
				s.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) { return nil, errors.New("synthetic unavailable source") }
			}, "object")),
		syntheticContract(restContract("zfs-pools", "/zfs/pools", "[]dto.ZFSPool", "Corrupted files populated, empty and null", 200, setPools, "list", "null")),
		restContract("zfs-pool", "/zfs/pools/sample", "dto.ZFSPool", "One pool object", 200, setPools, "object"),
		normalizeTimestamp(restContract("zfs-pool-missing", "/zfs/pools/missing", "dto.Response", "Unknown pool", 404, setPools, "object")),
		syntheticContract(eventContract("zfs-pools-event", "zfs_pools_update", "[]dto.ZFSPool", "Array-valued pool event", constants.TopicZFSPoolsUpdate, pools, "list", "null")),
		restContract("collector-status-list", "/collectors/status", "dto.CollectorsStatusResponse", "Full collector status list", 200, setManager, "object", "distinct-model"),
		normalizeTimestamp(restContract("collector-status", "/collectors/disk", "dto.CollectorResponse", "Full collector status object", 200, setManager, "object", "distinct-model")),
		syntheticContract(eventContract("collector-state-event", "update", "dto.CollectorStateEvent", "Partial collector update in generic envelope",
			constants.TopicCollectorStateChange, dto.CollectorStateEvent{Event: "collector_state_change", Collector: "disk", Status: "stopped", Interval: 30, Timestamp: contractTime}, "partial", "distinct-model")),
	}
}

type fixtureCollectorManager struct{ mockCollectorManager }

func (m *fixtureCollectorManager) GetAllStatus() dto.CollectorsStatusResponse {
	result := m.mockCollectorManager.GetAllStatus()
	result.Timestamp = contractTime
	result.Mode = "dynamic"
	return result
}

func powerContracts() []contractCapture {
	zero := 0.0
	ups := &dto.UPSStatus{Connected: true, Status: "OL", LoadPercent: &zero, Timestamp: contractTime}
	primary := &dto.NUTStatus{Connected: true, DeviceName: "sample-ups", Status: "OL", Timestamp: contractTime}
	secondary := &dto.NUTStatus{Connected: true, DeviceName: "sample-ats", Type: "ats", Timestamp: contractTime}
	nut := &dto.NUTResponse{Installed: true, Running: true, Status: primary, Statuses: []*dto.NUTStatus{primary, secondary},
		Devices: []dto.NUTDevice{{Name: primary.DeviceName, Available: true}, {Name: secondary.DeviceName, Available: true}}, Timestamp: contractTime}
	return []contractCapture{
		restContract("ups-measurements", "/ups", "dto.UPSStatus", "Zero and unknown measurements", 200,
			func(s *Server) { s.upsCache.Store(ups) }, "zero", "null"),
		normalizeTimestamp(restContract("ups-empty", "/ups", "dto.UPSStatus", "Disconnected fallback", 200, nil, "null")),
		eventContract("ups-event", "ups_status_update", "*dto.UPSStatus", "Basic UPS event", constants.TopicUPSStatusUpdate, ups, "distinct-model"),
		normalizeTimestamp(restContract("nut-not-installed", "/nut", "dto.NUTResponse", "NUT unavailable", 200, nil, "omitted")),
		restContract("nut-stopped", "/nut", "dto.NUTResponse", "NUT installed but stopped", 200,
			func(s *Server) { s.nutCache.Store(&dto.NUTResponse{Installed: true, Timestamp: contractTime}) }, "omitted"),
		restContract("nut-running", "/nut", "dto.NUTResponse", "Multiple NUT devices and primary alias", 200,
			func(s *Server) { s.nutCache.Store(nut) }, "alias", "list", "null"),
		eventContract("nut-event", "nut_status_update", "*dto.NUTResponse", "NUT response distinct from UPS event", constants.TopicNUTStatusUpdate, nut, "distinct-model"),
	}
}

func notificationContracts() []contractCapture {
	list := &dto.NotificationList{Timestamp: contractTime,
		Overview:      dto.NotificationOverview{Unread: dto.NotificationCounts{Info: 1, Total: 1}},
		Notifications: []dto.Notification{{ID: "sample-notification", Subject: "Example", Importance: "info", Type: "unread", Timestamp: contractTime}}}
	setList := func(s *Server) { s.notificationsCache.Store(list) }
	return []contractCapture{
		restContract("notifications", "/notifications", "dto.NotificationList", "List and overview with omitted title and link", 200, setList, "object", "omitted", "zero"),
		normalizeTimestamp(restContract("notifications-fallback", "/notifications", "dto.NotificationList", "Fallback empty list", 200, nil, "list")),
		restContract("notifications-collected-empty", "/notifications", "dto.NotificationList", "Collected nil list", 200,
			func(s *Server) { s.notificationsCache.Store(&dto.NotificationList{Timestamp: contractTime}) }, "null"),
		restContract("notifications-unread", "/notifications/unread", "notification wrapper", "Unread list and count wrapper", 200, setList, "object"),
		restContract("notifications-overview", "/notifications/overview", "dto.NotificationOverview", "Overview and zero archive counts", 200, setList, "object", "zero"),
		normalizeTimestamp(restContract("notification-missing", "/notifications/missing", "dto.Response", "Unknown notification", 404, setList, "object")),
		eventContract("notifications-event", "notifications_update", "*dto.NotificationList", "List envelope contains overview", constants.TopicNotificationsUpdate, list, "object"),
	}
}

func shareAndHealthContracts() []contractCapture {
	zero, measured := uint64(0), uint64(25)
	yes, no := true, false
	emptyLocations := []string{}
	shares := []dto.ShareInfo{
		{Name: "measured", Used: &measured, Exclusive: &yes, StorageUsed: 60, StorageFree: 40, StorageTotal: 100,
			StorageUsagePercent: 60, Free: 40, Total: 100, UsagePercent: 60, Timestamp: contractTime},
		{Name: "zero", Used: &zero, Exclusive: &no, Locations: &emptyLocations, LocationsUnchecked: []string{"disk1"}, Timestamp: contractTime},
		{Name: "unknown", Timestamp: contractTime},
	}
	setHealth := func(s *Server) {
		reg := platform.NewRegistry()
		reg.SetClock(func() time.Time { return contractTime })
		reg.SetCapabilities(dto.Capabilities{UnraidVersion: "7.3.1", CheckedAt: contractTime, Items: []dto.Capability{
			{Name: "hardware.gpu", Available: true, State: dto.CapabilityPresent},
			{Name: "hardware.nut", State: dto.CapabilityAbsent},
			{Name: "hardware.psu", State: dto.CapabilityUnknown, Detail: "synthetic probe timeout"},
		}})
		reg.Healthy("array")
		reg.Healthy("shares")
		reg.Report("shares", dto.SourceUnavailable, "synthetic unavailable source", nil)
		reg.Report("ups", dto.SourceDisabled, "synthetic disabled source", nil)
		s.ctx.Platform = reg
	}
	return []contractCapture{
		syntheticContract(restContract("shares-usage", "/shares", "[]dto.ShareInfo", "Measured, zero and omitted usage beside backing values", 200,
			func(s *Server) { s.sharesCache.Store(&shares) }, "list", "zero", "omitted", "alias")),
		restContract("shares-empty", "/shares", "[]dto.ShareInfo", "No collected shares", 200, nil, "list"),
		syntheticContract(eventContract("shares-null-event", "share_list_update", "[]dto.ShareInfo", "Nil slice produces null data",
			constants.TopicShareListUpdate, nil, "null")),
		restContract("capabilities", "/capabilities", "dto.Capabilities", "Present, absent and unknown capability states", 200, setHealth, "object", "list"),
		normalizeTimestamp(restContract("source-health", "/diagnostics/self-test", "selfTestResponse", "Healthy, unavailable and disabled sources", 200, setHealth, "object", "list")),
		syntheticContract(eventContract("source-health-event", "source_status_changed", "dto.SourceStatus", "Degraded source-health event",
			constants.TopicSourceStatusChanged, dto.SourceStatus{Subsystem: "shares", State: dto.SourceDegraded, Reason: "synthetic incomplete sample", LastChecked: contractTime}, "object")),
	}
}

func TestProducerContractAccess(t *testing.T) {
	s := newContractServer(t)
	calls := 0
	s.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
		calls++
		return &dto.NetworkServicesStatus{}, nil
	}
	for _, tc := range []struct {
		bearer string
		want   int
	}{{"", 401}, {"wrong-synthetic-token", 401}, {contractBearer, 200}} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings/network-services", nil)
		if tc.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		rec := httptest.NewRecorder()
		s.GetRouter().ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("REST status %d, want %d", rec.Code, tc.want)
		}
	}
	if calls != 1 {
		t.Fatalf("network services provider invoked %d times, want 1 authorized invocation", calls)
	}

	server := httptest.NewServer(s.GetRouter())
	defer server.Close()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	for _, tc := range []struct {
		headers http.Header
		want    int
	}{
		{nil, http.StatusUnauthorized},
		{http.Header{"Authorization": {"Bearer " + contractBearer}, "Origin": {"https://untrusted.example"}}, http.StatusForbidden},
	} {
		conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/ws", tc.headers)
		if conn != nil {
			_ = conn.Close()
		}
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil || response == nil || response.StatusCode != tc.want {
			t.Fatalf("WebSocket rejection should be HTTP %d, got %v", tc.want, err)
		}
	}
}
