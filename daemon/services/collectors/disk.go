package collectors

import (
	"bufio"
	"context"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/ini.v1"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

var (
	diskMountsPath   = "/proc/mounts"
	diskStatfs       = syscall.Statfs
	zpoolListBin     = constants.ZpoolBin
	zpoolListTimeout = 60 * time.Second
)

// DiskCollector collects detailed information about all disks in the Unraid system.
// It gathers disk metrics, SMART data, temperature, and usage statistics for array and cache disks.
type DiskCollector struct {
	ctx             *domain.Context
	mu              sync.Mutex
	prevIOTicks     map[string]uint64
	prevCollectTime time.Time
	varIni          string
	disksIni        string
	sysRoot         string
	smartProvider   *SMARTProvider
	sharedSMART     bool
	probeSMART      func(*dto.DiskInfo)
	probeDockerDisk func() *dto.DiskInfo
	runLSBLK        func(context.Context) (string, error)
	dockerDisk      *dto.DiskInfo
	smart           map[diskIdentity]diskSMARTSample
	capacity        map[diskCapacityIdentity]diskCapacitySample
}

type zfsPoolUsage struct {
	Size         uint64
	Used         uint64
	Free         uint64
	UsagePercent float64
}

// NewDiskCollector creates a new disk information collector with the given context.
func NewDiskCollector(ctx *domain.Context) *DiskCollector {
	c := &DiskCollector{
		ctx:           ctx,
		prevIOTicks:   make(map[string]uint64),
		varIni:        constants.VarIni,
		disksIni:      constants.DisksIni,
		sysRoot:       "/sys",
		smartProvider: NewSMARTProvider(),
	}
	c.smartProvider.spinStates = func() map[string]bool { return unraidSpinStates(c.disksIni) }
	c.probeDockerDisk = c.collectDockerVDisk
	c.runLSBLK = defaultRunLSBLK
	return c
}

// SetSMARTProvider injects a shared SMARTProvider owned above the collector.
func (c *DiskCollector) SetSMARTProvider(provider *SMARTProvider) {
	c.smartProvider = provider
	c.sharedSMART = provider != nil
}

func (c *DiskCollector) sysRootPath() string {
	if c.sysRoot != "" {
		return c.sysRoot
	}
	return "/sys"
}

// Collect gathers detailed disk information and publishes it to the event bus.
// It collects data from multiple sources including lsblk, smartctl, and Unraid configuration files.
func (c *DiskCollector) Collect() {
	c.CollectWithContext(context.Background())
}

// CollectWithContext gathers detailed disk information using ctx for
// cancellation and publishes it to the event bus.
func (c *DiskCollector) CollectWithContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	if !c.mu.TryLock() {
		logger.Debug("Disk: previous collect cycle still running, skipping overlapping run")
		return
	}
	defer c.mu.Unlock()

	if ctx.Err() != nil {
		return
	}

	logger.Debug("Collecting disk data...")

	// OS-resilience: validate disks.ini is readable before attempting the full parse.
	// A read error → unavailable (return without publishing); zero parsed disks → degraded
	// but still publish best-effort; otherwise report healthy.
	if c.ctx != nil && c.ctx.Platform != nil {
		f, openErr := os.Open(c.disksIni)
		if openErr != nil {
			c.ctx.Platform.Report("disk", dto.SourceUnavailable, "cannot read disks.ini", openErr)
			logger.Error("Disk: Failed to open %s: %v", c.disksIni, openErr)
			return // nothing valid to publish
		}
		_ = f.Close()
	}

	// Collect disk information
	disks, err := c.collectDisks(ctx)
	if err != nil {
		if ctx.Err() != nil {
			logger.Debug("Disk: Collection canceled: %v", ctx.Err())
			return
		}
		logger.Error("Disk: Failed to collect disk data: %v", err)
		return
	}
	if ctx.Err() != nil {
		logger.Debug("Disk: Collection canceled before publish: %v", ctx.Err())
		return
	}

	// Report source health and attach inline flag when not healthy.
	if c.ctx != nil && c.ctx.Platform != nil {
		if len(disks) == 0 {
			c.ctx.Platform.Report("disk", dto.SourceDegraded, "disks.ini yielded zero disks", nil)
		} else {
			c.ctx.Platform.Healthy("disk")
		}
		if st := c.ctx.Platform.StatusFor("disk"); st != nil {
			for i := range disks {
				disks[i].SourceStatus = st
			}
		}
	}

	if c.ctx == nil || c.ctx.Hub == nil {
		return
	}
	logger.Debug("Disk: Successfully collected %d disks, publishing event", len(disks))
	// Publish event
	domain.Publish(c.ctx.Hub, constants.TopicDiskListUpdate, disks)
	logger.Debug("Disk: Published %s event with %d disks", constants.TopicDiskListUpdate.Name, len(disks))
}

