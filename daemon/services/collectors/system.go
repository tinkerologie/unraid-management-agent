// Package collectors provides data collection services for system metrics.
package collectors

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"gopkg.in/ini.v1"
)

// SystemCollector collects overall system information including CPU, memory, uptime, and temperatures.
// It provides high-level system metrics and status information.
type SystemCollector struct {
	ctx      *domain.Context
	prevRAPL *lib.RAPLReading // Previous RAPL reading for power delta calculation

	cpuMu            sync.Mutex
	openCPUStat      func() (io.ReadCloser, error)
	prevCPU          systemCPUSnapshot
	lastCPUUsage     float64
	lastCPUPerCore   map[string]float64
	lastCPUBreakdown *dto.CPUBreakdown

	// sysfsRoot is the sysfs mount point ("/sys"); replaceable for tests.
	sysfsRoot string
	// varIni is the path to Unraid's runtime state file (constants.VarIni); replaceable for tests.
	varIni string

	// Sensor state belongs to this collector and survives dynamic refreshes.
	sensorMu      sync.Mutex
	fanQuarantine map[string]time.Time
	droppedTemps  map[string]bool
	now           func() time.Time
}

const fanQuarantineHold = 15 * time.Minute

func plausibleFanRPM(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= lib.MaxPlausibleRPM
}

func (c *SystemCollector) sensorTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// releaseExpiredFans also removes channels that disappeared from the inventory.
func (c *SystemCollector) releaseExpiredFans() {
	c.sensorMu.Lock()
	defer c.sensorMu.Unlock()
	now := c.sensorTime()
	for key, last := range c.fanQuarantine {
		if now.Sub(last) >= fanQuarantineHold {
			delete(c.fanQuarantine, key)
			logger.Debug("System: releasing fan channel %s from quarantine", key)
		}
	}
}

func (c *SystemCollector) acceptFan(key string, value float64) bool {
	c.sensorMu.Lock()
	defer c.sensorMu.Unlock()
	now := c.sensorTime()
	last, quarantined := c.fanQuarantine[key]
	if !plausibleFanRPM(value) {
		if c.fanQuarantine == nil {
			c.fanQuarantine = make(map[string]time.Time)
		}
		c.fanQuarantine[key] = now
		if !quarantined {
			logger.Debug("System: quarantining implausible fan channel %s=%v RPM", key, value)
		}
		return false
	}
	return !quarantined || now.Sub(last) >= fanQuarantineHold
}

func plausibleTelemetryTemp(label string, value float64) bool {
	if !lib.IsPlausibleTempC(value) {
		return false
	}
	label = strings.ToUpper(strings.TrimSpace(label))
	if (strings.Contains(label, "PECI") || strings.Contains(label, "DIMM")) && value <= 0 {
		return false
	}
	if label == "SYSTIN" || strings.HasPrefix(label, "AUXTIN") {
		return value <= 100
	}
	return true
}

func (c *SystemCollector) acceptTemperature(key, label string, value float64) bool {
	if plausibleTelemetryTemp(label, value) {
		return true
	}
	c.sensorMu.Lock()
	defer c.sensorMu.Unlock()
	if c.droppedTemps == nil {
		c.droppedTemps = make(map[string]bool)
	}
	if !c.droppedTemps[key] {
		c.droppedTemps[key] = true
		logger.Debug("System: ignoring implausible temperature %s (%s)=%v C", key, label, value)
	}
	return false
}

// NewSystemCollector creates a new system information collector with the given context.
func NewSystemCollector(ctx *domain.Context) *SystemCollector {
	return NewSystemCollectorWithVarIni(ctx, constants.VarIni)
}

// NewSystemCollectorWithVarIni creates a system collector backed by an explicit var.ini path.
func NewSystemCollectorWithVarIni(ctx *domain.Context, varIni string) *SystemCollector {
	return &SystemCollector{
		ctx:         ctx,
		sysfsRoot:   defaultSysfsRoot,
		varIni:      varIni,
		openCPUStat: func() (io.ReadCloser, error) { return os.Open("/proc/stat") },
	}
}

func (c *SystemCollector) varIniPath() string {
	if c.varIni != "" {
		return c.varIni
	}
	return constants.VarIni
}

// Collect gathers system information and publishes it to the event bus.
// It collects CPU, memory, uptime, and temperature data from /proc and /sys filesystems.
func (c *SystemCollector) Collect() {
	logger.Debug("Collecting system data...")

	// Collect system info
	systemInfo, err := c.collectSystemInfo()
	if err != nil {
		logger.Error("Failed to collect system info: %v", err)
		if c.ctx.Platform != nil {
			c.ctx.Platform.Report("system", dto.SourceUnavailable, "no system data", err)
		}
		return
	}

	// OS-resilience: validate the result shape — hostname and at least one CPU core
	// are always present on a live system; their absence signals a /proc read failure.
	if c.ctx.Platform != nil {
		switch {
		case systemInfo.Hostname == "" || systemInfo.CPUCores == 0:
			c.ctx.Platform.Report("system", dto.SourceDegraded, "incomplete system info (hostname/cpu missing)", nil)
		default:
			c.ctx.Platform.Healthy("system")
		}
		// Attach inline source_status flag (nil when healthy — response unchanged).
		systemInfo.SourceStatus = c.ctx.Platform.StatusFor("system")
	}

	// Publish event
	domain.Publish(c.ctx.Hub, constants.TopicSystemUpdate, systemInfo)
	logger.Debug("Published %s event", constants.TopicSystemUpdate.Name)
}

