package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

const sampleAPILspciOutput = `0000:00:00.0 "Host bridge" "Intel Corporation" "Xeon Host Bridge" -r07
0000:01:00.0 "VGA compatible controller" "NVIDIA Corporation" "GP104 [GeForce GTX 1080]" -ra1
0000:01:00.1 "Audio device" "NVIDIA Corporation" "GP104 High Definition Audio Controller" -ra1
`

const sampleAPILsusbOutput = `Bus 001 Device 001: ID 1d6b:0002 Linux Foundation 2.0 root hub
Bus 001 Device 002: ID 0781:5567 SanDisk Corp. Cruzer Blade
`

func writeFixturePCIDevice(t *testing.T, pciDir, addr, vendor, device, class, driver, iommuGroup string) {
	t.Helper()
	devDir := filepath.Join(pciDir, addr)
	if err := os.MkdirAll(devDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", devDir, err)
	}
	for name, val := range map[string]string{"vendor": vendor, "device": device, "class": class} {
		if err := os.WriteFile(filepath.Join(devDir, name), []byte(val+"\n"), 0o600); err != nil {
			t.Fatalf("write %s/%s: %v", addr, name, err)
		}
	}
	if driver != "" {
		if err := os.Symlink(filepath.Join("..", "..", "drivers", driver), filepath.Join(devDir, "driver")); err != nil {
			t.Fatalf("symlink driver %s: %v", addr, err)
		}
	}
	if iommuGroup != "" {
		if err := os.Symlink(filepath.Join("..", "..", "iommu_groups", iommuGroup), filepath.Join(devDir, "iommu_group")); err != nil {
			t.Fatalf("symlink iommu_group %s: %v", addr, err)
		}
	}
}

func writeFixtureUSBDevice(t *testing.T, usbDir, node string, attrs map[string]string) {
	t.Helper()
	devDir := filepath.Join(usbDir, node)
	if err := os.MkdirAll(devDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", devDir, err)
	}
	for k, v := range attrs {
		if err := os.WriteFile(filepath.Join(devDir, k), []byte(v+"\n"), 0o600); err != nil {
			t.Fatalf("write %s/%s: %v", node, k, err)
		}
	}
}

func setupHardwareInventoryAPIServer(
	t *testing.T,
	ctx *domain.Context,
	opts collectors.HardwareInventoryOptions,
) *Server {
	t.Helper()
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC) }
	}
	server := NewServer(ctx)
	server.SetHardwareInventoryProvider(collectors.NewHardwareInventoryProvider(opts))
	t.Cleanup(server.Stop)
	return server
}

