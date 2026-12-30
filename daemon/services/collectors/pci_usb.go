package collectors

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	defaultSysBusPCIDevices = "/sys/bus/pci/devices"
	defaultSysBusUSBDevices = "/sys/bus/usb/devices"

	maxSysfsAttrBytes    int64 = 4096
	maxVFIOPciCfgBytes   int64 = 256 << 10 // 256 KiB
	pciUSBCommandTimeout       = 5 * time.Second
)

var (
	// ErrPCIInventoryUnavailable indicates that the PCI sysfs directory cannot be read.
	ErrPCIInventoryUnavailable = errors.New("pci inventory source unavailable")
	// ErrUSBInventoryUnavailable indicates that the USB sysfs directory cannot be read.
	ErrUSBInventoryUnavailable = errors.New("usb inventory source unavailable")

	errLspciInFlight = errors.New("lspci: previous invocation has not exited yet; skipped")
	errLsusbInFlight = errors.New("lsusb: previous invocation has not exited yet; skipped")

	pciFullAddressRe  = regexp.MustCompile(`^[0-9a-f]{4,8}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	pciShortAddressRe = regexp.MustCompile(`^[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	hexID4Re          = regexp.MustCompile(`^[0-9a-f]{4}$`)
	lsusbLineRe       = regexp.MustCompile(`^Bus\s+(\d+)\s+Device\s+(\d+):\s+ID\s+([0-9a-fA-F]{4}):([0-9a-fA-F]{4})(?:\s+(.*))?$`)
)

type guardedCommandExecFunc func(ctx context.Context, timeout time.Duration, command string, args ...string) (string, <-chan struct{}, error)

// commandInflightGuard ensures at most one guarded subprocess runs at a time
// and skips subsequent invocations while a previous timed-out child process
// (e.g. wedged in uninterruptible D-state) has not yet exited.
type commandInflightGuard struct {
	mu       sync.Mutex
	inflight bool
	done     <-chan struct{}
	execFn   guardedCommandExecFunc
	errBusy  error
}

func (g *commandInflightGuard) busyError(command string) error {
	if g.errBusy != nil {
		return g.errBusy
	}
	return fmt.Errorf("%s: previous invocation has not exited yet; skipped", command)
}

func (g *commandInflightGuard) exec(ctx context.Context, timeout time.Duration, command string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	g.mu.Lock()
	if g.inflight {
		busyErr := g.busyError(command)
		g.mu.Unlock()
		return "", busyErr
	}
	if g.done != nil {
		select {
		case <-g.done:
			g.done = nil
		default:
			busyErr := g.busyError(command)
			g.mu.Unlock()
			return "", busyErr
		}
	}
	g.inflight = true
	execFn := g.execFn
	if execFn == nil {
		execFn = lib.ExecCommandStdoutGuarded
	}
	g.mu.Unlock()

	output, done, err := execFn(ctx, timeout, command, args...)

	g.mu.Lock()
	g.inflight = false
	if done != nil {
		select {
		case <-done:
			g.done = nil
		default:
			g.done = done
		}
	}
	g.mu.Unlock()

	return output, err
}

var (
	defaultLspciGuard = &commandInflightGuard{
		execFn:  lib.ExecCommandStdoutGuarded,
		errBusy: errLspciInFlight,
	}
	defaultLsusbGuard = &commandInflightGuard{
		execFn:  lib.ExecCommandStdoutGuarded,
		errBusy: errLsusbInFlight,
	}
)

// HardwareInventoryOptions configures a HardwareInventoryProvider.
type HardwareInventoryOptions struct {
	SysPCIDir  string
	SysUSBDir  string
	VFIOPciCfg string
	RunLspci   func(ctx context.Context) (string, error)
	RunLsusb   func(ctx context.Context) (string, error)
	Now        func() time.Time
}

// HardwareInventoryProvider reads host PCI (with IOMMU/VFIO status) and USB
// devices directly from sysfs and optionally enriches friendly names via
// lspci/lsusb.
type HardwareInventoryProvider struct {
	sysPCIDir  string
	sysUSBDir  string
	vfioPciCfg string
	runLspci   func(ctx context.Context) (string, error)
	runLsusb   func(ctx context.Context) (string, error)
	now        func() time.Time
}

// NewHardwareInventoryProvider creates a provider for reading host PCI and USB
// device inventories on demand.
func NewHardwareInventoryProvider(opts HardwareInventoryOptions) *HardwareInventoryProvider {
	sysPCIDir := opts.SysPCIDir
	if sysPCIDir == "" {
		sysPCIDir = defaultSysBusPCIDevices
	}
	sysUSBDir := opts.SysUSBDir
	if sysUSBDir == "" {
		sysUSBDir = defaultSysBusUSBDevices
	}
	vfioPciCfg := opts.VFIOPciCfg
	if vfioPciCfg == "" {
		vfioPciCfg = constants.VFIOPciCfg
	}
	runLspci := opts.RunLspci
	if runLspci == nil {
		runLspci = defaultRunLspci
	}
	runLsusb := opts.RunLsusb
	if runLsusb == nil {
		runLsusb = defaultRunLsusb
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &HardwareInventoryProvider{
		sysPCIDir:  sysPCIDir,
		sysUSBDir:  sysUSBDir,
		vfioPciCfg: vfioPciCfg,
		runLspci:   runLspci,
		runLsusb:   runLsusb,
		now:        now,
	}
}

func defaultRunLspci(ctx context.Context) (string, error) {
	if !lib.CommandExists("lspci") {
		return "", errors.New("lspci not found")
	}
	return defaultLspciGuard.exec(ctx, pciUSBCommandTimeout, "lspci", "-Dmm")
}

func defaultRunLsusb(ctx context.Context) (string, error) {
	if !lib.CommandExists("lsusb") {
		return "", errors.New("lsusb not found")
	}
	return defaultLsusbGuard.exec(ctx, pciUSBCommandTimeout, "lsusb")
}

// ListPCI reads host PCI devices from sysfs, enriches VFIO configuration status
// from vfio-pci.cfg, and optionally enriches friendly vendor/device/class names
// via lspci -Dmm. When vfioOnly is true, only devices that are VFIO-bound or
// VFIO-configured are returned.
func (p *HardwareInventoryProvider) ListPCI(ctx context.Context, vfioOnly bool) (*dto.PCIDeviceList, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(p.sysPCIDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPCIInventoryUnavailable, err)
	}

	vfioBindings := loadVFIOPciBindings(p.vfioPciCfg)

	devices := make([]dto.PCIDevice, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		name := entry.Name()
		addr := strings.ToLower(name)
		if !pciFullAddressRe.MatchString(addr) {
			continue
		}

		devDir := filepath.Join(p.sysPCIDir, name)
		vendorID := normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "vendor")), 4)
		deviceID := normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "device")), 4)
		classCode := normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "class")), 6)
		if vendorID == "" && deviceID == "" && classCode == "" {
			continue
		}

		driver := readSysfsSymlinkBase(filepath.Join(devDir, "driver"))
		iommuGroup := readSysfsIOMMUGroup(filepath.Join(devDir, "iommu_group"))
		vfioBound := driver == "vfio-pci"
		vfioConfigured := isVFIOConfigured(vfioBindings, addr, vendorID, deviceID)

		if vfioOnly && !vfioBound && !vfioConfigured {
			continue
		}

		devices = append(devices, dto.PCIDevice{
			Address:        addr,
			VendorID:       vendorID,
			DeviceID:       deviceID,
			ClassCode:      classCode,
			IOMMUGroup:     iommuGroup,
			Driver:         driver,
			VFIOBound:      vfioBound,
			VFIOConfigured: vfioConfigured,
		})
	}

	slices.SortFunc(devices, func(a, b dto.PCIDevice) int {
		return cmp.Compare(a.Address, b.Address)
	})

	if len(devices) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lspciRecords, err := loadLspciRecords(ctx, p.runLspci)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			logger.Debug("HardwareInventory: lspci enrichment skipped: %v", err)
		} else {
			for i := range devices {
				if rec, ok := lspciRecords[devices[i].Address]; ok {
					devices[i].ClassName = rec.Class
					devices[i].VendorName = rec.Vendor
					devices[i].DeviceName = rec.Device
				}
			}
		}
	}

	return &dto.PCIDeviceList{
		Devices:   devices,
		Count:     len(devices),
		Timestamp: p.now(),
	}, nil
}

