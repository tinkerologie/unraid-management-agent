package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

type mcpFlashBackupFixture struct {
	bootDir      string
	mountRoot    string
	destDir      string
	secretMarker string
	fixedNow     time.Time
}

func newMCPFlashBackupFixture(t *testing.T, createBoot bool, availBlocks uint64) (*mcpFlashBackupFixture, *controllers.FlashBackupController) {
	t.Helper()
	root := t.TempDir()
	bootDir := filepath.Join(root, "boot")
	mountRoot := filepath.Join(root, "mnt")
	destDir := filepath.Join(mountRoot, "user", "backups", "flash")

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	secretMarker := "FLASH_BOOT_SECRET_SHADOW_VALUE_DO_NOT_LEAK" // pragma: allowlist secret
	fixedNow := time.Date(2026, 4, 20, 10, 30, 0, 0, time.UTC)

	if createBoot {
		cfgDir := filepath.Join(bootDir, "config")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatalf("mkdir boot/config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "shadow"), []byte(secretMarker+"\n"), 0o600); err != nil {
			t.Fatalf("write boot/config/shadow: %v", err)
		}
		if err := os.WriteFile(filepath.Join(bootDir, "bzimage"), []byte("unraid-kernel-payload"), 0o644); err != nil {
			t.Fatalf("write boot/bzimage: %v", err)
		}
	}

	ctrl := controllers.NewFlashBackupController(controllers.FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mountRoot,
		Now:       func() time.Time { return fixedNow },
		SystemInfoFn: func() *dto.SystemInfo {
			return &dto.SystemInfo{Hostname: "tower", Version: "7.2.0"}
		},
		StatfsFn: func(_ string, st *syscall.Statfs_t) error {
			st.Bsize = 4096
			st.Bavail = availBlocks
			return nil
		},
	})

	return &mcpFlashBackupFixture{
		bootDir:      bootDir,
		mountRoot:    mountRoot,
		destDir:      destDir,
		secretMarker: secretMarker,
		fixedNow:     fixedNow,
	}, ctrl
}

func setupMCPFlashBackupEnv(
	t *testing.T,
	createBoot bool,
	availBlocks uint64,
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *api.Server, *mcp.ClientSession, *domain.ToolPolicyStore, *mcpFlashBackupFixture) {
	t.Helper()
	fixture, ctrl := newMCPFlashBackupFixture(t, createBoot, availBlocks)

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
	apiSrv.SetFlashBackupController(ctrl)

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
	return server, apiSrv, cs, store, fixture
}

func TestFlashBackupToolRegisteredAndSchema(t *testing.T) {
	_, _, cs, store, _ := setupMCPFlashBackupEnv(t, true, 1024, false, false, nil)

	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	var tool *mcp.Tool
	for _, candidate := range toolsRes.Tools {
		if candidate.Name == "backup_flash_drive" {
			tool = candidate
			break
		}
	}
	if tool == nil {
		t.Fatal("expected backup_flash_drive to be registered in ListTools")
	}

	gotReadOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	gotDestructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
	if gotReadOnly || gotDestructive {
		t.Errorf("backup_flash_drive annotations readOnly=%v destructive=%v, want readOnly=false destructive=false",
			gotReadOnly, gotDestructive)
	}

	var catalogItem *dto.MCPToolCatalogItem
	for _, item := range store.GetCatalog(false) {
		if item.Name == "backup_flash_drive" {
			cp := item
			catalogItem = &cp
			break
		}
	}
	if catalogItem == nil {
		t.Fatal("expected backup_flash_drive in ToolPolicyStore catalog")
	}
	if catalogItem.Category != "system" || catalogItem.ReadOnly || catalogItem.Destructive {
		t.Errorf("catalog backup_flash_drive = %+v, want category=system readOnly=false destructive=false", *catalogItem)
	}

	if tool.InputSchema == nil {
		t.Fatal("backup_flash_drive missing InputSchema")
	}
	rawSchema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal InputSchema: %v", err)
	}
	var schema struct {
		Type       string                    `json:"type"`
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v (raw=%s)", err, string(rawSchema))
	}
	if schema.Type != "object" {
		t.Errorf("schema.type = %q, want object", schema.Type)
	}
	if !slices.Contains(schema.Required, "destination_dir") {
		t.Errorf("expected destination_dir in required fields, got %v", schema.Required)
	}
	if slices.Contains(schema.Required, "compression_level") {
		t.Errorf("compression_level must be optional, got required=%v", schema.Required)
	}
	if slices.Contains(schema.Required, "confirm") {
		t.Errorf("confirm must be optional in schema (enforced by handler/policy), got required=%v", schema.Required)
	}
	for _, prop := range []string{"destination_dir", "compression_level", "confirm"} {
		if _, ok := schema.Properties[prop]; !ok {
			t.Errorf("backup_flash_drive schema missing property %q (raw=%s)", prop, string(rawSchema))
		}
	}
}