func (c *SystemCollector) collectSystemInfo() (*dto.SystemInfo, error) {
	info := &dto.SystemInfo{}

	// Get hostname
	hostname, err := os.Hostname()
	if err != nil {
		logger.Warning("Failed to get hostname: %v", err)
		info.Hostname = "unknown"
	} else {
		info.Hostname = hostname
	}

	// Load var.ini once per collection cycle and share across version fallback,
	// parity check speed, and boot/configuration health flags.
	varSection := c.loadVarIni()

	// Get Unraid version
	info.Version = c.getUnraidVersionFromVarIni(varSection)

	// Get Management Agent version
	info.AgentVersion = c.ctx.Version

	// Get uptime
	uptime, err := c.getUptime()
	if err != nil {
		logger.Warning("Failed to get uptime: %v", err)
	} else {
		info.Uptime = uptime
	}

	// Aggregate, per-core, and state breakdown usage share one snapshot and collection window.
	cpuPercent, perCoreUsage, cpuBreakdown, err := c.sampleCPU()
	if err != nil {
		logger.Warning("Failed to get CPU info: %v", err)
	} else {
		info.CPUUsage = cpuPercent
		info.CPUPerCore = perCoreUsage
		info.CPUBreakdown = cpuBreakdown
	}

	// Get CPU model and specs
	cpuModel, cpuCores, cpuThreads, cpuMHz := c.getCPUSpecs()
	info.CPUModel = cpuModel
	info.CPUCores = cpuCores
	info.CPUThreads = cpuThreads
	info.CPUMHz = cpuMHz

	// Get memory info
	memUsed, memTotal, memFree, memBuffers, memCached, err := c.getMemoryInfo()
	if err != nil {
		logger.Warning("Failed to get memory info: %v", err)
	} else {
		info.RAMUsed = memUsed
		info.RAMTotal = memTotal
		info.RAMFree = memFree
		info.RAMBuffers = memBuffers
		info.RAMCached = memCached
		if memTotal > 0 {
			info.RAMUsage = float64(memUsed) / float64(memTotal) * 100
		}
		info.RAMUsedMB = float64(memUsed) / (1024 * 1024)
		info.RAMTotalMB = float64(memTotal) / (1024 * 1024)
	}

	// Get swap info
	swapTotal, swapFree, err := c.getSwapInfo()
	if err != nil {
		logger.Warning("Failed to collect swap info: %v", err)
	} else {
		info.SwapTotal = swapTotal
		info.SwapFree = swapFree
		info.SwapUsed = swapTotal - swapFree
		if swapTotal > 0 {
			info.SwapUsage = float64(info.SwapUsed) / float64(swapTotal) * 100
		}
	}

	// Get swappiness kernel tunable
	info.Swappiness = c.getSwappiness()

	// Get server model and BIOS info
	serverModel, biosVersion, biosDate := c.getSystemHardwareInfo()
	info.ServerModel = serverModel
	info.BIOSVersion = biosVersion
	info.BIOSDate = biosDate

	// Stable identities of USB HID hwmon chips, keyed by lm-sensors chip name.
	chipDeviceIDs := hwmonChipDeviceIDs(c.sysfsRoot)

	// Get temperatures
	temperatures, err := c.getTemperatures()
	if err != nil {
		logger.Warning("Failed to get temperatures: %v", err)
	} else {
		populateSystemTemperatures(info, temperatures, chipDeviceIDs)
	}

	// Get fan speeds
	fans, err := c.getFans(chipDeviceIDs)
	if err != nil {
		logger.Debug("Failed to get fan speeds: %v", err)
	} else {
		info.Fans = fans
	}

	// Get virtualization features
	info.HVMEnabled = c.isHVMEnabled()
	info.IOMMUEnabled = c.isIOMMUEnabled()

	// Get additional system information
	info.OpenSSLVersion = c.getOpenSSLVersion()
	info.KernelVersion = c.getKernelVersion()
	info.ParityCheckSpeed = parityCheckSpeedFromVarIni(varSection)

	// Get boot and configuration health flags from var.ini
	populateBootConfigHealthFromVarIni(info, varSection)

	// Get CPU power consumption from Intel RAPL and merge per-package power/temp
	cpuPower, dramPower, pkgPower := c.getCPUPower()
	info.CPUPowerWatts = cpuPower
	info.DRAMPowerWatts = dramPower
	info.CPUPackages = mergeCPUPackages(pkgPower, c.extractCPUPackageTemps(temperatures))

	// Get CPU power state (scaling governor)
	info.CPUPowerState = c.getCPUPowerState()

	// Set timestamp
	info.Timestamp = time.Now()

	return info, nil
}

func (c *SystemCollector) getUptime() (int64, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}

	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("invalid uptime format")
	}

	uptime, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, err
	}

	return int64(uptime), nil
}

// cpuCounters follows the first eight /proc/stat fields. Guest counters are
// already included in user/nice and must not be counted again.
type cpuCounters [8]uint64

func (c cpuCounters) total() uint64 {
	var total uint64
	for _, value := range c {
		total += value
	}
	return total
}

func (c cpuCounters) idle() uint64 { return c[3] + c[4] }

type systemCPUSnapshot struct {
	aggregate      cpuCounters
	aggregateGuest uint64
	cores          map[string]cpuCounters
}

func parseCPUSnapshot(r io.Reader) (systemCPUSnapshot, error) {
	snapshot := systemCPUSnapshot{cores: make(map[string]cpuCounters)}
	foundAggregate := false
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if name != "cpu" {
			suffix, ok := strings.CutPrefix(name, "cpu")
			if !ok || suffix == "" || strings.ContainsFunc(suffix, func(r rune) bool { return r < '0' || r > '9' }) {
				continue
			}
		}
		if len(fields) < 9 {
			return systemCPUSnapshot{}, fmt.Errorf("invalid %s stat: need eight counters", name)
		}
		var counters cpuCounters
		for i := range counters {
			value, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil {
				return systemCPUSnapshot{}, fmt.Errorf("parse %s counter %d: %w", name, i, err)
			}
			counters[i] = value
		}
		if name == "cpu" {
			snapshot.aggregate = counters
			if len(fields) >= 10 {
				guest, err := strconv.ParseUint(fields[9], 10, 64)
				if err != nil {
					return systemCPUSnapshot{}, fmt.Errorf("parse %s guest counter: %w", name, err)
				}
				snapshot.aggregateGuest = guest
			}
			foundAggregate = true
		} else {
			snapshot.cores[name] = counters
		}
	}
	// The intr line after the CPU lines can exceed the scanner limit on large hosts.
	if err := scanner.Err(); err != nil && (!foundAggregate || !errors.Is(err, bufio.ErrTooLong)) {
		return systemCPUSnapshot{}, fmt.Errorf("scan CPU stats: %w", err)
	}
	if !foundAggregate {
		return systemCPUSnapshot{}, fmt.Errorf("aggregate cpu line not found in /proc/stat")
	}
	return snapshot, nil
}

type cpuDeltaStatus uint8

const (
	cpuDeltaValid cpuDeltaStatus = iota
	cpuDeltaZero
	cpuDeltaReset
)

func clampPercent(v float64) float64 {
	return math.Max(0, math.Min(100, v))
}

func cpuUsageDelta(previous, current cpuCounters) (float64, cpuDeltaStatus) {
	usage, _, status := cpuBreakdownDelta(previous, current, 0, 0)
	return usage, status
}

