package collectors

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

func writeSysfsAttr(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeFakeRAPLZone(t *testing.T, sysfsRoot, zoneDir, name string, energyUJ, maxRange uint64) {
	t.Helper()
	base := filepath.Join(sysfsRoot, "class", "powercap", zoneDir)
	writeSysfsAttr(t, filepath.Join(base, "name"), name)
	writeSysfsAttr(t, filepath.Join(base, "energy_uj"), fmt.Sprintf("%d", energyUJ))
	writeSysfsAttr(t, filepath.Join(base, "max_energy_range_uj"), fmt.Sprintf("%d", maxRange))
}

func writeFakeHwmonTemp(t *testing.T, sysfsRoot string, hwmonIdx int, chipName string, tempIdx int, label string, milliC int) {
	t.Helper()
	base := filepath.Join(sysfsRoot, "class", "hwmon", fmt.Sprintf("hwmon%d", hwmonIdx))
	writeSysfsAttr(t, filepath.Join(base, "name"), chipName)
	writeSysfsAttr(t, filepath.Join(base, fmt.Sprintf("temp%d_label", tempIdx)), label)
	writeSysfsAttr(t, filepath.Join(base, fmt.Sprintf("temp%d_input", tempIdx)), fmt.Sprintf("%d", milliC))
}

func assertFloatPtrNear(t *testing.T, name string, got *float64, want *float64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s = %v, want nil", name, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s = nil, want %v", name, *want)
		return
	}
	if math.IsNaN(*got) || math.Abs(*got-*want) > 1e-6 {
		t.Errorf("%s = %v, want %v", name, *got, *want)
	}
}

func TestSystemCollectorCPUPackagesSingleSocket(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Force sysfs hwmon fallback (no external sensors binary)
	sysfsRoot := t.TempDir()

	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 100_000_000, 262143328850)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0:0", "dram", 10_000_000, 262143328850)
	writeFakeHwmonTemp(t, sysfsRoot, 0, "coretemp", 1, "Package id 0", 48000)
	writeFakeHwmonTemp(t, sysfsRoot, 0, "coretemp", 2, "Core 0", 44000)

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	collector := NewSystemCollector(&domain.Context{Version: "test"})
	collector.sysfsRoot = sysfsRoot
	collector.now = func() time.Time { return now }
	collector.openCPUStat = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
	}

	// Cycle 1: RAPL baseline captured, only hwmon package temp available.
	info1, err := collector.collectSystemInfo()
	if err != nil {
		t.Fatalf("cycle 1 collectSystemInfo: %v", err)
	}
	if info1.CPUPowerWatts != nil {
		t.Fatalf("cycle 1 CPUPowerWatts = %v, want nil", *info1.CPUPowerWatts)
	}
	if len(info1.CPUPackages) != 1 {
		t.Fatalf("cycle 1 len(CPUPackages) = %d, want 1", len(info1.CPUPackages))
	}
	if info1.CPUPackages[0].ID != 0 || info1.CPUPackages[0].Name != "package-0" {
		t.Errorf("cycle 1 package identity = %+v", info1.CPUPackages[0])
	}
	assertFloatPtrNear(t, "cycle 1 power_watts", info1.CPUPackages[0].PowerWatts, nil)
	assertFloatPtrNear(t, "cycle 1 temp_celsius", info1.CPUPackages[0].TempCelsius, new(48.0))

	// Cycle 2: advance 10s, +325M µJ package (32.5W), +40M µJ dram (4.0W), temp 51.5C.
	now = now.Add(10 * time.Second)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 425_000_000, 262143328850)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0:0", "dram", 50_000_000, 262143328850)
	writeFakeHwmonTemp(t, sysfsRoot, 0, "coretemp", 1, "Package id 0", 51500)

	info2, err := collector.collectSystemInfo()
	if err != nil {
		t.Fatalf("cycle 2 collectSystemInfo: %v", err)
	}
	assertFloatPtrNear(t, "cycle 2 CPUPowerWatts", info2.CPUPowerWatts, new(32.5))
	assertFloatPtrNear(t, "cycle 2 DRAMPowerWatts", info2.DRAMPowerWatts, new(4.0))
	if len(info2.CPUPackages) != 1 {
		t.Fatalf("cycle 2 len(CPUPackages) = %d, want 1", len(info2.CPUPackages))
	}
	assertFloatPtrNear(t, "cycle 2 pkg0 power", info2.CPUPackages[0].PowerWatts, new(32.5))
	assertFloatPtrNear(t, "cycle 2 pkg0 temp", info2.CPUPackages[0].TempCelsius, new(51.5))
}

