package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/platform"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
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
	return slices.Concat(networkAndPoolContracts(), powerContracts(), notificationContracts(), shareAndHealthContracts(), operationalHealthContracts(), unraidCompatibilityContracts(), systemSettingsContracts(), diskAndArraySlotContracts(), flashBackupContracts(), hardwareCPUBootContracts(), authContracts())
}

func diskAndArraySlotContracts() []contractCapture {
	temp35 := 35.0
	temp41 := 41.0
	disks := []dto.DiskInfo{
		{
			ID:               "WDC_WD160EDGZ-11B2DA0_PARITY0",
			Device:           "sdb",
			Name:             "parity",
			Status:           "DISK_OK",
			Size:             16000900661248,
			Temperature:      &temp35,
			SMARTStatus:      "PASSED",
			Role:             "parity",
			SpinState:        "active",
			FirmwareRevision: "85.00A85",
			InterfaceType:    "sata",
			BytesPerSector:   512,
			Partitions: []dto.DiskPartition{
				{
					Name:     "sdb1",
					Size:     16000900611584,
					PartType: "0fc63daf-8483-4772-8e79-3d69d8477de4",
				},
			},
			Timestamp: contractTime,
		},
		{
			ID:               "Samsung_SSD_980_PRO_2TB_CACHE0",
			Device:           "nvme0n1",
			Name:             "cache",
			Status:           "DISK_OK",
			Size:             2000398934016,
			Used:             500000000000,
			Free:             1500398934016,
			Temperature:      &temp41,
			SMARTStatus:      "PASSED",
			FileSystem:       "btrfs",
			Role:             "cache",
			SpinState:        "active",
			FirmwareRevision: "5B2QGXA7",
			InterfaceType:    "nvme",
			BytesPerSector:   4096,
			Partitions: []dto.DiskPartition{
				{
					Name:       "nvme0n1p1",
					FileSystem: "btrfs",
					Size:       2000397885440,
					PartLabel:  "cache_pool",
					PartType:   "0fc63daf-8483-4772-8e79-3d69d8477de4",
				},
			},
			Timestamp: contractTime,
		},
		{
			Name:      "disk3",
			Status:    "DISK_NP",
			Role:      "data",
			Timestamp: contractTime,
		},
	}
	configureAssignable := func(content *string) func(*testing.T, *Server) {
		return func(t *testing.T, s *Server) {
			t.Helper()
			dir := t.TempDir()
			devsPath := filepath.Join(dir, "devs.ini")
			if content != nil {
				if err := os.WriteFile(devsPath, []byte(*content), 0o600); err != nil {
					t.Fatalf("write devs.ini: %v", err)
				}
			}
			s.SetAssignableDisksProvider(collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{
				DevsIniPath: devsPath,
				RunLSBLK: func(_ context.Context) (string, error) {
					return apiSampleAssignableLSBLK, nil
				},
				Now: func() time.Time { return contractTime },
			}))
		}
	}

	configureArraySlot := func(t *testing.T, s *Server) {
		t.Helper()
		h := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, apiSampleDevsIni)
		s.SetArraySlotController(controllers.NewArraySlotController(controllers.ArraySlotOptions{
			VarIniPath:        h.varIniPath,
			DisksIniPath:      h.disksIniPath,
			DevsIniPath:       h.devsIniPath,
			EmhttpdSocketPath: h.sockPath,
			Now:               func() time.Time { return contractTime },
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			OnUpdated:         func() {},
		}))
	}

	populatedDevs := apiSampleAssignableDevsIni
	emptyDevs := ""

	return []contractCapture{
		syntheticContract(restContract("disks-metadata", "/disks", "[]dto.DiskInfo",
			"Disk list with kernel-only firmware, interface, sector size, and raw/formatted partitions", 200,
			func(s *Server) { s.disksCache.Store(&disks) }, "list", "omitted", "null")),
		syntheticContract(eventContract("disks-metadata-event", "disk_list_update", "[]dto.DiskInfo",
			"Disk list update event with kernel-only hardware and partition metadata",
			constants.TopicDiskListUpdate, disks, "list", "omitted", "null")),
		restMethodContract("disks-assignable", http.MethodGet, "/disks/assignable", "", "dto.AssignableDiskList",
			"Assignable drives from native devs.ini enriched with kernel-only lsblk metadata", 200,
			configureAssignable(&populatedDevs), "object", "list", "omitted"),
		restMethodContract("disks-assignable-empty", http.MethodGet, "/disks/assignable", "", "dto.AssignableDiskList",
			"Empty assignable drives list when devs.ini is readable with zero entries", 200,
			configureAssignable(&emptyDevs), "object", "list", "zero"),
		normalizeTimestamp(restMethodContract("disks-assignable-unavailable", http.MethodGet, "/disks/assignable", "", "dto.Response",
			"Service unavailable when native devs.ini cannot be read", 503,
			configureAssignable(nil), "object")),
		restMethodContract("array-slot-assign", http.MethodPut, "/array/slots/disk1",
			`{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			"dto.ArraySlotAssignmentResponse", "Assign an assignable drive to an empty stopped-array Data slot", 200,
			configureArraySlot, "object"),
		restMethodContract("array-slot-unassign", http.MethodDelete, "/array/slots/disk2", "",
			"dto.ArraySlotAssignmentResponse", "Unassign a drive from a stopped-array Data slot", 200,
			configureArraySlot, "object"),
		normalizeTimestamp(restMethodContract("array-slot-parity-conflict", http.MethodPut, "/array/slots/parity2",
			`{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			"dto.Response", "Parity slot assignment rejected without explicit allow_parity=true", 409,
			configureArraySlot, "object")),
	}
}

