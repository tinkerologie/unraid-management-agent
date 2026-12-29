package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

func TestHandleMetrics(t *testing.T) {
	// Create server with test context
	ctx := &domain.Context{
		Port: 8043,
	}
	server := NewServer(ctx)

	// Populate cache with test data
	server.systemCache.Store(&dto.SystemInfo{
		Hostname:     "test-tower",
		Version:      "7.2.3",
		AgentVersion: "2026.01.01",
		Uptime:       3600,
		CPUUsage:     45.5,
		CPUTemp:      55.0,
		RAMTotal:     34359738368,
		RAMUsed:      17179869184,
		RAMUsage:     50.0,
		Timestamp:    time.Now(),
	})
	server.arrayCache.Store(&dto.ArrayStatus{
		State:               "Started",
		CapacitySampledAt:   new(time.Unix(3600, 0)),
		TotalBytes:          8000000000000,
		FreeBytes:           3000000000000,
		UsedPercent:         62.5,
		ParityValid:         true,
		ParityCheckStatus:   "idle",
		ParityCheckProgress: 0,
		NumDisks:            5,
		NumDataDisks:        3,
		NumParityDisks:      2,
		Timestamp:           time.Now(),
	})
	disksVal := []dto.DiskInfo{{
		Name:        "parity",
		Device:      "sda",
		Role:        "parity",
		Status:      "DISK_OK",
		Size:        4000000000000,
		Used:        0,
		Free:        0,
		Temperature: new(float64(35.0)),
		SMARTStatus: "PASSED",
		SpinState:   "active",
		Timestamp:   time.Now(),
	},
		{
			Name:        "disk1",
			Device:      "sdb",
			Role:        "data",
			Status:      "DISK_OK",
			Size:        4000000000000,
			Used:        2500000000000,
			Free:        1500000000000,
			Temperature: new(float64(32.0)),
			SMARTStatus: "PASSED",
			SpinState:   "standby",
			Timestamp:   time.Now(),
		},
	}
	server.disksCache.Store(&disksVal)
	dockerVal := []dto.ContainerInfo{{ID: "abc123", Name: "plex", Image: "plexinc/pms-docker", State: "running"},
		{ID: "def456", Name: "sonarr", Image: "linuxserver/sonarr", State: "running"},
		{ID: "ghi789", Name: "nginx", Image: "nginx:latest", State: "exited"},
	}
	server.dockerCache.Store(&dockerVal)
	vmsVal := []dto.VMInfo{{ID: "1", Name: "Windows10", State: "running"},
		{ID: "2", Name: "Ubuntu", State: "shutoff"},
	}
	server.vmsCache.Store(&vmsVal)
	sharesVal := []dto.ShareInfo{{Name: "appdata", Used: new(uint64(50000000000))},
		{Name: "media", Used: new(uint64(4000000000000))},
	}
	server.sharesCache.Store(&sharesVal)
	server.upsCache.Store(&dto.UPSStatus{
		Connected:     true,
		Status:        "OL",
		Model:         "APC Smart-UPS 1500",
		BatteryCharge: new(100.0),
		LoadPercent:   new(25.0),
		RuntimeLeft:   new(3600),
		Timestamp:     time.Now(),
	})

	// Create request
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()

	// Call handler
	server.handleMetrics(w, req)

	// Check response
	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", w.Code)
	}

	body := w.Body.String()

	// Verify system metrics
	if !strings.Contains(body, "unraid_system_info") {
		t.Error("Expected unraid_system_info metric")
	}
	if !strings.Contains(body, `hostname="test-tower"`) {
		t.Error("Expected hostname label")
	}
	if !strings.Contains(body, "unraid_system_uptime_seconds") {
		t.Error("Expected unraid_system_uptime_seconds metric")
	}
	if !strings.Contains(body, "unraid_cpu_usage_percent") {
		t.Error("Expected unraid_cpu_usage_percent metric")
	}

	// Verify array metrics
	if !strings.Contains(body, "unraid_array_state 1") {
		t.Error("Expected unraid_array_state = 1 for started array")
	}
	if !strings.Contains(body, "unraid_array_total_bytes") {
		t.Error("Expected unraid_array_total_bytes metric")
	}
	if !strings.Contains(body, "unraid_array_capacity_sample_timestamp_seconds 3600\n") {
		t.Error("Expected the array capacity sample timestamp")
	}
	if !strings.Contains(body, "unraid_parity_valid 1") {
		t.Error("Expected unraid_parity_valid = 1")
	}

	// Verify disk metrics
	if !strings.Contains(body, "unraid_disk_temperature_celsius") {
		t.Error("Expected unraid_disk_temperature_celsius metric")
	}
	if !strings.Contains(body, `disk="parity"`) {
		t.Error("Expected parity disk label")
	}
	if !strings.Contains(body, "unraid_disk_standby") {
		t.Error("Expected unraid_disk_standby metric")
	}

	// Verify Docker metrics
	if !strings.Contains(body, "unraid_docker_containers_total 3") {
		t.Error("Expected unraid_docker_containers_total = 3")
	}
	if !strings.Contains(body, "unraid_docker_containers_running 2") {
		t.Error("Expected unraid_docker_containers_running = 2")
	}
	if !strings.Contains(body, `name="plex"`) {
		t.Error("Expected plex container label")
	}

	// Verify VM metrics
	if !strings.Contains(body, "unraid_vms_total 2") {
		t.Error("Expected unraid_vms_total = 2")
	}
	if !strings.Contains(body, "unraid_vms_running 1") {
		t.Error("Expected unraid_vms_running = 1")
	}

	// Verify share metrics
	if !strings.Contains(body, "unraid_shares_total 2") {
		t.Error("Expected unraid_shares_total = 2")
	}
	if !strings.Contains(body, "unraid_share_used_bytes") {
		t.Error("Expected unraid_share_used_bytes metric")
	}

	// Verify UPS metrics
	if !strings.Contains(body, "unraid_ups_status") {
		t.Error("Expected unraid_ups_status metric")
	}
	if !strings.Contains(body, "unraid_ups_battery_charge_percent") {
		t.Error("Expected unraid_ups_battery_charge_percent metric")
	}

	// Verify service metrics (from network services)
	if !strings.Contains(body, "unraid_service_enabled") {
		t.Error("Expected unraid_service_enabled metric")
	}
	if !strings.Contains(body, "unraid_service_running") {
		t.Error("Expected unraid_service_running metric")
	}
}