func TestSystemCollectorCPUPackagesMultiSocketWithWrapAround(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sysfsRoot := t.TempDir()

	const maxRange = uint64(100_000_000)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 10_000_000, maxRange)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:1", "package-1", 90_000_000, maxRange)
	writeFakeHwmonTemp(t, sysfsRoot, 0, "coretemp", 1, "Package id 0", 46000)
	writeFakeHwmonTemp(t, sysfsRoot, 1, "coretemp", 1, "Package id 1", 53000)

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	collector := NewSystemCollector(&domain.Context{Version: "test"})
	collector.sysfsRoot = sysfsRoot
	collector.now = func() time.Time { return now }
	collector.openCPUStat = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
	}

	if _, err := collector.collectSystemInfo(); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}

	// Advance 2s:
	// package-0: 10M -> 40M = 30M µJ / 2s = 15W
	// package-1: 90M -> 20M (wrapped at 100M) = (100M - 90M + 20M) = 30M µJ / 2s = 15W (actually use 30M -> 40M µJ = 20W to keep distinct!)
	now = now.Add(2 * time.Second)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 40_000_000, maxRange)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:1", "package-1", 30_000_000, maxRange)

	info, err := collector.collectSystemInfo()
	if err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	// Total power: 15W + 20W = 35W
	assertFloatPtrNear(t, "CPUPowerWatts", info.CPUPowerWatts, new(35.0))
	if len(info.CPUPackages) != 2 {
		t.Fatalf("len(CPUPackages) = %d, want 2", len(info.CPUPackages))
	}
	if info.CPUPackages[0].ID != 0 || info.CPUPackages[0].Name != "package-0" {
		t.Errorf("pkg0 = %+v", info.CPUPackages[0])
	}
	assertFloatPtrNear(t, "pkg0 power", info.CPUPackages[0].PowerWatts, new(15.0))
	assertFloatPtrNear(t, "pkg0 temp", info.CPUPackages[0].TempCelsius, new(46.0))

	if info.CPUPackages[1].ID != 1 || info.CPUPackages[1].Name != "package-1" {
		t.Errorf("pkg1 = %+v", info.CPUPackages[1])
	}
	assertFloatPtrNear(t, "pkg1 power", info.CPUPackages[1].PowerWatts, new(20.0))
	assertFloatPtrNear(t, "pkg1 temp", info.CPUPackages[1].TempCelsius, new(53.0))
}

func TestSystemCollectorCPUPackagesNonRAPLHost(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	t.Run("single socket AMD k10temp prefers Tdie over Tctl", func(t *testing.T) {
		sysfsRoot := t.TempDir()
		writeFakeHwmonTemp(t, sysfsRoot, 0, "k10temp", 1, "Tctl", 72000)
		writeFakeHwmonTemp(t, sysfsRoot, 0, "k10temp", 2, "Tdie", 52000)

		collector := NewSystemCollector(&domain.Context{Version: "test"})
		collector.sysfsRoot = sysfsRoot
		collector.openCPUStat = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
		}

		info, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("collectSystemInfo: %v", err)
		}
		if info.CPUPowerWatts != nil {
			t.Errorf("expected nil CPUPowerWatts on non-RAPL host, got %v", *info.CPUPowerWatts)
		}
		if len(info.CPUPackages) != 1 {
			t.Fatalf("len(CPUPackages) = %d, want 1", len(info.CPUPackages))
		}
		if info.CPUPackages[0].ID != 0 || info.CPUPackages[0].Name != "package-0" {
			t.Errorf("pkg0 = %+v", info.CPUPackages[0])
		}
		assertFloatPtrNear(t, "pkg0 power", info.CPUPackages[0].PowerWatts, nil)
		assertFloatPtrNear(t, "pkg0 temp", info.CPUPackages[0].TempCelsius, new(52.0))

		raw, err := json.Marshal(info.CPUPackages[0])
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if strings.Contains(string(raw), `"power_watts"`) {
			t.Errorf("expected power_watts omitted on non-RAPL host, got %s", raw)
		}
	})

	t.Run("multi-socket AMD k10temp via sysfs hwmon", func(t *testing.T) {
		sysfsRoot := t.TempDir()
		writeFakeHwmonTemp(t, sysfsRoot, 0, "k10temp", 1, "Tctl", 49000)
		writeFakeHwmonTemp(t, sysfsRoot, 1, "k10temp", 1, "Tctl", 54000)

		collector := NewSystemCollector(&domain.Context{Version: "test"})
		collector.sysfsRoot = sysfsRoot
		collector.openCPUStat = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
		}

		info, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("collectSystemInfo: %v", err)
		}
		if len(info.CPUPackages) != 2 {
			t.Fatalf("len(CPUPackages) = %d, want 2: %+v", len(info.CPUPackages), info.CPUPackages)
		}
		assertFloatPtrNear(t, "pkg0 temp", info.CPUPackages[0].TempCelsius, new(49.0))
		assertFloatPtrNear(t, "pkg1 temp", info.CPUPackages[1].TempCelsius, new(54.0))
	})

	t.Run("no RAPL and no package temps omits cpu_packages", func(t *testing.T) {
		sysfsRoot := t.TempDir()
		writeFakeHwmonTemp(t, sysfsRoot, 0, "nct6798", 1, "MB Temp", 34000)

		collector := NewSystemCollector(&domain.Context{Version: "test"})
		collector.sysfsRoot = sysfsRoot
		collector.openCPUStat = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
		}

		info, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("collectSystemInfo: %v", err)
		}
		if len(info.CPUPackages) != 0 {
			t.Fatalf("expected empty CPUPackages, got %+v", info.CPUPackages)
		}
		raw, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if strings.Contains(string(raw), `"cpu_packages"`) {
			t.Errorf("expected cpu_packages omitted in JSON when empty, got %s", raw)
		}
	})
}

