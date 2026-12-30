package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func createFakePCIDevice(
	t *testing.T,
	pciRoot string,
	addr string,
	vendor string,
	device string,
	class string,
	driver string,
	iommuGroup string,
) {
	t.Helper()
	devDir := filepath.Join(pciRoot, addr)
	if err := os.MkdirAll(devDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", devDir, err)
	}
	writeAttr := func(name, val string) {
		if val == "" {
			return
		}
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(val+"\n"), 0o600); err != nil {
			t.Fatalf("write %s/%s: %v", addr, name, err)
		}
	}
	writeAttr("vendor", vendor)
	writeAttr("device", device)
	writeAttr("class", class)

	if driver != "" {
		if err := os.Symlink(filepath.Join("..", "..", "..", "bus", "pci", "drivers", driver), filepath.Join(devDir, "driver")); err != nil {
			t.Fatalf("symlink driver for %s: %v", addr, err)
		}
	}
	if iommuGroup != "" {
		if err := os.Symlink(filepath.Join("..", "..", "..", "kernel", "iommu_groups", iommuGroup), filepath.Join(devDir, "iommu_group")); err != nil {
			t.Fatalf("symlink iommu_group for %s: %v", addr, err)
		}
	}
}

func TestHardwareInventoryProvider_ListPCI_SysfsVFIOAndLspciEnrichment(t *testing.T) {
	tmp := t.TempDir()
	pciDir := filepath.Join(tmp, "pci")
	if err := os.MkdirAll(pciDir, 0o750); err != nil {
		t.Fatalf("mkdir pci: %v", err)
	}

	// Create out of order to verify deterministic address sorting.
	createFakePCIDevice(t, pciDir, "0000:02:00.0", "0x8086", "0x1533", "0x020000", "igb", "14")
	createFakePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")
	createFakePCIDevice(t, pciDir, "0000:00:00.0", "0x8086", "0x191f", "0x060000", "", "0")
	// Device configured in vfio-pci.cfg but currently bound to another driver.
	createFakePCIDevice(t, pciDir, "0000:01:00.1", "0x10de", "0x10f0", "0x040300", "snd_hda_intel", "12")

	vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
	if err := os.WriteFile(vfioCfg, []byte("BIND=\"0000:01:00.0|10de:1b80 0000:01:00.1|10de:10f0\"\n"), 0o600); err != nil {
		t.Fatalf("write vfio-pci.cfg: %v", err)
	}

	const sampleLspci = `0000:00:00.0 "Host bridge" "Intel Corporation" "Xeon E3-1200 v5/E3-1500 v5/6th Gen Core Processor Host Bridge/DRAM Registers" -r07 "Super Micro Computer Inc" "Device 0892"
0000:01:00.0 "VGA compatible controller" "NVIDIA Corporation" "GP104 [GeForce GTX 1080]" -ra1 "EVGA Corporation" "Device 6183"
0000:01:00.1 "Audio device" "NVIDIA Corporation" "GP104 High Definition Audio Controller" -ra1 "EVGA Corporation" "Device 6183"
0000:02:00.0 "Ethernet controller" "Intel Corporation" "I210 Gigabit Network Connection" -r03 "Super Micro Computer Inc" "Device 1533"
`

	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
		SysPCIDir:  pciDir,
		VFIOPciCfg: vfioCfg,
		RunLspci: func(_ context.Context) (string, error) {
			return sampleLspci, nil
		},
		Now: func() time.Time { return fixedNow },
	})

	list, err := provider.ListPCI(context.Background(), false)
	if err != nil {
		t.Fatalf("ListPCI returned error: %v", err)
	}
	if list.Count != 4 || len(list.Devices) != 4 {
		t.Fatalf("got count=%d len=%d, want 4", list.Count, len(list.Devices))
	}
	if !list.Timestamp.Equal(fixedNow) {
		t.Errorf("timestamp = %v, want %v", list.Timestamp, fixedNow)
	}

	// Verify deterministic sorting and IOMMU group 0 preservation.
	d0 := list.Devices[0]
	if d0.Address != "0000:00:00.0" || d0.VendorID != "8086" || d0.DeviceID != "191f" || d0.ClassCode != "060000" {
		t.Errorf("device[0] IDs mismatch: %+v", d0)
	}
	if d0.IOMMUGroup == nil || *d0.IOMMUGroup != 0 {
		t.Errorf("device[0] IOMMUGroup = %v, want 0", d0.IOMMUGroup)
	}
	if d0.Driver != "" || d0.VFIOBound || d0.VFIOConfigured {
		t.Errorf("device[0] driver/vfio mismatch: %+v", d0)
	}
	if d0.ClassName != "Host bridge" || d0.VendorName != "Intel Corporation" {
		t.Errorf("device[0] lspci names mismatch: %+v", d0)
	}

	// Verify VFIO-bound & configured GPU.
	d1 := list.Devices[1]
	if d1.Address != "0000:01:00.0" || d1.Driver != "vfio-pci" || !d1.VFIOBound || !d1.VFIOConfigured {
		t.Errorf("device[1] VFIO mismatch: %+v", d1)
	}
	if d1.IOMMUGroup == nil || *d1.IOMMUGroup != 12 {
		t.Errorf("device[1] IOMMUGroup = %v, want 12", d1.IOMMUGroup)
	}
	if d1.DeviceName != "GP104 [GeForce GTX 1080]" || d1.VendorName != "NVIDIA Corporation" || d1.ClassName != "VGA compatible controller" {
		t.Errorf("device[1] lspci enrichment mismatch: %+v", d1)
	}

	// Verify VFIO-configured but not currently bound audio function.
	d2 := list.Devices[2]
	if d2.Address != "0000:01:00.1" || d2.Driver != "snd_hda_intel" || d2.VFIOBound || !d2.VFIOConfigured {
		t.Errorf("device[2] VFIO mismatch: %+v", d2)
	}

	// Verify non-VFIO NIC.
	d3 := list.Devices[3]
	if d3.Address != "0000:02:00.0" || d3.Driver != "igb" || d3.VFIOBound || d3.VFIOConfigured {
		t.Errorf("device[3] mismatch: %+v", d3)
	}
}

