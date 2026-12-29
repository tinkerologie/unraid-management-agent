package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

const mcpSampleLspciOutput = `0000:00:00.0 "Host bridge" "Intel Corporation" "Xeon Host Bridge" -r07
0000:01:00.0 "VGA compatible controller" "NVIDIA Corporation" "GP104 [GeForce GTX 1080]" -ra1
0000:01:00.1 "Audio device" "NVIDIA Corporation" "GP104 High Definition Audio Controller" -ra1
`

const mcpSampleLsusbOutput = `Bus 001 Device 001: ID 1d6b:0002 Linux Foundation 2.0 root hub
Bus 001 Device 002: ID 0781:5567 SanDisk Corp. Cruzer Blade
`

func writeMCPFixturePCIDevice(t *testing.T, pciDir, addr, vendor, device, class, driver, iommuGroup string) {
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

func writeMCPFixtureUSBDevice(t *testing.T, usbDir, node string, attrs map[string]string) {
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

func setupMCPHardwareInventoryEnv(
	t *testing.T,
	opts collectors.HardwareInventoryOptions,
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *api.Server, *mcp.ClientSession, *domain.ToolPolicyStore) {
	t.Helper()
	if opts.Now == nil {
		fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		opts.Now = func() time.Time { return fixedNow }
	}
	provider := collectors.NewHardwareInventoryProvider(opts)

	ctx := &domain.Context{
		Hub: domain.NewEventBus(16),
		Config: domain.Config{
			Version:    "test-1.0.0",
			Port:       8043,
			ReadOnly:   readOnly,
			ToolPolicy: policies,
		},
	}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)
	apiSrv.SetHardwareInventoryProvider(provider)

	server := NewServer(ctx, apiSrv)
	store := domain.NewToolPolicyStore(t.TempDir(), policies)
	server.SetToolPolicyStore(store)
	if networkWriteLock {
		server.SetNetworkWriteLock(true)
	}
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize MCP server: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	t.Cleanup(cleanup)
	return server, apiSrv, cs, store
}

func populateSampleMCPHardwareSysfs(t *testing.T) (string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	pciDir := filepath.Join(tmp, "pci")
	usbDir := filepath.Join(tmp, "usb")
	if err := os.MkdirAll(pciDir, 0o750); err != nil {
		t.Fatalf("mkdir pci: %v", err)
	}
	if err := os.MkdirAll(usbDir, 0o750); err != nil {
		t.Fatalf("mkdir usb: %v", err)
	}

	writeMCPFixturePCIDevice(t, pciDir, "0000:00:00.0", "0x8086", "0x191f", "0x060000", "", "0")
	writeMCPFixturePCIDevice(t, pciDir, "0000:01:00.0", "0x10de", "0x1b80", "0x030000", "vfio-pci", "12")
	writeMCPFixturePCIDevice(t, pciDir, "0000:01:00.1", "0x10de", "0x10f0", "0x040300", "snd_hda_intel", "12")

	vfioCfg := filepath.Join(tmp, "vfio-pci.cfg")
	if err := os.WriteFile(vfioCfg, []byte("BIND=\"0000:01:00.0|10de:1b80 0000:01:00.1|10de:10f0\"\n"), 0o600); err != nil {
		t.Fatalf("write vfio-pci.cfg: %v", err)
	}

	writeMCPFixtureUSBDevice(t, usbDir, "usb1", map[string]string{
		"busnum":       "1",
		"devnum":       "1",
		"idVendor":     "1d6b",
		"idProduct":    "0002",
		"manufacturer": "Linux Foundation",
		"product":      "2.0 root hub",
		"speed":        "480",
		"bDeviceClass": "09",
		"bMaxPower":    "0mA",
		"serial":       "SECRET-ROOT-SERIAL-9999",
	})
	writeMCPFixtureUSBDevice(t, usbDir, "1-2", map[string]string{
		"busnum":       "1",
		"devnum":       "2",
		"idVendor":     "0781",
		"idProduct":    "5567",
		"manufacturer": "SanDisk",
		"product":      "Cruzer Blade",
		"speed":        "480",
		"bDeviceClass": "00",
		"bMaxPower":    "200mA",
		"serial":       "SECRET-USB-SERIAL-XYZ123",
	})
	// Interface sub-entry must be skipped.
	writeMCPFixtureUSBDevice(t, usbDir, "1-2:1.0", map[string]string{
		"bInterfaceClass": "08",
	})

	return pciDir, usbDir, vfioCfg
}

func TestMCPHardwareInventory_ToolsRegisteredAndAnnotations(t *testing.T) {
	pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
	_, _, cs, store := setupMCPHardwareInventoryEnv(t, collectors.HardwareInventoryOptions{
		SysPCIDir:  pciDir,
		SysUSBDir:  usbDir,
		VFIOPciCfg: vfioCfg,
		RunLspci:   func(_ context.Context) (string, error) { return mcpSampleLspciOutput, nil },
		RunLsusb:   func(_ context.Context) (string, error) { return mcpSampleLsusbOutput, nil },
	}, false, false, nil)

	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}

	listed := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		listed[tool.Name] = tool
	}

	for _, name := range []string{"get_pci_devices", "get_usb_devices"} {
		tool, ok := listed[name]
		if !ok {
			t.Fatalf("expected %s to be registered in ListTools", name)
		}
		gotReadOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		gotDestructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		if !gotReadOnly || gotDestructive {
			t.Errorf("%s annotations readOnly=%v destructive=%v, want readOnly=true destructive=false",
				name, gotReadOnly, gotDestructive)
		}
	}

	// Verify catalog entries.
	catalog := make(map[string]dto.MCPToolCatalogItem)
	for _, item := range store.GetCatalog(false) {
		catalog[item.Name] = item
	}
	for _, name := range []string{"get_pci_devices", "get_usb_devices"} {
		item, ok := catalog[name]
		if !ok {
			t.Errorf("expected %s in ToolPolicyStore catalog", name)
			continue
		}
		if item.Category != "system" || !item.ReadOnly || item.Destructive {
			t.Errorf("catalog entry for %s = %+v, want category=system readOnly=true destructive=false", name, item)
		}
	}
}