func systemSettingsContracts() []contractCapture {
	timeVarIni := "csrf_token=\"CONTRACT_CSRF\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
	tzTable := "UTC|(UTC+00:00) Coordinated Universal Time\nAmerica/New_York|(UTC-05:00) Eastern Time (US & Canada)\n"

	configureTime := func(t *testing.T, s *Server) {
		t.Helper()
		h := newAPIFakeEmhttpd(t, timeVarIni, "", tzTable)
		s.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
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
			SSHPortTaken:      func(int) bool { return false },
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

	configureUPS := func(t *testing.T, s *Server) {
		t.Helper()
		dir := t.TempDir()
		confPath := filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf")
		cfgPath := filepath.Join(dir, "boot", "config", "plugins", "dynamix.apcupsd", "dynamix.apcupsd.cfg")
		rcScriptPath := filepath.Join(dir, "etc", "rc.d", "rc.apcupsd")
		rc6Path := filepath.Join(dir, "etc", "rc.d", "rc.6")
		for _, f := range []struct {
			path string
			data string
			mode os.FileMode
		}{
			{confPath, apiSampleApcupsdConf, 0o644},
			{cfgPath, apiSampleDynamixCfg, 0o600},
			{rcScriptPath, "#!/bin/sh\nexit 0\n", 0o755},
			{rc6Path, apiSampleRc6, 0o755},
		} {
			if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", f.path, err)
			}
			if err := os.WriteFile(f.path, []byte(f.data), f.mode); err != nil {
				t.Fatalf("write %s: %v", f.path, err)
			}
		}
		runner := &apiFakeRcRunner{running: true}
		s.SetUPSConfigController(controllers.NewUPSConfigController(controllers.UPSConfigOptions{
			ConfPath:      confPath,
			PluginCfgPath: cfgPath,
			RcScriptPath:  rcScriptPath,
			Rc6Path:       rc6Path,
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
			ExecOutput:    runner.exec,
			Now:           func() time.Time { return contractTime },
			OnUpdated:     func() {},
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
		restMethodContract("settings-ups", http.MethodGet, "/settings/ups", "", "dto.UPSConfig",
			"Merged built-in apcupsd UPS configuration and live daemon status", 200, configureUPS, "object"),
		restMethodContract("settings-ups-update", http.MethodPut, "/settings/ups",
			`{"battery_level":20,"minutes":15,"kill_ups":true,"override_ups_capacity":null}`,
			"dto.UPSConfig", "Partial persistent apcupsd UPS configuration update clearing capacity override", 200, configureUPS, "object", "null"),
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

func writeContractNotifyFile(t *testing.T, dir, filename string, ts int64, event, subject, description, importance, link string) {
	t.Helper()
	content := fmt.Sprintf(
		"timestamp=%d\nevent=%q\nsubject=%q\ndescription=%q\nimportance=%q\nlink=%q\n",
		ts, event, subject, description, importance, link,
	)
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatalf("write contract notify file %s: %v", filename, err)
	}
}

func setupContractNotifyDirs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	unreadDir := filepath.Join(root, "unread")
	archiveDir := filepath.Join(root, "archive")
	if err := os.MkdirAll(unreadDir, 0o755); err != nil {
		t.Fatalf("mkdir unread: %v", err)
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	t.Cleanup(controllers.SetNotificationDirsForTest(unreadDir, archiveDir))
	t.Cleanup(controllers.SetNotificationClockForTest(func() time.Time { return contractTime }))
	return unreadDir, archiveDir
}

func notificationContracts() []contractCapture {
	list := &dto.NotificationList{Timestamp: contractTime,
		Overview:      dto.NotificationOverview{Unread: dto.NotificationCounts{Info: 1, Total: 1}},
		Notifications: []dto.Notification{{ID: "sample-notification", Subject: "Example", Importance: "info", Type: "unread", Timestamp: contractTime}}}
	setList := func(s *Server) { s.notificationsCache.Store(list) }

	triageList := &dto.NotificationList{
		Timestamp: contractTime,
		Overview: dto.NotificationOverview{
			Unread:  dto.NotificationCounts{Info: 1, Warning: 1, Alert: 2, Total: 4},
			Archive: dto.NotificationCounts{Alert: 1, Total: 1},
		},
		Notifications: []dto.Notification{
			{ID: "alert_old.notify", Title: "Disk Temp", Subject: "Disk 1", Description: "High temperature", Importance: "alert", Link: "/Main", Type: "unread", Timestamp: contractTime.Add(-2 * time.Minute)},
			{ID: "alert_new.notify", Title: "Disk Temp", Subject: "Disk 1", Description: "High temperature", Importance: "alert", Link: "/Main", Type: "unread", Timestamp: contractTime},
			{ID: "warn_parity.notify", Title: "Parity", Subject: "Parity Check", Description: "Slow speed", Importance: "warning", Type: "unread", Timestamp: contractTime.Add(-1 * time.Minute)},
			{ID: "info_ok.notify", Title: "Array", Subject: "Started", Description: "Healthy", Importance: "normal", Type: "unread", Timestamp: contractTime},
			{ID: "archived_alert.notify", Title: "Old Alert", Subject: "Disk 2", Description: "Resolved", Importance: "alert", Type: "archive", Timestamp: contractTime},
		},
	}

	return []contractCapture{
		restContract("notifications", "/notifications", "dto.NotificationList", "List and overview with omitted title and link", 200, setList, "object", "omitted", "zero"),
		normalizeTimestamp(restContract("notifications-fallback", "/notifications", "dto.NotificationList", "Fallback empty list", 200, nil, "list")),
		restContract("notifications-collected-empty", "/notifications", "dto.NotificationList", "Collected nil list", 200,
			func(s *Server) { s.notificationsCache.Store(&dto.NotificationList{Timestamp: contractTime}) }, "null"),
		restContract("notifications-unread", "/notifications/unread", "notification wrapper", "Unread list and count wrapper", 200, setList, "object"),
		restContract("notifications-overview", "/notifications/overview", "dto.NotificationOverview", "Overview and zero archive counts", 200, setList, "object", "zero"),
		restContract("notifications-warnings-and-alerts", "/notifications/warnings-and-alerts?limit=10", "dto.WarningsAndAlertsResponse",
			"Deduplicated unread warnings and alerts newest-first", 200,
			func(s *Server) { s.notificationsCache.Store(triageList) }, "object", "list"),
		restMethodContract("notifications-create-created", http.MethodPost, "/notifications",
			`{"title":"Disk Alert","subject":"Disk 1","description":"High temperature","importance":"alert","link":"/Main","if_unique":true}`,
			"dto.NotificationCreateResponse", "Create notification with if_unique when no equivalent unread exists", 201,
			func(t *testing.T, _ *Server) { setupContractNotifyDirs(t) }, "object", "omitted"),
		restMethodContract("notifications-create-deduplicated", http.MethodPost, "/notifications",
			`{"title":"Disk Alert","subject":"Disk 1","description":"High temperature","importance":"alert","link":"/Main","if_unique":true}`,
			"dto.NotificationCreateResponse", "Suppress duplicate unread notification when if_unique is true", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, _ := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "Disk_Alert_1767225600.notify", contractTime.Unix(), "Disk Alert", "Disk 1", "High temperature", "alert", "/Main")
			}, "object", "omitted"),
		normalizeTimestamp(restMethodContract("notifications-archive-all", http.MethodPost, "/notifications/archive/all?importance=info", "",
			"dto.NotificationBulkResponse", "Archive all matching unread notifications normalizing normal and info", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, _ := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "info_one.notify", contractTime.Unix(), "Info", "OK", "Desc", "info", "")
				writeContractNotifyFile(t, unreadDir, "normal_two.notify", contractTime.Unix(), "Normal", "OK", "Desc", "normal", "")
				writeContractNotifyFile(t, unreadDir, "alert_keep.notify", contractTime.Unix(), "Alert", "Stay", "Desc", "alert", "")
			}, "object", "zero")),
		normalizeTimestamp(restMethodContract("notifications-unarchive-all", http.MethodPost, "/notifications/unarchive/all?importance=warning", "",
			"dto.NotificationBulkResponse", "Unarchive matching archived notifications while skipping live unread creation copies", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, archiveDir := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "live_copy.notify", contractTime.Unix(), "Warn", "Live", "Desc", "warning", "/Main")
				writeContractNotifyFile(t, archiveDir, "live_copy.notify", contractTime.Unix(), "Warn", "Copy", "Desc", "warning", "")
				writeContractNotifyFile(t, archiveDir, "arch_warn.notify", contractTime.Unix(), "Warn 2", "Archived", "Desc", "warning", "")
			}, "object", "zero")),
		normalizeTimestamp(restMethodContract("notifications-archive-batch", http.MethodPost, "/notifications/archive/batch",
			`{"ids":["sample_unread.notify","missing.notify"]}`,
			"dto.NotificationBatchResponse", "Batch archive notification IDs continue-on-error", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, _ := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "sample_unread.notify", contractTime.Unix(), "Sample", "Sub", "Desc", "warning", "")
			}, "object", "list", "zero")),
		normalizeTimestamp(restMethodContract("notifications-unarchive-batch", http.MethodPost, "/notifications/unarchive/batch",
			`{"ids":["sample_archived.notify","live_copy.notify","missing.notify"]}`,
			"dto.NotificationBatchResponse", "Batch unarchive notification IDs with skipped creation copy and missing failure", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, archiveDir := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "live_copy.notify", contractTime.Unix(), "Live", "Sub", "Desc", "alert", "/Dashboard")
				writeContractNotifyFile(t, archiveDir, "live_copy.notify", contractTime.Unix(), "Live", "Sub", "Desc", "alert", "")
				writeContractNotifyFile(t, archiveDir, "sample_archived.notify", contractTime.Unix(), "Archived", "Sub", "Desc", "info", "")
			}, "object", "list", "zero")),
		normalizeTimestamp(restMethodContract("notifications-archive-purge", http.MethodDelete, "/notifications/archive", "",
			"dto.NotificationBulkResponse", "Purge all archived .notify files while preserving unread notifications", 200,
			func(t *testing.T, _ *Server) {
				unreadDir, archiveDir := setupContractNotifyDirs(t)
				writeContractNotifyFile(t, unreadDir, "stay_unread.notify", contractTime.Unix(), "Stay", "Sub", "Desc", "alert", "")
				writeContractNotifyFile(t, archiveDir, "old_one.notify", contractTime.Unix(), "Old 1", "Sub", "Desc", "info", "")
				writeContractNotifyFile(t, archiveDir, "old_two.notify", contractTime.Unix(), "Old 2", "Sub", "Desc", "warning", "")
			}, "object", "zero")),
		normalizeTimestamp(restContract("notification-missing", "/notifications/missing", "dto.Response", "Unknown notification", 404, setList, "object")),
		eventContract("notifications-event", "notifications_update", "*dto.NotificationList", "List envelope contains overview", constants.TopicNotificationsUpdate, list, "object"),
	}
}