func TestHardwareInventoryProvider_ListPCI_VMDDomain(t *testing.T) {
	tmp := t.TempDir()
	const addr = "10000:e1:00.0"
	createFakePCIDevice(t, tmp, addr, "0x8086", "0x0a54", "0x010802", "nvme", "5")
	vfioCfg := filepath.Join(t.TempDir(), "vfio-pci.cfg")
	if err := os.WriteFile(vfioCfg, []byte("BIND="+addr+"|8086:0a54\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
		SysPCIDir:  tmp,
		VFIOPciCfg: vfioCfg,
		RunLspci: func(context.Context) (string, error) {
			return addr + ` "Non-Volatile memory controller" "Intel Corporation" "NVMe Datacenter SSD"`, nil
		},
	})
	list, err := provider.ListPCI(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Devices) != 1 {
		t.Fatalf("got %d devices, want 1", len(list.Devices))
	}
	if d := list.Devices[0]; d.Address != addr || !d.VFIOConfigured || d.VendorName != "Intel Corporation" {
		t.Errorf("VMD device = %+v", d)
	}
}

func TestHardwareInventoryProvider_ListPCI_VFIOFilterDegradationAndEdgeCases(t *testing.T) {
	t.Run("vfioOnly filters to bound or configured devices and skips lspci when empty", func(t *testing.T) {
		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		createFakePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")
		createFakePCIDevice(t, pciDir, "0000:01:00.1", "0x10de", "0x10f0", "0x040300", "snd_hda_intel", "12")
		createFakePCIDevice(t, pciDir, "0000:02:00.0", "0x8086", "0x1533", "0x020000", "igb", "14")

		vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
		if err := os.WriteFile(vfioCfg, []byte("# comment\nBIND=0000:01:00.1|10de:10f0\n"), 0o600); err != nil {
			t.Fatalf("write vfio-pci.cfg: %v", err)
		}

		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return "", errors.New("lspci unavailable") },
		})

		list, err := provider.ListPCI(context.Background(), true)
		if err != nil {
			t.Fatalf("ListPCI(vfioOnly=true) error: %v", err)
		}
		if list.Count != 2 || len(list.Devices) != 2 {
			t.Fatalf("got count=%d, want 2: %+v", list.Count, list.Devices)
		}
		if list.Devices[0].Address != "0000:01:00.0" || !list.Devices[0].VFIOBound || list.Devices[0].VFIOConfigured {
			t.Errorf("device[0] mismatch: %+v", list.Devices[0])
		}
		if list.Devices[1].Address != "0000:01:00.1" || list.Devices[1].VFIOBound || !list.Devices[1].VFIOConfigured {
			t.Errorf("device[1] mismatch: %+v", list.Devices[1])
		}
		// Graceful lspci degradation leaves hex IDs intact and friendly names empty.
		if list.Devices[0].VendorID != "10de" || list.Devices[0].VendorName != "" {
			t.Errorf("expected hex ID fallback without lspci names: %+v", list.Devices[0])
		}

		// When no VFIO devices exist, lspci must not be called.
		noVFIOPCIDir := filepath.Join(tmp, "pci-novfio")
		if err := os.MkdirAll(noVFIOPCIDir, 0o750); err != nil {
			t.Fatalf("mkdir pci-novfio: %v", err)
		}
		createFakePCIDevice(t, noVFIOPCIDir, "0000:02:00.0", "0x8086", "0x1533", "0x020000", "igb", "14")
		var lspciCalls atomic.Int32
		noVFIOProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  noVFIOPCIDir,
			VFIOPciCfg: filepath.Join(tmp, "missing-vfio.cfg"),
			RunLspci: func(_ context.Context) (string, error) {
				lspciCalls.Add(1)
				return "", nil
			},
		})
		emptyList, err := noVFIOProvider.ListPCI(context.Background(), true)
		if err != nil {
			t.Fatalf("ListPCI(vfioOnly=true) on empty VFIO set error: %v", err)
		}
		if emptyList.Count != 0 || emptyList.Devices == nil || len(emptyList.Devices) != 0 {
			t.Fatalf("expected non-nil empty devices slice, got %+v", emptyList)
		}
		if lspciCalls.Load() != 0 {
			t.Errorf("lspci called %d times, want 0 when no devices match", lspciCalls.Load())
		}
	})

	t.Run("vfio-pci.cfg variations, symlink rejection, and real-style sysfs device symlinks", func(t *testing.T) {
		tmp := t.TempDir()
		realDevices := filepath.Join(tmp, "devices")
		pciDir := filepath.Join(tmp, "bus", "pci", "devices")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pciDir: %v", err)
		}

		// Create actual device dirs under /devices and symlink from /bus/pci/devices like real Linux sysfs.
		createFakePCIDevice(t, realDevices, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "", "")
		createFakePCIDevice(t, realDevices, "0000:02:00.0", "0x8086", "0x1533", "0x020000", "igb", "3")
		createFakePCIDevice(t, realDevices, "0000:03:00.0", "0x144d", "0xa808", "0x010802", "nvme", "5")
		for _, addr := range []string{"0000:01:00.0", "0000:02:00.0", "0000:03:00.0"} {
			if err := os.Symlink(filepath.Join(realDevices, addr), filepath.Join(pciDir, addr)); err != nil {
				t.Fatalf("symlink pci device %s: %v", addr, err)
			}
		}
		// Non-PCI junk file should be skipped.
		if err := os.WriteFile(filepath.Join(pciDir, "not-a-pci-addr"), []byte("ignore"), 0o600); err != nil {
			t.Fatalf("write junk file: %v", err)
		}

		// Short address (01:00.0|10DE:1B80), bare address (0000:02:00.0), and mismatched vendor:device on 0000:03:00.0.
		vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
		if err := os.WriteFile(vfioCfg, []byte("BIND='01:00.0|10DE:1B80 0000:02:00.0 0000:03:00.0|dead:beef'\n"), 0o600); err != nil {
			t.Fatalf("write vfio-pci.cfg: %v", err)
		}

		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return "", errors.New("absent") },
		})

		list, err := provider.ListPCI(context.Background(), false)
		if err != nil {
			t.Fatalf("ListPCI error: %v", err)
		}
		if list.Count != 3 {
			t.Fatalf("count = %d, want 3", list.Count)
		}
		if !list.Devices[0].VFIOConfigured || list.Devices[0].IOMMUGroup != nil {
			t.Errorf("0000:01:00.0 expected vfio_configured=true and nil iommu_group: %+v", list.Devices[0])
		}
		if !list.Devices[1].VFIOConfigured {
			t.Errorf("0000:02:00.0 expected bare address vfio_configured=true: %+v", list.Devices[1])
		}
		if list.Devices[2].VFIOConfigured {
			t.Errorf("0000:03:00.0 with mismatched vendor:device must not be vfio_configured: %+v", list.Devices[2])
		}

		// Symlinked vfio-pci.cfg must be refused gracefully (vfio_configured=false, no error).
		symlinkCfg := filepath.Join(tmp, "vfio-link.cfg")
		if err := os.Symlink(vfioCfg, symlinkCfg); err != nil {
			t.Fatalf("symlink vfio-pci.cfg: %v", err)
		}
		symlinkProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: symlinkCfg,
			RunLspci:   func(_ context.Context) (string, error) { return "", errors.New("absent") },
		})
		symList, err := symlinkProvider.ListPCI(context.Background(), false)
		if err != nil {
			t.Fatalf("ListPCI with symlink vfio-pci.cfg error: %v", err)
		}
		for _, d := range symList.Devices {
			if d.VFIOConfigured {
				t.Errorf("symlink vfio-pci.cfg must be ignored, got vfio_configured=true on %s", d.Address)
			}
		}
	})

	t.Run("missing sysfs PCI directory returns ErrPCIInventoryUnavailable and canceled context propagates", func(t *testing.T) {
		tmp := t.TempDir()
		missingProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir: filepath.Join(tmp, "does-not-exist"),
		})
		if _, err := missingProvider.ListPCI(context.Background(), false); !errors.Is(err, ErrPCIInventoryUnavailable) {
			t.Fatalf("err = %v, want ErrPCIInventoryUnavailable", err)
		}

		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		createFakePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "1")
		cancelCtx, cancel := context.WithCancel(context.Background())
		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: filepath.Join(tmp, "missing.cfg"),
			RunLspci: func(runCtx context.Context) (string, error) {
				cancel()
				return "", runCtx.Err()
			},
		})
		if _, err := provider.ListPCI(cancelCtx, false); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ListPCI err = %v, want context.Canceled", err)
		}
	})
}