func TestMCPHardwareInventory_ExecutionAndPrivacy(t *testing.T) {
	t.Run("get_pci_devices returns full list, preserves iommu_group 0, and filters vfio_only", func(t *testing.T) {
		pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return mcpSampleLspciOutput, nil },
		}, false, false, nil)

		res, text := callToolJSON(t, cs, "get_pci_devices", nil)
		if res.IsError {
			t.Fatalf("get_pci_devices returned IsError: %s", text)
		}
		if !strings.Contains(text, `"iommu_group": 0`) && !strings.Contains(text, `"iommu_group":0`) {
			t.Errorf("expected iommu_group 0 in JSON output: %s", text)
		}
		var all dto.PCIDeviceList
		if err := json.Unmarshal([]byte(text), &all); err != nil {
			t.Fatalf("decode PCIDeviceList: %v (raw=%s)", err, text)
		}
		if all.Count != 3 || len(all.Devices) != 3 {
			t.Fatalf("got count=%d len=%d, want 3", all.Count, len(all.Devices))
		}
		if all.Devices[1].DeviceName != "GP104 [GeForce GTX 1080]" || !all.Devices[1].VFIOBound || !all.Devices[1].VFIOConfigured {
			t.Errorf("device[1] mismatch: %+v", all.Devices[1])
		}

		resVFIO, textVFIO := callToolJSON(t, cs, "get_pci_devices", map[string]any{"vfio_only": true})
		if resVFIO.IsError {
			t.Fatalf("get_pci_devices(vfio_only=true) returned IsError: %s", textVFIO)
		}
		var filtered dto.PCIDeviceList
		if err := json.Unmarshal([]byte(textVFIO), &filtered); err != nil {
			t.Fatalf("decode filtered PCIDeviceList: %v", err)
		}
		if filtered.Count != 2 || len(filtered.Devices) != 2 {
			t.Fatalf("filtered count=%d len=%d, want 2: %+v", filtered.Count, len(filtered.Devices), filtered.Devices)
		}
		if filtered.Devices[0].Address != "0000:01:00.0" || filtered.Devices[1].Address != "0000:01:00.1" {
			t.Errorf("unexpected filtered addresses: %+v", filtered.Devices)
		}
	})

	t.Run("get_usb_devices returns enriched devices and strictly excludes USB serial numbers", func(t *testing.T) {
		pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: vfioCfg,
			RunLsusb:   func(_ context.Context) (string, error) { return mcpSampleLsusbOutput, nil },
		}, false, false, nil)

		res, text := callToolJSON(t, cs, "get_usb_devices", nil)
		if res.IsError {
			t.Fatalf("get_usb_devices returned IsError: %s", text)
		}
		lower := strings.ToLower(text)
		for _, forbidden := range []string{"serial", "secret-usb-serial-xyz123", "secret-root-serial-9999"} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("USB output must never expose %q: %s", forbidden, text)
			}
		}

		var list dto.USBDeviceList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("decode USBDeviceList: %v", err)
		}
		if list.Count != 2 || len(list.Devices) != 2 {
			t.Fatalf("got count=%d len=%d, want 2", list.Count, len(list.Devices))
		}
		if list.Devices[1].VendorID != "0781" || list.Devices[1].ProductID != "5567" || list.Devices[1].Description != "SanDisk Corp. Cruzer Blade" {
			t.Errorf("USB device[1] mismatch: %+v", list.Devices[1])
		}
	})

	t.Run("returns IsError without leaking host paths when sysfs directories are missing", func(t *testing.T) {
		tmp := t.TempDir()
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, collectors.HardwareInventoryOptions{
			SysPCIDir: filepath.Join(tmp, "missing-pci"),
			SysUSBDir: filepath.Join(tmp, "missing-usb"),
		}, false, false, nil)

		for _, tc := range []struct {
			tool string
		}{
			{tool: "get_pci_devices"},
			{tool: "get_usb_devices"},
		} {
			res, text := callToolJSON(t, cs, tc.tool, nil)
			if !res.IsError {
				t.Fatalf("%s expected IsError on missing sysfs, got: %s", tc.tool, text)
			}
			if !strings.Contains(strings.ToLower(text), "unavailable") {
				t.Errorf("%s expected unavailable message, got: %q", tc.tool, text)
			}
			if strings.Contains(text, tmp) || strings.Contains(text, "no such file") {
				t.Errorf("%s error leaked internal path: %q", tc.tool, text)
			}
		}
	})

	t.Run("degrades gracefully when lspci and lsusb fail", func(t *testing.T) {
		pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: vfioCfg,
			RunLspci:   func(_ context.Context) (string, error) { return "", errors.New("lspci missing") },
			RunLsusb:   func(_ context.Context) (string, error) { return "", errors.New("lsusb missing") },
		}, false, false, nil)

		pciRes, pciText := callToolJSON(t, cs, "get_pci_devices", nil)
		if pciRes.IsError || !strings.Contains(pciText, `"10de"`) {
			t.Fatalf("degraded get_pci_devices failed: %s", pciText)
		}
		usbRes, usbText := callToolJSON(t, cs, "get_usb_devices", nil)
		if usbRes.IsError || !strings.Contains(usbText, `"0781"`) {
			t.Fatalf("degraded get_usb_devices failed: %s", usbText)
		}
	})

	t.Run("returns generic IsError when context is canceled", func(t *testing.T) {
		pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
		provider := collectors.NewHardwareInventoryProvider(collectors.HardwareInventoryOptions{
			SysPCIDir:  pciDir,
			SysUSBDir:  usbDir,
			VFIOPciCfg: vfioCfg,
		})

		server := NewServer(&domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test-1.0.0", Port: 8043},
		}, newMockCacheProvider())
		server.SetHardwareInventoryProvider(provider)
		if err := server.Initialize(); err != nil {
			t.Fatalf("Initialize MCP server: %v", err)
		}
		server.mcpServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "tools/call" {
					canceledCtx, cancel := context.WithCancel(ctx)
					cancel()
					return next(canceledCtx, method, req)
				}
				return next(ctx, method, req)
			}
		})

		cs, cleanup := connectClientToServer(t, server)
		t.Cleanup(cleanup)

		pciRes, pciText := callToolJSON(t, cs, "get_pci_devices", nil)
		if !pciRes.IsError || pciText != "Failed to list PCI devices" {
			t.Errorf("canceled get_pci_devices: isError=%v text=%q", pciRes.IsError, pciText)
		}
		usbRes, usbText := callToolJSON(t, cs, "get_usb_devices", nil)
		if !usbRes.IsError || usbText != "Failed to list USB devices" {
			t.Errorf("canceled get_usb_devices: isError=%v text=%q", usbRes.IsError, usbText)
		}
	})
}