func TestSystemCollectorCPUPackagesRAPLOnly(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sysfsRoot := t.TempDir()
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 10_000_000, 100_000_000)

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	collector := NewSystemCollector(&domain.Context{Version: "test"})
	collector.sysfsRoot = sysfsRoot
	collector.now = func() time.Time { return now }
	collector.openCPUStat = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
	}

	if _, err := collector.collectSystemInfo(); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	now = now.Add(1 * time.Second)
	writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 35_000_000, 100_000_000)

	info, err := collector.collectSystemInfo()
	if err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if len(info.CPUPackages) != 1 {
		t.Fatalf("len(CPUPackages) = %d, want 1", len(info.CPUPackages))
	}
	assertFloatPtrNear(t, "pkg0 power", info.CPUPackages[0].PowerWatts, new(25.0))
	assertFloatPtrNear(t, "pkg0 temp", info.CPUPackages[0].TempCelsius, nil)

	raw, err := json.Marshal(info.CPUPackages[0])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), `"temp_celsius"`) {
		t.Errorf("expected temp_celsius omitted when unavailable, got %s", raw)
	}
}

func TestBuildCPUPackagesFromSensorsOutput(t *testing.T) {
	t.Run("Intel sensors -u multi-socket merges with RAPL power", func(t *testing.T) {
		collector := NewSystemCollector(nil)
		collector.sysfsRoot = t.TempDir()
		sensorsOut := `coretemp-isa-0000
Adapter: ISA adapter
Package id 0:
  temp1_input: 47.000
Core 0:
  temp2_input: 43.000

coretemp-isa-0001
Adapter: ISA adapter
Package id 1:
  temp1_input: 52.000
Core 0:
  temp2_input: 48.000
`
		temps := collector.parseSensorsOutput(sensorsOut)
		pkgs := mergeCPUPackages(
			[]lib.RAPLPackagePower{
				{ID: 0, Name: "package-0", Watts: 28.5},
				{ID: 1, Name: "package-1", Watts: 31.0},
			},
			collector.extractCPUPackageTemps(temps),
		)

		want := []dto.CPUPackageInfo{
			{ID: 0, Name: "package-0", PowerWatts: new(28.5), TempCelsius: new(47.0)},
			{ID: 1, Name: "package-1", PowerWatts: new(31.0), TempCelsius: new(52.0)},
		}
		if len(pkgs) != len(want) {
			t.Fatalf("len(pkgs) = %d, want %d: %+v", len(pkgs), len(want), pkgs)
		}
		for i := range want {
			if pkgs[i].ID != want[i].ID || pkgs[i].Name != want[i].Name {
				t.Errorf("pkgs[%d] = %+v, want %+v", i, pkgs[i], want[i])
			}
			assertFloatPtrNear(t, fmt.Sprintf("pkgs[%d].PowerWatts", i), pkgs[i].PowerWatts, want[i].PowerWatts)
			assertFloatPtrNear(t, fmt.Sprintf("pkgs[%d].TempCelsius", i), pkgs[i].TempCelsius, want[i].TempCelsius)
		}
	})

	t.Run("AMD k10temp sensors -u multi-socket prefers Tdie", func(t *testing.T) {
		collector := NewSystemCollector(nil)
		collector.sysfsRoot = t.TempDir()
		sensorsOut := `k10temp-pci-00c3
Adapter: PCI adapter
Tctl:
  temp1_input: 71.000
Tdie:
  temp2_input: 51.000

k10temp-pci-00cb
Adapter: PCI adapter
Tctl:
  temp1_input: 56.000
`
		temps := collector.parseSensorsOutput(sensorsOut)
		pkgs := mergeCPUPackages(nil, collector.extractCPUPackageTemps(temps))
		if len(pkgs) != 2 {
			t.Fatalf("len(pkgs) = %d, want 2: %+v", len(pkgs), pkgs)
		}
		assertFloatPtrNear(t, "pkg0 temp", pkgs[0].TempCelsius, new(51.0))
		assertFloatPtrNear(t, "pkg1 temp", pkgs[1].TempCelsius, new(56.0))
	})
}