func operationalHealthContracts() []contractCapture {
	degradedArray := &dto.ArrayStatus{
		State:               "STARTED",
		UsedPercent:         52.5,
		FreeBytes:           47500000000000,
		TotalBytes:          100000000000000,
		ParityValid:         false,
		ParityCheckStatus:   "idle",
		ParityCheckProgress: 0,
		NumDisks:            10,
		NumDataDisks:        8,
		NumParityDisks:      2,
		NumDisabledDisks:    1,
		NumInvalidDisks:     1,
		NumMissingDisks:     1,
		NumNewDisks:         0,
		NumMountedDisks:     7,
		NumUnmountableDisks: 1,
		FSState:             "Started",
		Timestamp:           contractTime,
	}
	sysBootHealth := &dto.SystemInfo{
		Hostname:     "tower",
		Version:      "7.3.1",
		AgentVersion: "2026.12.01",
		Uptime:       86400,
		SafeMode:     new(true),
		StartMode:    "Normal",
		ConfigValid:  new(false),
		ConfigError:  "invalid",
		Fans:         []dto.FanInfo{},
		Timestamp:    contractTime,
	}
	sysBootHealthOmitted := &dto.SystemInfo{
		Hostname:     "tower",
		Version:      "7.3.1",
		AgentVersion: "2026.12.01",
		Uptime:       86400,
		Fans:         []dto.FanInfo{},
		Timestamp:    contractTime,
	}

	return []contractCapture{
		syntheticContract(restContract("array-degraded", "/array", "dto.ArrayStatus",
			"Array status with var.ini degradation, mount, and filesystem state fields", 200,
			func(s *Server) { s.arrayCache.Store(degradedArray) }, "object", "zero")),
		syntheticContract(restContract("system-boot-health", "/system", "dto.SystemInfo",
			"System info with var.ini safe mode and invalid config boot health flags", 200,
			func(s *Server) { s.systemCache.Store(sysBootHealth) }, "object", "omitted")),
		syntheticContract(restContract("system-boot-health-omitted", "/system", "dto.SystemInfo",
			"System info omitting nullable boot/config health fields when var.ini keys are unavailable", 200,
			func(s *Server) { s.systemCache.Store(sysBootHealthOmitted) }, "object", "omitted")),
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

func flashBackupContracts() []contractCapture {
	const (
		canonicalDestPath = "/mnt/user/backups/flash"
		sha256Sentinel    = "0000000000000000000000000000000000000000000000000000000000000000"
	)

	setupFlashFixture := func(t *testing.T, s *Server, fileBytes []byte, availBlocks uint64) string {
		t.Helper()
		root := t.TempDir()
		bootDir := filepath.Join(root, "boot")
		mountRoot := filepath.Join(root, "mnt")
		destDir := filepath.Join(mountRoot, "user", "backups", "flash")

		cfgDir := filepath.Join(bootDir, "config")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatalf("mkdir boot/config: %v", err)
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			t.Fatalf("mkdir destDir: %v", err)
		}
		samplePath := filepath.Join(cfgDir, "ident.cfg")
		if err := os.WriteFile(samplePath, fileBytes, 0o644); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		if err := os.Chmod(samplePath, 0o644); err != nil {
			t.Fatalf("chmod ident.cfg: %v", err)
		}
		if err := os.Chtimes(samplePath, contractTime, contractTime); err != nil {
			t.Fatalf("chtimes ident.cfg: %v", err)
		}

		s.SetFlashBackupController(controllers.NewFlashBackupController(controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mountRoot,
			Now:       func() time.Time { return contractTime },
			SystemInfoFn: func() *dto.SystemInfo {
				return &dto.SystemInfo{Hostname: "tower", Version: "7.2.0"}
			},
			StatfsFn: func(_ string, st *syscall.Statfs_t) error {
				st.Bsize = 4096
				st.Bavail = availBlocks
				return nil
			},
		}))
		return destDir
	}

	var createDestDir string
	createCase := contractCapture{
		contractCase: contractCase{
			ID:               "flash-backup-create",
			Transport:        "rest",
			Method:           http.MethodPost,
			Path:             "/api/v1/system/flash/backup",
			Status:           http.StatusOK,
			Model:            "dto.FlashBackupResponse",
			Case:             "Atomically save a pure-Go ZIP backup of /boot into a validated /mnt directory and return metadata",
			Semantics:        []string{"object"},
			Origin:           "producer-reachable",
			NormalizedFields: []string{"/path", "/sha256", "/duration_ms"},
		},
		configureWithT: func(t *testing.T, s *Server) {
			createDestDir = setupFlashFixture(t, s, []byte("NAME=\"Tower\"\n"), 1024)
		},
		bodyFn: func(t *testing.T, _ *Server) string {
			payload, err := json.Marshal(map[string]any{
				"destination_dir":   createDestDir,
				"compression_level": 0,
			})
			if err != nil {
				t.Fatalf("marshal flash backup request: %v", err)
			}
			return string(payload)
		},
		normalizeFn: func(t *testing.T, raw []byte) []byte {
			t.Helper()
			var resp dto.FlashBackupResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("decode FlashBackupResponse: %v", err)
			}
			resolvedDest, err := filepath.EvalSymlinks(createDestDir)
			if err != nil {
				t.Fatalf("eval symlinks destDir: %v", err)
			}
			wantPath := filepath.Join(resolvedDest, resp.Filename)
			if resp.Path != wantPath {
				t.Fatalf("path = %q, want %q", resp.Path, wantPath)
			}
			archiveBytes, err := os.ReadFile(resp.Path)
			if err != nil {
				t.Fatalf("read saved flash backup %s: %v", resp.Path, err)
			}
			if int64(len(archiveBytes)) != resp.SizeBytes || resp.SizeBytes <= 0 {
				t.Fatalf("size_bytes = %d, disk len = %d", resp.SizeBytes, len(archiveBytes))
			}
			sum := sha256.Sum256(archiveBytes)
			if wantHash := hex.EncodeToString(sum[:]); resp.SHA256 != wantHash {
				t.Fatalf("sha256 = %q, want %q", resp.SHA256, wantHash)
			}
			if resp.DurationMS < 0 {
				t.Fatalf("duration_ms = %d, want >= 0", resp.DurationMS)
			}

			out := raw
			pathJSON, err := json.Marshal(resp.Path)
			if err != nil {
				t.Fatalf("marshal path: %v", err)
			}
			canonicalJSON, err := json.Marshal(canonicalDestPath + "/" + resp.Filename)
			if err != nil {
				t.Fatalf("marshal canonical path: %v", err)
			}
			pathField := append([]byte(`"path":`), pathJSON...)
			if bytes.Count(out, pathField) != 1 {
				t.Fatalf("expected one exact path field in %s", string(out))
			}
			out = bytes.Replace(out, pathField, append([]byte(`"path":`), canonicalJSON...), 1)

			shaField := []byte(fmt.Sprintf(`"sha256":%q`, resp.SHA256))
			if bytes.Count(out, shaField) != 1 {
				t.Fatalf("expected one exact sha256 field in %s", string(out))
			}
			out = bytes.Replace(out, shaField, []byte(fmt.Sprintf(`"sha256":%q`, sha256Sentinel)), 1)

			durField := []byte(fmt.Sprintf(`"duration_ms":%d`, resp.DurationMS))
			if bytes.Count(out, durField) != 1 {
				t.Fatalf("expected one exact duration_ms field in %s", string(out))
			}
			out = bytes.Replace(out, durField, []byte(`"duration_ms":0`), 1)
			return out
		},
	}

	var conflictDestDir string
	conflictCase := normalizeTimestamp(contractCapture{
		contractCase: contractCase{
			ID:        "flash-backup-conflict",
			Transport: "rest",
			Method:    http.MethodPost,
			Path:      "/api/v1/system/flash/backup",
			Status:    http.StatusConflict,
			Model:     "dto.Response",
			Case:      "Concurrent flash backup rejected by single-flight lock",
			Semantics: []string{"object"},
			Origin:    "producer-reachable",
		},
		configureWithT: func(t *testing.T, s *Server) {
			conflictDestDir = setupFlashFixture(t, s, []byte("NAME=\"Tower\"\n"), 1024)
			started := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- s.GetFlashBackupController().StreamBackup(
					context.Background(),
					io.Discard,
					controllers.DefaultFlashBackupCompressionLevel,
					func(_ string) error {
						close(started)
						<-release
						return nil
					},
				)
			}()
			<-started
			t.Cleanup(func() {
				close(release)
				if err := <-done; err != nil {
					t.Errorf("background contract flash backup failed: %v", err)
				}
			})
		},
		bodyFn: func(t *testing.T, _ *Server) string {
			payload, err := json.Marshal(map[string]any{"destination_dir": conflictDestDir})
			if err != nil {
				t.Fatalf("marshal conflict request: %v", err)
			}
			return string(payload)
		},
	})

	var lowSpaceDestDir string
	lowSpaceCase := normalizeTimestamp(contractCapture{
		contractCase: contractCase{
			ID:        "flash-backup-insufficient-storage",
			Transport: "rest",
			Method:    http.MethodPost,
			Path:      "/api/v1/system/flash/backup",
			Status:    http.StatusInsufficientStorage,
			Model:     "dto.Response",
			Case:      "Flash backup rejected when destination free space is below 1.5x included /boot size",
			Semantics: []string{"object"},
			Origin:    "producer-reachable",
		},
		configureWithT: func(t *testing.T, s *Server) {
			lowSpaceDestDir = setupFlashFixture(t, s, bytes.Repeat([]byte("a"), 8192), 1)
		},
		bodyFn: func(t *testing.T, _ *Server) string {
			payload, err := json.Marshal(map[string]any{"destination_dir": lowSpaceDestDir})
			if err != nil {
				t.Fatalf("marshal insufficient storage request: %v", err)
			}
			return string(payload)
		},
	})

	invalidDestCase := normalizeTimestamp(restMethodContract(
		"flash-backup-invalid-destination",
		http.MethodPost,
		"/system/flash/backup",
		`{"destination_dir":"/mnt/../etc"}`,
		"dto.Response",
		"Flash backup rejected when destination_dir contains traversal segments",
		http.StatusBadRequest,
		nil,
		"object",
	))

	return []contractCapture{
		createCase,
		invalidDestCase,
		conflictCase,
		lowSpaceCase,
	}
}