func cpuBreakdownDelta(previous, current cpuCounters, prevGuest, currGuest uint64) (float64, *dto.CPUBreakdown, cpuDeltaStatus) {
	status := cpuDeltaValid
	switch {
	case current.total() < previous.total():
		previous = cpuCounters{}
		prevGuest = 0
		status = cpuDeltaReset
	case current.total() == previous.total():
		return 0, nil, cpuDeltaZero
	}
	var delta cpuCounters
	for i := range delta {
		// Linux iowait can decrease independently; never underflow a field.
		if current[i] >= previous[i] {
			delta[i] = current[i] - previous[i]
		}
	}
	total := delta.total()
	if total == 0 {
		return 0, nil, cpuDeltaZero
	}
	var deltaGuest uint64
	if currGuest >= prevGuest {
		deltaGuest = currGuest - prevGuest
	}
	totalF := float64(total)
	busy := totalF - float64(delta.idle())
	usage := clampPercent(busy / totalF * 100)
	breakdown := &dto.CPUBreakdown{
		User:    clampPercent(float64(delta[0]) / totalF * 100),
		Nice:    clampPercent(float64(delta[1]) / totalF * 100),
		System:  clampPercent(float64(delta[2]) / totalF * 100),
		Idle:    clampPercent(float64(delta[3]) / totalF * 100),
		IOWait:  clampPercent(float64(delta[4]) / totalF * 100),
		IRQ:     clampPercent(float64(delta[5]) / totalF * 100),
		SoftIRQ: clampPercent(float64(delta[6]) / totalF * 100),
		Steal:   clampPercent(float64(delta[7]) / totalF * 100),
		Guest:   clampPercent(float64(deltaGuest) / totalF * 100),
	}
	return usage, breakdown, status
}

func cloneCPUBreakdown(b *dto.CPUBreakdown) *dto.CPUBreakdown {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

// sampleCPU reads /proc/stat once and computes aggregate usage, per-core usage,
// and the per-state CPU breakdown over the same window. It retains the complete
// baseline on read/parse failure or an aggregate zero delta. Returned maps and
// breakdown pointers are copies so published DTOs cannot mutate history.
func (c *SystemCollector) sampleCPU() (float64, map[string]float64, *dto.CPUBreakdown, error) {
	c.cpuMu.Lock()
	defer c.cpuMu.Unlock()

	file, err := c.openCPUStat()
	if err != nil {
		return 0, nil, nil, fmt.Errorf("open CPU stats: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing CPU stat file: %v", err)
		}
	}()
	snapshot, err := parseCPUSnapshot(file)
	if err != nil {
		return 0, nil, nil, err
	}
	usage, breakdown, status := cpuBreakdownDelta(
		c.prevCPU.aggregate,
		snapshot.aggregate,
		c.prevCPU.aggregateGuest,
		snapshot.aggregateGuest,
	)
	if status == cpuDeltaZero {
		return c.lastCPUUsage, maps.Clone(c.lastCPUPerCore), cloneCPUBreakdown(c.lastCPUBreakdown), nil
	}
	perCore := make(map[string]float64, len(snapshot.cores))
	for name, counters := range snapshot.cores {
		value, coreStatus := cpuUsageDelta(c.prevCPU.cores[name], counters)
		if coreStatus == cpuDeltaZero {
			value = c.lastCPUPerCore[name]
			snapshot.cores[name] = c.prevCPU.cores[name]
		}
		perCore[name] = value
	}
	c.prevCPU = snapshot
	c.lastCPUUsage = usage
	c.lastCPUPerCore = perCore
	c.lastCPUBreakdown = breakdown
	return usage, maps.Clone(perCore), cloneCPUBreakdown(breakdown), nil
}

func (c *SystemCollector) getMemoryInfo() (uint64, uint64, uint64, uint64, uint64, error) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing meminfo file: %v", err)
		}
	}()

	var memTotal, memFree, memBuffers, memCached uint64

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		key := strings.TrimSuffix(fields[0], ":")
		value, _ := strconv.ParseUint(fields[1], 10, 64)
		value *= 1024 // Convert from KB to bytes

		switch key {
		case "MemTotal":
			memTotal = value
		case "MemFree":
			memFree = value
		case "Buffers":
			memBuffers = value
		case "Cached":
			memCached = value
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, 0, 0, 0, 0, err
	}

	// Calculate used memory (excluding buffers and cache)
	memUsed := memTotal - memFree - memBuffers - memCached
	// Calculate actual free (including buffers and cache)
	memActualFree := memFree + memBuffers + memCached

	return memUsed, memTotal, memActualFree, memBuffers, memCached, nil
}

// getSwapInfo reads swap totals from /proc/meminfo.
// It returns the total and free swap in bytes. A system with no swap configured
// reports SwapTotal=0, which is valid and not an error.
func (c *SystemCollector) getSwapInfo() (swapTotal, swapFree uint64, err error) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if cerr := file.Close(); cerr != nil {
			logger.Debug("Error closing meminfo file: %v", cerr)
		}
	}()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}

		key := strings.TrimSuffix(fields[0], ":")
		value, perr := strconv.ParseUint(fields[1], 10, 64)
		if perr != nil {
			continue
		}
		value *= 1024 // Convert from KB to bytes

		switch key {
		case "SwapTotal":
			swapTotal = value
		case "SwapFree":
			swapFree = value
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}

	return swapTotal, swapFree, nil
}

// getSwappiness reads the kernel vm.swappiness tunable from /proc/sys/vm/swappiness.
// It returns -1 when the value is unavailable (e.g. not running on Linux).
func (c *SystemCollector) getSwappiness() int {
	data, err := os.ReadFile("/proc/sys/vm/swappiness")
	if err != nil {
		logger.Debug("Failed to read swappiness: %v", err)
		return -1
	}

	value, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		logger.Debug("Failed to parse swappiness %q: %v", string(data), err)
		return -1
	}

	return value
}

func (c *SystemCollector) getTemperatures() (map[string]float64, error) {
	// Try using sensors command first
	// stdout only: stderr ("ERROR: Can't get value of subfeature ...") would
	// interleave with the readings and corrupt the parse.
	output, err := lib.ExecCommandStdout("sensors", "-u")
	if err == nil {
		temperatures := c.parseSensorsOutput(output)
		if len(temperatures) > 0 {
			return temperatures, nil
		}
	}

	// Fallback: try reading from /sys/class/hwmon
	temperatures, err := c.readHwmonTemperatures()
	if err != nil {
		return nil, err
	}

	return temperatures, nil
}