func (c *DiskCollector) collectDisks(ctx context.Context) ([]dto.DiskInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger.Debug("Disk: Starting collection from %s", constants.DisksIni)

	// Parse disks.ini
	disks, err := c.parseDisksINI()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// The native array state is shared by all storage probes in this run.
	cfg, err := ini.Load(c.varIni)
	if err != nil {
		logger.Debug("Disk: Skipping storage probes: cannot read %s: %v", c.varIni, err)
	}
	idle := err == nil && ArrayOperationStatus(cfg.Section("")) == ""
	c.enrichDisks(ctx, disks, idle)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Record the collection timestamp for delta-based IO utilization
	c.prevCollectTime = time.Now()

	logger.Debug("Disk: Parsed %d disks successfully", len(disks))

	// The backing image can be on the array or under /mnt/user.
	if idle && ctx.Err() == nil {
		c.dockerDisk = c.probeDockerDisk()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.dockerDisk != nil {
		disks = append(disks, *c.dockerDisk)
		logger.Debug("Disk: Added Docker vDisk to collection")
	}

	// Collect Log filesystem information
	if logFS := c.collectLogFilesystem(); logFS != nil {
		disks = append(disks, *logFS)
		logger.Debug("Disk: Added Log filesystem to collection")
	}

	return disks, nil
}

// parseDisksINI parses the disks.ini file and returns a slice of DiskInfo
func (c *DiskCollector) parseDisksINI() ([]dto.DiskInfo, error) {
	file, err := os.Open(c.disksIni)
	if err != nil {
		logger.Error("Disk: Failed to open file: %v", err)
		return nil, err
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing disk file: %v", err)
		}
	}()
	logger.Debug("Disk: File opened successfully")

	return c.parseDisksINIFrom(file)
}

// parseDisksINIFrom parses disks.ini-formatted content into DiskInfo records.
// Each ["name"] section header starts a new disk; key=value lines within a
// section are applied via parseDiskKeyValue. Content before the first section
// header is ignored.
func (c *DiskCollector) parseDisksINIFrom(r io.Reader) ([]dto.DiskInfo, error) {
	var disks []dto.DiskInfo
	scanner := bufio.NewScanner(r)
	var currentDisk *dto.DiskInfo

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Check for section header: ["diskname"]
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			// Save previous disk if exists
			if currentDisk != nil {
				finalizeDiskSource(currentDisk)
				disks = append(disks, *currentDisk)
			}

			// Start new disk
			currentDisk = &dto.DiskInfo{
				Timestamp: time.Now(),
			}
			continue
		}

		// Parse key=value pairs
		if currentDisk != nil && strings.Contains(line, "=") {
			c.parseDiskKeyValue(currentDisk, line)
		}
	}

	// Save last disk
	if currentDisk != nil {
		finalizeDiskSource(currentDisk)
		disks = append(disks, *currentDisk)
	}

	if err := scanner.Err(); err != nil {
		logger.Error("Disk: Scanner error: %v", err)
		return disks, err
	}

	return disks, nil
}