func createFakeUSBDevice(
	t *testing.T,
	usbRoot string,
	nodeName string,
	attrs map[string]string,
) {
	t.Helper()
	devDir := filepath.Join(usbRoot, nodeName)
	if err := os.MkdirAll(devDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", devDir, err)
	}
	for k, v := range attrs {
		if err := os.WriteFile(filepath.Join(devDir, k), []byte(v+"\n"), 0o600); err != nil {
			t.Fatalf("write %s/%s: %v", nodeName, k, err)
		}
	}
}

func TestHardwareInventoryProvider_ListUSB_SysfsPrivacySortingAndLsusb(t *testing.T) {
	tmp := t.TempDir()
	usbDir := filepath.Join(tmp, "usb")
	if err := os.MkdirAll(usbDir, 0o750); err != nil {
		t.Fatalf("mkdir usb: %v", err)
	}

	// Out-of-order devices plus interface sub-entries containing ':'.
	createFakeUSBDevice(t, usbDir, "2-1", map[string]string{
		"busnum":       "2",
		"devnum":       "3",
		"idVendor":     "0781",
		"idProduct":    "5567",
		"manufacturer": "SanDisk",
		"product":      "Cruzer Blade",
		"speed":        "480",
		"bDeviceClass": "00",
		"bMaxPower":    "200mA",
		"serial":       "SUPER-SECRET-USB-SERIAL-99999",
	})
	// Interface sub-entry must be skipped.
	createFakeUSBDevice(t, usbDir, "2-1:1.0", map[string]string{
		"busnum":    "2",
		"devnum":    "3",
		"idVendor":  "0781",
		"idProduct": "5567",
	})
	// Root hub without sysfs manufacturer/product (relies on lsusb fallback).
	createFakeUSBDevice(t, usbDir, "usb1", map[string]string{
		"busnum":       "1",
		"devnum":       "1",
		"idVendor":     "1d6b",
		"idProduct":    "0002",
		"speed":        "480",
		"bDeviceClass": "09",
		"bMaxPower":    "0mA",
		"serial":       "0000:00:14.0",
	})
	// Device on bus 1, dev 10 (numeric sort must put dev 2 before dev 10).
	createFakeUSBDevice(t, usbDir, "1-4", map[string]string{
		"busnum":       "1",
		"devnum":       "10",
		"idVendor":     "051d",
		"idProduct":    "0002",
		"manufacturer": "American Power Conversion",
		"product":      "Back-UPS RS 1500G",
		"speed":        "12",
		"bDeviceClass": "00",
		"bMaxPower":    "2mA",
		"serial":       "APC-PRIVATE-SERIAL-1234",
	})
	createFakeUSBDevice(t, usbDir, "1-2", map[string]string{
		"busnum":       "1",
		"devnum":       "2",
		"idVendor":     "046d",
		"idProduct":    "c52b",
		"speed":        "12",
		"bDeviceClass": "00",
		"bMaxPower":    "98mA",
	})
	// Malformed entry missing idVendor/idProduct must be skipped.
	createFakeUSBDevice(t, usbDir, "bad-entry", map[string]string{
		"busnum": "9",
	})

	const sampleLsusb = `Bus 001 Device 001: ID 1d6b:0002 Linux Foundation 2.0 root hub
Bus 001 Device 002: ID 046d:c52b Logitech, Inc. Unifying Receiver
Bus 001 Device 010: ID 051d:0002 American Power Conversion Uninterruptible Power Supply
Bus 002 Device 003: ID 0781:5567 SanDisk Corp. Cruzer Blade
`

	fixedNow := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
		SysUSBDir: usbDir,
		RunLsusb: func(_ context.Context) (string, error) {
			return sampleLsusb, nil
		},
		Now: func() time.Time { return fixedNow },
	})

	list, err := provider.ListUSB(context.Background())
	if err != nil {
		t.Fatalf("ListUSB error: %v", err)
	}
	if list.Count != 4 || len(list.Devices) != 4 {
		t.Fatalf("got count=%d len=%d, want 4: %+v", list.Count, len(list.Devices), list.Devices)
	}
	if !list.Timestamp.Equal(fixedNow) {
		t.Errorf("timestamp = %v, want %v", list.Timestamp, fixedNow)
	}

	// Deterministic numeric sort: (1,1), (1,2), (1,10), (2,3).
	wantOrder := [][2]int{{1, 1}, {1, 2}, {1, 10}, {2, 3}}
	for i, want := range wantOrder {
		if list.Devices[i].Bus != want[0] || list.Devices[i].Device != want[1] {
			t.Errorf("device[%d] bus/dev = (%d,%d), want (%d,%d)", i, list.Devices[i].Bus, list.Devices[i].Device, want[0], want[1])
		}
	}

	// Root hub gets lsusb description and product fallback.
	if list.Devices[0].Description != "Linux Foundation 2.0 root hub" || list.Devices[0].Product != "Linux Foundation 2.0 root hub" {
		t.Errorf("device[0] lsusb fallback mismatch: %+v", list.Devices[0])
	}
	if list.Devices[0].Class != "09" || list.Devices[0].MaxPower != "0mA" || list.Devices[0].Speed != "480" {
		t.Errorf("device[0] attrs mismatch: %+v", list.Devices[0])
	}

	// SanDisk keeps sysfs manufacturer/product and also carries lsusb description.
	d3 := list.Devices[3]
	if d3.VendorID != "0781" || d3.ProductID != "5567" ||
		d3.Manufacturer != "SanDisk" || d3.Product != "Cruzer Blade" ||
		d3.Description != "SanDisk Corp. Cruzer Blade" ||
		d3.Speed != "480" || d3.Class != "00" || d3.MaxPower != "200mA" {
		t.Errorf("device[3] mismatch: %+v", d3)
	}

	// Privacy assertion: USB serial numbers MUST NEVER appear in serialized JSON.
	rawJSON, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal USBDeviceList: %v", err)
	}
	jsonStr := string(rawJSON)
	for _, forbidden := range []string{"serial", "SUPER-SECRET-USB-SERIAL-99999", "APC-PRIVATE-SERIAL-1234", "0000:00:14.0"} {
		if strings.Contains(strings.ToLower(jsonStr), strings.ToLower(forbidden)) {
			t.Errorf("USB JSON leaked forbidden serial token %q: %s", forbidden, jsonStr)
		}
	}
}