// populateSystemTemperatures keeps CPU and motherboard classification unchanged.
func populateSystemTemperatures(info *dto.SystemInfo, temperatures map[string]float64, chipDeviceIDs map[string]string) {
	// Build full temperature readings list and extract CPU/MB temps
	tempReadings := make([]dto.TemperatureReading, 0, len(temperatures))

	// AMD k10temp exposes Tdie only when Tctl carries a cooling offset (e.g. +20 C on
	// Ryzen 1x00X, +27 C on Threadripper 1950X). Tdie is then the real die temperature,
	// so Tctl must not be reported as the CPU temperature.
	hasTdie := false
	for name, temp := range temperatures {
		if lib.IsPlausibleTempC(temp) && strings.Contains(strings.ToLower(name), "tdie") {
			hasTdie = true
			break
		}
	}

	for name, temp := range temperatures {
		if !lib.IsPlausibleTempC(temp) {
			continue
		}

		nameLower := strings.ToLower(name)

		// Classify sensor type
		sensorType := "other"
		source := ""
		if parts := strings.SplitN(name, "_", 2); len(parts) > 0 {
			source = parts[0]
		}

		// Intel coretemp ("Core N", "Package id N"), Nuvoton SuperIO ("CPUTIN") and
		// AMD k10temp ("Tctl", "Tdie", "TccdN").
		if strings.Contains(nameLower, "core") || strings.Contains(nameLower, "package") || strings.Contains(nameLower, "cputin") ||
			strings.Contains(nameLower, "tctl") || strings.Contains(nameLower, "tdie") || strings.Contains(nameLower, "tccd") {
			sensorType = "cpu"
			offsetTctl := hasTdie && strings.Contains(nameLower, "tctl")
			if !offsetTctl && (info.CPUTemp == 0 || temp > info.CPUTemp) {
				info.CPUTemp = temp
			}
		} else if strings.Contains(nameLower, "mb_temp") {
			sensorType = "motherboard"
			if info.MotherboardTemp == nil || temp > *info.MotherboardTemp {
				info.MotherboardTemp = new(temp)
			}
		} else if strings.Contains(nameLower, "pch") || strings.Contains(nameLower, "chipset") {
			sensorType = "chipset"
		}

		tempReadings = append(tempReadings, dto.TemperatureReading{
			Name:       name,
			Value:      temp,
			SensorType: sensorType,
			Source:     source,
			DeviceID:   chipDeviceIDs[source],
		})
	}
	info.Temperatures = tempReadings
}

func (c *SystemCollector) parseSensorsOutput(output string) map[string]float64 {
	temperatures := make(map[string]float64)
	lines := strings.Split(output, "\n")

	var currentChip string
	var currentLabel string
	for _, line := range lines {
		originalLine := line
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// New chip/adapter
		if !strings.Contains(line, ":") && !strings.HasPrefix(originalLine, " ") {
			currentChip = line
			currentLabel = ""
			continue
		}

		// Sensor label (e.g., "MB Temp:", "Core 0:", "SYSTIN:")
		// These are lines that end with ":" and are not indented with spaces
		if strings.HasSuffix(line, ":") && !strings.HasPrefix(originalLine, " ") && !strings.Contains(line, "_") {
			currentLabel = strings.TrimSuffix(line, ":")
			continue
		}

		// Temperature input line (indented with spaces). Only tempN_input: voltage (inN), current
		// (currN), power (powerN) and fan inputs share the _input suffix but are not temperatures.
		if strings.Contains(line, "_input:") && currentChip != "" {
			parts := strings.Split(line, ":")
			if len(parts) == 2 {
				key := strings.TrimSpace(parts[0])
				if !strings.HasPrefix(key, "temp") {
					continue
				}
				valueStr := strings.TrimSpace(parts[1])
				if value, err := strconv.ParseFloat(valueStr, 64); err == nil {
					if !c.acceptTemperature(currentChip+"/"+key, currentLabel, value) {
						continue
					}
					// Create a friendly name using label if available, otherwise use key
					var name string
					if currentLabel != "" {
						name = fmt.Sprintf("%s_%s_%s", currentChip, currentLabel, key)
					} else {
						name = fmt.Sprintf("%s_%s", currentChip, key)
					}
					name = strings.ReplaceAll(name, " ", "_")
					// sensors -u already outputs in degrees, no need to divide
					temperatures[name] = value
				}
			}
		}
	}

	return temperatures
}

func (c *SystemCollector) readHwmonTemperatures() (map[string]float64, error) {
	temperatures := make(map[string]float64)

	// Read from /sys/class/hwmon/hwmon*/temp*_input
	for i := range 10 {
		for j := 1; j < 20; j++ {
			path := filepath.Join(c.sysfsRoot, "class", "hwmon", fmt.Sprintf("hwmon%d/temp%d_input", i, j))
			// #nosec G304 -- path is constructed from /sys/class/hwmon using bounded numeric indices.
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}

			value, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
			if err != nil {
				continue
			}

			// Try to get label
			labelPath := filepath.Join(c.sysfsRoot, "class", "hwmon", fmt.Sprintf("hwmon%d/temp%d_label", i, j))
			// #nosec G304 -- labelPath is constructed from /sys/class/hwmon using bounded numeric indices.
			labelData, err := os.ReadFile(labelPath)
			label := fmt.Sprintf("hwmon%d_temp%d", i, j)
			if err == nil {
				label = strings.TrimSpace(string(labelData))
			}

			value /= 1000.0 // Convert from millidegrees
			if c.acceptTemperature(path, label, value) {
				temperatures[label] = value
			}
		}
	}

	if len(temperatures) == 0 {
		return nil, fmt.Errorf("no temperature sensors found")
	}

	return temperatures, nil
}

func (c *SystemCollector) getFans(chipDeviceIDs map[string]string) ([]dto.FanInfo, error) {
	// Try using sensors command first
	// stdout only: stderr ("ERROR: Can't get value of subfeature ...") would
	// interleave with the readings and corrupt the parse.
	output, err := lib.ExecCommandStdout("sensors", "-u")
	if err == nil {
		if fans := c.parseFanSpeeds(output, chipDeviceIDs); len(fans) > 0 || len(parseSensorsFanReadings(output)) > 0 {
			// Filtered channels are present, not missing: do not retry them
			// through sysfs and change their published names.
			return fans, nil
		}
	}

	// If no fans found, try fallback
	fanMap, err := c.readHwmonFanSpeeds()
	if err != nil {
		return nil, err
	}

	// Convert map to slice
	fans := make([]dto.FanInfo, 0, len(fanMap))
	for _, fan := range fanMap {
		fans = append(fans, fan)
	}

	return fans, nil
}

// sensorsFanReading is one fanN_input value from `sensors -u`.
type sensorsFanReading struct {
	chip    string  // lm-sensors chip name, e.g. "nct6798-isa-0290"
	label   string  // fan channel, e.g. "fan1"
	feature string  // the channel's lm-sensors label, e.g. "CPU Fan"; "" if none
	value   float64 // raw fanN_input value, checked with plausibleFanRPM
}