// parseDiskKeyValue parses a single key=value line from disks.ini
func (c *DiskCollector) parseDiskKeyValue(disk *dto.DiskInfo, line string) {
	parts := strings.SplitN(line, "=", 2)
	if len(parts) != 2 {
		return
	}

	key := strings.TrimSpace(parts[0])
	value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

	switch key {
	case "name":
		disk.Name = value
	case "device":
		disk.Device = value
	case "id":
		disk.ID = value
	case "status":
		disk.Status = value
	case "size":
		if size, err := strconv.ParseUint(value, 10, 64); err == nil {
			disk.Size = size * 1024 // Unraid disks.ini stores size in KiB (1024-byte blocks)
		}
	case "temp":
		// Unavailable temperature is not evidence of spin state.
		disk.Temperature = parseOptionalFloat(value)
	case "numErrors":
		if errors, err := strconv.Atoi(value); err == nil {
			disk.SMARTErrors = errors
		}
	case "spindownDelay":
		if delay, err := strconv.Atoi(value); err == nil {
			disk.SpindownDelay = delay
		}
	case "fsType":
		disk.FileSystem = value
	case "transport":
		disk.Transport = value
	case "spundown":
		switch value {
		case "0":
			disk.SpinState = "active"
		case "1":
			disk.SpinState = "standby"
		default:
			disk.SpinState = "unknown"
		}
	case "type":
		if strings.EqualFold(value, "Flash") {
			disk.Role = "flash"
		}
	case "fsFree", "fsUsed", "fsSize":
		// Limit KiB to 54 bits so converting to bytes cannot overflow uint64.
		if kib, err := strconv.ParseUint(value, 10, 54); err == nil {
			bytes := kib * 1024
			switch key {
			case "fsFree":
				disk.Free = bytes
				disk.FreeFromSource = true
			case "fsUsed":
				disk.Used = bytes
			case "fsSize":
				disk.FilesystemSize = bytes
			}
		}
	// Per-disk temperature threshold overrides (Issue #46)
	case "warning":
		// Per-disk warning temperature override
		if value != "" {
			if temp, err := strconv.Atoi(value); err == nil {
				disk.TempWarning = &temp
			}
		}
	case "critical":
		// Per-disk critical temperature override
		if value != "" {
			if temp, err := strconv.Atoi(value); err == nil {
				disk.TempCritical = &temp
			}
		}
	}
}

// finalizeDiskSource derives values only from the completed INI section, regardless of key order.
func finalizeDiskSource(disk *dto.DiskInfo) {
	if disk.FilesystemSize > 0 {
		// ZFS capacity describes the whole pool. Keep physical size for other
		// filesystems unless their combined usage exceeds it (e.g. striped btrfs).
		// Compare without adding Used and Free, which could overflow uint64.
		if strings.EqualFold(disk.FileSystem, "zfs") || disk.Used > disk.Size || disk.Free > disk.Size-disk.Used {
			disk.Size = disk.FilesystemSize
		}
		disk.UsagePercent = float64(disk.Used) / float64(disk.FilesystemSize) * 100
	}
	if disk.Device == "" {
		disk.SpinState = ""
	} else if disk.SpinState == "" {
		disk.SpinState = "unknown"
	}
}

// enrichDisks enhances each disk with additional statistics
func (c *DiskCollector) enrichDisks(ctx context.Context, disks []dto.DiskInfo, idle bool) {
	if ctx.Err() != nil {
		return
	}
	var zfsPoolUsages map[string]zfsPoolUsage
	if idle {
		zfsPoolUsages = c.getZFSPoolUsages(ctx)
		if ctx.Err() != nil {
			return
		}
	}
	var lsblkByDevice map[string]lsblkDiskMeta
	for i := range disks {
		if ctx.Err() != nil {
			return
		}
		if disks[i].Device != "" {
			lsblkByDevice = loadLSBLKMetadata(ctx, c.runLSBLK)
			break
		}
	}
	if ctx.Err() != nil {
		return
	}
	var smartByDevice map[string]*DiskSMARTData
	if idle && c.probeSMART == nil && c.smartProvider != nil {
		spinStates := unraidSpinStates(c.disksIni)
		refs := make([]diskRef, 0, len(disks))
		for i := range disks {
			if disks[i].Device != "" {
				refs = append(refs, describeDisk(c.sysRootPath(), disks[i].Device, spinStates))
			}
		}
		smartByDevice = c.smartProvider.LookupDiskSMART(ctx, SMARTCallerDisk, refs)
		if ctx.Err() != nil {
			return
		}
	}
	smartSamples := make(map[diskIdentity]diskSMARTSample, len(disks))
	capacitySamples := make(map[diskCapacityIdentity]diskCapacitySample, len(disks))

	for i := range disks {
		if ctx.Err() != nil {
			return
		}
		// Apply kernel-only lsblk hardware/partition metadata (zero spin-up)
		// with disks.ini transport fallback.
		c.enrichWithLSBLK(&disks[i], lsblkByDevice)

		// Get model and serial number
		c.enrichWithModelAndSerial(&disks[i])

		// Get I/O statistics
		c.enrichWithIOStats(&disks[i])

		if ctx.Err() != nil {
			return
		}
		c.enrichDiskSMART(ctx, &disks[i], idle, smartByDevice, smartSamples)
		if ctx.Err() != nil {
			return
		}

		// Keep mount metadata when a capacity fallback would touch a disk.
		mountMeasured := c.enrichWithMountInfo(ctx, &disks[i], idle)
		if ctx.Err() != nil {
			return
		}

		// Get disk role
		c.enrichWithRole(&disks[i])

		// Without INI capacity, use pool-level usage for ZFS cache/pool disks
		// so mirrored pools and child datasets report the same numbers as Unraid.
		poolMeasured := c.enrichWithZFSPoolUsage(&disks[i], zfsPoolUsages)
		c.retainDiskCapacity(&disks[i], idle, mountMeasured || poolMeasured, capacitySamples)

		// Get spin state
		if disks[i].Device != "" {
			c.enrichWithSpinState(&disks[i])
		}
	}
	c.smart = smartSamples
	c.capacity = capacitySamples
}

