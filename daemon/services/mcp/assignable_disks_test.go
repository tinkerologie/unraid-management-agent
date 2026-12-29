package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

const mcpSampleAssignableDevsIni = `["dev1"]
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456"
sectors="23437770752"
sector_size="512"
transport="ata"

["dev2"]
name="dev2"
device="nvme1n1"
id="Samsung_SSD_980_PRO_2TB_S5GXNX0R999999"
sectors="3907029168"
transport="nvme"
`

const mcpSampleAssignableLSBLK = `{
   "blockdevices": [
      {
         "name": "sde",
         "type": "disk",
         "size": 12000138625024,
         "tran": "sata",
         "log-sec": 512,
         "rev": "83.00A83 ",
         "model": "WDC WD120EFBX-68B0EN0",
         "serial": "WD-WMC4N0123456",
         "children": [
            {
               "name": "sde1",
               "type": "part",
               "size": 12000137576448,
               "fstype": null,
               "partlabel": null,
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"
            }
         ]
      },
      {
         "name": "nvme1n1",
         "type": "disk",
         "size": 2000398934016,
         "tran": "nvme",
         "log-sec": 4096,
         "rev": "5B2QGXA7",
         "model": "Samsung SSD 980 PRO 2TB",
         "serial": "S5GXNX0R999999",
         "children": [
            {
               "name": "nvme1n1p1",
               "type": "part",
               "size": 2000397885440,
               "fstype": "xfs",
               "partlabel": "cache_spare",
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"
            }
         ]
      }
   ]
}`