func TestMCPFlashBackup_ControllerSharingAndRaceSafe(t *testing.T) {
	t.Run("api server cache provider shares the exact same controller pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetFlashBackupController() != apiSrv.GetFlashBackupController() {
			t.Fatalf("MCP controller %p != API controller %p", mcpSrv.GetFlashBackupController(), apiSrv.GetFlashBackupController())
		}
	})

	t.Run("non-api cache provider initializes a single shared controller safely", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())

		first := server.GetFlashBackupController()
		second := server.GetFlashBackupController()
		if first == nil || first != second {
			t.Fatalf("expected identical non-nil controller across calls: first=%p second=%p", first, second)
		}

		const goroutines = 32
		for range 8 {
			server.SetFlashBackupController(nil)

			results := make([]*controllers.FlashBackupController, goroutines)
			var ready sync.WaitGroup
			ready.Add(goroutines)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range goroutines {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					ready.Done()
					<-start
					results[idx] = server.GetFlashBackupController()
				}(i)
			}
			ready.Wait()
			close(start)
			wg.Wait()

			if results[0] == nil {
				t.Fatal("expected non-nil lazily initialized controller")
			}
			for i := 1; i < goroutines; i++ {
				if results[i] != results[0] {
					t.Fatalf("goroutine %d got different controller pointer %p, want %p", i, results[i], results[0])
				}
			}
		}
	})

	t.Run("api-backed mcp server re-fetches shared controller after SetFlashBackupController(nil)", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		mcpSrv.SetFlashBackupController(nil)
		if got := mcpSrv.GetFlashBackupController(); got != apiSrv.GetFlashBackupController() {
			t.Fatalf("lazy api-backed controller %p != api controller %p", got, apiSrv.GetFlashBackupController())
		}
	})

	t.Run("SetFlashBackupController injects cacheProvider SystemInfo lookup when unset", func(t *testing.T) {
		fixture, _ := newMCPFlashBackupFixture(t, true, 1024)
		mockCache := newMockCacheProvider()
		mockCache.systemInfo = &dto.SystemInfo{
			Hostname: "MCP-Host",
			Version:  "7.4.0",
		}
		mcpSrv := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, mockCache)

		ctrl := controllers.NewFlashBackupController(controllers.FlashBackupOptions{
			BootDir:   fixture.bootDir,
			MountRoot: fixture.mountRoot,
			Now:       func() time.Time { return fixture.fixedNow },
			StatfsFn: func(_ string, st *syscall.Statfs_t) error {
				st.Bsize = 4096
				st.Bavail = 1024
				return nil
			},
		})
		mcpSrv.SetFlashBackupController(ctrl)

		resp, err := mcpSrv.GetFlashBackupController().SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: fixture.destDir,
		})
		if err != nil {
			t.Fatalf("SaveBackup failed: %v", err)
		}
		wantFilename := "mcp-host-v7-4-0-boot-backup-20260420-103000.zip"
		if resp.Filename != wantFilename {
			t.Fatalf("Filename = %q, want %q", resp.Filename, wantFilename)
		}
	})

	t.Run("nil cacheProvider initializes default controller cleanly", func(t *testing.T) {
		mcpSrv := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, nil)
		ctrl := mcpSrv.GetFlashBackupController()
		if ctrl == nil {
			t.Fatal("expected non-nil default FlashBackupController with nil cacheProvider")
		}
	})
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected %s to be empty, found %d entries", dir, len(entries))
	}
}