// enrichWithLSBLK applies kernel-only metadata from the single per-cycle
// lsblk snapshot and falls back to disks.ini transport for interface_type.
func (c *DiskCollector) enrichWithLSBLK(disk *dto.DiskInfo, lsblkByDevice map[string]lsblkDiskMeta) {
	if disk.Device == "" {
		return
	}
	devName := normalizeBlockDeviceName(disk.Device)
	if meta, ok := lsblkByDevice[devName]; ok {
		if meta.FirmwareRevision != "" {
			disk.FirmwareRevision = meta.FirmwareRevision
		}
		if meta.BytesPerSector > 0 {
			disk.BytesPerSector = meta.BytesPerSector
		}
		if len(meta.Partitions) > 0 {
			disk.Partitions = cloneDiskPartitions(meta.Partitions)
		}
		disk.InterfaceType = resolveInterfaceType(meta.Transport, disk.Transport)
		return
	}
	disk.InterfaceType = resolveInterfaceType("", disk.Transport)
}

// enrichWithModelAndSerial extracts model and serial number from sysfs and disk ID.
// The disk ID in Unraid follows the pattern: {model}_{serial} where spaces in model are replaced with underscores.
// Examples:
//   - WUH721816ALE6L4_2CGV0URP → Model: WUH721816ALE6L4, Serial: 2CGV0URP
//   - WDC_WD100EFAX-68LHPN0_JEKV15MZ → Model: WDC WD100EFAX-68LHPN0, Serial: JEKV15MZ
//   - SPCC_M.2_PCIe_SSD_A240910N4M051200021 → Model: SPCC M.2 PCIe SSD, Serial: A240910N4M051200021
func (c *DiskCollector) enrichWithModelAndSerial(disk *dto.DiskInfo) {
	// Skip if no ID to parse
	if disk.ID == "" {
		return
	}

	// Try to read model from sysfs first (most reliable)
	if disk.Device != "" {
		modelPath := "/sys/block/" + disk.Device + "/device/model"
		// #nosec G304 -- modelPath is constructed from /sys/block with a trusted device name.
		if data, err := os.ReadFile(modelPath); err == nil {
			model := strings.TrimSpace(string(data))
			if model != "" {
				disk.Model = model
				// Extract serial by removing model prefix from ID
				// Model in sysfs has spaces, but ID has underscores instead of spaces
				modelInID := strings.ReplaceAll(model, " ", "_")
				if after, ok := strings.CutPrefix(disk.ID, modelInID+"_"); ok {
					disk.SerialNumber = after
					logger.Debug("Disk: Extracted model='%s' serial='%s' for device %s from sysfs",
						disk.Model, disk.SerialNumber, disk.Device)
					return
				}
			}
		}
	}

	// Fallback: parse ID field directly
	// The ID format is {model}_{serial} where serial is typically the last underscore-separated segment
	// However, some models contain underscores (e.g., SPCC_M.2_PCIe_SSD), so we need to be careful
	c.parseModelSerialFromID(disk)
}