func TestHardwareInventoryProvider_ListUSB_DegradationAndErrors(t *testing.T) {
	t.Run("degrades gracefully when lsusb is absent or fails", func(t *testing.T) {
		tmp := t.TempDir()
		realUSB := filepath.Join(tmp, "devices")
		usbDir := filepath.Join(tmp, "bus", "usb", "devices")
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}
		createFakeUSBDevice(t, realUSB, "1-1", map[string]string{
			"busnum":       "1",
			"devnum":       "2",
			"idVendor":     "0781",
			"idProduct":    "5567",
			"manufacturer": "SanDisk",
			"product":      "Cruzer Blade",
			"speed":        "480",
			"bDeviceClass": "00",
			"bMaxPower":    "200mA",
		})
		// Symlink device directory to mirror real Linux /sys/bus/usb/devices layout.
		if err := os.Symlink(filepath.Join(realUSB, "1-1"), filepath.Join(usbDir, "1-1")); err != nil {
			t.Fatalf("symlink usb device: %v", err)
		}

		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb:  func(_ context.Context) (string, error) { return "", errors.New("lsusb missing") },
		})

		list, err := provider.ListUSB(context.Background())
		if err != nil {
			t.Fatalf("ListUSB error: %v", err)
		}
		if list.Count != 1 || list.Devices[0].Manufacturer != "SanDisk" || list.Devices[0].Description != "" {
			t.Errorf("degraded USB response mismatch: %+v", list)
		}
	})

	t.Run("empty USB directory skips lsusb, missing dir returns ErrUSBInventoryUnavailable, canceled ctx propagates", func(t *testing.T) {
		tmp := t.TempDir()
		emptyUSB := filepath.Join(tmp, "empty-usb")
		if err := os.MkdirAll(emptyUSB, 0o750); err != nil {
			t.Fatalf("mkdir empty-usb: %v", err)
		}
		var lsusbCalls atomic.Int32
		emptyProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysUSBDir: emptyUSB,
			RunLsusb: func(_ context.Context) (string, error) {
				lsusbCalls.Add(1)
				return "", nil
			},
		})
		list, err := emptyProvider.ListUSB(context.Background())
		if err != nil {
			t.Fatalf("empty ListUSB error: %v", err)
		}
		if list.Count != 0 || list.Devices == nil || len(list.Devices) != 0 {
			t.Fatalf("expected empty non-nil slice, got %+v", list)
		}
		if lsusbCalls.Load() != 0 {
			t.Errorf("lsusb called %d times on empty dir, want 0", lsusbCalls.Load())
		}

		missingProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysUSBDir: filepath.Join(tmp, "missing-usb"),
		})
		if _, err := missingProvider.ListUSB(context.Background()); !errors.Is(err, ErrUSBInventoryUnavailable) {
			t.Fatalf("missing USB err = %v, want ErrUSBInventoryUnavailable", err)
		}

		usbDir := filepath.Join(tmp, "usb-cancel")
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb-cancel: %v", err)
		}
		createFakeUSBDevice(t, usbDir, "1-1", map[string]string{
			"busnum":    "1",
			"devnum":    "2",
			"idVendor":  "0781",
			"idProduct": "5567",
		})
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelProvider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb: func(runCtx context.Context) (string, error) {
				cancel()
				return "", runCtx.Err()
			},
		})
		if _, err := cancelProvider.ListUSB(cancelCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ListUSB err = %v, want context.Canceled", err)
		}
	})
}