func TestSystemCollectorCPUPackagesIgnoresPsysAndNonCPUHwmon(t *testing.T) {
	t.Run("excludes psys top-level RAPL zone from cpu_packages and CPUPowerWatts", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		sysfsRoot := t.TempDir()

		// Simulate Intel Skylake-Raptor Lake host with package-0 + psys.
		writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 100_000_000, 262143328850)
		writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:1", "psys", 400_000_000, 262143328850)
		writeFakeHwmonTemp(t, sysfsRoot, 0, "coretemp", 1, "Package id 0", 49000)

		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		collector := NewSystemCollector(&domain.Context{Version: "test"})
		collector.sysfsRoot = sysfsRoot
		collector.now = func() time.Time { return now }
		collector.openCPUStat = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
		}

		if _, err := collector.collectSystemInfo(); err != nil {
			t.Fatalf("cycle 1: %v", err)
		}

		// Advance 2s: package-0 +60M µJ (30W), psys +140M µJ (70W) must be ignored.
		now = now.Add(2 * time.Second)
		writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:0", "package-0", 160_000_000, 262143328850)
		writeFakeRAPLZone(t, sysfsRoot, "intel-rapl:1", "psys", 540_000_000, 262143328850)

		info, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("cycle 2: %v", err)
		}

		assertFloatPtrNear(t, "CPUPowerWatts", info.CPUPowerWatts, new(30.0))
		if len(info.CPUPackages) != 1 {
			t.Fatalf("len(CPUPackages) = %d, want 1 (only package-0): %+v", len(info.CPUPackages), info.CPUPackages)
		}
		if info.CPUPackages[0].ID != 0 || info.CPUPackages[0].Name != "package-0" {
			t.Errorf("CPUPackages[0] = %+v, want package-0", info.CPUPackages[0])
		}
		assertFloatPtrNear(t, "pkg0 power", info.CPUPackages[0].PowerWatts, new(30.0))
		assertFloatPtrNear(t, "pkg0 temp", info.CPUPackages[0].TempCelsius, new(49.0))
	})

	t.Run("skips non-CPU hwmon drivers such as nvme and iwlwifi across full collection path", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir()) // Force sysfs hwmon path (no external sensors binary)
		sysfsRoot := t.TempDir()
		// Even if non-CPU hwmon chips have misleading "Package id N" or "Tdie" labels,
		// both readHwmonPackageTemps and full collectSystemInfo must skip them.
		writeFakeHwmonTemp(t, sysfsRoot, 0, "nvme", 1, "Package id 0", 95000)
		writeFakeHwmonTemp(t, sysfsRoot, 1, "iwlwifi_1", 1, "Package id 1", 88000)
		writeFakeHwmonTemp(t, sysfsRoot, 2, "iwlwifi", 1, "Tdie", 84000)
		writeFakeHwmonTemp(t, sysfsRoot, 3, "coretemp", 1, "Package id 0", 47500)

		collector := NewSystemCollector(&domain.Context{Version: "test"})
		collector.sysfsRoot = sysfsRoot
		collector.openCPUStat = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("cpu 20 0 10 70 0 0 0 0\n")), nil
		}

		got, scanned := collector.readHwmonPackageTemps()
		if !scanned || len(got) != 1 {
			t.Fatalf("readHwmonPackageTemps() = (%v, %v), want only coretemp package 0", got, scanned)
		}
		if temp, ok := got[0]; !ok || math.Abs(temp-47.5) > 1e-6 {
			t.Errorf("got[0] = (%v, %v), want (47.5, true)", temp, ok)
		}

		// Full collection path: readHwmonTemperatures strips driver prefixes, so
		// extractCPUPackageTemps must NOT report iwlwifi's 88C as package 1.
		info, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("collectSystemInfo: %v", err)
		}
		if len(info.CPUPackages) != 1 {
			t.Fatalf("full path CPUPackages = %+v, want only coretemp package-0", info.CPUPackages)
		}
		assertFloatPtrNear(t, "full path pkg0 temp", info.CPUPackages[0].TempCelsius, new(47.5))

		// Chip-prefixed sensors -u output with a misleading non-CPU driver must also be rejected.
		sensorsTemps := map[string]float64{
			"iwlwifi_1-virtual-0_Package_id_1_temp1_input": 88.0,
			"nvme-pci-0100_Package_id_0_temp1_input":       95.0,
			"coretemp-isa-0000_Package_id_0_temp1_input":   47.5,
		}
		fromSensors := collector.extractCPUPackageTemps(sensorsTemps)
		if len(fromSensors) != 1 {
			t.Fatalf("extractCPUPackageTemps(sensors) = %v, want only coretemp package 0", fromSensors)
		}
		if math.Abs(fromSensors[0]-47.5) > 1e-6 {
			t.Errorf("fromSensors[0] = %v, want 47.5", fromSensors[0])
		}

		// With only non-CPU drivers present, both readHwmonPackageTemps and full collectSystemInfo return empty.
		nonCPURoot := t.TempDir()
		writeFakeHwmonTemp(t, nonCPURoot, 0, "nvme", 1, "Package id 0", 55000)
		writeFakeHwmonTemp(t, nonCPURoot, 1, "iwlwifi", 1, "Package id 1", 60000)
		collector.sysfsRoot = nonCPURoot
		if gotNone, ok := collector.readHwmonPackageTemps(); !ok || len(gotNone) != 0 {
			t.Errorf("readHwmonPackageTemps() on non-CPU chips = (%v, %v), want (empty, true)", gotNone, ok)
		}
		infoNone, err := collector.collectSystemInfo()
		if err != nil {
			t.Fatalf("collectSystemInfo (non-CPU only): %v", err)
		}
		if len(infoNone.CPUPackages) != 0 {
			t.Errorf("full path CPUPackages on non-CPU chips = %+v, want empty", infoNone.CPUPackages)
		}
	})
}