func TestMCPHardwareInventory_PoliciesReadOnlyAndWriteLock(t *testing.T) {
	pciDir, usbDir, vfioCfg := populateSampleMCPHardwareSysfs(t)
	opts := collectors.HardwareInventoryOptions{
		SysPCIDir:  pciDir,
		SysUSBDir:  usbDir,
		VFIOPciCfg: vfioCfg,
		RunLspci:   func(_ context.Context) (string, error) { return mcpSampleLspciOutput, nil },
		RunLsusb:   func(_ context.Context) (string, error) { return mcpSampleLsusbOutput, nil },
	}

	t.Run("global read-only mode allows PCI and USB tools", func(t *testing.T) {
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, opts, true, false, nil)
		if res, text := callToolJSON(t, cs, "get_pci_devices", nil); res.IsError || !strings.Contains(text, "0000:01:00.0") {
			t.Fatalf("get_pci_devices failed in read-only mode: %s", text)
		}
		if res, text := callToolJSON(t, cs, "get_usb_devices", nil); res.IsError || !strings.Contains(text, "Cruzer Blade") {
			t.Fatalf("get_usb_devices failed in read-only mode: %s", text)
		}
	})

	t.Run("network write lock allows PCI and USB tools", func(t *testing.T) {
		_, _, cs, _ := setupMCPHardwareInventoryEnv(t, opts, false, true, nil)
		if res, text := callToolJSON(t, cs, "get_pci_devices", nil); res.IsError || !strings.Contains(text, "0000:01:00.0") {
			t.Fatalf("get_pci_devices failed under network write lock: %s", text)
		}
		if res, text := callToolJSON(t, cs, "get_usb_devices", nil); res.IsError || !strings.Contains(text, "Cruzer Blade") {
			t.Fatalf("get_usb_devices failed under network write lock: %s", text)
		}
	})

	t.Run("PolicyHidden hides tools and blocks execution while PolicyReadOnly allows", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"get_pci_devices": domain.PolicyHidden,
			"get_usb_devices": domain.PolicyHidden,
		}
		_, _, cs, store := setupMCPHardwareInventoryEnv(t, opts, false, false, policies)

		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "get_pci_devices" || tool.Name == "get_usb_devices" {
				t.Errorf("hidden tool %s should not appear in ListTools", tool.Name)
			}
		}
		for _, name := range []string{"get_pci_devices", "get_usb_devices"} {
			if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name}); err == nil {
				t.Errorf("calling hidden tool %s should fail", name)
			}
		}

		store.Replace(map[string]domain.ToolPolicyValue{
			"get_pci_devices": domain.PolicyReadOnly,
			"get_usb_devices": domain.PolicyReadOnly,
		})
		if res, text := callToolJSON(t, cs, "get_pci_devices", nil); res.IsError || !strings.Contains(text, "0000:01:00.0") {
			t.Fatalf("get_pci_devices failed under PolicyReadOnly: %s", text)
		}
		if res, text := callToolJSON(t, cs, "get_usb_devices", nil); res.IsError || !strings.Contains(text, "Cruzer Blade") {
			t.Fatalf("get_usb_devices failed under PolicyReadOnly: %s", text)
		}
	})
}

