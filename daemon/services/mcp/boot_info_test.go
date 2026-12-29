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

const mcpSampleBootVarIni73 = `mdState="STOPPED"
enableBootTransfer="yes"
bootSizeDefault="16384"
bootEligible="yes"
reservedNames="flash,user,boot,disk0"
`

const mcpSampleBootVarIniLegacy = `NAME="Tower"
version="6.12.15"
mdState="STARTED"
`

const mcpSampleBootDevsIni = `["dev1"]
name="dev1"
device="nvme1n1"
id="Samsung_SSD_980_PRO_2TB_S5GXNX0R999999"
sectors="3907029168"
transport="nvme"

["dev2"]
name="dev2"
device="sde"
id="Tiny_SSD_8GB_SNTINY01"
sectors="16777216"
transport="ata"
`

const mcpSampleBootLSBLK = `{
	"blockdevices": [
		{
			"name": "nvme0n1",
			"type": "disk",
			"size": 500107862016,
			"tran": "nvme",
			"children": [
				{"name": "nvme0n1p1", "type": "part", "size": 1073741824, "fstype": "vfat", "partlabel": "EFI", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
				{"name": "nvme0n1p2", "type": "part", "size": 17179869184, "fstype": "zfs_member", "partlabel": "UNRAID-BOOT", "parttype": "6a898cc3-1dd2-11b2-99a6-080020736631"}
			]
		},
		{
			"name": "nvme1n1",
			"type": "disk",
			"size": 2000398934016,
			"tran": "nvme",
			"model": "Samsung SSD 980 PRO 2TB",
			"serial": "S5GXNX0R999999",
			"children": [
				{"name": "nvme1n1p1", "type": "part", "size": 2000397885440, "fstype": "xfs"}
			]
		},
		{
			"name": "sde",
			"type": "disk",
			"size": 8589934592,
			"tran": "sata",
			"model": "Tiny SSD 8GB",
			"serial": "SNTINY01"
		}
	]
}`