func TestMapDieTempsToPackages(t *testing.T) {
	tests := []struct {
		name string
		cpus [][2]int // physical_package_id, die_id
		in   map[int]float64
		want map[int]float64
	}{
		{"one package with two dies", [][2]int{{0, 0}, {0, 1}}, map[int]float64{0: 50, 1: 61}, map[int]float64{0: 61}},
		{"two packages with two dies each", [][2]int{{0, 0}, {0, 1}, {1, 0}, {1, 1}}, map[int]float64{0: 50, 1: 51, 2: 72, 3: 60}, map[int]float64{0: 51, 1: 72}},
		{"two packages with one die each", [][2]int{{0, 0}, {1, 0}}, map[int]float64{0: 50, 1: 60}, map[int]float64{0: 50, 1: 60}},
		{"one die without a reading", [][2]int{{0, 0}, {0, 1}}, map[int]float64{1: 60}, map[int]float64{0: 60}},
		{"die missing from the topology", [][2]int{{0, 0}, {0, 1}}, map[int]float64{0: 50, 2: 60}, map[int]float64{0: 50, 2: 60}},
		{"no topology", nil, map[int]float64{0: 50, 1: 60}, map[int]float64{0: 50, 1: 60}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewSystemCollector(nil)
			c.sysfsRoot = t.TempDir()
			for i, cpu := range tt.cpus {
				dir := filepath.Join(c.sysfsRoot, "devices", "system", "cpu", fmt.Sprintf("cpu%d", i), "topology")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				for file, id := range map[string]int{"physical_package_id": cpu[0], "die_id": cpu[1]} {
					if err := os.WriteFile(filepath.Join(dir, file), fmt.Appendln(nil, id), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := c.extractCPUPackageTemps(coretempReadings(tt.in)); !maps.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func coretempReadings(byID map[int]float64) map[string]float64 {
	readings := make(map[string]float64, len(byID))
	for id, temp := range byID {
		readings[fmt.Sprintf("coretemp-isa-%04d_Package id %d", id, id)] = temp
	}
	return readings
}
