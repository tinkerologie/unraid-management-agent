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

const apiSampleBootVarIni73 = `mdState="STOPPED"
enableBootTransfer="yes"
bootSizeDefault="16384"
bootEligible="yes"
reservedNames="flash,user,boot,disk0"
`

const apiSampleBootVarIniLegacy = `NAME="Tower"
version="6.12.15"
mdState="STARTED"
`

const apiSampleBootDevsIni = `["dev1"]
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

const apiSampleBootLSBLK = `{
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

func setupBootInfoAPITestServer(
	t *testing.T,
	ctx *domain.Context,
	varContent *string,
	devsContent *string,
	detectBoot func() *dto.BootInfo,
	runLSBLK func(context.Context) (string, error),
) *Server {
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

	server := NewServer(ctx)
	server.SetBootInfoProvider(collectors.NewBootInfoProvider(collectors.BootInfoOptions{
		VarIniPath:  varPath,
		DevsIniPath: devsPath,
		DetectBoot:  detectBoot,
		RunLSBLK:    runLSBLK,
		Now:         func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) },
	}))
	t.Cleanup(server.Stop)
	return server
}

func TestSystemBootHTTP_SuccessLegacyAndContextErrors(t *testing.T) {
	t.Run("GET /api/v1/system/boot returns Unraid 7.3+ boot info, flags, flash setup detection, and candidate warnings", func(t *testing.T) {
		varIni := apiSampleBootVarIni73
		devsIni := apiSampleBootDevsIni
		server := setupBootInfoAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&varIni,
			&devsIni,
			func() *dto.BootInfo {
				return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"}
			},
			func(context.Context) (string, error) {
				return apiSampleBootLSBLK, nil
			},
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/system/boot status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}

		var info dto.SystemBootInfo
		if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
			t.Fatalf("decode response: %v", err)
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
			t.Fatalf("CandidateDrives len = %d, want 2: %+v", len(info.CandidateDrives), info.CandidateDrives)
		}
		if len(info.DriveWarnings) != 2 {
			t.Errorf("DriveWarnings = %v, want 2 warnings", info.DriveWarnings)
		}
	})

	t.Run("GET /api/v1/system/boot degrades gracefully on Unraid 6.12/7.2 without 7.3+ keys, devs.ini, or lsblk", func(t *testing.T) {
		varIni := apiSampleBootVarIniLegacy
		server := setupBootInfoAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&varIni,
			nil,
			func() *dto.BootInfo {
				return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"}
			},
			func(context.Context) (string, error) {
				return "", errors.New("lsblk missing")
			},
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}

		body := rr.Body.String()
		for _, omitted := range []string{`"boot_eligible"`, `"enable_boot_transfer"`, `"boot_size_default_mib"`, `"reserved_names"`, `"drive_warnings"`} {
			if strings.Contains(body, omitted) {
				t.Errorf("legacy fallback JSON should omit %s, got: %s", omitted, body)
			}
		}
		if !strings.Contains(body, `"candidate_drives":[]`) {
			t.Errorf("expected empty candidate_drives array, got: %s", body)
		}
	})

	t.Run("GET /api/v1/system/boot returns 408/504 on canceled or timed out request context", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelServer := setupBootInfoAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			nil,
			nil,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb"} },
			func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		)
		cancelReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil).WithContext(cancelCtx)
		cancelRR := httptest.NewRecorder()
		cancelServer.router.ServeHTTP(cancelRR, cancelReq)
		if cancelRR.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled GET status = %d, want 408; body=%s", cancelRR.Code, cancelRR.Body.String())
		}

		timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer timeoutCancel()
		timeoutServer := setupBootInfoAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			nil,
			nil,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb"} },
			func(runCtx context.Context) (string, error) {
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		)
		timeoutReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil).WithContext(timeoutCtx)
		timeoutRR := httptest.NewRecorder()
		timeoutServer.router.ServeHTTP(timeoutRR, timeoutReq)
		if timeoutRR.Code != http.StatusGatewayTimeout {
			t.Fatalf("timed-out GET status = %d, want 504; body=%s", timeoutRR.Code, timeoutRR.Body.String())
		}
	})
}

func TestSystemBootHTTP_AuthReadOnlyAndLazyProviderInit(t *testing.T) {
	t.Run("API_TOKEN protects GET /api/v1/system/boot with 401 and allows Bearer token", func(t *testing.T) {
		server := setupBootInfoAPITestServer(
			t,
			&domain.Context{
				Config: domain.Config{APIToken: "secret-boot-token"},
				Hub:    domain.NewEventBus(8),
			},
			nil,
			nil,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1"} },
			func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil },
		)

		unauthRR := httptest.NewRecorder()
		server.router.ServeHTTP(unauthRR, httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil))
		if unauthRR.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET status = %d, want 401", unauthRR.Code)
		}

		authReq := httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil)
		authReq.Header.Set("Authorization", "Bearer secret-boot-token")
		authRR := httptest.NewRecorder()
		server.router.ServeHTTP(authRR, authReq)
		if authRR.Code != http.StatusOK {
			t.Fatalf("authenticated GET status = %d, want 200; body=%s", authRR.Code, authRR.Body.String())
		}
	})

	t.Run("GET /api/v1/system/boot stays accessible under network write lock", func(t *testing.T) {
		server := setupBootInfoAPITestServer(
			t,
			&domain.Context{
				Config: domain.Config{AllowUnauthenticatedWrites: false},
				Hub:    domain.NewEventBus(8),
			},
			nil,
			nil,
			func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1"} },
			func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil },
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/system/boot", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET under write lock status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("SetBootInfoProvider(nil) lazily initializes a single thread-safe instance", func(t *testing.T) {
		server := NewServer(&domain.Context{Hub: domain.NewEventBus(8)})
		t.Cleanup(server.Stop)

		server.SetBootInfoProvider(nil)

		const workers = 8
		got := make([]*collectors.BootInfoProvider, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				got[idx] = server.GetBootInfoProvider()
			}(i)
		}
		close(start)
		wg.Wait()

		if got[0] == nil {
			t.Fatal("expected lazily initialized BootInfoProvider")
		}
		for i := 1; i < workers; i++ {
			if got[i] != got[0] {
				t.Fatalf("worker %d got %p, want %p", i, got[i], got[0])
			}
		}
	})
}