// parseFanSpeeds parses fan inputs from `sensors -u` output.
//
// Fans are named "<chip model>_<fanN>" (e.g. "it8721-isa-0290" + "fan1_input"
// -> "it8721_fan1"). When several chips in the output share a chip model (two
// identical USB fan controllers, for example), every fan of those chips is
// named "<chip model>-<suffix>_<fanN>" instead so none overwrites another; the
// suffix is the chip's stable device ID when it has one (see
// hwmonChipDeviceIDs), otherwise the rest of the chip name.
func (c *SystemCollector) parseFanSpeeds(output string, chipDeviceIDs map[string]string) []dto.FanInfo {
	c.releaseExpiredFans()
	readings := parseSensorsFanReadings(output)
	if len(readings) == 0 {
		return nil
	}

	// Distinct chips (with at least one fan) per chip model.
	chipsByModel := make(map[string][]string)
	for _, r := range readings {
		model := chipModel(r.chip)
		if !slices.Contains(chipsByModel[model], r.chip) {
			chipsByModel[model] = append(chipsByModel[model], r.chip)
		}
	}

	// Name prefix per chip.
	prefixes := make(map[string]string)
	for model, chips := range chipsByModel {
		if len(chips) == 1 {
			prefixes[chips[0]] = model
			continue
		}
		// Device IDs are only usable as a suffix if they tell the chips apart.
		idCount := make(map[string]int)
		for _, chip := range chips {
			if id := chipDeviceIDs[chip]; id != "" {
				idCount[id]++
			}
		}
		for _, chip := range chips {
			if id := chipDeviceIDs[chip]; id != "" && idCount[id] == 1 {
				prefixes[chip] = model + "-" + id
			} else {
				prefixes[chip] = chip
			}
		}
	}

	fans := make([]dto.FanInfo, 0, len(readings))
	index := make(map[string]int, len(readings))
	identities := hwmonFanIdentities(c.sysfsRoot)
	gpuChips := hwmonChipGPUs(c.sysfsRoot)
	for _, r := range readings {
		name := prefixes[r.chip] + "_" + r.label
		// Filter after naming, so a dropped reading does not change the
		// names of the chip's other fans.
		identity := identities[r.chip]
		if identity == "" {
			// A unique chip model can still be matched when its bus does
			// not expose a recognised lm-sensors address in sysfs.
			if len(chipsByModel[chipModel(r.chip)]) == 1 {
				identity = identities[chipModel(r.chip)]
			}
		}
		if identity == "" {
			if id := chipDeviceIDs[r.chip]; id != "" {
				identity = chipModel(r.chip) + "/" + id
			} else {
				identity = r.chip
			}
		}
		if !c.acceptFan(identity+"/"+r.label, r.value) {
			continue
		}
		info := dto.FanInfo{
			Name:     name,
			RPM:      int(math.Round(r.value)),
			Source:   r.chip,
			DeviceID: chipDeviceIDs[r.chip],
			Label:    r.feature,
		}
		if pciID := gpuChips[r.chip]; pciID != "" {
			info.Role = dto.FanRoleGPU
			info.PCIID = pciID
		}
		if i, ok := index[info.Name]; ok {
			// Same chip and channel listed twice: keep the latest value.
			fans[i] = info
			continue
		}
		index[info.Name] = len(fans)
		fans = append(fans, info)
	}

	return fans
}

// parseSensorsFanReadings extracts every fanN_input value from `sensors -u`
// output, in output order, with the label of the feature it belongs to.
// `sensors -u` prints each feature's label on its own line ending in ":"
// ("Coolant Flow (rpm):"), followed by its subfeatures ("fan8_input: 742.000").
func parseSensorsFanReadings(output string) []sensorsFanReading {
	var readings []sensorsFanReading
	lines := strings.Split(output, "\n")

	var currentChip, currentFeature string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// New chip/adapter
		if !strings.Contains(line, ":") && !strings.HasPrefix(line, " ") {
			currentChip = line
			currentFeature = ""
			continue
		}

		// Feature label line
		if label, ok := strings.CutSuffix(line, ":"); ok {
			currentFeature = strings.TrimSpace(label)
			continue
		}

		// A feature's label belongs to its first input only.
		feature := currentFeature
		if strings.Contains(line, "_input:") {
			currentFeature = ""
		}

		// Fan input line
		if strings.Contains(line, "fan") && strings.Contains(line, "_input:") && currentChip != "" {
			parts := strings.Split(line, ":")
			if len(parts) == 2 {
				key := strings.TrimSpace(parts[0])
				valueStr := strings.TrimSpace(parts[1])
				if floatVal, err := strconv.ParseFloat(valueStr, 64); err == nil {
					channel := strings.TrimSuffix(key, "_input")
					if feature == channel {
						// Unlabelled channel: sensors prints its name ("fan1:").
						feature = ""
					}
					readings = append(readings, sensorsFanReading{
						chip:    currentChip,
						label:   channel,
						feature: feature,
						value:   floatVal,
					})
				}
			}
		}
	}

	return readings
}

// chipModel returns the chip model part of an lm-sensors chip name
// (everything before the first "-"), e.g. "octo-hid-3-13" -> "octo".
func chipModel(chip string) string {
	model, _, _ := strings.Cut(chip, "-")
	return model
}

// readHwmonFanSpeeds reads fan inputs from sysfs, keyed by fan name. A fan on
// a display-class PCI device gets a GPU-derived name and GPU metadata.
func (c *SystemCollector) readHwmonFanSpeeds() (map[string]dto.FanInfo, error) {
	c.releaseExpiredFans()
	fanSpeeds := make(map[string]dto.FanInfo)
	hwmonDir := filepath.Join(c.sysfsRoot, "class", "hwmon")

	// Read from <sysfs>/class/hwmon/hwmon*/fan*_input
	for i := range 10 {
		chipDir := filepath.Join(hwmonDir, fmt.Sprintf("hwmon%d", i))
		gpuPCIID := ""
		if kind, pciID := lib.ResolveHwmonDisplayDevice(chipDir); kind == lib.HwmonDeviceDisplay {
			gpuPCIID = pciID
		}
		for j := 1; j < 20; j++ {
			path := filepath.Join(chipDir, fmt.Sprintf("fan%d_input", j))
			// #nosec G304 -- path is constructed from the hwmon class directory using bounded numeric indices.
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}

			value, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				continue
			}
			// Skip unpopulated channels — hwmon lists every slot on the chip,
			// including ones with no fan connected (always read 0 RPM).
			if value == 0 {
				continue
			}

			// Try to get label
			labelPath := filepath.Join(chipDir, fmt.Sprintf("fan%d_label", j))
			// #nosec G304 -- labelPath is constructed from the hwmon class directory using bounded numeric indices.
			labelData, err := os.ReadFile(labelPath)
			label := fmt.Sprintf("Fan %d", j)
			if err == nil {
				label = strings.TrimSpace(string(labelData))
			}
			fan := dto.FanInfo{Name: label, RPM: value}
			if gpuPCIID != "" {
				// labelData is empty when the channel has no label.
				gpuLabel := strings.TrimSpace(string(labelData))
				fan.Name = lib.GPUFanName(lib.GPUName(gpuPCIID), gpuLabel, j, len(lib.HwmonFanChannels(chipDir)))
				fan.Role = dto.FanRoleGPU
				fan.PCIID = gpuPCIID
			}

			_, identity := hwmonFanIdentity(chipDir, c.sysfsRoot)
			key := fmt.Sprintf("%s/fan%d", identity, j)
			if !c.acceptFan(key, float64(value)) {
				continue
			}
			fanSpeeds[fan.Name] = fan
		}
	}

	if len(fanSpeeds) == 0 {
		return nil, fmt.Errorf("no fan sensors found")
	}

	return fanSpeeds, nil
}

