package collectors

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	maxBootVarIniBytes    int64  = 1 << 20 // 1 MiB
	maxBootSizeDefaultMiB uint64 = math.MaxUint64 / (1024 * 1024)

	// GPT partition type GUIDs relevant to Unraid 7.3+ internal boot layouts.
	gptEFISystemPartitionGUID = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	gptSolarisZFSGUID         = "6a898cc3-1dd2-11b2-99a6-080020736631"
	gptFreeBSDZFSGUID         = "516e7cba-6ecf-11d6-8ff8-00022d09712b"
)

// BootInfoOptions configures a BootInfoProvider.
type BootInfoOptions struct {
	VarIniPath  string
	DevsIniPath string
	DetectBoot  func() *dto.BootInfo
	RunLSBLK    func(ctx context.Context) (string, error)
	Now         func() time.Time
}

// BootInfoProvider gathers read-only boot device state, Unraid 7.3+
// internal-boot eligibility flags from var.ini, flash-with-internal-boot-setup
// detection, and non-USB assignable candidate drive warnings.
type BootInfoProvider struct {
	varIniPath  string
	devsIniPath string
	detectBoot  func() *dto.BootInfo
	runLSBLK    func(ctx context.Context) (string, error)
	now         func() time.Time
}

// NewBootInfoProvider creates an on-demand provider for read-only system boot
// and internal-boot eligibility information.
func NewBootInfoProvider(opts BootInfoOptions) *BootInfoProvider {
	varPath := opts.VarIniPath
	if varPath == "" {
		varPath = constants.VarIni
	}
	devsPath := opts.DevsIniPath
	if devsPath == "" {
		devsPath = constants.DevsIni
	}
	detectBoot := opts.DetectBoot
	if detectBoot == nil {
		detectBoot = lib.DetectBootInfo
	}
	runLSBLK := opts.RunLSBLK
	if runLSBLK == nil {
		runLSBLK = defaultRunLSBLK
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &BootInfoProvider{
		varIniPath:  varPath,
		devsIniPath: devsPath,
		detectBoot:  detectBoot,
		runLSBLK:    runLSBLK,
		now:         now,
	}
}

// Get collects the current system boot device info, Unraid 7.3+ internal-boot
// var.ini flags, flash-with-internal-boot-setup state, and candidate drive
// warnings. Missing var.ini/devs.ini or lsblk failures degrade gracefully.
func (p *BootInfoProvider) Get(ctx context.Context) (*dto.SystemBootInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	info := &dto.SystemBootInfo{
		DeviceType:      "unknown",
		CandidateDrives: []dto.BootCandidateDrive{},
		Timestamp:       p.now(),
	}

	if boot := p.detectBoot(); boot != nil {
		if boot.DeviceType != "" {
			info.DeviceType = boot.DeviceType
		}
		info.Device = boot.Device
		info.FileSystem = boot.FileSystem
		info.BootPool = boot.BootPool
		info.BootPoolType = boot.BootPoolType
	}

	p.populateFromVarIni(info)

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	lsblkByDevice := loadLSBLKMetadata(ctx, p.runLSBLK)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	bootBaseDevice := bootBaseBlockDevice(info.Device)
	info.BootedFromFlashWithInternalBootSetup = detectFlashWithInternalBootSetup(info.DeviceType, bootBaseDevice, lsblkByDevice)

	p.populateCandidateDrives(info, bootBaseDevice, lsblkByDevice)

	return info, nil
}

func (p *BootInfoProvider) populateFromVarIni(info *dto.SystemBootInfo) {
	data, err := lib.ReadBoundedRegularFile(p.varIniPath, maxBootVarIniBytes)
	if err != nil {
		logger.Debug("BootInfo: var.ini unavailable (%s): %v", p.varIniPath, err)
		return
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), int(maxBootVarIniBytes))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val := strings.TrimSpace(strings.Trim(strings.TrimSpace(rawVal), `"`))

		switch key {
		case "bootEligible":
			if parsed, valid := parseVarIniBool(val); valid {
				info.BootEligible = new(parsed)
			}
		case "enableBootTransfer":
			if parsed, valid := parseVarIniBool(val); valid {
				info.EnableBootTransfer = new(parsed)
			}
		case "bootSizeDefault":
			if parsed, convErr := strconv.Atoi(val); convErr == nil && parsed > 0 && uint64(parsed) <= maxBootSizeDefaultMiB {
				info.BootSizeDefaultMiB = new(parsed)
			}
		case "mdState":
			if val != "" {
				stopped := strings.EqualFold(val, "STOPPED")
				info.ArrayStopped = new(stopped)
			}
		case "reservedNames":
			if names := parseCommaSeparatedList(val); len(names) > 0 {
				info.ReservedNames = names
			}
		}
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("BootInfo: error scanning var.ini (%s): %v", p.varIniPath, err)
	}
}