// parseModelSerialFromID attempts to parse model and serial from the disk ID.
// This is a fallback when sysfs model is not available.
func (c *DiskCollector) parseModelSerialFromID(disk *dto.DiskInfo) {
	id := disk.ID

	// Find the last underscore - serial is typically the last segment
	lastUnderscore := strings.LastIndex(id, "_")
	if lastUnderscore == -1 {
		// No underscore found, ID might just be a name (e.g., "Ultra_Fit" for USB)
		// or a single value - can't reliably split
		logger.Debug("Disk: Cannot parse model/serial from ID '%s' (no underscore pattern)", id)
		return
	}

	// Serial numbers are typically alphanumeric, 6-20 characters
	// Models often contain hyphens, dots, or additional underscores
	potentialSerial := id[lastUnderscore+1:]
	potentialModel := id[:lastUnderscore]

	// Validate that the potential serial looks like a serial number
	// Serial numbers are typically alphanumeric without special characters like dots or hyphens
	isValidSerial := len(potentialSerial) >= 4 && len(potentialSerial) <= 30
	for _, ch := range potentialSerial {
		isAlphaNumeric := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if !isAlphaNumeric {
			isValidSerial = false
			break
		}
	}

	if isValidSerial {
		disk.SerialNumber = potentialSerial
		// Convert underscores back to spaces for the model
		disk.Model = strings.ReplaceAll(potentialModel, "_", " ")
		logger.Debug("Disk: Parsed model='%s' serial='%s' from ID '%s'",
			disk.Model, disk.SerialNumber, id)
	} else {
		logger.Debug("Disk: Cannot reliably parse model/serial from ID '%s'", id)
	}
}

// enrichWithIOStats adds I/O statistics from /sys/block.
// IOUtilization is computed as a delta between the current and previous io_ticks
// divided by the elapsed wall-clock time, producing a 0–100% value.
func (c *DiskCollector) enrichWithIOStats(disk *dto.DiskInfo) {
	if disk.Device == "" {
		return
	}

	// Read from /sys/block/{device}/stat
	statPath := "/sys/block/" + disk.Device + "/stat"
	// #nosec G304 -- statPath is constructed from /sys/block with a trusted device name.
	data, err := os.ReadFile(statPath)
	if err != nil {
		return // Device might be spun down or not available
	}

	fields := strings.Fields(string(data))
	if len(fields) < 11 {
		return
	}

	// Parse fields (see Documentation/block/stat.txt in Linux kernel)
	// read I/Os, read merges, read sectors, read ticks,
	// write I/Os, write merges, write sectors, write ticks,
	// in_flight, io_ticks, time_in_queue
	if readOps, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
		disk.ReadOps = readOps
	}
	if readSectors, err := strconv.ParseUint(fields[2], 10, 64); err == nil {
		disk.ReadBytes = readSectors * 512 // Sectors to bytes
	}
	if writeOps, err := strconv.ParseUint(fields[4], 10, 64); err == nil {
		disk.WriteOps = writeOps
	}
	if writeSectors, err := strconv.ParseUint(fields[6], 10, 64); err == nil {
		disk.WriteBytes = writeSectors * 512 // Sectors to bytes
	}
	if ioTicks, err := strconv.ParseUint(fields[9], 10, 64); err == nil {
		// io_ticks is cumulative milliseconds spent doing I/O since boot.
		// Compute utilization as delta(io_ticks) / delta(wall_time) * 100.
		prev, hasPrev := c.prevIOTicks[disk.Device]
		c.prevIOTicks[disk.Device] = ioTicks

		if hasPrev && !c.prevCollectTime.IsZero() {
			elapsedMs := time.Since(c.prevCollectTime).Milliseconds()
			if elapsedMs > 0 && ioTicks >= prev {
				util := float64(ioTicks-prev) / float64(elapsedMs) * 100.0
				if util > 100.0 {
					util = 100.0
				}
				disk.IOUtilization = util
			}
		}
		// On the first collection, IOUtilization stays at zero (omitted from JSON).
	}
}