// getCPUSpecs reads CPU model, cores, threads, and frequency from /proc/cpuinfo
func (c *SystemCollector) getCPUSpecs() (string, int, int, float64) {
	file, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "Unknown", 0, 0, 0.0
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing cpuinfo file: %v", err)
		}
	}()

	var cpuModel string
	var cpuMHz float64
	// Track unique core IDs per physical socket to get true physical core count
	// Key: "physical_id:core_id", used to count unique physical cores
	coreIDs := make(map[string]bool)
	var currentPhysicalID string
	processors := 0

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])

		switch key {
		case "model name":
			if cpuModel == "" {
				cpuModel = value
			}
		case "cpu MHz":
			if mhz, err := strconv.ParseFloat(value, 64); err == nil && cpuMHz == 0 {
				cpuMHz = mhz
			}
		case "physical id":
			currentPhysicalID = value
		case "core id":
			// Track unique physical cores using "physical_id:core_id" combination
			coreKey := currentPhysicalID + ":" + value
			coreIDs[coreKey] = true
		case "processor":
			processors++
		}
	}

	cpuCores := len(coreIDs)
	if cpuCores == 0 {
		cpuCores = 1 // Fallback to at least 1 core
	}

	return cpuModel, cpuCores, processors, cpuMHz
}

// getSystemHardwareInfo uses dmidecode to get server model and BIOS info
func (c *SystemCollector) getSystemHardwareInfo() (string, string, string) {
	var serverModel, biosVersion, biosDate string

	// Get system product name (server model)
	if output, err := lib.ExecCommandOutput("dmidecode", "-s", "system-product-name"); err == nil {
		serverModel = strings.TrimSpace(output)
	}

	// Get BIOS version
	if output, err := lib.ExecCommandOutput("dmidecode", "-s", "bios-version"); err == nil {
		biosVersion = strings.TrimSpace(output)
	}

	// Get BIOS release date
	if output, err := lib.ExecCommandOutput("dmidecode", "-s", "bios-release-date"); err == nil {
		biosDate = strings.TrimSpace(output)
	}

	return serverModel, biosVersion, biosDate
}

// isHVMEnabled checks if hardware virtualization (HVM) is enabled
// Checks for vmx (Intel) or svm (AMD) flags in /proc/cpuinfo
func (c *SystemCollector) isHVMEnabled() bool {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}

	content := string(data)
	// Check for Intel VT-x (vmx) or AMD-V (svm)
	return strings.Contains(content, " vmx ") || strings.Contains(content, " svm ")
}

// isIOMMUEnabled checks if IOMMU is enabled
// Checks kernel command line and /sys/class/iommu/
func (c *SystemCollector) isIOMMUEnabled() bool {
	// Check kernel command line for IOMMU parameters
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err == nil {
		content := string(cmdline)
		if strings.Contains(content, "intel_iommu=on") || strings.Contains(content, "amd_iommu=on") {
			return true
		}
	}

	// Check if /sys/class/iommu/ exists and has entries
	entries, err := os.ReadDir("/sys/class/iommu")
	if err == nil && len(entries) > 0 {
		return true
	}

	return false
}

// getOpenSSLVersion gets the OpenSSL version
func (c *SystemCollector) getOpenSSLVersion() string {
	output, err := lib.ExecCommandOutput("openssl", "version")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(output)
}

// getKernelVersion gets the kernel version
func (c *SystemCollector) getKernelVersion() string {
	output, err := lib.ExecCommandOutput("uname", "-r")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(output)
}

// loadVarIni loads and parses var.ini once, returning its default section or
// nil when the file is missing or unreadable.
func (c *SystemCollector) loadVarIni() *ini.Section {
	cfg, err := ini.Load(c.varIniPath())
	if err != nil {
		logger.Debug("System: Failed to load %s: %v", c.varIniPath(), err)
		return nil
	}
	return cfg.Section("")
}

// getUnraidVersionFromVarIni gets the Unraid OS version from /etc/unraid-version
// or falls back to the already-parsed var.ini section.
func (c *SystemCollector) getUnraidVersionFromVarIni(section *ini.Section) string {
	// Try reading from /etc/unraid-version first
	data, err := os.ReadFile("/etc/unraid-version")
	if err == nil {
		content := strings.TrimSpace(string(data))
		// The file contains version="7.2.0" format
		if after, ok := strings.CutPrefix(content, "version="); ok {
			version := after
			version = strings.Trim(version, "\"")
			return version
		}
		// If it's just the version number without the prefix
		return content
	}

	// Fallback: read from parsed var.ini
	if section != nil && section.HasKey("version") {
		return strings.TrimSpace(strings.Trim(section.Key("version").String(), `"`))
	}

	// If all else fails, return empty string
	return ""
}

// parityCheckSpeedFromVarIni extracts the parity check speed from the parsed var.ini section.
func parityCheckSpeedFromVarIni(section *ini.Section) string {
	if section == nil || !section.HasKey("sbSynced") {
		return ""
	}
	value := strings.Trim(section.Key("sbSynced").String(), `"`)
	if strings.Contains(value, "MB/s") {
		return value
	}
	return ""
}

// populateBootConfigHealthFromVarIni parses boot and configuration health flags from var.ini.
// Pointer fields remain nil when var.ini is missing/unreadable or keys are absent/empty,
// so absent runtime state never fabricates a false config_valid=false alarm.
func populateBootConfigHealthFromVarIni(info *dto.SystemInfo, section *ini.Section) {
	if section == nil {
		return
	}

	if section.HasKey("safeMode") {
		if val, ok := parseVarIniBool(section.Key("safeMode").String()); ok {
			info.SafeMode = new(val)
		}
	}
	if section.HasKey("startMode") {
		info.StartMode = strings.TrimSpace(strings.Trim(section.Key("startMode").String(), `"`))
	}
	if section.HasKey("configError") {
		info.ConfigError = strings.TrimSpace(strings.Trim(section.Key("configError").String(), `"`))
	}
	// emhttpd reports "yes" or the reason the configuration is invalid (such as "error",
	// "invalid", "ineligible", "nokeyserver" or "withdrawn"), not a yes/no flag.
	if raw := strings.TrimSpace(strings.Trim(section.Key("configValid").String(), `"`)); raw != "" {
		valid := strings.EqualFold(raw, "yes")
		info.ConfigValid = new(valid)
		if !valid && info.ConfigError == "" {
			info.ConfigError = raw
		}
	}
}

func parseVarIniBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(strings.Trim(raw, `"`))) {
	case "yes", "true", "1":
		return true, true
	case "no", "false", "0":
		return false, true
	default:
		return false, false
	}
}

var packageIDTempRe = regexp.MustCompile(`(?i)package[_\s]+id[_\s]+(\d+)`)

// readRAPLReading reads current RAPL energy counters, respecting c.sysfsRoot and
// c.now when overridden in tests.
func (c *SystemCollector) readRAPLReading() *lib.RAPLReading {
	var reading *lib.RAPLReading
	if c.sysfsRoot != "" && c.sysfsRoot != defaultSysfsRoot {
		reading = lib.ReadRAPLEnergyAt(filepath.Join(c.sysfsRoot, "class", "powercap"))
	} else {
		reading = lib.ReadRAPLEnergy()
	}
	if reading != nil && c.now != nil {
		reading.Time = c.now()
	}
	return reading
}

// getCPUPower reads CPU power consumption from Intel RAPL (Running Average Power Limit).
// It requires two consecutive readings to calculate power in watts.
// Returns nil pointers if RAPL is not available or on the first collection cycle.
func (c *SystemCollector) getCPUPower() (cpuPower *float64, dramPower *float64, pkgPower []lib.RAPLPackagePower) {
	currRAPL := c.readRAPLReading()
	if currRAPL == nil {
		c.prevRAPL = nil
		return nil, nil, nil
	}

	// Calculate power from delta between previous and current readings
	power := lib.CalculateRAPLPower(c.prevRAPL, currRAPL)

	// Store current reading for next cycle
	c.prevRAPL = currRAPL

	if power == nil {
		// First reading — no delta available yet
		logger.Debug("RAPL: first reading captured, power will be available on next collection")
		return nil, nil, nil
	}

	cpu := power.PackageWatts
	logger.Debug("CPU Power: %.2f W, DRAM Power: %.2f W", power.PackageWatts, power.DRAMWatts)

	// Only expose DRAM watts when DRAM zones actually exist.
	// Otherwise keep it nil rather than reporting a misleading 0.
	var dram *float64
	if len(currRAPL.DRAM) > 0 {
		d := power.DRAMWatts
		dram = &d
	}

	return &cpu, dram, power.Packages
}

// extractCPUPackageTemps extracts per-socket CPU package temperatures keyed by
// package ID from parsed temperature readings (sensors -u or hwmon) with a
// direct hwmon sysfs scan to distinguish multi-socket AMD k10temp chips.
func (c *SystemCollector) extractCPUPackageTemps(temperatures map[string]float64) map[int]float64 {
	// 1. Explicit "Package id N" entries from chip-prefixed CPU drivers (sensors -u).
	pkgTemps := make(map[int]float64)
	for name, temp := range temperatures {
		if !lib.IsPlausibleTempC(temp) {
			continue
		}
		chip, rest, ok := strings.Cut(name, "_")
		if !ok || !isCPUDriverPrefix(strings.ToLower(chip)) {
			continue
		}
		if matches := packageIDTempRe.FindStringSubmatch(rest); len(matches) == 2 {
			if id, err := strconv.Atoi(matches[1]); err == nil && id >= 0 {
				pkgTemps[id] = temp
			}
		}
	}
	if len(pkgTemps) > 0 {
		return c.mapDieTempsToPackages(pkgTemps)
	}

	// 2. Chip-prefixed AMD k10temp / zenpower entries from sensors -u.
	tdieByChip := make(map[string]float64)
	tctlByChip := make(map[string]float64)
	chipSet := make(map[string]struct{})
	for name, temp := range temperatures {
		if !lib.IsPlausibleTempC(temp) {
			continue
		}
		chip, rest, ok := strings.Cut(name, "_")
		if !ok {
			continue
		}
		chipLower := strings.ToLower(chip)
		if !strings.HasPrefix(chipLower, "k10temp") && !strings.HasPrefix(chipLower, "zenpower") {
			continue
		}
		restLower := strings.ToLower(rest)
		switch {
		case strings.Contains(restLower, "tdie"):
			tdieByChip[chip] = temp
			chipSet[chip] = struct{}{}
		case strings.Contains(restLower, "tctl"):
			tctlByChip[chip] = temp
			chipSet[chip] = struct{}{}
		}
	}
	if len(chipSet) > 0 {
		chips := make([]string, 0, len(chipSet))
		for chip := range chipSet {
			chips = append(chips, chip)
		}
		slices.Sort(chips)
		for idx, chip := range chips {
			if v, ok := tdieByChip[chip]; ok {
				pkgTemps[idx] = v
			} else if v, ok := tctlByChip[chip]; ok {
				pkgTemps[idx] = v
			}
		}
		return pkgTemps
	}

	// 3. Direct sysfs hwmon scan (authoritatively filters by CPU hwmon driver and
	// distinguishes multi-socket k10temp chips).
	hwmonTemps, hwmonScanned := c.readHwmonPackageTemps()
	if len(hwmonTemps) > 0 {
		return hwmonTemps
	}
	if hwmonScanned {
		return nil
	}

	// 4. Bare Package id N / Tdie / Tctl fallback only when sysfs hwmon is absent.
	for name, temp := range temperatures {
		if !lib.IsPlausibleTempC(temp) {
			continue
		}
		if matches := packageIDTempRe.FindStringSubmatch(name); len(matches) == 2 {
			if id, err := strconv.Atoi(matches[1]); err == nil && id >= 0 {
				pkgTemps[id] = temp
			}
		}
	}
	if len(pkgTemps) > 0 {
		return c.mapDieTempsToPackages(pkgTemps)
	}

	var hasTdie, hasTctl bool
	var tdieVal, tctlVal float64
	for name, temp := range temperatures {
		if !lib.IsPlausibleTempC(temp) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "tdie":
			hasTdie = true
			tdieVal = temp
		case "tctl":
			hasTctl = true
			tctlVal = temp
		}
	}
	if hasTdie {
		pkgTemps[0] = tdieVal
	} else if hasTctl {
		pkgTemps[0] = tctlVal
	}

	return pkgTemps
}

const maxHwmonAttrBytes = 4096

