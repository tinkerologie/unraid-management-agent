package lib

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const maxRAPLSysfsBytes = 4096

// SysPowercapPath is the default path to the powercap sysfs interface.
// This can be overridden in tests.
var SysPowercapPath = "/sys/class/powercap"

// RAPLZone represents a single RAPL power zone (package, core, uncore, or dram).
type RAPLZone struct {
	Name     string // e.g. "package-0", "core", "uncore", "dram"
	EnergyUJ uint64 // Energy counter in microjoules
	MaxRange uint64 // Max energy range before wraparound (microjoules)
}

// RAPLReading represents a snapshot of all RAPL energy counters at a point in time.
type RAPLReading struct {
	Packages []RAPLZone // Top-level package zones (one per socket)
	Core     []RAPLZone // CPU core zones
	Uncore   []RAPLZone // Uncore (GPU, memory controller) zones
	DRAM     []RAPLZone // DRAM zones
	Time     time.Time  // When this reading was taken
}

// RAPLPackagePower represents calculated power consumption for a single CPU package (socket).
type RAPLPackagePower struct {
	ID    int     // Numeric package/socket identifier (e.g. 0 for "package-0")
	Name  string  // RAPL zone name (e.g. "package-0")
	Watts float64 // Package power consumption in watts
}

// RAPLPower represents calculated power consumption in watts.
type RAPLPower struct {
	PackageWatts float64            // Total CPU package power (cores + uncore)
	DRAMWatts    float64            // DRAM power consumption
	Packages     []RAPLPackagePower // Per-package CPU power breakdown sorted by ID
}

// IsRAPLAvailable checks if the Intel RAPL powercap interface is available.
func IsRAPLAvailable() bool {
	entries, err := os.ReadDir(SysPowercapPath)
	if err != nil {
		return false
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "intel-rapl:") && !strings.Contains(entry.Name()[len("intel-rapl:"):], ":") {
			return true
		}
	}

	return false
}

// ReadRAPLEnergy reads the current energy counters from all RAPL zones.
// Returns nil if RAPL is not available or cannot be read.
func ReadRAPLEnergy() *RAPLReading {
	return ReadRAPLEnergyAt(SysPowercapPath)
}

// ReadRAPLEnergyAt reads the current energy counters from all RAPL zones under powercapPath.
// Returns nil if RAPL is not available or cannot be read.
func ReadRAPLEnergyAt(powercapPath string) *RAPLReading {
	entries, err := os.ReadDir(powercapPath)
	if err != nil {
		return nil
	}

	reading := &RAPLReading{
		Time: time.Now(),
	}

	// Find top-level package zones (intel-rapl:0, intel-rapl:1, etc.)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "intel-rapl:") {
			continue
		}

		suffix := name[len("intel-rapl:"):]

		// Top-level package zone has no colon in suffix (e.g. "0", "1").
		// Filter out non-package top-level zones such as Intel "psys" (whole-platform energy).
		if !strings.Contains(suffix, ":") {
			zone := readRAPLZone(filepath.Join(powercapPath, name))
			if zone == nil || !isRAPLPackageZoneName(zone.Name) {
				continue
			}
			reading.Packages = append(reading.Packages, *zone)

			// Read sub-zones (intel-rapl:0:0, intel-rapl:0:1, etc.)
			readSubZonesAt(powercapPath, entries, reading, suffix)
		}
	}

	if len(reading.Packages) == 0 {
		return nil
	}

	return reading
}

// isRAPLPackageZoneName reports whether a top-level RAPL zone name refers to a
// CPU package (e.g. "package-0", "package-1") rather than a platform-wide zone
// like "psys".
func isRAPLPackageZoneName(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "package")
}

// readSubZonesAt reads the sub-zones of a RAPL package under powercapPath
// using the already-read directory entries.
func readSubZonesAt(powercapPath string, entries []os.DirEntry, reading *RAPLReading, parentSuffix string) {
	prefix := "intel-rapl:" + parentSuffix + ":"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}

		zone := readRAPLZone(filepath.Join(powercapPath, entry.Name()))
		if zone == nil {
			continue
		}

		switch zone.Name {
		case "core":
			reading.Core = append(reading.Core, *zone)
		case "uncore":
			reading.Uncore = append(reading.Uncore, *zone)
		case "dram":
			reading.DRAM = append(reading.DRAM, *zone)
		default:
			logger.Debug("Unknown RAPL sub-zone: %s", zone.Name)
		}
	}
}