func setupMCPAssignableDisksEnv(
	t *testing.T,
	devsContent *string,
	runLSBLK func(context.Context) (string, error),
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *api.Server, *mcp.ClientSession, *domain.ToolPolicyStore) {
	t.Helper()
	dir := t.TempDir()
	devsPath := filepath.Join(dir, "devs.ini")
	if devsContent != nil {
		if err := os.WriteFile(devsPath, []byte(*devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}
	}

	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	provider := collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{
		DevsIniPath: devsPath,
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
	apiSrv.SetAssignableDisksProvider(provider)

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

func TestAssignableDisksToolRegisteredAndNoSlotWriteTool(t *testing.T) {
	empty := ""
	_, _, cs, store := setupMCPAssignableDisksEnv(t, &empty, nil, false, false, nil)

	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}

	listed := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		listed[tool.Name] = tool

		// Guardrail: array slot assignment is intentionally REST-only and MUST NOT
		// be exposed as an MCP tool.
		lowerName := strings.ToLower(tool.Name)
		if strings.Contains(lowerName, "slot") && (strings.Contains(lowerName, "assign") || strings.Contains(lowerName, "array")) {
			t.Errorf("unexpected array slot assignment MCP tool registered: %q", tool.Name)
		}
		if strings.Contains(lowerName, "assign_disk") || strings.Contains(lowerName, "unassign_disk") || strings.Contains(lowerName, "array_slot") {
			t.Errorf("unexpected disk/array slot write MCP tool registered: %q", tool.Name)
		}
	}

	tool, ok := listed["get_assignable_disks"]
	if !ok {
		t.Fatalf("expected get_assignable_disks to be registered in ListTools")
	}
	gotReadOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	gotDestructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
	if !gotReadOnly || gotDestructive {
		t.Errorf("get_assignable_disks annotations readOnly=%v destructive=%v, want readOnly=true destructive=false",
			gotReadOnly, gotDestructive)
	}

	var foundCatalog bool
	for _, item := range store.GetCatalog(false) {
		if item.Name == "get_assignable_disks" {
			foundCatalog = true
			if item.Category != "disk" || !item.ReadOnly || item.Destructive {
				t.Errorf("catalog entry = %+v, want category=disk readOnly=true destructive=false", item)
			}
		}
		// Double-check no write tool in the catalog claims array slot assignment.
		if !item.ReadOnly && (strings.Contains(item.Name, "slot") && (strings.Contains(item.Name, "array") || strings.Contains(item.Name, "disk"))) {
			t.Errorf("unexpected write tool in catalog for array/disk slot assignment: %q", item.Name)
		}
	}
	if !foundCatalog {
		t.Errorf("expected get_assignable_disks in ToolPolicyStore catalog")
	}
}

func TestMCPAssignableDisks_ExecutionAndErrors(t *testing.T) {
	t.Run("returns enriched assignable disks from devs.ini with single lsblk call", func(t *testing.T) {
		content := mcpSampleAssignableDevsIni
		var lsblkCalls atomic.Int32
		_, _, cs, _ := setupMCPAssignableDisksEnv(
			t,
			&content,
			func(_ context.Context) (string, error) {
				lsblkCalls.Add(1)
				return mcpSampleAssignableLSBLK, nil
			},
			false,
			false,
			nil,
		)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError {
			t.Fatalf("get_assignable_disks returned IsError: %s", text)
		}
		if got := lsblkCalls.Load(); got != 1 {
			t.Fatalf("lsblk calls = %d, want 1", got)
		}

		var list dto.AssignableDiskList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("decode AssignableDiskList: %v (raw=%s)", err, text)
		}
		if list.Count != 2 || len(list.Disks) != 2 {
			t.Fatalf("got count=%d len=%d, want 2", list.Count, len(list.Disks))
		}

		d0 := list.Disks[0]
		if d0.ID != "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456" ||
			d0.Device != "sde" ||
			d0.FirmwareRevision != "83.00A83" ||
			d0.InterfaceType != "sata" ||
			d0.BytesPerSector != 512 ||
			len(d0.Partitions) != 1 ||
			d0.Partitions[0].Name != "sde1" ||
			d0.Partitions[0].FileSystem != "" {
			t.Errorf("disk[0] mismatch: %+v", d0)
		}

		d1 := list.Disks[1]
		if d1.ID != "Samsung_SSD_980_PRO_2TB_S5GXNX0R999999" ||
			d1.FirmwareRevision != "5B2QGXA7" ||
			d1.InterfaceType != "nvme" ||
			d1.BytesPerSector != 4096 ||
			len(d1.Partitions) != 1 ||
			d1.Partitions[0].FileSystem != "xfs" ||
			d1.Partitions[0].PartLabel != "cache_spare" {
			t.Errorf("disk[1] mismatch: %+v", d1)
		}

		// Confirm raw partition omitted fs_type while formatted partition included it.
		var rawDoc struct {
			Disks []struct {
				Partitions []map[string]any `json:"partitions"`
			} `json:"disks"`
		}
		if err := json.Unmarshal([]byte(text), &rawDoc); err != nil {
			t.Fatalf("decode raw JSON: %v", err)
		}
		if _, hasFS := rawDoc.Disks[0].Partitions[0]["fs_type"]; hasFS {
			t.Errorf("raw unformatted partition sde1 must omit fs_type: %s", text)
		}
		if rawDoc.Disks[1].Partitions[0]["fs_type"] != "xfs" {
			t.Errorf("formatted partition nvme1n1p1 fs_type = %v, want xfs", rawDoc.Disks[1].Partitions[0]["fs_type"])
		}
	})

	t.Run("returns empty list when devs.ini is readable and empty without running lsblk", func(t *testing.T) {
		empty := ""
		_, _, cs, _ := setupMCPAssignableDisksEnv(
			t,
			&empty,
			func(_ context.Context) (string, error) {
				t.Error("lsblk should not run when devs.ini has no entries")
				return "", nil
			},
			false,
			false,
			nil,
		)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError {
			t.Fatalf("unexpected IsError on empty devs.ini: %s", text)
		}
		var list dto.AssignableDiskList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("decode AssignableDiskList: %v (raw=%s)", err, text)
		}
		if list.Count != 0 || list.Disks == nil || len(list.Disks) != 0 {
			t.Errorf("expected empty non-nil list and count=0, got: %+v (raw=%s)", list, text)
		}
	})

	t.Run("returns IsError when devs.ini is missing or unreadable without leaking host path", func(t *testing.T) {
		_, _, cs, _ := setupMCPAssignableDisksEnv(t, nil, nil, false, false, nil)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if !res.IsError {
			t.Fatalf("expected IsError when devs.ini is unavailable, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "unavailable") {
			t.Errorf("expected unavailable error message, got: %q", text)
		}
		if strings.Contains(text, "no such file") || strings.Contains(text, "/devs.ini") {
			t.Errorf("error message should not leak internal filesystem paths: %q", text)
		}
	})

	t.Run("degrades gracefully when lsblk fails", func(t *testing.T) {
		content := mcpSampleAssignableDevsIni
		_, _, cs, _ := setupMCPAssignableDisksEnv(
			t,
			&content,
			func(_ context.Context) (string, error) {
				return "", errors.New("lsblk unavailable")
			},
			false,
			false,
			nil,
		)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError {
			t.Fatalf("expected graceful degradation, got IsError: %s", text)
		}
		var list dto.AssignableDiskList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("decode AssignableDiskList: %v", err)
		}
		if list.Count != 2 || list.Disks[0].InterfaceType != "sata" || list.Disks[0].Size != 23437770752*512 {
			t.Errorf("degraded result mismatch: %+v", list)
		}
	})

	t.Run("returns IsError with generic message when request context is canceled", func(t *testing.T) {
		dir := t.TempDir()
		devsPath := filepath.Join(dir, "devs.ini")
		if err := os.WriteFile(devsPath, []byte(mcpSampleAssignableDevsIni), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}

		provider := collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{
			DevsIniPath: devsPath,
			RunLSBLK: func(_ context.Context) (string, error) {
				return mcpSampleAssignableLSBLK, nil
			},
		})

		server := NewServer(&domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test-1.0.0", Port: 8043},
		}, newMockCacheProvider())
		server.SetAssignableDisksProvider(provider)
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

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if !res.IsError {
			t.Fatalf("expected IsError=true when context canceled, got: %s", text)
		}
		if text != "Failed to list assignable disks" {
			t.Errorf("error text = %q, want %q", text, "Failed to list assignable disks")
		}
	})
}