func TestMCPFlashBackup_ConfirmMetadataOnlyAndErrors(t *testing.T) {
	t.Run("missing confirm and confirm=false reject without creating files", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, false, nil)

		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"omitted", map[string]any{"destination_dir": fixture.destDir}},
			{"false", map[string]any{"destination_dir": fixture.destDir, "confirm": false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, text := callToolJSON(t, cs, "backup_flash_drive", tc.args)
				if res.IsError {
					t.Fatalf("expected non-error confirm prompt, got IsError: %s", text)
				}
				if !strings.Contains(text, "confirm=true") {
					t.Fatalf("expected confirm=true message, got: %q", text)
				}
				assertDirEmpty(t, fixture.destDir)
			})
		}
	})

	t.Run("valid backup returns metadata only without leaking archive bytes or boot secrets", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, false, nil)

		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir":   fixture.destDir,
			"compression_level": 0,
			"confirm":           true,
		})
		if res.IsError {
			t.Fatalf("backup_flash_drive failed: %s", text)
		}

		// Ensure no raw ZIP header or /boot secret file contents appear anywhere in tool output.
		if strings.Contains(text, "PK\x03\x04") || strings.Contains(text, fixture.secretMarker) || strings.Contains(text, "unraid-kernel-payload") {
			t.Fatalf("backup_flash_drive leaked archive bytes or /boot contents: %q", text)
		}

		// Ensure output JSON contains ONLY the documented metadata keys.
		var rawMap map[string]any
		if err := json.Unmarshal([]byte(text), &rawMap); err != nil {
			t.Fatalf("decode raw JSON map: %v (raw=%s)", err, text)
		}
		wantKeys := []string{"duration_ms", "filename", "path", "sha256", "size_bytes", "timestamp"}
		gotKeys := make([]string, 0, len(rawMap))
		for k := range rawMap {
			gotKeys = append(gotKeys, k)
		}
		slices.Sort(gotKeys)
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("metadata JSON keys = %v, want %v", gotKeys, wantKeys)
		}

		var got dto.FlashBackupResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode FlashBackupResponse: %v (raw=%s)", err, text)
		}
		wantFilename := "tower-v7-2-0-boot-backup-20260420-103000.zip"
		if got.Filename != wantFilename {
			t.Errorf("filename = %q, want %q", got.Filename, wantFilename)
		}
		resolvedDest, err := filepath.EvalSymlinks(fixture.destDir)
		if err != nil {
			t.Fatalf("eval symlinks destDir: %v", err)
		}
		wantPath := filepath.Join(resolvedDest, wantFilename)
		if got.Path != wantPath {
			t.Errorf("path = %q, want %q", got.Path, wantPath)
		}
		if !got.Timestamp.Equal(fixture.fixedNow) {
			t.Errorf("timestamp = %v, want %v", got.Timestamp, fixture.fixedNow)
		}

		// Verify saved ZIP on disk matches returned size_bytes and sha256.
		archiveBytes, err := os.ReadFile(got.Path)
		if err != nil {
			t.Fatalf("read saved archive %s: %v", got.Path, err)
		}
		if int64(len(archiveBytes)) != got.SizeBytes || got.SizeBytes <= 0 {
			t.Errorf("size_bytes = %d, disk len = %d", got.SizeBytes, len(archiveBytes))
		}
		sum := sha256.Sum256(archiveBytes)
		if wantHex := hex.EncodeToString(sum[:]); got.SHA256 != wantHex {
			t.Errorf("sha256 = %q, want %q", got.SHA256, wantHex)
		}

		zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
		if err != nil {
			t.Fatalf("open saved zip: %v", err)
		}
		var names []string
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		if !slices.Contains(names, "config/shadow") || !slices.Contains(names, "bzimage") {
			t.Errorf("expected boot files in archive, got %v", names)
		}
	})

	t.Run("invalid destination_dir and compression_level return IsError", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, false, nil)

		cases := []struct {
			name string
			args map[string]any
		}{
			{"empty destination_dir", map[string]any{"destination_dir": "", "confirm": true}},
			{"boot dir rejected", map[string]any{"destination_dir": fixture.bootDir, "confirm": true}},
			{"traversal rejected", map[string]any{"destination_dir": fixture.mountRoot + "/../etc", "confirm": true}},
			{"compression too low", map[string]any{"destination_dir": fixture.destDir, "compression_level": -1, "confirm": true}},
			{"compression too high", map[string]any{"destination_dir": fixture.destDir, "compression_level": 10, "confirm": true}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res, text := callToolJSON(t, cs, "backup_flash_drive", tc.args)
				if !res.IsError {
					t.Fatalf("expected IsError for %s, got: %s", tc.name, text)
				}
			})
		}
		assertDirEmpty(t, fixture.destDir)
	})

	t.Run("insufficient storage returns IsError", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 0, false, false, nil)

		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if !res.IsError {
			t.Fatalf("expected IsError on insufficient storage, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "insufficient storage") {
			t.Errorf("expected insufficient storage message, got: %q", text)
		}
		assertDirEmpty(t, fixture.destDir)
	})

	t.Run("unavailable boot directory returns IsError", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, false, 1024, false, false, nil)

		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if !res.IsError {
			t.Fatalf("expected IsError when /boot unavailable, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "unavailable") {
			t.Errorf("expected unavailable error message, got: %q", text)
		}
		assertDirEmpty(t, fixture.destDir)
	})

	t.Run("shares single-flight lock with REST controller", func(t *testing.T) {
		_, apiSrv, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, false, nil)

		started := make(chan struct{})
		release := make(chan struct{})
		streamErrCh := make(chan error, 1)

		go func() {
			streamErrCh <- apiSrv.GetFlashBackupController().StreamBackup(
				context.Background(),
				io.Discard,
				controllers.DefaultFlashBackupCompressionLevel,
				func(_ string) error {
					close(started)
					<-release
					return nil
				},
			)
		}()

		<-started

		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if !res.IsError {
			close(release)
			t.Fatalf("expected IsError conflict while REST backup is in flight, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "already in progress") {
			close(release)
			t.Errorf("expected single-flight conflict error, got: %q", text)
		}

		close(release)
		if err := <-streamErrCh; err != nil {
			t.Fatalf("REST StreamBackup failed: %v", err)
		}

		// Once REST backup completes, MCP backup succeeds.
		res, text = callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if res.IsError {
			t.Fatalf("expected MCP backup to succeed after REST lock released, got: %s", text)
		}
	})
}