func TestHardwarePCIHTTP_EndpointsFilterAndErrors(t *testing.T) {
	t.Run("GET /api/v1/hardware/pci returns devices, preserves iommu_group 0, filters vfio_only, validates bool", func(t *testing.T) {
		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		writeFixturePCIDevice(t, pciDir, "0000:00:00.0", "0x8086", "0x191f", "0x060000", "", "0")
		writeFixturePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")
		writeFixturePCIDevice(t, pciDir, "0000:01:00.1", "0x10de", "0x10f0", "0x040300", "snd_hda_intel", "12")

		vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
		if err := os.WriteFile(vfioCfg, []byte("BIND=\"0000:01:00.0|10de:1b80 0000:01:00.1|10de:10f0\"\n"), 0o600); err != nil {
			t.Fatalf("write vfio-pci.cfg: %v", err)
		}

		server := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return sampleAPILspciOutput, nil },
		})

		// Full PCI list.
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/hardware/pci status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), `"iommu_group":0`) {
			t.Errorf("expected iommu_group 0 in JSON body: %s", rr.Body.String())
		}
		var all dto.PCIDeviceList
		if err := json.Unmarshal(rr.Body.Bytes(), &all); err != nil {
			t.Fatalf("unmarshal PCI list: %v", err)
		}
		if all.Count != 3 || len(all.Devices) != 3 {
			t.Fatalf("got count=%d len=%d, want 3", all.Count, len(all.Devices))
		}
		if all.Devices[1].DeviceName != "GP104 [GeForce GTX 1080]" || !all.Devices[1].VFIOBound || !all.Devices[1].VFIOConfigured {
			t.Errorf("device[1] mismatch: %+v", all.Devices[1])
		}

		// ?vfio_only=true returns only VFIO-bound or VFIO-configured devices.
		vfioRR := httptest.NewRecorder()
		server.router.ServeHTTP(vfioRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci?vfio_only=true", nil))
		if vfioRR.Code != http.StatusOK {
			t.Fatalf("GET ?vfio_only=true status = %d, want 200; body=%s", vfioRR.Code, vfioRR.Body.String())
		}
		var filtered dto.PCIDeviceList
		if err := json.Unmarshal(vfioRR.Body.Bytes(), &filtered); err != nil {
			t.Fatalf("unmarshal filtered PCI list: %v", err)
		}
		if filtered.Count != 2 || len(filtered.Devices) != 2 {
			t.Fatalf("filtered count=%d len=%d, want 2: %+v", filtered.Count, len(filtered.Devices), filtered.Devices)
		}
		if filtered.Devices[0].Address != "0000:01:00.0" || filtered.Devices[1].Address != "0000:01:00.1" {
			t.Errorf("unexpected filtered addresses: %+v", filtered.Devices)
		}

		// Invalid boolean query returns 400 Bad Request.
		badRR := httptest.NewRecorder()
		server.router.ServeHTTP(badRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci?vfio_only=maybe", nil))
		if badRR.Code != http.StatusBadRequest {
			t.Fatalf("invalid vfio_only status = %d, want 400; body=%s", badRR.Code, badRR.Body.String())
		}
	})

	t.Run("GET /api/v1/hardware/pci degrades gracefully when lspci and vfio-pci.cfg are absent", func(t *testing.T) {
		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		writeFixturePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")

		server := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: filepath.Join(tmp, "nonexistent-vfio.cfg"),
			RunLspci:   func(_ context.Context) (string, error) { return "", errors.New("lspci not found") },
		})

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("degraded GET /api/v1/hardware/pci status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		var list dto.PCIDeviceList
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if list.Count != 1 || list.Devices[0].VendorID != "10de" || list.Devices[0].VendorName != "" || list.Devices[0].VFIOConfigured {
			t.Errorf("degraded PCI device mismatch: %+v", list)
		}
	})

	t.Run("GET /api/v1/hardware/pci returns 503 on missing sysfs and 408/504 on canceled/timed-out context", func(t *testing.T) {
		tmp := t.TempDir()
		missingServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysPCIDir: filepath.Join(tmp, "missing-pci"),
		})
		rr := httptest.NewRecorder()
		missingServer.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci", nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing sysfs status = %d, want 503; body=%s", rr.Code, rr.Body.String())
		}

		pciDir := filepath.Join(tmp, "pci")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		writeFixturePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: filepath.Join(tmp, "missing.cfg"),
			RunLspci: func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})
		cancelRR := httptest.NewRecorder()
		cancelServer.router.ServeHTTP(cancelRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci", nil).WithContext(cancelCtx))
		if cancelRR.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled status = %d, want 408; body=%s", cancelRR.Code, cancelRR.Body.String())
		}

		timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer timeoutCancel()
		timeoutServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			VFIOPciCfg: filepath.Join(tmp, "missing.cfg"),
			RunLspci: func(runCtx context.Context) (string, error) {
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})
		timeoutRR := httptest.NewRecorder()
		timeoutServer.router.ServeHTTP(timeoutRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/pci", nil).WithContext(timeoutCtx))
		if timeoutRR.Code != http.StatusGatewayTimeout {
			t.Fatalf("timed-out status = %d, want 504; body=%s", timeoutRR.Code, timeoutRR.Body.String())
		}
	})
}