// readBoundedRAPLFile reads a small regular sysfs attribute file up to maxRAPLSysfsBytes.
func readBoundedRAPLFile(path string) string {
	data, err := ReadBoundedRegularFile(path, maxRAPLSysfsBytes)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// readRAPLZone reads a single RAPL zone's data.
func readRAPLZone(zonePath string) *RAPLZone {
	name := readBoundedRAPLFile(filepath.Join(zonePath, "name"))
	if name == "" {
		return nil
	}

	energyStr := readBoundedRAPLFile(filepath.Join(zonePath, "energy_uj"))
	if energyStr == "" {
		return nil
	}

	energy, err := strconv.ParseUint(energyStr, 10, 64)
	if err != nil {
		return nil
	}

	zone := &RAPLZone{
		Name:     name,
		EnergyUJ: energy,
	}

	// Read max energy range for wraparound detection
	maxRangeStr := readBoundedRAPLFile(filepath.Join(zonePath, "max_energy_range_uj"))
	if maxRangeStr != "" {
		maxRange, err := strconv.ParseUint(maxRangeStr, 10, 64)
		if err == nil {
			zone.MaxRange = maxRange
		}
	}

	return zone
}

// parseRAPLPackageID extracts the numeric socket ID from a RAPL package zone name
// such as "package-0" or "package-0-die-1". Falls back to fallbackIdx when the suffix is non-numeric.
func parseRAPLPackageID(name string, fallbackIdx int) int {
	if suffix, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(name)), "package-"); ok {
		suffix, _, _ = strings.Cut(suffix, "-die-")
		if id, err := strconv.Atoi(suffix); err == nil && id >= 0 {
			return id
		}
	}
	return fallbackIdx
}

// CalculateRAPLPower computes power in watts from two consecutive RAPL readings.
// Returns nil if either reading is nil or if the time delta is too small.
func CalculateRAPLPower(prev, curr *RAPLReading) *RAPLPower {
	if prev == nil || curr == nil {
		return nil
	}

	elapsed := curr.Time.Sub(prev.Time).Seconds()
	if elapsed <= 0 {
		return nil
	}

	power := &RAPLPower{}

	// Match package zones by zone name so reordering or partial updates stay accurate.
	// Ignore any non-package zones (e.g. "psys") if passed directly by callers.
	prevByName := make(map[string]RAPLZone, len(prev.Packages))
	for _, z := range prev.Packages {
		if isRAPLPackageZoneName(z.Name) {
			prevByName[z.Name] = z
		}
	}

	var totalPackageWatts float64
	for i, currZone := range curr.Packages {
		if !isRAPLPackageZoneName(currZone.Name) {
			continue
		}
		prevZone, ok := prevByName[currZone.Name]
		if !ok {
			continue
		}

		maxRange := currZone.MaxRange
		if maxRange == 0 {
			maxRange = prevZone.MaxRange
		}

		deltaUJ := energyDelta(prevZone.EnergyUJ, currZone.EnergyUJ, maxRange)
		watts := float64(deltaUJ) / (elapsed * 1_000_000) // µJ → J/s (watts)
		totalPackageWatts += watts

		// Multi-die CPUs have one zone per die; report their sum as one package.
		name, _, _ := strings.Cut(currZone.Name, "-die-")
		if j := slices.IndexFunc(power.Packages, func(p RAPLPackagePower) bool { return p.Name == name }); j >= 0 {
			power.Packages[j].Watts += watts
			continue
		}
		power.Packages = append(power.Packages, RAPLPackagePower{
			ID:    parseRAPLPackageID(currZone.Name, i),
			Name:  name,
			Watts: watts,
		})
	}

	slices.SortFunc(power.Packages, func(a, b RAPLPackagePower) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})

	power.PackageWatts = totalPackageWatts

	// Calculate DRAM power (summed across sockets; sub-zones share the name "dram")
	power.DRAMWatts = calculateZonePower(prev.DRAM, curr.DRAM, elapsed)

	return power
}

// calculateZonePower computes total power for a set of zones matched by position.
// This is safe because Linux sysfs enumerates powercap zones in deterministic order.
func calculateZonePower(prev, curr []RAPLZone, elapsedSeconds float64) float64 {
	var totalWatts float64

	for i := range curr {
		if i >= len(prev) {
			break
		}

		deltaUJ := energyDelta(prev[i].EnergyUJ, curr[i].EnergyUJ, curr[i].MaxRange)
		watts := float64(deltaUJ) / (elapsedSeconds * 1_000_000) // µJ → J/s (watts)
		totalWatts += watts
	}

	return totalWatts
}

// energyDelta calculates the difference between two energy readings,
// handling counter wraparound using max_energy_range_uj.
func energyDelta(prev, curr, maxRange uint64) uint64 {
	if curr >= prev {
		return curr - prev
	}

	// Counter wrapped around
	if maxRange > 0 {
		if maxRange < prev {
			return 0
		}
		return (maxRange - prev) + curr
	}

	// Fallback: assume 64-bit wraparound (shouldn't happen in practice)
	return curr + (^uint64(0) - prev) + 1
}

// FormatRAPLPower returns a human-readable string of the power reading.
func FormatRAPLPower(power *RAPLPower) string {
	if power == nil {
		return "RAPL power data unavailable"
	}

	return fmt.Sprintf("CPU Package: %.2f W, DRAM: %.2f W", power.PackageWatts, power.DRAMWatts)
}