func TestMetricsContentType(t *testing.T) {
	ctx := &domain.Context{Port: 8043}
	server := NewServer(ctx)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()

	server.handleMetrics(w, req)

	contentType := w.Header().Get("Content-Type")
	if !strings.Contains(contentType, "text/plain") && !strings.Contains(contentType, "application/openmetrics-text") {
		t.Errorf("Expected text/plain or openmetrics content type, got %s", contentType)
	}
}

func TestMetricsWithEmptyCache(t *testing.T) {
	ctx := &domain.Context{Port: 8043}
	server := NewServer(ctx)

	// Don't populate any cache - should not panic
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()

	server.handleMetrics(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200 with empty cache, got %d", w.Code)
	}
}

func TestMetricsArrayStateValues(t *testing.T) {
	ctx := &domain.Context{Port: 8043}
	server := NewServer(ctx)

	tests := []struct {
		name          string
		state         string
		expectedValue string
	}{
		{"Started uppercase", "STARTED", "1"},
		{"Started lowercase", "Started", "1"},
		{"Stopped", "Stopped", "0"},
		{"Maintenance", "Maintenance", "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server.arrayCache.Store(&dto.ArrayStatus{
				State:      tt.state,
				TotalBytes: 1000,
				FreeBytes:  500,
			})

			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			w := httptest.NewRecorder()

			server.handleMetrics(w, req)

			body := w.Body.String()
			expected := "unraid_array_state " + tt.expectedValue
			if !strings.Contains(body, expected) {
				t.Errorf("Expected %s for state %s", expected, tt.state)
			}
		})
	}
}