// enrichWithSMARTData adds SMART health status and attributes for a single disk
// using the shared SMARTProvider (`smartctl -j -a -n standby,2,3 -d <type>`).
func (c *DiskCollector) enrichWithSMARTData(ctx context.Context, disk *dto.DiskInfo) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || disk == nil || disk.Device == "" {
		return
	}

	disk.SMARTStatus = "UNKNOWN"
	if c.smartProvider == nil {
		return
	}

	spinStates := unraidSpinStates(c.disksIni)
	ref := describeDisk(c.sysRootPath(), disk.Device, spinStates)
	data := c.smartProvider.LookupSingleDiskSMART(ctx, ref)
	if ctx.Err() != nil {
		logger.Debug("Disk: SMART check for %s canceled: %v", disk.Device, ctx.Err())
		return
	}
	if data != nil {
		data.ApplyToDisk(disk)
	}
}

// enrichWithMountInfo adds mount metadata and reports whether it measured capacity.
func (c *DiskCollector) enrichWithMountInfo(ctx context.Context, disk *dto.DiskInfo, probeCapacity bool) bool {
	if disk.Name == "" || (ctx != nil && ctx.Err() != nil) {
		return false
	}

	// Read /proc/mounts to find mount point
	data, err := os.ReadFile(diskMountsPath)
	if err != nil {
		return false
	}

	// For Unraid array disks, the mount point is /mnt/diskN where N is the disk number
	// The device in /proc/mounts is /dev/mdNp1 (e.g., /dev/md1p1 for disk1)
	// For cache/flash, it's the actual device (e.g., /dev/nvme0n1p1, /dev/sda1)

	var mountPoint string
	lines := strings.SplitSeq(string(data), "\n")

	for line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		// Check if mount point matches /mnt/{diskname}
		expectedMountPoint := "/mnt/" + disk.Name
		if fields[1] == expectedMountPoint {
			mountPoint = fields[1]
			break
		}

		// Also check for direct device match (for cache, flash, etc.)
		if disk.Device != "" {
			devicePath := "/dev/" + disk.Device
			if fields[0] == devicePath || strings.HasPrefix(fields[0], devicePath) {
				mountPoint = fields[1]
				break
			}
		}
	}

	if mountPoint == "" {
		return false
	}

	disk.MountPoint = mountPoint
	if disk.FreeFromSource || !probeCapacity || (ctx != nil && ctx.Err() != nil) {
		return false
	}

	var stat syscall.Statfs_t
	if err := diskStatfs(disk.MountPoint, &stat); err != nil || stat.Bsize <= 0 || stat.Blocks == 0 || stat.Bfree > stat.Blocks {
		return false
	}
	bsize := uint64(stat.Bsize) // #nosec G115 -- Bsize is checked above.
	if stat.Blocks > math.MaxUint64/bsize {
		return false
	}
	totalBytes := stat.Blocks * bsize
	disk.Free = stat.Bfree * bsize
	disk.Used = totalBytes - disk.Free
	disk.UsagePercent = float64(disk.Used) / float64(totalBytes) * 100
	return true
}

// enrichWithRole preserves source roles and determines missing roles from disk name/ID.
func (c *DiskCollector) enrichWithRole(disk *dto.DiskInfo) {
	if disk.Role != "" {
		return
	}
	// Determine role based on disk name/ID
	name := strings.ToLower(disk.Name)
	id := strings.ToLower(disk.ID)

	switch {
	case name == "flash":
		disk.Role = "flash"
	case strings.Contains(name, "parity2") || strings.Contains(id, "parity2"):
		disk.Role = "parity2"
	case strings.Contains(name, "parity") || strings.Contains(id, "parity"):
		disk.Role = "parity"
	case strings.Contains(name, "cache") || strings.Contains(id, "cache"):
		disk.Role = "cache"
	case strings.Contains(name, "pool") || strings.Contains(id, "pool"):
		disk.Role = "pool"
	case strings.Contains(name, "disk") || strings.Contains(id, "disk"):
		disk.Role = "data"
	default:
		disk.Role = "unknown"
	}
}

func shouldUseZFSPoolUsage(disk *dto.DiskInfo) bool {
	if disk.FreeFromSource {
		return false
	}
	if strings.EqualFold(disk.FileSystem, "zfs") {
		return true
	}

	return disk.Role == "cache" || disk.Role == "pool"
}