func TestMCPHardwareInventory_ProviderSharingAndRaceSafe(t *testing.T) {
	t.Run("api server cache provider shares the exact same provider pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetHardwareInventoryProvider() != apiSrv.GetHardwareInventoryProvider() {
			t.Fatalf("MCP provider %p != API provider %p", mcpSrv.GetHardwareInventoryProvider(), apiSrv.GetHardwareInventoryProvider())
		}

		mcpSrv.SetHardwareInventoryProvider(nil)
		if got := mcpSrv.GetHardwareInventoryProvider(); got != apiSrv.GetHardwareInventoryProvider() {
			t.Fatalf("lazy api-backed provider %p != api provider %p", got, apiSrv.GetHardwareInventoryProvider())
		}
	})

	t.Run("non-api cache provider initializes a single shared provider safely", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())
		server.SetHardwareInventoryProvider(nil)

		const goroutines = 16
		results := make([]*collectors.HardwareInventoryProvider, goroutines)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range goroutines {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = server.GetHardwareInventoryProvider()
			}(i)
		}
		close(start)
		wg.Wait()

		if results[0] == nil {
			t.Fatal("expected non-nil lazily initialized provider")
		}
		for i := 1; i < goroutines; i++ {
			if results[i] != results[0] {
				t.Fatalf("goroutine %d got different provider pointer %p, want %p", i, results[i], results[0])
			}
		}
	})
}