// TestRuntimeMetricsExposed verifies the Go runtime collectors are registered
// so go_goroutines and heap stats are scrapable for long-term leak monitoring.
// (process_* metrics are Linux-only, so they are not asserted here.)
func TestRuntimeMetricsExposed(t *testing.T) {
	ctx := &domain.Context{Port: 8043}
	server := NewServer(ctx)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	server.handleMetrics(w, req)

	body := w.Body.String()
	for _, want := range []string{"go_goroutines", "go_memstats_heap_inuse_bytes"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected runtime metric %q in /metrics output", want)
		}
	}
}

func TestShareMetricsOptionalUsage(t *testing.T) {
	server := NewServer(&domain.Context{Port: 8043})
	scrape := func(shares []dto.ShareInfo) string {
		server.sharesCache.Store(&shares)
		rr := httptest.NewRecorder()
		server.handleMetrics(rr, httptest.NewRequest("GET", "/metrics", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d", rr.Code)
		}
		return rr.Body.String()
	}
	for _, tt := range []struct {
		name   string
		used   *uint64
		sample string
	}{
		{"measured", new(uint64(7)), "unraid_share_used_bytes{name=\"media\"} 7\n"},
		{"known zero", new(uint64(0)), "unraid_share_used_bytes{name=\"media\"} 0\n"},
		{"unknown", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := scrape([]dto.ShareInfo{{Name: "media", Used: tt.used, StorageUsed: 40, StorageFree: 60, StorageTotal: 100}})
			if tt.sample == "" {
				if strings.Contains(body, "unraid_share_used_bytes{name=\"media\"}") {
					t.Error("unknown usage emitted")
				}
			} else if !strings.Contains(body, tt.sample) {
				t.Errorf("missing %s", tt.sample)
			}
			for _, want := range []string{"unraid_share_storage_used_bytes{name=\"media\"} 40\n", "unraid_share_storage_free_bytes{name=\"media\"} 60\n", "unraid_share_storage_total_bytes{name=\"media\"} 100\n"} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %s", want)
				}
			}
		})
	}
	body := scrape([]dto.ShareInfo{})
	for _, metric := range []string{"unraid_share_used_bytes{", "unraid_share_storage_used_bytes{", "unraid_share_storage_free_bytes{", "unraid_share_storage_total_bytes{"} {
		if strings.Contains(body, metric) {
			t.Errorf("stale series: %s", metric)
		}
	}
}

func TestMetricsNullableMeasurements(t *testing.T) {
	server := newMetricsTestServer()
	gpu := []*dto.GPUMetrics{{Name: "nullable", Temperature: new(0.0), MemoryTemperature: new(0.0), MemoryUsed: new(uint64(0)), MemoryTotal: new(uint64(0)), PowerDraw: new(0.0)}}
	disks := []dto.DiskInfo{{Name: "nullable", Device: "sda", Temperature: new(0.0)}}
	server.gpuCache.Store(&gpu)
	server.disksCache.Store(&disks)
	names := []string{"unraid_gpu_temperature_celsius", "unraid_gpu_memory_temperature_celsius", "unraid_gpu_memory_used_bytes", "unraid_gpu_memory_total_bytes", "unraid_gpu_power_watts", "unraid_disk_temperature_celsius"}
	body := getMetricsBody(t, server)
	for _, name := range names {
		if !strings.Contains(body, name+"{") {
			t.Errorf("measured zero missing for %s", name)
		}
	}
	gpu[0] = &dto.GPUMetrics{Name: "nullable"}
	disks[0].Temperature = nil
	body = getMetricsBody(t, server)
	for _, name := range names {
		if strings.Contains(body, name+"{") {
			t.Errorf("unavailable series remains for %s", name)
		}
	}
	// An inventory disappearing must clear the formerly available series too.
	gpu[0].Temperature = new(40.0)
	gpu[0].MemoryTemperature = new(42.0)
	disks[0].Temperature = new(40.0)
	getMetricsBody(t, server)
	server.gpuCache.Store(nil)
	server.disksCache.Store(nil)
	body = getMetricsBody(t, server)
	for _, name := range names {
		if strings.Contains(body, name+"{") {
			t.Errorf("stale inventory series remains for %s", name)
		}
	}
}