// ListUSB reads attached host USB devices from sysfs (skipping interface
// sub-entries containing ':'), optionally enriches friendly descriptions via
// lsusb, and strictly excludes USB serial numbers for privacy.
func (p *HardwareInventoryProvider) ListUSB(ctx context.Context) (*dto.USBDeviceList, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(p.sysUSBDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUSBInventoryUnavailable, err)
	}

	devices := make([]dto.USBDevice, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		name := entry.Name()
		// Skip USB interface sub-entries (e.g. "1-1:1.0") and unsafe entry names.
		if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, ":/\\\x00") {
			continue
		}

		devDir := filepath.Join(p.sysUSBDir, name)
		vendorID := normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "idVendor")), 4)
		productID := normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "idProduct")), 4)
		if !hexID4Re.MatchString(vendorID) || !hexID4Re.MatchString(productID) {
			continue
		}

		busNum, err := strconv.Atoi(readBoundedSysfsAttr(filepath.Join(devDir, "busnum")))
		if err != nil || busNum <= 0 {
			continue
		}
		devNum, err := strconv.Atoi(readBoundedSysfsAttr(filepath.Join(devDir, "devnum")))
		if err != nil || devNum <= 0 {
			continue
		}

		// Intentionally never read or expose the sysfs "serial" attribute for privacy.
		devices = append(devices, dto.USBDevice{
			Bus:          busNum,
			Device:       devNum,
			VendorID:     vendorID,
			ProductID:    productID,
			Manufacturer: readBoundedSysfsAttr(filepath.Join(devDir, "manufacturer")),
			Product:      readBoundedSysfsAttr(filepath.Join(devDir, "product")),
			Speed:        readBoundedSysfsAttr(filepath.Join(devDir, "speed")),
			Class:        normalizePCIHex(readBoundedSysfsAttr(filepath.Join(devDir, "bDeviceClass")), 2),
			MaxPower:     readBoundedSysfsAttr(filepath.Join(devDir, "bMaxPower")),
		})
	}

	slices.SortFunc(devices, func(a, b dto.USBDevice) int {
		if c := cmp.Compare(a.Bus, b.Bus); c != 0 {
			return c
		}
		return cmp.Compare(a.Device, b.Device)
	})

	if len(devices) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lsusbRecords, err := loadLsusbRecords(ctx, p.runLsusb)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			logger.Debug("HardwareInventory: lsusb enrichment skipped: %v", err)
		} else {
			for i := range devices {
				key := usbBusDevKey{bus: devices[i].Bus, device: devices[i].Device}
				rec, ok := lsusbRecords[key]
				if !ok || rec.vendorID != devices[i].VendorID || rec.productID != devices[i].ProductID {
					continue
				}
				if rec.description != "" {
					devices[i].Description = rec.description
					if devices[i].Product == "" {
						devices[i].Product = rec.description
					}
				}
			}
		}
	}

	return &dto.USBDeviceList{
		Devices:   devices,
		Count:     len(devices),
		Timestamp: p.now(),
	}, nil
}