func TestMCPFlashBackup_ReadOnlyNetworkLockAndPolicies(t *testing.T) {
	t.Run("read-only mode blocks backup_flash_drive without creating files", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, true, false, nil)

		_, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if text != readOnlyBlockedMessage {
			t.Errorf("backup_flash_drive in read-only mode = %q, want %q", text, readOnlyBlockedMessage)
		}
		assertDirEmpty(t, fixture.destDir)
	})

	t.Run("network write lock blocks backup_flash_drive without creating files", func(t *testing.T) {
		_, _, cs, _, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, true, nil)

		_, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if text != writesLockedBlockedMessage {
			t.Errorf("backup_flash_drive under network write lock = %q, want %q", text, writesLockedBlockedMessage)
		}
		assertDirEmpty(t, fixture.destDir)
	})

	t.Run("per-tool policies hidden, read_only, ask, allow, and default", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"backup_flash_drive": domain.PolicyHidden,
		}
		_, _, cs, store, fixture := setupMCPFlashBackupEnv(t, true, 1024, false, false, policies)

		// PolicyHidden hides backup_flash_drive from ListTools and rejects CallTool.
		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "backup_flash_drive" {
				t.Errorf("hidden tool backup_flash_drive should not appear in ListTools")
			}
		}
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "backup_flash_drive",
			Arguments: map[string]any{"destination_dir": fixture.destDir, "confirm": true},
		}); err == nil {
			t.Errorf("calling hidden tool backup_flash_drive should fail")
		}

		// PolicyReadOnly blocks backup_flash_drive.
		store.Replace(map[string]domain.ToolPolicyValue{
			"backup_flash_drive": domain.PolicyReadOnly,
		})
		_, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if !strings.Contains(text, "set to read-only") {
			t.Errorf("expected PolicyReadOnly message, got: %q", text)
		}
		assertDirEmpty(t, fixture.destDir)

		// PolicyAsk requires confirm=true, then succeeds.
		store.Replace(map[string]domain.ToolPolicyValue{
			"backup_flash_drive": domain.PolicyAsk,
		})
		_, text = callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("expected PolicyAsk confirm prompt, got: %q", text)
		}
		assertDirEmpty(t, fixture.destDir)

		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if res.IsError {
			t.Fatalf("PolicyAsk + confirm=true failed: %s", text)
		}
		var got dto.FlashBackupResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode PolicyAsk response: %v (raw=%s)", err, text)
		}
		if got.Filename == "" || got.SizeBytes <= 0 {
			t.Fatalf("unexpected PolicyAsk metadata: %+v", got)
		}

		// PolicyAllow bypasses confirm=false.
		store.Replace(map[string]domain.ToolPolicyValue{
			"backup_flash_drive": domain.PolicyAllow,
		})
		res, text = callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         false,
		})
		if res.IsError {
			t.Fatalf("PolicyAllow failed: %s", text)
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode PolicyAllow response: %v (raw=%s)", err, text)
		}
		if got.SHA256 == "" {
			t.Fatalf("expected non-empty sha256 under PolicyAllow: %+v", got)
		}

		// PolicyDefault restores confirm=true gate.
		store.Replace(map[string]domain.ToolPolicyValue{
			"backup_flash_drive": domain.PolicyDefault,
		})
		_, text = callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         false,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("expected PolicyDefault confirm prompt, got: %q", text)
		}
	})
}