func resolveZFSPoolName(disk *dto.DiskInfo, poolUsages map[string]zfsPoolUsage) (string, bool) {
	if len(poolUsages) == 0 {
		return "", false
	}

	diskName := strings.TrimSpace(disk.Name)
	if _, ok := poolUsages[diskName]; ok {
		return diskName, true
	}

	trimmedName := strings.TrimRightFunc(diskName, func(r rune) bool {
		return r >= '0' && r <= '9'
	})
	if trimmedName != "" && trimmedName != diskName {
		if _, ok := poolUsages[trimmedName]; ok {
			return trimmedName, true
		}
	}

	if disk.MountPoint != "" && strings.HasPrefix(disk.MountPoint, "/mnt/") {
		poolName := strings.TrimPrefix(disk.MountPoint, "/mnt/")
		poolName = strings.SplitN(poolName, "/", 2)[0]
		if _, ok := poolUsages[poolName]; ok {
			return poolName, true
		}
	}

	return "", false
}

func (c *DiskCollector) enrichWithZFSPoolUsage(disk *dto.DiskInfo, poolUsages map[string]zfsPoolUsage) bool {
	if !shouldUseZFSPoolUsage(disk) {
		return false
	}

	poolName, ok := resolveZFSPoolName(disk, poolUsages)
	if !ok {
		return false
	}

	usage := poolUsages[poolName]

	disk.Size = usage.Size
	disk.Used = usage.Used
	disk.Free = usage.Free
	disk.UsagePercent = usage.UsagePercent

	return true
}

func (c *DiskCollector) getZFSPoolUsages(ctx context.Context) map[string]zfsPoolUsage {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	zpoolCtx, cancel := context.WithTimeout(ctx, zpoolListTimeout)
	defer cancel()

	output, err := lib.ExecCommandOutputWithContext(zpoolCtx, zpoolListBin, "list", "-Hp", "-o",
		"name,size,allocated,free,capacity")
	if err != nil {
		logger.Debug("Disk: Failed to load ZFS pool usage: %v", err)
		return nil
	}

	usages := make(map[string]zfsPoolUsage)
	for line := range strings.SplitSeq(output, "\n") {
		name, usage, ok := parseZFSPoolUsageLine(line)
		if ok {
			usages[name] = usage
		}
	}

	if len(usages) == 0 {
		logger.Debug("Disk: No parseable ZFS pool usage found in zpool output")
	}

	return usages
}

func parseZFSPoolUsageLine(line string) (string, zfsPoolUsage, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", zfsPoolUsage{}, false
	}

	fields := strings.Fields(line)
	if len(fields) < 5 {
		return "", zfsPoolUsage{}, false
	}

	size, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return "", zfsPoolUsage{}, false
	}

	used, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return "", zfsPoolUsage{}, false
	}

	free, err := strconv.ParseUint(fields[3], 10, 64)
	if err != nil {
		return "", zfsPoolUsage{}, false
	}

	usagePercent, err := strconv.ParseFloat(strings.TrimSuffix(fields[4], "%"), 64)
	if err != nil {
		return "", zfsPoolUsage{}, false
	}

	return fields[0], zfsPoolUsage{
		Size:         size,
		Used:         used,
		Free:         free,
		UsagePercent: usagePercent,
	}, true
}

// enrichWithSpinState fills only the default; disks.ini is the source of spin state.
func (c *DiskCollector) enrichWithSpinState(disk *dto.DiskInfo) {
	if disk.Device != "" && disk.SpinState == "" {
		disk.SpinState = "unknown"
	}
}