func TestHardwareUSBHTTP_EndpointsPrivacyDegradationAndErrors(t *testing.T) {
	t.Run("GET /api/v1/hardware/usb returns enriched USB devices and strictly omits serial numbers", func(t *testing.T) {
		tmp := t.TempDir()
		usbDir := filepath.Join(tmp, "usb")
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}
		writeFixtureUSBDevice(t, usbDir, "usb1", map[string]string{
			"busnum":       "1",
			"devnum":       "1",
			"idVendor":     "1d6b",
			"idProduct":    "0002",
			"speed":        "480",
			"bDeviceClass": "09",
			"bMaxPower":    "0mA",
		})
		writeFixtureUSBDevice(t, usbDir, "1-1", map[string]string{
			"busnum":       "1",
			"devnum":       "2",
			"idVendor":     "0781",
			"idProduct":    "5567",
			"manufacturer": "SanDisk",
			"product":      "Cruzer Blade",
			"speed":        "480",
			"bDeviceClass": "00",
			"bMaxPower":    "200mA",
			"serial":       "TOP-SECRET-USB-SERIAL-XYZ",
		})
		writeFixtureUSBDevice(t, usbDir, "1-1:1.0", map[string]string{
			"busnum":    "1",
			"devnum":    "2",
			"idVendor":  "0781",
			"idProduct": "5567",
		})

		server := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb:  func(_ context.Context) (string, error) { return sampleAPILsusbOutput, nil },
		})

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/usb", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/hardware/usb status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}

		body := rr.Body.String()
		if strings.Contains(strings.ToLower(body), "serial") || strings.Contains(body, "TOP-SECRET-USB-SERIAL-XYZ") {
			t.Fatalf("GET /api/v1/hardware/usb leaked USB serial: %s", body)
		}

		var list dto.USBDeviceList
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("unmarshal USB list: %v", err)
		}
		if list.Count != 2 || len(list.Devices) != 2 {
			t.Fatalf("got count=%d len=%d, want 2", list.Count, len(list.Devices))
		}
		if list.Devices[1].Manufacturer != "SanDisk" || list.Devices[1].Description != "SanDisk Corp. Cruzer Blade" {
			t.Errorf("device[1] mismatch: %+v", list.Devices[1])
		}
	})

	t.Run("GET /api/v1/hardware/usb degrades when lsusb fails and returns 503/408/504 on errors", func(t *testing.T) {
		tmp := t.TempDir()
		missingServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysUSBDir: filepath.Join(tmp, "missing-usb"),
		})
		rr := httptest.NewRecorder()
		missingServer.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/usb", nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing USB sysfs status = %d, want 503", rr.Code)
		}

		usbDir := filepath.Join(tmp, "usb")
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}
		writeFixtureUSBDevice(t, usbDir, "1-1", map[string]string{
			"busnum":    "1",
			"devnum":    "2",
			"idVendor":  "0781",
			"idProduct": "5567",
		})

		degradedServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb:  func(_ context.Context) (string, error) { return "", errors.New("lsusb missing") },
		})
		degRR := httptest.NewRecorder()
		degradedServer.router.ServeHTTP(degRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/usb", nil))
		if degRR.Code != http.StatusOK {
			t.Fatalf("degraded USB status = %d, want 200", degRR.Code)
		}

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb: func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})
		cancelRR := httptest.NewRecorder()
		cancelServer.router.ServeHTTP(cancelRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/usb", nil).WithContext(cancelCtx))
		if cancelRR.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled USB status = %d, want 408", cancelRR.Code)
		}

		timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer timeoutCancel()
		timeoutServer := setupHardwareInventoryAPIServer(t, &domain.Context{Hub: domain.NewEventBus(8)}, collectors.HardwareInventoryOptions{
			SysUSBDir: usbDir,
			RunLsusb: func(runCtx context.Context) (string, error) {
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})
		timeoutRR := httptest.NewRecorder()
		timeoutServer.router.ServeHTTP(timeoutRR, httptest.NewRequest(http.MethodGet, "/api/v1/hardware/usb", nil).WithContext(timeoutCtx))
		if timeoutRR.Code != http.StatusGatewayTimeout {
			t.Fatalf("timed-out USB status = %d, want 504", timeoutRR.Code)
		}
	})
}

func TestHardwareInventoryHTTP_AuthAndLazyProviderInit(t *testing.T) {
	t.Run("API_TOKEN protects both hardware inventory endpoints", func(t *testing.T) {
		tmp := t.TempDir()
		pciDir := filepath.Join(tmp, "pci")
		usbDir := filepath.Join(tmp, "usb")
		if err := os.MkdirAll(pciDir, 0o750); err != nil {
			t.Fatalf("mkdir pci: %v", err)
		}
		if err := os.MkdirAll(usbDir, 0o750); err != nil {
			t.Fatalf("mkdir usb: %v", err)
		}

		server := setupHardwareInventoryAPIServer(t, &domain.Context{
			Config: domain.Config{APIToken: "secret-hw-token"},
			Hub:    domain.NewEventBus(8),
		}, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: filepath.Join(tmp, "missing.cfg"),
		})

		for _, endpoint := range []string{"/api/v1/hardware/pci", "/api/v1/hardware/usb"} {
			unauthRR := httptest.NewRecorder()
			server.router.ServeHTTP(unauthRR, httptest.NewRequest(http.MethodGet, endpoint, nil))
			if unauthRR.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated %s status = %d, want 401", endpoint, unauthRR.Code)
			}

			authReq := httptest.NewRequest(http.MethodGet, endpoint, nil)
			authReq.Header.Set("Authorization", "Bearer secret-hw-token")
			authRR := httptest.NewRecorder()
			server.router.ServeHTTP(authRR, authReq)
			if authRR.Code != http.StatusOK {
				t.Fatalf("authenticated %s status = %d, want 200; body=%s", endpoint, authRR.Code, authRR.Body.String())
			}
		}
	})

	t.Run("SetHardwareInventoryProvider(nil) lazily initializes a single thread-safe instance", func(t *testing.T) {
		server := NewServer(&domain.Context{Hub: domain.NewEventBus(8)})
		t.Cleanup(server.Stop)

		server.SetHardwareInventoryProvider(nil)

		const workers = 8
		got := make([]*collectors.HardwareInventoryProvider, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				got[idx] = server.GetHardwareInventoryProvider()
			}(i)
		}
		close(start)
		wg.Wait()

		if got[0] == nil {
			t.Fatal("expected lazily initialized HardwareInventoryProvider")
		}
		for i := 1; i < workers; i++ {
			if got[i] != got[0] {
				t.Fatalf("worker %d got %p, want %p", i, got[i], got[0])
			}
		}
	})
}