func TestMCPAssignableDisks_PoliciesReadOnlyAndWriteLock(t *testing.T) {
	content := mcpSampleAssignableDevsIni
	lsblkOK := func(_ context.Context) (string, error) { return mcpSampleAssignableLSBLK, nil }

	t.Run("global read-only mode allows get_assignable_disks", func(t *testing.T) {
		_, _, cs, _ := setupMCPAssignableDisksEnv(t, &content, lsblkOK, true, false, nil)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError || !strings.Contains(text, "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456") {
			t.Fatalf("get_assignable_disks failed in read-only mode: %s", text)
		}
	})

	t.Run("network write lock allows get_assignable_disks", func(t *testing.T) {
		_, _, cs, _ := setupMCPAssignableDisksEnv(t, &content, lsblkOK, false, true, nil)

		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError || !strings.Contains(text, "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456") {
			t.Fatalf("get_assignable_disks failed under network write lock: %s", text)
		}
	})

	t.Run("per-tool PolicyHidden hides from ListTools and blocks CallTool while PolicyReadOnly allows", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"get_assignable_disks": domain.PolicyHidden,
		}
		_, _, cs, store := setupMCPAssignableDisksEnv(t, &content, lsblkOK, false, false, policies)

		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "get_assignable_disks" {
				t.Errorf("hidden get_assignable_disks should not appear in ListTools")
			}
		}
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_assignable_disks"}); err == nil {
			t.Errorf("calling hidden get_assignable_disks should fail")
		}

		store.Replace(map[string]domain.ToolPolicyValue{
			"get_assignable_disks": domain.PolicyReadOnly,
		})
		res, text := callToolJSON(t, cs, "get_assignable_disks", nil)
		if res.IsError || !strings.Contains(text, "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456") {
			t.Fatalf("get_assignable_disks should work under PolicyReadOnly: %s", text)
		}
	})
}

func TestMCPAssignableDisks_ProviderSharingAndRaceSafe(t *testing.T) {
	t.Run("api server cache provider shares the exact same provider pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetAssignableDisksProvider() != apiSrv.GetAssignableDisksProvider() {
			t.Fatalf("MCP provider %p != API provider %p", mcpSrv.GetAssignableDisksProvider(), apiSrv.GetAssignableDisksProvider())
		}

		mcpSrv.SetAssignableDisksProvider(nil)
		if got := mcpSrv.GetAssignableDisksProvider(); got != apiSrv.GetAssignableDisksProvider() {
			t.Fatalf("lazy api-backed provider %p != api provider %p", got, apiSrv.GetAssignableDisksProvider())
		}
	})

	t.Run("non-api cache provider initializes a single shared provider safely", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())
		server.SetAssignableDisksProvider(nil)

		const goroutines = 16
		results := make([]*collectors.AssignableDisksProvider, goroutines)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range goroutines {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = server.GetAssignableDisksProvider()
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

	t.Run("non-api cache provider lazily creates default provider on first GetAssignableDisksProvider call", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())
		server.SetAssignableDisksProvider(nil)

		first := server.GetAssignableDisksProvider()
		second := server.GetAssignableDisksProvider()
		if first == nil || first != second {
			t.Fatalf("expected stable lazily created default provider, got %p and %p", first, second)
		}
	})
}