func TestParseVFIOPciCfg_InlineComments(t *testing.T) {
	cfg := strings.Join([]string{
		`# Full line comment`,
		`BIND="0000:01:00.0|10de:1b80" # GPU (old 0000:09:00.0|dead:beef)`,
		`BIND='0000:01:00.1|10de:10f0' # GPU audio 0000:0a:00.0`,
		`BIND=0000:02:00.0|8086:1533 # NIC 0000:0b:00.0`,
		`BIND="0000:03:00.0"#tight comment 0000:0c:00.0`,
	}, "\n")

	bindings := parseVFIOPciCfg(strings.NewReader(cfg))

	if !isVFIOConfigured(bindings, "0000:01:00.0", "10de", "1b80") {
		t.Error("expected double-quoted BIND with inline comment to match 0000:01:00.0")
	}
	if !isVFIOConfigured(bindings, "0000:01:00.1", "10de", "10f0") {
		t.Error("expected single-quoted BIND with inline comment to match 0000:01:00.1")
	}
	if !isVFIOConfigured(bindings, "0000:02:00.0", "8086", "1533") {
		t.Error("expected unquoted BIND with inline comment to match 0000:02:00.0")
	}
	if !isVFIOConfigured(bindings, "0000:03:00.0", "144d", "a808") {
		t.Error("expected tight inline comment after quote to match bare 0000:03:00.0")
	}
	for _, commentedAddr := range []string{"0000:09:00.0", "0000:0a:00.0", "0000:0b:00.0", "0000:0c:00.0"} {
		if _, ok := bindings[commentedAddr]; ok {
			t.Errorf("commented-out address %s must not be parsed as a VFIO binding", commentedAddr)
		}
	}
}

