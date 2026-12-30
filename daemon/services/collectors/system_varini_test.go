package collectors

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestSystemCollectorVarIniBootAndConfigHealth(t *testing.T) {
	tests := []struct {
		name               string
		varIniContent      string
		varIniFixture      string
		missingFile        bool
		wantSafeMode       *bool
		wantStartMode      string
		wantConfigValid    *bool
		wantConfigError    string
		wantSafeKey        bool
		wantStartKey       bool
		wantConfigValidKey bool
		wantConfigErrorKey bool
	}{
		{
			name: "healthy normal boot",
			varIniContent: `version="7.3.1"
safeMode="no"
startMode="Normal"
configValid="yes"
`,
			wantSafeMode:       new(false),
			wantStartMode:      "Normal",
			wantConfigValid:    new(true),
			wantConfigError:    "",
			wantSafeKey:        true,
			wantStartKey:       true,
			wantConfigValidKey: true,
			wantConfigErrorKey: false,
		},
		{
			name: "safe mode and invalid config with explicit error",
			varIniContent: `version="7.3.1"
safeMode="yes"
startMode="Maintenance"
configValid="error"
configError="Missing key file"
`,
			wantSafeMode:       new(true),
			wantStartMode:      "Maintenance",
			wantConfigValid:    new(false),
			wantConfigError:    "Missing key file",
			wantSafeKey:        true,
			wantStartKey:       true,
			wantConfigValidKey: true,
			wantConfigErrorKey: true,
		},
		{
			name:               "unraid 7.3.1 fixture",
			varIniFixture:      "testdata/fixtures/unraid-7.3.1/var.ini",
			wantSafeMode:       new(false),
			wantStartMode:      "Normal",
			wantConfigValid:    new(true),
			wantConfigError:    "",
			wantSafeKey:        true,
			wantStartKey:       true,
			wantConfigValidKey: true,
			wantConfigErrorKey: false,
		},
		{
			name: "alternate boolean representations",
			varIniContent: `safeMode="TRUE"
startMode="Normal"
configValid="YES"
`,
			wantSafeMode:       new(true),
			wantStartMode:      "Normal",
			wantConfigValid:    new(true),
			wantConfigError:    "",
			wantSafeKey:        true,
			wantStartKey:       true,
			wantConfigValidKey: true,
			wantConfigErrorKey: false,
		},
		{
			name: "false boolean representation with empty configError",
			varIniContent: `safeMode="false"
configValid="invalid"
configError=""
`,
			wantSafeMode:       new(false),
			wantStartMode:      "",
			wantConfigValid:    new(false),
			wantConfigError:    "invalid",
			wantSafeKey:        true,
			wantStartKey:       false,
			wantConfigValidKey: true,
			wantConfigErrorKey: true,
		},
		{
			name:               "missing var.ini omits all boot/config health fields",
			missingFile:        true,
			wantSafeMode:       nil,
			wantStartMode:      "",
			wantConfigValid:    nil,
			wantConfigError:    "",
			wantSafeKey:        false,
			wantStartKey:       false,
			wantConfigValidKey: false,
			wantConfigErrorKey: false,
		},
		{
			name: "absent or unrecognized boolean keys remain nil and omitted",
			varIniContent: `version="7.3.1"
safeMode="maybe"
configValid=""
configError=""
`,
			wantSafeMode:       nil,
			wantStartMode:      "",
			wantConfigValid:    nil,
			wantConfigError:    "",
			wantSafeKey:        false,
			wantStartKey:       false,
			wantConfigValidKey: false,
			wantConfigErrorKey: false,
		},
		{
			name: "partial keys only emit present valid keys",
			varIniContent: `safeMode="yes"
`,
			wantSafeMode:       new(true),
			wantStartMode:      "",
			wantConfigValid:    nil,
			wantConfigError:    "",
			wantSafeKey:        true,
			wantStartKey:       false,
			wantConfigValidKey: false,
			wantConfigErrorKey: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := domain.NewEventBus(4)
			sub := hub.Sub(constants.TopicSystemUpdate.Name)
			t.Cleanup(func() { hub.Unsub(sub) })

			c := NewSystemCollector(&domain.Context{Hub: hub, Version: "test"})
			c.sysfsRoot = t.TempDir()

			switch {
			case tt.missingFile:
				c.varIni = filepath.Join(t.TempDir(), "does-not-exist", "var.ini")
			case tt.varIniFixture != "":
				c.varIni = tt.varIniFixture
			default:
				p := filepath.Join(t.TempDir(), "var.ini")
				if err := os.WriteFile(p, []byte(tt.varIniContent), 0o600); err != nil {
					t.Fatalf("write var.ini: %v", err)
				}
				c.varIni = p
			}

			c.Collect()

			select {
			case event := <-sub:
				info, ok := event.(*dto.SystemInfo)
				if !ok {
					t.Fatalf("expected *dto.SystemInfo, got %T", event)
				}
				if (info.SafeMode == nil) != (tt.wantSafeMode == nil) ||
					(info.SafeMode != nil && *info.SafeMode != *tt.wantSafeMode) {
					t.Errorf("SafeMode = %v, want %v", info.SafeMode, tt.wantSafeMode)
				}
				if info.StartMode != tt.wantStartMode {
					t.Errorf("StartMode = %q, want %q", info.StartMode, tt.wantStartMode)
				}
				if (info.ConfigValid == nil) != (tt.wantConfigValid == nil) ||
					(info.ConfigValid != nil && *info.ConfigValid != *tt.wantConfigValid) {
					t.Errorf("ConfigValid = %v, want %v", info.ConfigValid, tt.wantConfigValid)
				}
				if info.ConfigError != tt.wantConfigError {
					t.Errorf("ConfigError = %q, want %q", info.ConfigError, tt.wantConfigError)
				}

				raw, err := json.Marshal(info)
				if err != nil {
					t.Fatalf("json.Marshal: %v", err)
				}
				var wire map[string]any
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatalf("json.Unmarshal: %v", err)
				}
				for key, wantPresent := range map[string]bool{
					"safe_mode":    tt.wantSafeKey,
					"start_mode":   tt.wantStartKey,
					"config_valid": tt.wantConfigValidKey,
					"config_error": tt.wantConfigErrorKey,
				} {
					_, exists := wire[key]
					if exists != wantPresent {
						t.Errorf("JSON key %q present=%v, want %v (payload: %s)", key, exists, wantPresent, raw)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for system_update event")
			}
		})
	}
}