func mountMCPTestServerWithFlashBackup(
	t *testing.T,
	config domain.Config,
	ctrl *controllers.FlashBackupController,
) (*httptest.Server, *api.Server) {
	t.Helper()
	config.Version = "test-1.0.0"
	config.Port = 8043
	ctx := &domain.Context{Config: config, Hub: domain.NewEventBus(64)}

	apiServer := api.NewServer(ctx)
	apiServer.SetFlashBackupController(ctrl)

	mcpServer := NewServer(ctx, apiServer)
	mcpServer.SetNetworkWriteLock(ctx.WritesLocked())
	if err := mcpServer.Initialize(); err != nil {
		t.Fatalf("Initialize() failed: %v", err)
	}
	apiServer.RegisterMCPRoutes(mcpServer.GetHTTPHandler())
	apiServer.RegisterMCPStatelessRoute(mcpServer.GetStatelessHTTPHandler())

	ts := httptest.NewServer(apiServer.GetRouter())
	t.Cleanup(func() {
		ts.Close()
		apiServer.Stop()
	})
	return ts, apiServer
}

func TestMCPFlashBackup_HTTPVerifiedCredentialParity(t *testing.T) {
	const testToken = "flash-backup-mcp-bearer-token"

	t.Run("unauthenticated HTTP MCP rejected even when API_TOKEN is empty and ALLOW_UNAUTHENTICATED_WRITES is true", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			endpoint string
			version  string
		}{
			{name: "stateless", endpoint: "/mcp-stateless", version: "2026-07-28"},
			{name: "stateful", endpoint: "/mcp", version: "2025-11-25"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture, ctrl := newMCPFlashBackupFixture(t, true, 1024)
				ts, _ := mountMCPTestServerWithFlashBackup(t, domain.Config{
					APIToken:                   "",
					AllowUnauthenticatedWrites: true,
				}, ctrl)

				cs := connectMCPHTTP(t, ts, tc.endpoint, "", tc.version)
				res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
					"destination_dir": fixture.destDir,
					"confirm":         true,
				})
				if !res.IsError {
					t.Fatalf("expected IsError for unauthenticated HTTP MCP call, got: %s", text)
				}
				if !strings.Contains(strings.ToLower(text), "verified") {
					t.Errorf("expected verified credential error message, got: %q", text)
				}
				assertDirEmpty(t, fixture.destDir)
			})
		}
	})

	t.Run("verified bearer token over HTTP MCP succeeds", func(t *testing.T) {
		fixture, ctrl := newMCPFlashBackupFixture(t, true, 1024)
		ts, _ := mountMCPTestServerWithFlashBackup(t, domain.Config{
			APIToken: testToken,
		}, ctrl)

		cs := connectMCPHTTP(t, ts, "/mcp-stateless", testToken, "2026-07-28")
		res, text := callToolJSON(t, cs, "backup_flash_drive", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if res.IsError {
			t.Fatalf("expected verified HTTP MCP backup_flash_drive to succeed, got: %s", text)
		}

		var got dto.FlashBackupResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode FlashBackupResponse: %v (raw=%s)", err, text)
		}
		if got.Filename == "" || got.SizeBytes <= 0 || got.SHA256 == "" {
			t.Fatalf("unexpected backup response: %+v", got)
		}
		if _, err := os.Stat(got.Path); err != nil {
			t.Fatalf("expected backup archive on disk at %q: %v", got.Path, err)
		}
	})
}