func readBoundedHwmonFile(path string) (string, bool) {
	data, err := lib.ReadBoundedRegularFile(path, maxHwmonAttrBytes)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

func isCPUHwmonDriver(chipLower string) bool {
	switch chipLower {
	case "coretemp", "k10temp", "zenpower", "fam15h_power", "amd_energy", "k8temp":
		return true
	default:
		return false
	}
}

func isCPUDriverPrefix(chipLower string) bool {
	base, _, _ := strings.Cut(chipLower, "-")
	return isCPUHwmonDriver(base)
}

func (c *SystemCollector) readHwmonPackageTemps() (map[int]float64, bool) {
	hwmonRoot := filepath.Join(c.sysfsRoot, "class", "hwmon")
	entries, err := os.ReadDir(hwmonRoot)
	if err != nil {
		return nil, false
	}

	type hwmonEntry struct {
		idx  int
		name string
	}
	var hwmonDirs []hwmonEntry
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), "hwmon")
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(suffix)
		if err != nil || idx < 0 {
			continue
		}
		hwmonDirs = append(hwmonDirs, hwmonEntry{idx: idx, name: entry.Name()})
	}
	slices.SortFunc(hwmonDirs, func(a, b hwmonEntry) int {
		return cmp.Compare(a.idx, b.idx)
	})

	explicitPkg := make(map[int]float64)
	var amdChipTemps []float64

	for _, hd := range hwmonDirs {
		chipDir := filepath.Join(hwmonRoot, hd.name)
		chipName, ok := readBoundedHwmonFile(filepath.Join(chipDir, "name"))
		chipLower := strings.ToLower(chipName)
		if !ok || !isCPUHwmonDriver(chipLower) {
			continue
		}
		isAMD := chipLower == "k10temp" || chipLower == "zenpower"

		var hasTdie, hasTctl bool
		var tdieVal, tctlVal float64

		for j := 1; j < 20; j++ {
			inputPath := filepath.Join(chipDir, fmt.Sprintf("temp%d_input", j))
			rawVal, ok := readBoundedHwmonFile(inputPath)
			if !ok {
				continue
			}
			milliC, err := strconv.ParseFloat(rawVal, 64)
			if err != nil {
				continue
			}
			tempC := milliC / 1000.0
			label, _ := readBoundedHwmonFile(filepath.Join(chipDir, fmt.Sprintf("temp%d_label", j)))
			if !c.acceptTemperature(inputPath, label, tempC) {
				continue
			}

			if matches := packageIDTempRe.FindStringSubmatch(label); len(matches) == 2 {
				if id, err := strconv.Atoi(matches[1]); err == nil && id >= 0 {
					explicitPkg[id] = tempC
				}
			}

			if isAMD {
				switch strings.ToLower(label) {
				case "tdie":
					hasTdie = true
					tdieVal = tempC
				case "tctl":
					hasTctl = true
					tctlVal = tempC
				}
			}
		}

		if isAMD {
			if hasTdie {
				amdChipTemps = append(amdChipTemps, tdieVal)
			} else if hasTctl {
				amdChipTemps = append(amdChipTemps, tctlVal)
			}
		}
	}

	if len(explicitPkg) > 0 {
		return c.mapDieTempsToPackages(explicitPkg), true
	}
	if len(amdChipTemps) > 0 {
		res := make(map[int]float64, len(amdChipTemps))
		for i, temp := range amdChipTemps {
			res[i] = temp
		}
		return res, true
	}
	return nil, true
}

// mapDieTempsToPackages converts coretemp "Package id N" temperatures to
// temperatures keyed by package, keeping the hottest die. The kernel numbers dies
// there, not packages, in package and die order. Temperatures are returned
// unchanged when the topology is unknown or does not contain every die.
func (c *SystemCollector) mapDieTempsToPackages(temps map[int]float64) map[int]float64 {
	type die struct{ pkg, id int }
	seen := make(map[die]bool)
	dirs, _ := filepath.Glob(filepath.Join(c.sysfsRoot, "devices", "system", "cpu", "cpu[0-9]*", "topology"))
	for _, dir := range dirs {
		pkg, pkgErr := strconv.Atoi(readSysfsValue(filepath.Join(dir, "physical_package_id")))
		id, dieErr := strconv.Atoi(readSysfsValue(filepath.Join(dir, "die_id")))
		if pkgErr == nil && dieErr == nil {
			seen[die{pkg, id}] = true
		}
	}
	dies := slices.SortedFunc(maps.Keys(seen), func(a, b die) int {
		return cmp.Or(cmp.Compare(a.pkg, b.pkg), cmp.Compare(a.id, b.id))
	})
	result := make(map[int]float64)
	for n, temp := range temps {
		if n >= len(dies) {
			return temps
		}
		pkg := dies[n].pkg
		if hottest, ok := result[pkg]; !ok || temp > hottest {
			result[pkg] = temp
		}
	}
	return result
}

// mergeCPUPackages combines per-socket RAPL power deltas and package temperatures
// by package ID, returning a deterministic slice sorted ascending by ID.
func mergeCPUPackages(raplPkgs []lib.RAPLPackagePower, pkgTemps map[int]float64) []dto.CPUPackageInfo {
	if len(raplPkgs) == 0 && len(pkgTemps) == 0 {
		return nil
	}

	byID := make(map[int]dto.CPUPackageInfo, max(len(raplPkgs), len(pkgTemps)))
	for _, p := range raplPkgs {
		name := p.Name
		if name == "" {
			name = fmt.Sprintf("package-%d", p.ID)
		}
		watts := p.Watts
		byID[p.ID] = dto.CPUPackageInfo{
			ID:         p.ID,
			Name:       name,
			PowerWatts: &watts,
		}
	}

	for id, temp := range pkgTemps {
		t := temp
		if existing, ok := byID[id]; ok {
			existing.TempCelsius = &t
			byID[id] = existing
		} else {
			byID[id] = dto.CPUPackageInfo{
				ID:          id,
				Name:        fmt.Sprintf("package-%d", id),
				TempCelsius: &t,
			}
		}
	}

	result := make([]dto.CPUPackageInfo, 0, len(byID))
	for _, pkg := range byID {
		result = append(result, pkg)
	}
	slices.SortFunc(result, func(a, b dto.CPUPackageInfo) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return result
}

// getCPUPowerState reads the current CPU scaling governor configuration.
func (c *SystemCollector) getCPUPowerState() *dto.CPUPowerState {
	gov, err := lib.ReadCPUGovernor()
	if err != nil {
		logger.Debug("CPU governor not available: %v", err)
		return nil
	}

	state := &dto.CPUPowerState{
		Governor: gov,
		Driver:   lib.ReadCPUFreqDriver(),
	}

	if available, err := lib.ReadAvailableGovernors(); err == nil {
		state.AvailableGovernors = available
	}

	state.MinFreqMHz, state.MaxFreqMHz, state.CurrentFreqMHz = lib.ReadCPUFreqLimits()

	return state
}