func hardwareCPUBootContracts() []contractCapture {
	configureHardwareInventory := func(t *testing.T, s *Server) {
		t.Helper()
		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		usbDir := filepath.Join(tmp, "usb")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}

		writeFixturePCIDevice(t, pciDir, "0000:00:00.0", "0x8086", "0x191f", "0x060000", "", "0")
		writeFixturePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")
		writeFixturePCIDevice(t, pciDir, "0000:01:00.1", "0x10de", "0x10f0", "0x040300", "snd_hda_intel", "12")

		vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
		if err := os.WriteFile(vfioCfg, []byte("BIND=\"0000:01:00.0|10de:1b80 0000:01:00.1|10de:10f0\"\n"), 0o600); err != nil {
			t.Fatalf("write vfio-pci.cfg: %v", err)
		}

		writeFixtureUSBDevice(t, usbDir, "usb1", map[string]string{
			"busnum":       "1",
			"devnum":       "1",
			"idVendor":     "1d6b",
			"idProduct":    "0002",
			"manufacturer": "Linux Foundation",
			"product":      "2.0 root hub",
			"speed":        "480",
			"bDeviceClass": "09",
			"bMaxPower":    "0mA",
			"serial":       "CONTRACT-SECRET-ROOT-SERIAL",
		})
		writeFixtureUSBDevice(t, usbDir, "1-2", map[string]string{
			"busnum":       "1",
			"devnum":       "2",
			"idVendor":     "0781",
			"idProduct":    "5567",
			"manufacturer": "SanDisk",
			"product":      "Cruzer Blade",
			"speed":        "480",
			"bDeviceClass": "00",
			"bMaxPower":    "200mA",
			"serial":       "CONTRACT-SECRET-USB-SERIAL",
		})
		writeFixtureUSBDevice(t, usbDir, "1-2:1.0", map[string]string{
			"bInterfaceClass": "08",
		})

		s.SetHardwareInventoryProvider(collectors.NewHardwareInventoryProvider(collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return sampleAPILspciOutput, nil },
			RunLsusb:   func(_ context.Context) (string, error) { return sampleAPILsusbOutput, nil },
			Now:        func() time.Time { return contractTime },
		}))
	}

	configureBoot := func(varContent string, devsContent *string, runLSBLK func(context.Context) (string, error)) func(*testing.T, *Server) {
		return func(t *testing.T, s *Server) {
			t.Helper()
			dir := t.TempDir()
			varPath := filepath.Join(dir, "var.ini")
			if err := os.WriteFile(varPath, []byte(varContent), 0o600); err != nil {
				t.Fatalf("write var.ini: %v", err)
			}
			devsPath := filepath.Join(dir, "devs.ini")
			if devsContent != nil {
				if err := os.WriteFile(devsPath, []byte(*devsContent), 0o600); err != nil {
					t.Fatalf("write devs.ini: %v", err)
				}
			}
			s.SetBootInfoProvider(collectors.NewBootInfoProvider(collectors.BootInfoOptions{
				VarIniPath:  varPath,
				DevsIniPath: devsPath,
				DetectBoot: func() *dto.BootInfo {
					return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"}
				},
				RunLSBLK: runLSBLK,
				Now:      func() time.Time { return contractTime },
			}))
		}
	}

	pkg0Power := 42.5
	pkg0Temp := 48.0
	pkg1Power := 38.2
	pkg1Temp := 46.5
	totalPower := 80.7
	dramPower := 6.4
	mbTemp := 34.0
	sysTelemetry := &dto.SystemInfo{
		Hostname:        "tower",
		Version:         "7.3.1",
		AgentVersion:    "2026.12.01",
		Uptime:          86400,
		CPUUsage:        35.2,
		CPUModel:        "Intel(R) Xeon(R) Gold 6248 CPU @ 2.50GHz",
		CPUCores:        40,
		CPUThreads:      80,
		CPUMHz:          2500.0,
		CPUTemp:         48.0,
		CPUPowerWatts:   &totalPower,
		DRAMPowerWatts:  &dramPower,
		MotherboardTemp: &mbTemp,
		CPUBreakdown: &dto.CPUBreakdown{
			User:    25.4,
			Nice:    0.2,
			System:  8.1,
			Idle:    62.5,
			IOWait:  2.3,
			IRQ:     0.1,
			SoftIRQ: 1.2,
			Steal:   0.2,
			Guest:   0.0,
		},
		CPUPackages: []dto.CPUPackageInfo{
			{ID: 0, Name: "package-0", PowerWatts: &pkg0Power, TempCelsius: &pkg0Temp},
			{ID: 1, Name: "package-1", PowerWatts: &pkg1Power, TempCelsius: &pkg1Temp},
		},
		RAMUsage:   50.0,
		RAMTotal:   68719476736,
		RAMUsed:    34359738368,
		RAMFree:    34359738368,
		RAMUsedMB:  32768.0,
		RAMTotalMB: 65536.0,
		Swappiness: 60,
		Fans:       []dto.FanInfo{},
		Timestamp:  contractTime,
	}

	devs73 := apiSampleBootDevsIni
	return []contractCapture{
		restMethodContract("hardware-pci", http.MethodGet, "/hardware/pci", "", "dto.PCIDeviceList",
			"Host PCI devices from sysfs with IOMMU group 0, active driver, VFIO flags, and lspci names", 200,
			configureHardwareInventory, "object", "list", "zero", "omitted"),
		restMethodContract("hardware-pci-vfio-only", http.MethodGet, "/hardware/pci?vfio_only=true", "", "dto.PCIDeviceList",
			"Host PCI devices filtered to VFIO-bound or VFIO-configured functions", 200,
			configureHardwareInventory, "object", "list"),
		restMethodContract("hardware-usb", http.MethodGet, "/hardware/usb", "", "dto.USBDeviceList",
			"Privacy-safe host USB devices from sysfs enriched with lsusb descriptions and zero serial exposure", 200,
			configureHardwareInventory, "object", "list", "omitted"),
		syntheticContract(restContract("system-cpu-telemetry", "/system", "dto.SystemInfo",
			"System metrics with additive /proc/stat cpu_breakdown and multi-socket cpu_packages telemetry", 200,
			func(s *Server) { s.systemCache.Store(sysTelemetry) }, "object", "list", "zero", "omitted")),
		restMethodContract("system-boot-eligible", http.MethodGet, "/system/boot", "", "dto.SystemBootInfo",
			"Unraid 7.3+ read-only internal boot eligibility flags, flash setup detection, and candidate drive warnings", 200,
			configureBoot(apiSampleBootVarIni73, &devs73, func(context.Context) (string, error) { return apiSampleBootLSBLK, nil }),
			"object", "list"),
		restMethodContract("system-boot-legacy", http.MethodGet, "/system/boot", "", "dto.SystemBootInfo",
			"Unraid 6.12/7.2 graceful fallback omitting 7.3+ internal-boot keys when absent", 200,
			configureBoot(apiSampleBootVarIniLegacy, nil, func(context.Context) (string, error) { return "", errors.New("lsblk unavailable") }),
			"object", "list", "omitted"),
	}
}