func setupMCPBootInfoEnv(
	t *testing.T,
	varContent *string,
	devsContent *string,
	detectBoot func() *dto.BootInfo,
	runLSBLK func(context.Context) (string, error),
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *api.Server, *mcp.ClientSession, *domain.ToolPolicyStore) {
	t.Helper()
	dir := t.TempDir()
	varPath := filepath.Join(dir, "var.ini")
	if varContent != nil {
		if err := os.WriteFile(varPath, []byte(*varContent), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
	}
	devsPath := filepath.Join(dir, "devs.ini")
	if devsContent != nil {
		if err := os.WriteFile(devsPath, []byte(*devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}
	}

	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	provider := collectors.NewBootInfoProvider(collectors.BootInfoOptions{
		VarIniPath:  varPath,
		DevsIniPath: devsPath,
		DetectBoot:  detectBoot,
		RunLSBLK:    runLSBLK,
		Now:         func() time.Time { return fixedNow },
	})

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
	apiSrv.SetBootInfoProvider(provider)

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

func TestMCPBootInfo_ToolRegisteredAndAnnotations(t *testing.T) {
	varIni := mcpSampleBootVarIni73
	devsIni := mcpSampleBootDevsIni
	_, _, cs, store := setupMCPBootInfoEnv(
		t,
		&varIni,
		&devsIni,
		func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"} },
		func(context.Context) (string, error) { return mcpSampleBootLSBLK, nil },
		false,
		false,
		nil,
	)

	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}

	var found *mcp.Tool
	for _, tool := range toolsRes.Tools {
		if tool.Name == "get_boot_info" {
			found = tool
			break
		}
	}
	if found == nil {
		t.Fatalf("expected get_boot_info to be registered in ListTools")
	}
	gotReadOnly := found.Annotations != nil && found.Annotations.ReadOnlyHint
	gotDestructive := found.Annotations != nil && found.Annotations.DestructiveHint != nil && *found.Annotations.DestructiveHint
	if !gotReadOnly || gotDestructive {
		t.Errorf("get_boot_info annotations readOnly=%v destructive=%v, want readOnly=true destructive=false",
			gotReadOnly, gotDestructive)
	}

	var foundCatalog bool
	for _, item := range store.GetCatalog(false) {
		if item.Name == "get_boot_info" {
			foundCatalog = true
			if item.Category != "system" || !item.ReadOnly || item.Destructive {
				t.Errorf("catalog entry = %+v, want category=system readOnly=true destructive=false", item)
			}
		}
	}
	if !foundCatalog {
		t.Errorf("expected get_boot_info in ToolPolicyStore catalog")
	}
}

func TestMCPBootInfo_ExecutionAndLegacyFallback(t *testing.T) {
	t.Run("returns Unraid 7.3+ boot info, eligibility flags, flash setup detection, and candidate warnings", func(t *testing.T) {
		varIni := mcpSampleBootVarIni73
		devsIni := mcpSampleBootDevsIni
		_, _, cs, _ := setupMCPBootInfoEnv(
			t,
			&varIni,
			&devsIni,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"} },
			func(context.Context) (string, error) { return mcpSampleBootLSBLK, nil },
			false,
			false,
			nil,
		)

		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if res.IsError {
			t.Fatalf("get_boot_info returned IsError: %s", text)
		}

		var info dto.SystemBootInfo
		if err := json.Unmarshal([]byte(text), &info); err != nil {
			t.Fatalf("decode SystemBootInfo: %v (raw=%s)", err, text)
		}
		if info.DeviceType != "usb" || info.Device != "sda1" || info.FileSystem != "vfat" {
			t.Errorf("boot device mismatch: %+v", info)
		}
		if info.BootEligible == nil || !*info.BootEligible {
			t.Errorf("BootEligible = %v, want true", info.BootEligible)
		}
		if info.EnableBootTransfer == nil || !*info.EnableBootTransfer {
			t.Errorf("EnableBootTransfer = %v, want true", info.EnableBootTransfer)
		}
		if info.BootSizeDefaultMiB == nil || *info.BootSizeDefaultMiB != 16384 {
			t.Errorf("BootSizeDefaultMiB = %v, want 16384", info.BootSizeDefaultMiB)
		}
		if info.ArrayStopped == nil || !*info.ArrayStopped {
			t.Errorf("ArrayStopped = %v, want true", info.ArrayStopped)
		}
		if !info.BootedFromFlashWithInternalBootSetup {
			t.Errorf("BootedFromFlashWithInternalBootSetup = false, want true")
		}
		if len(info.CandidateDrives) != 2 {
			t.Fatalf("CandidateDrives len = %d, want 2", len(info.CandidateDrives))
		}
		if len(info.DriveWarnings) != 2 {
			t.Errorf("DriveWarnings = %v, want 2 warnings", info.DriveWarnings)
		}
	})

	t.Run("degrades gracefully on older Unraid 6.12/7.2 without 7.3+ keys, devs.ini, or lsblk", func(t *testing.T) {
		varIni := mcpSampleBootVarIniLegacy
		_, _, cs, _ := setupMCPBootInfoEnv(
			t,
			&varIni,
			nil,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"} },
			func(context.Context) (string, error) { return "", errors.New("lsblk unavailable") },
			false,
			false,
			nil,
		)

		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if res.IsError {
			t.Fatalf("expected graceful degradation, got IsError: %s", text)
		}
		for _, omitted := range []string{`"boot_eligible"`, `"enable_boot_transfer"`, `"boot_size_default_mib"`, `"reserved_names"`, `"drive_warnings"`} {
			if strings.Contains(text, omitted) {
				t.Errorf("legacy JSON should omit %s, got: %s", omitted, text)
			}
		}
		var info dto.SystemBootInfo
		if err := json.Unmarshal([]byte(text), &info); err != nil {
			t.Fatalf("decode SystemBootInfo: %v", err)
		}
		if info.CandidateDrives == nil || len(info.CandidateDrives) != 0 {
			t.Errorf("expected empty non-nil candidate_drives, got: %+v", info.CandidateDrives)
		}
	})

	t.Run("returns generic IsError when context is canceled", func(t *testing.T) {
		provider := collectors.NewBootInfoProvider(collectors.BootInfoOptions{
			VarIniPath:  filepath.Join(t.TempDir(), "missing-var.ini"),
			DevsIniPath: filepath.Join(t.TempDir(), "missing-devs.ini"),
			DetectBoot:  func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb"} },
		})

		server := NewServer(&domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test-1.0.0", Port: 8043},
		}, newMockCacheProvider())
		server.SetBootInfoProvider(provider)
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

		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if !res.IsError || text != "Failed to read system boot information" {
			t.Errorf("canceled get_boot_info: isError=%v text=%q", res.IsError, text)
		}
	})
}

func TestMCPBootInfo_PoliciesReadOnlyAndWriteLock(t *testing.T) {
	varIni := mcpSampleBootVarIni73
	devsIni := mcpSampleBootDevsIni
	detect := func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"} }
	lsblk := func(context.Context) (string, error) { return mcpSampleBootLSBLK, nil }

	t.Run("global read-only mode allows get_boot_info", func(t *testing.T) {
		_, _, cs, _ := setupMCPBootInfoEnv(t, &varIni, &devsIni, detect, lsblk, true, false, nil)
		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if res.IsError || !strings.Contains(text, `"boot_eligible"`) {
			t.Fatalf("get_boot_info failed in read-only mode: %s", text)
		}
	})

	t.Run("network write lock allows get_boot_info", func(t *testing.T) {
		_, _, cs, _ := setupMCPBootInfoEnv(t, &varIni, &devsIni, detect, lsblk, false, true, nil)
		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if res.IsError || !strings.Contains(text, `"boot_eligible"`) {
			t.Fatalf("get_boot_info failed under network write lock: %s", text)
		}
	})

	t.Run("PolicyHidden hides tool and blocks execution while PolicyReadOnly allows", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"get_boot_info": domain.PolicyHidden,
		}
		_, _, cs, store := setupMCPBootInfoEnv(t, &varIni, &devsIni, detect, lsblk, false, false, policies)

		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "get_boot_info" {
				t.Errorf("hidden get_boot_info should not appear in ListTools")
			}
		}
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_boot_info"}); err == nil {
			t.Errorf("calling hidden get_boot_info should fail")
		}

		store.Replace(map[string]domain.ToolPolicyValue{
			"get_boot_info": domain.PolicyReadOnly,
		})
		res, text := callToolJSON(t, cs, "get_boot_info", nil)
		if res.IsError || !strings.Contains(text, `"boot_eligible"`) {
			t.Fatalf("get_boot_info failed under PolicyReadOnly: %s", text)
		}
	})
}

func TestMCPBootInfo_ProviderSharingAndRaceSafe(t *testing.T) {
	t.Run("api server cache provider shares the exact same provider pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetBootInfoProvider() != apiSrv.GetBootInfoProvider() {
			t.Fatalf("MCP provider %p != API provider %p", mcpSrv.GetBootInfoProvider(), apiSrv.GetBootInfoProvider())
		}

		mcpSrv.SetBootInfoProvider(nil)
		if got := mcpSrv.GetBootInfoProvider(); got != apiSrv.GetBootInfoProvider() {
			t.Fatalf("lazy api-backed provider %p != api provider %p", got, apiSrv.GetBootInfoProvider())
		}
	})

	t.Run("non-api cache provider initializes a single shared provider safely", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())
		server.SetBootInfoProvider(nil)

		const goroutines = 16
		results := make([]*collectors.BootInfoProvider, goroutines)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range goroutines {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = server.GetBootInfoProvider()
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
