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
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

const apiSampleAssignableDevsIni = `["dev1"]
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

const apiSampleAssignableLSBLK = `{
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
         "serial": "S5GXNX0R999999"
      }
   ]
}`

func setupAssignableDisksAPITestServer(
	t *testing.T,
	ctx *domain.Context,
	devsContent *string,
	runLSBLK func(context.Context) (string, error),
) *Server {
	t.Helper()
	dir := t.TempDir()
	devsPath := filepath.Join(dir, "devs.ini")
	if devsContent != nil {
		if err := os.WriteFile(devsPath, []byte(*devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}
	}

	server := NewServer(ctx)
	server.SetAssignableDisksProvider(collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{
		DevsIniPath: devsPath,
		RunLSBLK:    runLSBLK,
		Now:         func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) },
	}))
	t.Cleanup(server.Stop)
	return server
}

func TestAssignableDisksHTTP_SuccessRoutePrecedenceAndEmptyOrUnavailable(t *testing.T) {
	t.Run("GET /api/v1/disks/assignable returns enriched disks and is not captured by /disks/{id}", func(t *testing.T) {
		content := apiSampleAssignableDevsIni
		var lsblkCalls atomic.Int32
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&content,
			func(_ context.Context) (string, error) {
				lsblkCalls.Add(1)
				return apiSampleAssignableLSBLK, nil
			},
		)

		// Populate disks cache to confirm /disks/{id} still resolves regular IDs
		// while /disks/assignable routes to the assignable-disks handler.
		server.disksCache.Store(&[]dto.DiskInfo{
			{
				ID:               "WDC_DISK1",
				Name:             "disk1",
				Device:           "sdb",
				FirmwareRevision: "83.00A83",
				InterfaceType:    "sata",
				BytesPerSector:   512,
				Partitions: []dto.DiskPartition{
					{Name: "sdb1", Size: 16000900611584, PartType: "0fc63daf-8483-4772-8e79-3d69d8477de4"},
				},
			},
		})

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/disks/assignable status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		if got := lsblkCalls.Load(); got != 1 {
			t.Fatalf("lsblk calls = %d, want 1", got)
		}

		var list dto.AssignableDiskList
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if list.Count != 2 || len(list.Disks) != 2 {
			t.Fatalf("got count=%d len=%d, want 2: %+v", list.Count, len(list.Disks), list)
		}
		if list.Disks[0].ID != "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456" ||
			list.Disks[0].FirmwareRevision != "83.00A83" ||
			list.Disks[0].InterfaceType != "sata" ||
			list.Disks[0].BytesPerSector != 512 ||
			len(list.Disks[0].Partitions) != 1 ||
			list.Disks[0].Partitions[0].Name != "sde1" {
			t.Errorf("disk[0] mismatch: %+v", list.Disks[0])
		}
		if strings.Contains(rr.Body.String(), `"fs_type"`) {
			t.Errorf("raw unformatted partition must omit fs_type in JSON: %s", rr.Body.String())
		}

		// Confirm /api/v1/disks/{id} still resolves regular disk IDs.
		diskRR := httptest.NewRecorder()
		server.router.ServeHTTP(diskRR, httptest.NewRequest(http.MethodGet, "/api/v1/disks/disk1", nil))
		if diskRR.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/disks/disk1 status = %d, want 200; body=%s", diskRR.Code, diskRR.Body.String())
		}
		if !strings.Contains(diskRR.Body.String(), `"firmware_revision":"83.00A83"`) ||
			!strings.Contains(diskRR.Body.String(), `"interface_type":"sata"`) ||
			!strings.Contains(diskRR.Body.String(), `"bytes_per_sector":512`) {
			t.Errorf("GET /api/v1/disks/disk1 missing enriched metadata: %s", diskRR.Body.String())
		}

		// Confirm /api/v1/disks returns enriched metadata too.
		disksRR := httptest.NewRecorder()
		server.router.ServeHTTP(disksRR, httptest.NewRequest(http.MethodGet, "/api/v1/disks", nil))
		if disksRR.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/disks status = %d, want 200", disksRR.Code)
		}
		if !strings.Contains(disksRR.Body.String(), `"partitions":[{"name":"sdb1","size_bytes":16000900611584,"part_type":"0fc63daf-8483-4772-8e79-3d69d8477de4"}]`) {
			t.Errorf("GET /api/v1/disks missing expected raw partition JSON: %s", disksRR.Body.String())
		}
	})

	t.Run("GET returns 200 with empty array when devs.ini is readable and empty", func(t *testing.T) {
		empty := ""
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&empty,
			func(_ context.Context) (string, error) {
				t.Error("lsblk should not run for empty devs.ini")
				return "", nil
			},
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), `"disks":[]`) || !strings.Contains(rr.Body.String(), `"count":0`) {
			t.Errorf("expected empty disks array and count 0, got: %s", rr.Body.String())
		}
	})

	t.Run("GET returns 503 when devs.ini is missing or unreadable", func(t *testing.T) {
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			nil,
			nil,
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET status = %d, want 503; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("GET degrades gracefully to 200 when lsblk fails", func(t *testing.T) {
		content := apiSampleAssignableDevsIni
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&content,
			func(_ context.Context) (string, error) {
				return "", errors.New("lsblk missing")
			},
		)

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}

		var list dto.AssignableDiskList
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if list.Count != 2 || list.Disks[0].InterfaceType != "sata" || list.Disks[0].Size != 23437770752*512 {
			t.Errorf("degraded response mismatch: %+v", list)
		}
	})

	t.Run("GET returns 408/504 instead of fake 200 OK on canceled or timed out context", func(t *testing.T) {
		content := apiSampleAssignableDevsIni

		cancelCtx, cancel := context.WithCancel(context.Background())
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&content,
			func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil).WithContext(cancelCtx)
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled GET status = %d, want 408; body=%s", rr.Code, rr.Body.String())
		}

		timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer timeoutCancel()
		timeoutServer := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{Hub: domain.NewEventBus(8)},
			&content,
			func(runCtx context.Context) (string, error) {
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		)
		timeoutReq := httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil).WithContext(timeoutCtx)
		timeoutRR := httptest.NewRecorder()
		timeoutServer.router.ServeHTTP(timeoutRR, timeoutReq)
		if timeoutRR.Code != http.StatusGatewayTimeout {
			t.Fatalf("timed-out GET status = %d, want 504; body=%s", timeoutRR.Code, timeoutRR.Body.String())
		}
	})
}

func TestAssignableDisksHTTP_AuthAndLazyProviderInit(t *testing.T) {
	t.Run("API_TOKEN protects GET /api/v1/disks/assignable with 401 and allows Bearer token", func(t *testing.T) {
		empty := ""
		server := setupAssignableDisksAPITestServer(
			t,
			&domain.Context{
				Config: domain.Config{APIToken: "secret-assignable-token"},
				Hub:    domain.NewEventBus(8),
			},
			&empty,
			nil,
		)

		unauthRR := httptest.NewRecorder()
		server.router.ServeHTTP(unauthRR, httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil))
		if unauthRR.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET status = %d, want 401", unauthRR.Code)
		}

		authReq := httptest.NewRequest(http.MethodGet, "/api/v1/disks/assignable", nil)
		authReq.Header.Set("Authorization", "Bearer secret-assignable-token")
		authRR := httptest.NewRecorder()
		server.router.ServeHTTP(authRR, authReq)
		if authRR.Code != http.StatusOK {
			t.Fatalf("authenticated GET status = %d, want 200; body=%s", authRR.Code, authRR.Body.String())
		}
	})

	t.Run("SetAssignableDisksProvider(nil) lazily initializes a single thread-safe instance", func(t *testing.T) {
		server := NewServer(&domain.Context{Hub: domain.NewEventBus(8)})
		t.Cleanup(server.Stop)

		server.SetAssignableDisksProvider(nil)

		const workers = 8
		got := make([]*collectors.AssignableDisksProvider, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				got[idx] = server.GetAssignableDisksProvider()
			}(i)
		}
		close(start)
		wg.Wait()

		if got[0] == nil {
			t.Fatal("expected lazily initialized AssignableDisksProvider")
		}
		for i := 1; i < workers; i++ {
			if got[i] != got[0] {
				t.Fatalf("worker %d got %p, want %p", i, got[i], got[0])
			}
		}
	})
}