func TestMCPDiskTools_EnrichedMetadata(t *testing.T) {
	mock := newMockCacheProvider()
	mock.disks = []dto.DiskInfo{
		{
			ID:               "WDC_WD160EDGZ_PARITY0",
			Device:           "sdb",
			Name:             "parity",
			Role:             "parity",
			Status:           "DISK_OK",
			Size:             16000900661248,
			FirmwareRevision: "85.00A85",
			InterfaceType:    "sata",
			BytesPerSector:   512,
			Partitions: []dto.DiskPartition{
				{
					Name:     "sdb1",
					Size:     16000900611584,
					PartType: "0fc63daf-8483-4772-8e79-3d69d8477de4",
				},
			},
			Timestamp: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		},
		{
			ID:               "Samsung_SSD_980_PRO_CACHE0",
			Device:           "nvme0n1",
			Name:             "cache",
			Role:             "cache",
			Status:           "DISK_OK",
			Size:             2000398934016,
			FileSystem:       "btrfs",
			FirmwareRevision: "5B2QGXA7",
			InterfaceType:    "nvme",
			BytesPerSector:   4096,
			Partitions: []dto.DiskPartition{
				{
					Name:       "nvme0n1p1",
					FileSystem: "btrfs",
					Size:       2000397885440,
					PartLabel:  "cache_pool",
					PartType:   "0fc63daf-8483-4772-8e79-3d69d8477de4",
				},
			},
			Timestamp: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		},
	}

	server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, mock)
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize MCP server: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	t.Run("list_disks surfaces firmware_revision, interface_type, bytes_per_sector, and partitions", func(t *testing.T) {
		res, text := callToolJSON(t, cs, "list_disks", nil)
		if res.IsError {
			t.Fatalf("list_disks failed: %s", text)
		}
		var disks []dto.DiskInfo
		if err := json.Unmarshal([]byte(text), &disks); err != nil {
			t.Fatalf("decode list_disks: %v (raw=%s)", err, text)
		}
		if len(disks) != 2 {
			t.Fatalf("got %d disks, want 2", len(disks))
		}
		if disks[0].FirmwareRevision != "85.00A85" ||
			disks[0].InterfaceType != "sata" ||
			disks[0].BytesPerSector != 512 ||
			len(disks[0].Partitions) != 1 ||
			disks[0].Partitions[0].Name != "sdb1" {
			t.Errorf("parity disk enriched metadata mismatch: %+v", disks[0])
		}
		if disks[1].FirmwareRevision != "5B2QGXA7" ||
			disks[1].InterfaceType != "nvme" ||
			disks[1].BytesPerSector != 4096 ||
			len(disks[1].Partitions) != 1 ||
			disks[1].Partitions[0].FileSystem != "btrfs" ||
			disks[1].Partitions[0].PartLabel != "cache_pool" {
			t.Errorf("cache disk enriched metadata mismatch: %+v", disks[1])
		}

		// Verify raw JSON omits fs_type on raw parity partition.
		var rawDisks []struct {
			Partitions []map[string]any `json:"partitions"`
		}
		if err := json.Unmarshal([]byte(text), &rawDisks); err != nil {
			t.Fatalf("decode raw list_disks: %v", err)
		}
		if _, hasFS := rawDisks[0].Partitions[0]["fs_type"]; hasFS {
			t.Errorf("raw parity partition sdb1 must omit fs_type: %s", text)
		}
	})

	t.Run("get_disk_info surfaces enriched metadata for a single disk", func(t *testing.T) {
		res, text := callToolJSON(t, cs, "get_disk_info", map[string]any{"disk_id": "parity"})
		if res.IsError {
			t.Fatalf("get_disk_info failed: %s", text)
		}
		var disk dto.DiskInfo
		if err := json.Unmarshal([]byte(text), &disk); err != nil {
			t.Fatalf("decode get_disk_info: %v (raw=%s)", err, text)
		}
		if disk.FirmwareRevision != "85.00A85" ||
			disk.InterfaceType != "sata" ||
			disk.BytesPerSector != 512 ||
			len(disk.Partitions) != 1 ||
			disk.Partitions[0].PartType != "0fc63daf-8483-4772-8e79-3d69d8477de4" {
			t.Errorf("get_disk_info enriched metadata mismatch: %+v", disk)
		}
	})
}