type usbBusDevKey struct {
	bus    int
	device int
}

type lsusbRecord struct {
	vendorID    string
	productID   string
	description string
}

func loadLsusbRecords(ctx context.Context, runLsusb func(context.Context) (string, error)) (map[usbBusDevKey]lsusbRecord, error) {
	out, err := runLsusb(ctx)
	if err != nil {
		return nil, err
	}
	records := make(map[usbBusDevKey]lsusbRecord)
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		m := lsusbLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		bus, err1 := strconv.Atoi(m[1])
		dev, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil || bus <= 0 || dev <= 0 {
			continue
		}
		records[usbBusDevKey{bus: bus, device: dev}] = lsusbRecord{
			vendorID:    strings.ToLower(m[3]),
			productID:   strings.ToLower(m[4]),
			description: strings.TrimSpace(m[5]),
		}
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("HardwareInventory: error scanning lsusb output: %v", err)
	}
	return records, nil
}

type vfioBindRule struct {
	vendorDevice string // empty means match any device at that address
}

func loadVFIOPciBindings(cfgPath string) map[string][]vfioBindRule {
	if cfgPath == "" {
		return nil
	}
	data, err := lib.ReadBoundedRegularFile(cfgPath, maxVFIOPciCfgBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Debug("HardwareInventory: unable to read %s: %v", cfgPath, err)
		}
		return nil
	}
	return parseVFIOPciCfg(bytes.NewReader(data))
}