func parseCommaSeparatedList(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func bootBaseBlockDevice(dev string) string {
	dev = normalizeBlockDeviceName(dev)
	if dev == "" {
		return ""
	}
	if strings.Contains(dev, "nvme") || strings.HasPrefix(dev, "mmcblk") {
		if idx := strings.LastIndex(dev, "p"); idx > 0 {
			return dev[:idx]
		}
		return dev
	}
	return strings.TrimRight(dev, "0123456789")
}

func detectFlashWithInternalBootSetup(deviceType, bootBaseDevice string, lsblkByDevice map[string]lsblkDiskMeta) bool {
	if !strings.EqualFold(strings.TrimSpace(deviceType), "usb") || len(lsblkByDevice) == 0 {
		return false
	}
	for devName, disk := range lsblkByDevice {
		if bootBaseDevice != "" && devName == bootBaseDevice {
			continue
		}
		if normalizeInterfaceType(disk.Transport) == "usb" {
			continue
		}
		if hasInternalBootGPTLayout(disk) {
			return true
		}
	}
	return false
}

func hasInternalBootGPTLayout(disk lsblkDiskMeta) bool {
	var hasESP bool
	var hasUnraidBootMarker bool

	for _, part := range disk.Partitions {
		partType := strings.ToLower(strings.TrimSpace(part.PartType))
		partLabel := strings.ToLower(strings.TrimSpace(part.PartLabel))
		fsType := strings.ToLower(strings.TrimSpace(part.FileSystem))

		if partType == gptEFISystemPartitionGUID {
			hasESP = true
		}
		if isUnraidBootPartLabel(partLabel) {
			hasUnraidBootMarker = true
		}
		if fsType == "zfs_member" || fsType == "zfs" || partType == gptSolarisZFSGUID || partType == gptFreeBSDZFSGUID {
			hasUnraidBootMarker = true
		}
	}

	return hasESP && hasUnraidBootMarker
}

func isUnraidBootPartLabel(label string) bool {
	if label == "" {
		return false
	}
	return label == "boot" ||
		label == "unraid" ||
		label == "unraid-boot" ||
		label == "unraid_boot" ||
		strings.Contains(label, "unraid")
}

func (p *BootInfoProvider) populateCandidateDrives(info *dto.SystemBootInfo, bootBaseDevice string, lsblkByDevice map[string]lsblkDiskMeta) {
	data, err := lib.ReadBoundedRegularFile(p.devsIniPath, maxAssignableDevsIniBytes)
	if err != nil {
		logger.Debug("BootInfo: devs.ini unavailable (%s): %v", p.devsIniPath, err)
		return
	}

	entries, err := parseDevsINI(bytes.NewReader(data))
	if err != nil {
		logger.Debug("BootInfo: failed to parse devs.ini (%s): %v", p.devsIniPath, err)
		return
	}

	candidates := make([]dto.BootCandidateDrive, 0, len(entries))
	for _, entry := range entries {
		disk := buildAssignableDisk(entry, lsblkByDevice)
		if strings.EqualFold(disk.InterfaceType, "usb") {
			continue
		}
		if bootBaseDevice != "" && disk.Device != "" && disk.Device == bootBaseDevice {
			continue
		}

		candidate := evaluateBootCandidateDrive(disk, info.BootSizeDefaultMiB)
		candidates = append(candidates, candidate)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Device != candidates[j].Device {
			return candidates[i].Device < candidates[j].Device
		}
		return candidates[i].ID < candidates[j].ID
	})

	info.CandidateDrives = candidates

	var aggregated []string
	for _, cand := range candidates {
		label := cand.Device
		if label == "" {
			label = cand.ID
		}
		for _, w := range cand.Warnings {
			if label != "" {
				aggregated = append(aggregated, fmt.Sprintf("%s: %s", label, w))
			} else {
				aggregated = append(aggregated, w)
			}
		}
	}
	if len(aggregated) > 0 {
		info.DriveWarnings = aggregated
	}
}

func evaluateBootCandidateDrive(disk dto.AssignableDisk, bootSizeDefaultMiB *int) dto.BootCandidateDrive {
	eligible := true
	var warnings []string

	if bootSizeDefaultMiB != nil && *bootSizeDefaultMiB > 0 {
		minMiB := *bootSizeDefaultMiB
		if uint64(minMiB) > maxBootSizeDefaultMiB {
			eligible = false
			warnings = append(warnings, fmt.Sprintf("Default internal boot size (%d MiB) exceeds supported drive capacity", minMiB))
		} else {
			minBytes := uint64(minMiB) * 1024 * 1024
			switch {
			case disk.Size == 0:
				eligible = false
				warnings = append(warnings, fmt.Sprintf("Drive capacity could not be determined (requires at least %d MiB)", minMiB))
			case disk.Size < minBytes:
				eligible = false
				warnings = append(warnings, fmt.Sprintf("Capacity (%d MiB) is below the default internal boot size (%d MiB)", disk.Size/(1024*1024), minMiB))
			}
		}
	}

	if len(disk.Partitions) > 0 {
		partNames := make([]string, 0, len(disk.Partitions))
		for _, part := range disk.Partitions {
			if part.Name != "" {
				partNames = append(partNames, part.Name)
			}
		}
		if len(disk.Partitions) == 1 {
			warnings = append(warnings, fmt.Sprintf("Drive has 1 existing partition (%s); existing data will be erased if used for internal boot", strings.Join(partNames, ", ")))
		} else {
			warnings = append(warnings, fmt.Sprintf("Drive has %d existing partitions (%s); existing data will be erased if used for internal boot", len(disk.Partitions), strings.Join(partNames, ", ")))
		}
	}

	return dto.BootCandidateDrive{
		ID:            disk.ID,
		Name:          disk.Name,
		Device:        disk.Device,
		Model:         disk.Model,
		SerialNumber:  disk.SerialNumber,
		SizeBytes:     disk.Size,
		InterfaceType: disk.InterfaceType,
		Eligible:      eligible,
		Warnings:      warnings,
	}
}