func TestHealthNullableDiskTemperature(t *testing.T) {
	server := newMetricsTestServer()
	disks := []dto.DiskInfo{
		{Name: "standby", Device: "sdd", Role: "data", Status: "DISK_OK", SMARTStatus: "UNKNOWN", SpinState: "standby"},
		{Name: "hot", Device: "sdb", Role: "data", Status: "DISK_OK", SMARTStatus: "PASSED", Temperature: new(60.0)},
		{Name: "cool", Device: "sda", Role: "parity", Status: "DISK_OK", SMARTStatus: "PASSED", Temperature: new(32.0)},
	}
	server.disksCache.Store(&disks)
	health := server.GetHealthStatus()
	if health["healthy_disks"] != 1 || health["warning_disks"] != 1 || health["unknown_disks"] != 1 {
		t.Fatalf("health=%v", health)
	}
	report := BuildHealthReport(nil, &dto.ArrayStatus{State: "Started"}, disks, nil)
	for _, finding := range report.Findings {
		if strings.Contains(finding.Title, "standby") && strings.Contains(finding.Title, "temperature") {
			t.Errorf("unknown temperature caused finding: %+v", finding)
		}
	}
	if report.Warning != 1 {
		t.Errorf("expected one hot-disk warning: %+v", report)
	}
}

func TestMetricsArrayDegradationAndConditionalSystemHealthGauges(t *testing.T) {
	server := newMetricsTestServer()

	// 1. Healthy array & normal boot with valid config
	server.arrayCache.Store(&dto.ArrayStatus{
		State:               "STARTED",
		NumDisks:            8,
		NumDataDisks:        6,
		NumParityDisks:      2,
		NumDisabledDisks:    0,
		NumInvalidDisks:     0,
		NumMissingDisks:     0,
		NumNewDisks:         0,
		NumMountedDisks:     6,
		NumUnmountableDisks: 0,
		FSState:             "Started",
	})
	server.systemCache.Store(&dto.SystemInfo{
		Hostname:    "tower",
		Version:     "7.3.1",
		SafeMode:    new(false),
		StartMode:   "Normal",
		ConfigValid: new(true),
	})

	body := getMetricsBody(t, server)
	for _, want := range []string{
		"unraid_array_disabled_disks 0\n",
		"unraid_array_invalid_disks 0\n",
		"unraid_array_missing_disks 0\n",
		"unraid_array_unmountable_disks 0\n",
		"unraid_system_safe_mode 0\n",
		"unraid_system_config_valid 1\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("healthy scrape missing %q", want)
		}
	}

	// 2. Degraded array & safe-mode + invalid config
	server.arrayCache.Store(&dto.ArrayStatus{
		State:               "STARTED",
		NumDisabledDisks:    1,
		NumInvalidDisks:     2,
		NumMissingDisks:     1,
		NumNewDisks:         1,
		NumMountedDisks:     4,
		NumUnmountableDisks: 3,
		FSState:             "Started",
	})
	server.systemCache.Store(&dto.SystemInfo{
		Hostname:    "tower",
		Version:     "7.3.1",
		SafeMode:    new(true),
		StartMode:   "Maintenance",
		ConfigValid: new(false),
		ConfigError: "ERROR_KEY_MISSING",
	})

	body = getMetricsBody(t, server)
	for _, want := range []string{
		"unraid_array_disabled_disks 1\n",
		"unraid_array_invalid_disks 2\n",
		"unraid_array_missing_disks 1\n",
		"unraid_array_unmountable_disks 3\n",
		"unraid_system_safe_mode 1\n",
		"unraid_system_config_valid 0\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("degraded/invalid scrape missing %q", want)
		}
	}

	// 3. Partial nil: only SafeMode set, ConfigValid nil -> only safe_mode emitted
	server.systemCache.Store(&dto.SystemInfo{
		Hostname:    "tower",
		SafeMode:    new(true),
		ConfigValid: nil,
	})
	body = getMetricsBody(t, server)
	if !strings.Contains(body, "unraid_system_safe_mode 1\n") {
		t.Error("expected unraid_system_safe_mode when SafeMode is non-nil")
	}
	if strings.Contains(body, "unraid_system_config_valid") {
		t.Error("expected unraid_system_config_valid to be completely withheld when ConfigValid is nil")
	}

	// 4. Both nil (e.g. var.ini absent/unreadable) -> both gauges completely withheld (no stale values)
	server.systemCache.Store(&dto.SystemInfo{
		Hostname:    "tower",
		SafeMode:    nil,
		ConfigValid: nil,
	})
	body = getMetricsBody(t, server)
	for _, forbidden := range []string{"unraid_system_safe_mode", "unraid_system_config_valid"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("expected %q to be completely withheld when nil", forbidden)
		}
	}

	// 5. Nil systemCache -> both gauges completely withheld
	server.systemCache.Store(nil)
	body = getMetricsBody(t, server)
	for _, forbidden := range []string{"unraid_system_safe_mode", "unraid_system_config_valid"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("expected %q to be completely withheld when systemCache is nil", forbidden)
		}
	}
}