func TestSystemCollectorConfigValidReasons(t *testing.T) {
	// Values the webGUI's ArrayOperation.page distinguishes for configValid.
	for _, reason := range []string{"error", "invalid", "ineligible", "nokeyserver", "withdrawn"} {
		t.Run(reason, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "var.ini")
			if err := os.WriteFile(p, []byte("configValid=\""+reason+"\"\n"), 0o600); err != nil {
				t.Fatalf("write var.ini: %v", err)
			}
			c := NewSystemCollector(&domain.Context{Hub: domain.NewEventBus(1)})
			c.varIni = p
			info := &dto.SystemInfo{}
			populateBootConfigHealthFromVarIni(info, c.loadVarIni())
			if info.ConfigValid == nil || *info.ConfigValid {
				t.Errorf("ConfigValid = %v, want false", info.ConfigValid)
			}
			if info.ConfigError != reason {
				t.Errorf("ConfigError = %q, want %q", info.ConfigError, reason)
			}
		})
	}
}

func TestSystemCollectorVarIniSeamUsedForVersionAndParitySpeed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "var.ini")
	content := "version=\"7.3.1\"\nsbSynced=\"186 MB/s\"\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write var.ini: %v", err)
	}
	c := NewSystemCollector(&domain.Context{Hub: domain.NewEventBus(1)})
	c.varIni = p
	sec := c.loadVarIni()
	if got := parityCheckSpeedFromVarIni(sec); got != "186 MB/s" {
		t.Errorf("parityCheckSpeedFromVarIni() = %q, want %q", got, "186 MB/s")
	}
	if _, err := os.Stat("/etc/unraid-version"); os.IsNotExist(err) {
		if got := c.getUnraidVersionFromVarIni(sec); got != "7.3.1" {
			t.Errorf("getUnraidVersionFromVarIni() = %q, want %q", got, "7.3.1")
		}
	}
}

func TestSystemCollectorSingleVarIniLoadPopulatesAllFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "var.ini")
	content := `version="7.3.1"
sbSynced="195 MB/s"
safeMode="yes"
startMode="Maintenance"
configValid="ineligible"
`
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write var.ini: %v", err)
	}
	c := NewSystemCollector(&domain.Context{Hub: domain.NewEventBus(1), Version: "test"})
	c.sysfsRoot = t.TempDir()
	c.varIni = p

	info, err := c.collectSystemInfo()
	if err != nil {
		t.Fatalf("collectSystemInfo() failed: %v", err)
	}
	if info.ParityCheckSpeed != "195 MB/s" {
		t.Errorf("ParityCheckSpeed = %q, want %q", info.ParityCheckSpeed, "195 MB/s")
	}
	if info.SafeMode == nil || !*info.SafeMode {
		t.Errorf("SafeMode = %v, want true", info.SafeMode)
	}
	if info.StartMode != "Maintenance" {
		t.Errorf("StartMode = %q, want Maintenance", info.StartMode)
	}
	if info.ConfigValid == nil || *info.ConfigValid {
		t.Errorf("ConfigValid = %v, want false", info.ConfigValid)
	}
	if info.ConfigError != "ineligible" {
		t.Errorf("ConfigError = %q, want ineligible", info.ConfigError)
	}
	if _, err := os.Stat("/etc/unraid-version"); os.IsNotExist(err) {
		if info.Version != "7.3.1" {
			t.Errorf("Version = %q, want 7.3.1", info.Version)
		}
	}
}

func TestSystemCollectorVarIniPathDefaultFallback(t *testing.T) {
	c := &SystemCollector{}
	if got := c.varIniPath(); got != constants.VarIni {
		t.Errorf("(&SystemCollector{}).varIniPath() = %q, want %q", got, constants.VarIni)
	}
}