// collectDockerVDisk collects Docker vDisk usage information
func (c *DiskCollector) collectDockerVDisk() *dto.DiskInfo {
	// Check if Docker mount point exists
	dockerMountPoint := "/var/lib/docker"
	if _, err := os.Stat(dockerMountPoint); err != nil {
		logger.Debug("Docker mount point not found: %v", err)
		return nil
	}

	// Get filesystem statistics using statfs
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dockerMountPoint, &stat); err != nil {
		logger.Debug("Failed to get Docker vDisk stats: %v", err)
		return nil
	}

	// Calculate sizes in bytes (safe conversion - Bsize is always positive)
	//nolint:gosec // G115: Bsize is always positive on Linux systems
	bsize := uint64(stat.Bsize)
	totalBytes := stat.Blocks * bsize
	freeBytes := stat.Bfree * bsize
	usedBytes := totalBytes - freeBytes

	// Calculate usage percentage
	var usagePercent float64
	if totalBytes > 0 {
		usagePercent = float64(usedBytes) / float64(totalBytes) * 100
	}

	// Try to find the actual vDisk file path
	vdiskPath := c.findDockerVDiskPath()

	// Determine filesystem type
	filesystem := c.getFilesystemType(dockerMountPoint)

	dockerVDisk := &dto.DiskInfo{
		ID:           "docker_vdisk",
		Name:         "Docker vDisk",
		Role:         "docker_vdisk",
		Size:         totalBytes,
		Used:         usedBytes,
		Free:         freeBytes,
		UsagePercent: usagePercent,
		MountPoint:   dockerMountPoint,
		FileSystem:   filesystem,
		Status:       "DISK_OK",
		Timestamp:    time.Now(),
	}

	// Add vDisk path if found
	if vdiskPath != "" {
		dockerVDisk.Device = vdiskPath
	}

	return dockerVDisk
}

// findDockerVDiskPath attempts to locate the Docker vDisk file
func (c *DiskCollector) findDockerVDiskPath() string {
	// Common Docker vDisk locations on Unraid
	possiblePaths := []string{
		"/mnt/user/system/docker/docker.vdisk",
		"/mnt/cache/system/docker/docker.vdisk",
		"/var/lib/docker.img",
	}

	for _, path := range possiblePaths {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	return ""
}

// getFilesystemType determines the filesystem type for a mount point
func (c *DiskCollector) getFilesystemType(mountPoint string) string {
	// Read /proc/mounts to find filesystem type
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "unknown"
	}

	lines := strings.SplitSeq(string(data), "\n")
	for line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			// fields[1] is mount point, fields[2] is filesystem type
			if fields[1] == mountPoint {
				return fields[2]
			}
		}
	}

	return "unknown"
}

// collectLogFilesystem collects Log filesystem usage information
func (c *DiskCollector) collectLogFilesystem() *dto.DiskInfo {
	// Check if log mount point exists
	logMountPoint := "/var/log"
	if _, err := os.Stat(logMountPoint); err != nil {
		logger.Debug("Log mount point not found: %v", err)
		return nil
	}

	// Get filesystem statistics using statfs
	var stat syscall.Statfs_t
	if err := syscall.Statfs(logMountPoint, &stat); err != nil {
		logger.Debug("Failed to get Log filesystem stats: %v", err)
		return nil
	}

	// Calculate sizes in bytes (safe conversion - Bsize is always positive)
	//nolint:gosec // G115: Bsize is always positive on Linux systems
	bsize := uint64(stat.Bsize)
	totalBytes := stat.Blocks * bsize
	freeBytes := stat.Bfree * bsize
	usedBytes := totalBytes - freeBytes

	// Calculate usage percentage
	var usagePercent float64
	if totalBytes > 0 {
		usagePercent = float64(usedBytes) / float64(totalBytes) * 100
	}

	// Determine filesystem type
	filesystem := c.getFilesystemType(logMountPoint)

	// Determine device name from /proc/mounts
	deviceName := c.getDeviceForMountPoint(logMountPoint)

	logFS := &dto.DiskInfo{
		ID:           "log_filesystem",
		Name:         "Log",
		Role:         "log",
		Device:       deviceName,
		Size:         totalBytes,
		Used:         usedBytes,
		Free:         freeBytes,
		UsagePercent: usagePercent,
		MountPoint:   logMountPoint,
		FileSystem:   filesystem,
		Status:       "DISK_OK",
		Timestamp:    time.Now(),
	}

	return logFS
}

// getDeviceForMountPoint finds the device name for a given mount point
func (c *DiskCollector) getDeviceForMountPoint(mountPoint string) string {
	// Read /proc/mounts to find device
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "unknown"
	}

	lines := strings.SplitSeq(string(data), "\n")
	for line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			// fields[0] is device, fields[1] is mount point
			if fields[1] == mountPoint {
				return fields[0]
			}
		}
	}

	return "unknown"
}