func TestCommandInflightGuard_SkipsWedgedSubprocessAndDegradesToSysfs(t *testing.T) {
	t.Run("wedged done channel skips spawning second subprocess until child exits", func(t *testing.T) {
		stuckDone := make(chan struct{})
		var calls atomic.Int32
		g := &commandInflightGuard{
			errBusy: errLspciInFlight,
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				n := calls.Add(1)
				if n == 1 {
					return "", stuckDone, errors.New("command lspci did not finish within 5s: context deadline exceeded")
				}
				closed := make(chan struct{})
				close(closed)
				return `0000:01:00.0 "VGA compatible controller" "NVIDIA Corporation" "GP104"`, closed, nil
			},
		}

		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		createFakePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")

		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: filepath.Join(tmp, "missing.cfg"),
			RunLspci: func(ctx context.Context) (string, error) {
				return g.exec(ctx, pciUSBCommandTimeout, "lspci", "-Dmm")
			},
		})

		// First ListPCI triggers wedged lspci -> degrades cleanly to sysfs-only.
		list1, err := provider.ListPCI(context.Background(), false)
		if err != nil {
			t.Fatalf("first ListPCI error = %v", err)
		}
		if list1.Count != 1 || list1.Devices[0].VendorID != "10de" || list1.Devices[0].VendorName != "" {
			t.Fatalf("first ListPCI unexpected result: %+v", list1)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls after first ListPCI = %d, want 1", calls.Load())
		}

		// Second ListPCI while first child is still wedged skips spawning a second subprocess.
		list2, err := provider.ListPCI(context.Background(), false)
		if err != nil {
			t.Fatalf("second ListPCI error = %v", err)
		}
		if list2.Count != 1 || list2.Devices[0].VendorID != "10de" || list2.Devices[0].VendorName != "" {
			t.Fatalf("second ListPCI unexpected sysfs-only fallback: %+v", list2)
		}
		if calls.Load() != 1 {
			t.Fatalf("wedged child must prevent second subprocess spawn, got calls = %d", calls.Load())
		}

		// Once wedged child exits, enrichment recovers automatically.
		close(stuckDone)
		list3, err := provider.ListPCI(context.Background(), false)
		if err != nil {
			t.Fatalf("third ListPCI error = %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls after recovery = %d, want 2", calls.Load())
		}
		if list3.Devices[0].VendorName != "NVIDIA Corporation" || list3.Devices[0].DeviceName != "GP104" {
			t.Errorf("expected recovered lspci enrichment, got %+v", list3.Devices[0])
		}
	})

	t.Run("wedged lsusb guard skips second subprocess and degrades cleanly to sysfs", func(t *testing.T) {
		stuckDone := make(chan struct{})
		defer close(stuckDone)
		var calls atomic.Int32
		g := &commandInflightGuard{
			errBusy: errLsusbInFlight,
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				calls.Add(1)
				return "", stuckDone, errors.New("command lsusb timed out")
			},
		}

		tmp := t.TempDir()
		usbDir := filepath.Join(tmp, "usb")
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}
		createFakeUSBDevice(t, usbDir, "1-1", map[string]string{
			"busnum":       "1",
			"devnum":       "2",
			"idVendor":     "0781",
			"idProduct":    "5567",
			"manufacturer": "SanDisk",
			"product":      "Cruzer Blade",
		})

		provider := NewHardwareInventoryProvider(HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb: func(ctx context.Context) (string, error) {
				return g.exec(ctx, pciUSBCommandTimeout, "lsusb")
			},
		})

		for attempt := 1; attempt <= 2; attempt++ {
			list, err := provider.ListUSB(context.Background())
			if err != nil {
				t.Fatalf("attempt %d ListUSB error = %v", attempt, err)
			}
			if list.Count != 1 || list.Devices[0].Manufacturer != "SanDisk" || list.Devices[0].Description != "" {
				t.Fatalf("attempt %d ListUSB unexpected result: %+v", attempt, list)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("wedged lsusb must prevent second subprocess spawn, got calls = %d", calls.Load())
		}
	})

	t.Run("concurrent invocation returns busy error without spawning second subprocess", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		g := &commandInflightGuard{
			errBusy: errLspciInFlight,
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				calls.Add(1)
				close(started)
				<-release
				closed := make(chan struct{})
				close(closed)
				return "ok", closed, nil
			},
		}

		firstDone := make(chan error, 1)
		go func() {
			_, err := g.exec(context.Background(), pciUSBCommandTimeout, "lspci", "-Dmm")
			firstDone <- err
		}()

		<-started
		if _, err := g.exec(context.Background(), pciUSBCommandTimeout, "lspci", "-Dmm"); !errors.Is(err, errLspciInFlight) {
			t.Fatalf("concurrent exec err = %v, want errLspciInFlight", err)
		}
		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first exec err = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})
}