func authContracts() []contractCapture {
	const (
		contractAdminPlaintext = "uma_contract_admin_token_0000000000000000000001"
		contractOpPlaintext    = "uma_contract_operator_token_0000000000000000002"
		contractROPlaintext    = "uma_contract_readonly_token_0000000000000000003"
	)

	hashHex := func(secret string) string {
		sum := sha256.Sum256([]byte(secret))
		return hex.EncodeToString(sum[:])
	}

	seedDeterministicTokens := func(t *testing.T, s *Server) {
		t.Helper()
		dir := t.TempDir()
		storeJSON := fmt.Sprintf(`{
  "version": 1,
  "tokens": [
    {
      "id": "tok_0000000000000001",
      "name": "admin-cli",
      "prefix": "uma_contract",
      "hash_sha256": %q,
      "role": "admin",
      "created_at": "2026-01-01T00:00:00Z",
      "revoked": false
    },
    {
      "id": "tok_0000000000000002",
      "name": "home-assistant",
      "prefix": "uma_contract",
      "hash_sha256": %q,
      "role": "operator",
      "domains": ["docker", "vm"],
      "created_at": "2026-01-01T00:00:00Z",
      "expires_at": "2099-01-01T00:00:00Z",
      "last_used_at": "2026-01-01T00:00:00Z",
      "revoked": false
    },
    {
      "id": "tok_0000000000000003",
      "name": "grafana",
      "prefix": "uma_contract",
      "hash_sha256": %q,
      "role": "read_only",
      "created_at": "2026-01-01T00:00:00Z",
      "revoked": false
    }
  ]
}
`, hashHex(contractAdminPlaintext), hashHex(contractOpPlaintext), hashHex(contractROPlaintext))
		if err := os.WriteFile(filepath.Join(dir, domain.AuthTokensConfigFile), []byte(storeJSON), 0o600); err != nil {
			t.Fatalf("write deterministic tokens.json: %v", err)
		}
		store := domain.NewTokenStore(dir)
		if err := store.Load(); err != nil {
			t.Fatalf("load deterministic token store: %v", err)
		}
		s.SetTokenStore(store)
	}

	createCase := contractCapture{
		contractCase: contractCase{
			ID:               "auth-tokens-create",
			Transport:        "rest",
			Method:           http.MethodPost,
			Path:             "/api/v1/auth/tokens",
			Status:           http.StatusCreated,
			Model:            "dto.CreateTokenResponse",
			Case:             "Create a domain-scoped operator API token returning one-time plaintext secret and metadata",
			Semantics:        []string{"object", "list"},
			Origin:           "producer-reachable",
			NormalizedFields: []string{"/token", "/id", "/prefix", "/created_at"},
		},
		body:           `{"name":"automation-docker","role":"operator","domains":["vm","docker"],"expires_at":"2099-01-01T00:00:00Z"}`,
		configureWithT: seedDeterministicTokens,
		normalizeFn: func(t *testing.T, raw []byte) []byte {
			t.Helper()
			var resp dto.CreateTokenResponse
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("unmarshal CreateTokenResponse: %v", err)
			}
			if !strings.HasPrefix(resp.Token, domain.TokenPrefix) || len(resp.Token) != len(domain.TokenPrefix)+43 {
				t.Fatalf("unexpected generated token shape: len=%d prefix_ok=%v", len(resp.Token), strings.HasPrefix(resp.Token, domain.TokenPrefix))
			}
			if !strings.HasPrefix(resp.ID, "tok_") || len(resp.ID) != 20 {
				t.Fatalf("unexpected generated token id %q", resp.ID)
			}
			if resp.Prefix != resp.Token[:12] {
				t.Fatalf("prefix %q != token[:12]", resp.Prefix)
			}
			resp.Token = "uma_0000000000000000000000000000000000000000000"
			resp.ID = "tok_0000000000000004"
			resp.Prefix = "uma_00000000"
			resp.CreatedAt = contractTime
			out, err := json.Marshal(resp)
			if err != nil {
				t.Fatalf("marshal normalized CreateTokenResponse: %v", err)
			}
			return out
		},
	}

	meLegacyCase := restMethodContract(
		"auth-me-legacy",
		http.MethodGet,
		"/auth/me",
		"",
		"dto.AuthMeResponse",
		"Current principal for legacy global API_TOKEN (implicit admin)",
		http.StatusOK,
		seedDeterministicTokens,
		"object",
		"omitted",
	)

	meManagedCase := contractCapture{
		contractCase: contractCase{
			ID:        "auth-me-managed",
			Transport: "rest",
			Method:    http.MethodGet,
			Path:      "/api/v1/auth/me",
			Status:    http.StatusOK,
			Model:     "dto.AuthMeResponse",
			Case:      "Current principal for a domain-scoped managed operator API token",
			Semantics: []string{"object", "list"},
			Origin:    "producer-reachable",
		},
		configureWithT: seedDeterministicTokens,
		bearerFn:       func(*testing.T, *Server) string { return contractOpPlaintext },
	}

	listCase := restMethodContract(
		"auth-tokens-list",
		http.MethodGet,
		"/auth/tokens",
		"",
		"dto.TokenListResponse",
		"Admin listing of managed API token metadata with zero secret or hash exposure",
		http.StatusOK,
		seedDeterministicTokens,
		"object",
		"list",
		"omitted",
	)

	revokeCase := normalizeTimestamp(restMethodContract(
		"auth-tokens-revoke",
		http.MethodDelete,
		"/auth/tokens/tok_0000000000000002",
		"",
		"dto.RevokeTokenResponse",
		"Admin revocation of a managed API token by ID",
		http.StatusOK,
		seedDeterministicTokens,
		"object",
	))

	revokeLastAdminCase := normalizeTimestamp(contractCapture{
		contractCase: contractCase{
			ID:        "auth-tokens-revoke-last-admin",
			Transport: "rest",
			Method:    http.MethodDelete,
			Path:      "/api/v1/auth/tokens/tok_0000000000000001",
			Status:    http.StatusConflict,
			Model:     "dto.Response",
			Case:      "Lockout guard rejects revoking the last active admin token when no legacy API_TOKEN is configured",
			Semantics: []string{"object"},
			Origin:    "producer-reachable",
		},
		noLegacyToken:  true,
		configureWithT: seedDeterministicTokens,
		bearerFn:       func(*testing.T, *Server) string { return contractAdminPlaintext },
	})

	rbacForbiddenCase := contractCapture{
		contractCase: contractCase{
			ID:        "auth-rbac-forbidden",
			Transport: "rest",
			Method:    http.MethodPost,
			Path:      "/api/v1/docker/abc123def456/start",
			Status:    http.StatusForbidden,
			Model:     "error",
			Case:      "RBAC denies a read_only API token attempting a mutating container control route",
			Semantics: []string{"object"},
			Origin:    "producer-reachable",
		},
		configureWithT: seedDeterministicTokens,
		bearerFn:       func(*testing.T, *Server) string { return contractROPlaintext },
	}

	return []contractCapture{
		meLegacyCase,
		meManagedCase,
		listCase,
		createCase,
		revokeCase,
		revokeLastAdminCase,
		rbacForbiddenCase,
	}
}