type mcpDeadlineTrackingRecorder struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *mcpDeadlineTrackingRecorder) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	d.deadlines = append(d.deadlines, t)
	d.mu.Unlock()
	return nil
}

func (d *mcpDeadlineTrackingRecorder) snapshotDeadlines() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]time.Time, len(d.deadlines))
	copy(out, d.deadlines)
	return out
}

func TestMCPFlashBackup_HTTPWriteDeadlineManagement(t *testing.T) {
	const testToken = "flash-backup-deadline-bearer-token"

	newTestRouter := func(t *testing.T, cfg domain.Config) (http.Handler, *mcpFlashBackupFixture) {
		t.Helper()
		fixture, ctrl := newMCPFlashBackupFixture(t, true, 1024)
		cfg.Version = "test-1.0.0"
		cfg.Port = 8043
		ctx := &domain.Context{Config: cfg, Hub: domain.NewEventBus(64)}

		apiServer := api.NewServer(ctx)
		apiServer.SetFlashBackupController(ctrl)
		t.Cleanup(apiServer.Stop)

		mcpServer := NewServer(ctx, apiServer)
		mcpServer.SetNetworkWriteLock(ctx.WritesLocked())
		if err := mcpServer.Initialize(); err != nil {
			t.Fatalf("Initialize() failed: %v", err)
		}
		apiServer.RegisterMCPRoutes(mcpServer.GetHTTPHandler())
		apiServer.RegisterMCPStatelessRoute(mcpServer.GetStatelessHTTPHandler())
		return apiServer.GetRouter(), fixture
	}

	callStatelessPOST := func(t *testing.T, router http.Handler, token string, args map[string]any) (*mcpDeadlineTrackingRecorder, time.Time) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "backup_flash_drive",
				"arguments": args,
			},
		})
		if err != nil {
			t.Fatalf("marshal jsonrpc: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp-stateless", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := &mcpDeadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		router.ServeHTTP(rec, req)
		return rec, before
	}

	t.Run("successful backup sets finite POST deadline then clears it via onReady after preflight", func(t *testing.T) {
		router, fixture := newTestRouter(t, domain.Config{APIToken: testToken})

		rec, before := callStatelessPOST(t, router, testToken, map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		deadlines := rec.snapshotDeadlines()
		if len(deadlines) != 2 {
			t.Fatalf("SetWriteDeadline calls = %d (%v), want 2 (initial finite + cleared zero)", len(deadlines), deadlines)
		}
		minExpected := before.Add(mcpPostWriteTimeout - 10*time.Second)
		maxExpected := before.Add(mcpPostWriteTimeout + 10*time.Second)
		if deadlines[0].IsZero() || deadlines[0].Before(minExpected) || deadlines[0].After(maxExpected) {
			t.Fatalf("initial deadline = %v, want finite ~now+%v (window [%v, %v])", deadlines[0], mcpPostWriteTimeout, minExpected, maxExpected)
		}
		if !deadlines[1].IsZero() {
			t.Fatalf("second deadline = %v, want zero time (cleared via onReady)", deadlines[1])
		}
		if !strings.Contains(rec.Body.String(), "tower-v7-2-0-boot-backup-20260420-103000.zip") {
			t.Fatalf("expected backup filename in MCP response body, got: %s", rec.Body.String())
		}
	})

	t.Run("failed validation keeps write deadline bounded without clearing", func(t *testing.T) {
		router, fixture := newTestRouter(t, domain.Config{APIToken: testToken})

		rec, _ := callStatelessPOST(t, router, testToken, map[string]any{
			"destination_dir": fixture.bootDir,
			"confirm":         true,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 JSON-RPC error response; body=%s", rec.Code, rec.Body.String())
		}

		deadlines := rec.snapshotDeadlines()
		if len(deadlines) != 1 {
			t.Fatalf("SetWriteDeadline calls = %d (%v), want 1 (bounded, never cleared)", len(deadlines), deadlines)
		}
		if deadlines[0].IsZero() {
			t.Fatalf("expected finite bounded deadline on validation error, got zero time")
		}
	})

	t.Run("unconfirmed call keeps write deadline bounded without clearing", func(t *testing.T) {
		router, fixture := newTestRouter(t, domain.Config{APIToken: testToken})

		rec, _ := callStatelessPOST(t, router, testToken, map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         false,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		deadlines := rec.snapshotDeadlines()
		if len(deadlines) != 1 || deadlines[0].IsZero() {
			t.Fatalf("unconfirmed call deadlines = %v, want single finite bounded deadline", deadlines)
		}
	})

	t.Run("unauthenticated HTTP MCP call keeps write deadline bounded without clearing", func(t *testing.T) {
		router, fixture := newTestRouter(t, domain.Config{
			APIToken:                   "",
			AllowUnauthenticatedWrites: true,
		})

		rec, _ := callStatelessPOST(t, router, "", map[string]any{
			"destination_dir": fixture.destDir,
			"confirm":         true,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		deadlines := rec.snapshotDeadlines()
		if len(deadlines) != 1 || deadlines[0].IsZero() {
			t.Fatalf("unauthenticated call deadlines = %v, want single finite bounded deadline", deadlines)
		}
	})
}

func TestCheckFlashBackupHTTPAuthRejectsNonAdmin(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	opTok, err := store.Create(domain.CreateTokenInput{Name: "op", Role: domain.AuthRoleOperator})
	if err != nil {
		t.Fatalf("Create(operator): %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "adm", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin): %v", err)
	}

	apiServer := api.NewServer(&domain.Context{Config: domain.Config{Port: 8043, WebSocketDisabled: true}})
	t.Cleanup(apiServer.Stop)
	apiServer.SetTokenStore(store)

	var captured *auth.TokenInfo
	apiServer.RegisterMCPStatelessRoute(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = auth.TokenInfoFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	captureTokenInfo := func(bearer string) *auth.TokenInfo {
		captured = nil
		req := httptest.NewRequest(http.MethodPost, "/mcp-stateless", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		apiServer.GetRouter().ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent || captured == nil {
			t.Fatalf("capture TokenInfo failed: code=%d tokenInfo=%v", rr.Code, captured)
		}
		return captured
	}

	// Non-admin operator TokenInfo is rejected by defense-in-depth check.
	opRes := checkFlashBackupHTTPAuth(&mcp.CallToolRequest{
		Extra: &mcp.RequestExtra{
			Header:    http.Header{},
			TokenInfo: captureTokenInfo(opTok.Token),
		},
	})
	if opRes == nil || !opRes.IsError {
		t.Fatalf("operator checkFlashBackupHTTPAuth = %+v, want IsError=true", opRes)
	}
	if len(opRes.Content) == 0 || !strings.Contains(opRes.Content[0].(*mcp.TextContent).Text, "admin role") {
		t.Fatalf("operator error text = %+v, want admin role message", opRes.Content)
	}

	// Admin TokenInfo is permitted.
	adminRes := checkFlashBackupHTTPAuth(&mcp.CallToolRequest{
		Extra: &mcp.RequestExtra{
			Header:    http.Header{},
			TokenInfo: captureTokenInfo(adminTok.Token),
		},
	})
	if adminRes != nil {
		t.Fatalf("admin checkFlashBackupHTTPAuth = %+v, want nil", adminRes)
	}
}