func TestVarIniEndToEndHTTPArraySystemAndMetrics(t *testing.T) {
	tests := []struct {
		name               string
		varIni             string
		missingVarIni      bool
		wantArrayFields    map[string]any
		wantSystemPresent  map[string]any
		wantSystemAbsent   []string
		wantMetricsPresent []string
		wantMetricsAbsent  []string
	}{
		{
			name: "healthy state",
			varIni: `version="7.3.1"
safeMode="no"
startMode="Normal"
configValid="yes"
mdState="STARTED"
mdNumDisks="6"
mdNumDisabled="0"
mdNumInvalid="0"
mdNumMissing="0"
mdNumNew="0"
fsNumMounted="5"
fsNumUnmountable="0"
fsState="Started"
sbSynced="1735897200"
sbSyncErrs="0"
mdResync="0"
mdResyncPos="0"
`,
			wantArrayFields: map[string]any{
				"num_disabled_disks":    float64(0),
				"num_invalid_disks":     float64(0),
				"num_missing_disks":     float64(0),
				"num_new_disks":         float64(0),
				"num_mounted_disks":     float64(5),
				"num_unmountable_disks": float64(0),
				"fs_state":              "Started",
			},
			wantSystemPresent: map[string]any{
				"safe_mode":    false,
				"start_mode":   "Normal",
				"config_valid": true,
			},
			wantSystemAbsent: []string{"config_error"},
			wantMetricsPresent: []string{
				"unraid_array_disabled_disks 0\n",
				"unraid_array_invalid_disks 0\n",
				"unraid_array_missing_disks 0\n",
				"unraid_array_unmountable_disks 0\n",
				"unraid_system_safe_mode 0\n",
				"unraid_system_config_valid 1\n",
			},
		},
		{
			name: "degraded array state",
			varIni: `version="7.3.1"
safeMode="no"
startMode="Normal"
configValid="yes"
mdState="STARTED"
mdNumDisks="6"
mdNumDisabled="1"
mdNumInvalid="2"
mdNumMissing="1"
mdNumNew="1"
fsNumMounted="3"
fsNumUnmountable="2"
fsState="Started"
sbSynced="1735897200"
sbSyncErrs="0"
mdResync="0"
mdResyncPos="0"
`,
			wantArrayFields: map[string]any{
				"num_disabled_disks":    float64(1),
				"num_invalid_disks":     float64(2),
				"num_missing_disks":     float64(1),
				"num_new_disks":         float64(1),
				"num_mounted_disks":     float64(3),
				"num_unmountable_disks": float64(2),
				"fs_state":              "Started",
			},
			wantSystemPresent: map[string]any{
				"safe_mode":    false,
				"start_mode":   "Normal",
				"config_valid": true,
			},
			wantSystemAbsent: []string{"config_error"},
			wantMetricsPresent: []string{
				"unraid_array_disabled_disks 1\n",
				"unraid_array_invalid_disks 2\n",
				"unraid_array_missing_disks 1\n",
				"unraid_array_unmountable_disks 2\n",
				"unraid_system_safe_mode 0\n",
				"unraid_system_config_valid 1\n",
			},
		},
		{
			name: "safe mode state",
			varIni: `version="7.3.1"
safeMode="yes"
startMode="Maintenance"
configValid="yes"
mdState="STOPPED"
mdNumDisks="6"
mdNumDisabled="0"
mdNumInvalid="0"
mdNumMissing="0"
mdNumNew="0"
fsNumMounted="0"
fsNumUnmountable="0"
fsState="Stopped"
mdResync="0"
mdResyncPos="0"
`,
			wantArrayFields: map[string]any{
				"num_disabled_disks":    float64(0),
				"num_invalid_disks":     float64(0),
				"num_missing_disks":     float64(0),
				"num_new_disks":         float64(0),
				"num_mounted_disks":     float64(0),
				"num_unmountable_disks": float64(0),
				"fs_state":              "Stopped",
			},
			wantSystemPresent: map[string]any{
				"safe_mode":    true,
				"start_mode":   "Maintenance",
				"config_valid": true,
			},
			wantSystemAbsent: []string{"config_error"},
			wantMetricsPresent: []string{
				"unraid_system_safe_mode 1\n",
				"unraid_system_config_valid 1\n",
			},
		},
		{
			name: "invalid config state",
			varIni: `version="7.3.1"
safeMode="no"
startMode="Normal"
configValid="no"
configError="ERROR_KEY_INVALID"
mdState="STARTED"
mdNumDisks="6"
mdNumDisabled="0"
mdNumInvalid="0"
mdNumMissing="0"
mdNumNew="0"
fsNumMounted="5"
fsNumUnmountable="0"
fsState="Started"
mdResync="0"
mdResyncPos="0"
`,
			wantArrayFields: map[string]any{
				"num_disabled_disks":    float64(0),
				"num_invalid_disks":     float64(0),
				"num_missing_disks":     float64(0),
				"num_new_disks":         float64(0),
				"num_mounted_disks":     float64(5),
				"num_unmountable_disks": float64(0),
				"fs_state":              "Started",
			},
			wantSystemPresent: map[string]any{
				"safe_mode":    false,
				"start_mode":   "Normal",
				"config_valid": false,
				"config_error": "ERROR_KEY_INVALID",
			},
			wantMetricsPresent: []string{
				"unraid_system_safe_mode 0\n",
				"unraid_system_config_valid 0\n",
			},
		},
		{
			name:          "missing var.ini omits system health fields and gauges",
			missingVarIni: true,
			wantSystemAbsent: []string{
				"safe_mode",
				"start_mode",
				"config_valid",
				"config_error",
			},
			wantMetricsAbsent: []string{
				"unraid_system_safe_mode",
				"unraid_system_config_valid",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := domain.NewEventBus(8)
			ctx := &domain.Context{Hub: hub, Port: 8043, Version: "test"}
			server := NewServer(ctx)

			dir := t.TempDir()
			varIniPath := filepath.Join(dir, "var.ini")
			disksIniPath := filepath.Join(dir, "disks.ini")
			if !tt.missingVarIni {
				if err := os.WriteFile(varIniPath, []byte(tt.varIni), 0o600); err != nil {
					t.Fatalf("write var.ini: %v", err)
				}
				if err := os.WriteFile(disksIniPath, []byte("[parity]\ntype=\"Parity\"\nstatus=\"DISK_OK\"\n"), 0o600); err != nil {
					t.Fatalf("write disks.ini: %v", err)
				}
			}

			// Collect system via real SystemCollector + EventBus
			sysSub := hub.Sub(constants.TopicSystemUpdate.Name)
			t.Cleanup(func() { hub.Unsub(sysSub) })
			sysCollector := collectors.NewSystemCollectorWithVarIni(ctx, varIniPath)
			sysCollector.Collect()
			select {
			case ev := <-sysSub:
				server.systemCache.Store(ev.(*dto.SystemInfo))
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for system_update")
			}

			// Collect array via real ArrayCollector + EventBus when var.ini exists
			if !tt.missingVarIni {
				arrSub := hub.Sub(constants.TopicArrayStatusUpdate.Name)
				t.Cleanup(func() { hub.Unsub(arrSub) })
				arrCollector := collectors.NewArrayCollectorWithPaths(ctx, varIniPath, disksIniPath)
				arrCollector.Collect()
				select {
				case ev := <-arrSub:
					server.arrayCache.Store(ev.(*dto.ArrayStatus))
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for array_status_update")
				}

				// Real HTTP GET /api/v1/array
				arrRec := httptest.NewRecorder()
				server.router.ServeHTTP(arrRec, httptest.NewRequest(http.MethodGet, "/api/v1/array", nil))
				if arrRec.Code != http.StatusOK {
					t.Fatalf("GET /api/v1/array status=%d body=%s", arrRec.Code, arrRec.Body.String())
				}
				var arrJSON map[string]any
				if err := json.Unmarshal(arrRec.Body.Bytes(), &arrJSON); err != nil {
					t.Fatalf("unmarshal /api/v1/array: %v", err)
				}
				for key, want := range tt.wantArrayFields {
					if got, ok := arrJSON[key]; !ok || got != want {
						t.Errorf("/api/v1/array[%q] = %v (present=%v), want %v", key, got, ok, want)
					}
				}
			}

			// Real HTTP GET /api/v1/system
			sysRec := httptest.NewRecorder()
			server.router.ServeHTTP(sysRec, httptest.NewRequest(http.MethodGet, "/api/v1/system", nil))
			if sysRec.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/system status=%d body=%s", sysRec.Code, sysRec.Body.String())
			}
			var sysJSON map[string]any
			if err := json.Unmarshal(sysRec.Body.Bytes(), &sysJSON); err != nil {
				t.Fatalf("unmarshal /api/v1/system: %v", err)
			}
			for key, want := range tt.wantSystemPresent {
				if got, ok := sysJSON[key]; !ok || got != want {
					t.Errorf("/api/v1/system[%q] = %v (present=%v), want %v", key, got, ok, want)
				}
			}
			for _, key := range tt.wantSystemAbsent {
				if val, exists := sysJSON[key]; exists {
					t.Errorf("/api/v1/system unexpectedly contains %q=%v", key, val)
				}
			}

			// Real HTTP GET /metrics
			metricsRec := httptest.NewRecorder()
			server.router.ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if metricsRec.Code != http.StatusOK {
				t.Fatalf("GET /metrics status=%d", metricsRec.Code)
			}
			body := metricsRec.Body.String()
			for _, want := range tt.wantMetricsPresent {
				if !strings.Contains(body, want) {
					t.Errorf("/metrics missing %q", want)
				}
			}
			for _, absent := range tt.wantMetricsAbsent {
				if strings.Contains(body, absent) {
					t.Errorf("/metrics unexpectedly contains %q", absent)
				}
			}
		})
	}
}