// stripUnquotedShellComment removes an inline `#...` comment occurring outside
// single or double quotes.
func stripUnquotedShellComment(s string) string {
	var quote byte
	for i := range len(s) {
		ch := s[i]
		if quote == 0 {
			if ch == '"' || ch == '\'' {
				quote = ch
				continue
			}
			if ch == '#' {
				return s[:i]
			}
		} else if ch == quote {
			quote = 0
		}
	}
	return s
}

func parseVFIOPciCfg(r io.Reader) map[string][]vfioBindRule {
	bindings := make(map[string][]vfioBindRule)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 4096), int(maxVFIOPciCfgBytes))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, rawVal, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "BIND" {
			continue
		}
		val := strings.TrimSpace(stripUnquotedShellComment(rawVal))
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		} else {
			val = strings.Trim(val, `"'`)
		}
		for _, tok := range strings.Fields(val) {
			addrPart, vidPidPart, hasID := strings.Cut(tok, "|")
			addr := normalizePCIAddress(addrPart)
			if addr == "" {
				continue
			}
			var rule vfioBindRule
			if hasID {
				normID := normalizeVendorDevicePair(vidPidPart)
				if normID == "" {
					continue
				}
				rule.vendorDevice = normID
			}
			bindings[addr] = append(bindings[addr], rule)
		}
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("HardwareInventory: error scanning vfio-pci.cfg: %v", err)
	}
	return bindings
}

func isVFIOConfigured(bindings map[string][]vfioBindRule, addr, vendorID, deviceID string) bool {
	if len(bindings) == 0 {
		return false
	}
	rules, ok := bindings[addr]
	if !ok {
		return false
	}
	pair := vendorID + ":" + deviceID
	for _, rule := range rules {
		if rule.vendorDevice == "" || rule.vendorDevice == pair {
			return true
		}
	}
	return false
}

func normalizePCIAddress(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if pciFullAddressRe.MatchString(s) {
		return s
	}
	if pciShortAddressRe.MatchString(s) {
		return "0000:" + s
	}
	return ""
}

func normalizeVendorDevicePair(raw string) string {
	vendor, device, ok := strings.Cut(strings.ToLower(strings.TrimSpace(raw)), ":")
	if !ok {
		return ""
	}
	vendor = strings.TrimPrefix(vendor, "0x")
	device = strings.TrimPrefix(device, "0x")
	if !hexID4Re.MatchString(vendor) || !hexID4Re.MatchString(device) {
		return ""
	}
	return vendor + ":" + device
}

func normalizePCIHex(raw string, width int) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "0x")
	if s == "" {
		return ""
	}
	for _, ch := range s {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return ""
		}
	}
	if len(s) < width {
		s = strings.Repeat("0", width-len(s)) + s
	}
	return s
}

func loadLspciRecords(ctx context.Context, runLspci func(context.Context) (string, error)) (map[string]lib.LspciRecord, error) {
	out, err := runLspci(ctx)
	if err != nil {
		return nil, err
	}
	records := make(map[string]lib.LspciRecord)
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		rec, ok := lib.ParseLspciRecord(line)
		if !ok {
			continue
		}
		records[strings.ToLower(rec.PCIID)] = rec
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("HardwareInventory: error scanning lspci output: %v", err)
	}
	return records, nil
}

func readSysfsSymlinkBase(path string) string {
	target, err := os.Readlink(path)
	if err != nil {
		return ""
	}
	base := filepath.Base(target)
	if base == "." || base == "/" || base == "" {
		return ""
	}
	return base
}

func readSysfsIOMMUGroup(path string) *int {
	base := readSysfsSymlinkBase(path)
	if base == "" {
		return nil
	}
	group, err := strconv.Atoi(base)
	if err != nil || group < 0 {
		return nil
	}
	return &group
}

// readBoundedSysfsAttr reads a small regular sysfs attribute file without
// following a symlink at the attribute leaf or reading unbounded data.
func readBoundedSysfsAttr(path string) string {
	data, err := lib.ReadBoundedRegularFile(path, maxSysfsAttrBytes)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
