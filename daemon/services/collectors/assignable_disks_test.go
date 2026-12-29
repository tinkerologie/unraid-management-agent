package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const sampleAssignableLSBLKJSON = `{
   "blockdevices": [
      {
         "name": "sde",
         "type": "disk",
         "size": 12000138625024,
         "tran": "sata",
         "log-sec": 512,
         "rev": "83.00A83 ",
         "model": "WDC WD120EFBX-68B0EN0 ",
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
         "size": "2000398934016",
         "tran": "nvme",
         "log-sec": "4096",
         "rev": "5B2QGXA7",
         "model": "Samsung SSD 980 PRO 2TB",
         "serial": "S5GXNX0R999999",
         "children": [
            {
               "name": "nvme1n1p1",
               "type": "part",
               "size": "2000397885440",
               "fstype": "crypto_LUKS",
               "partlabel": "vault",
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"
            }
         ]
      },
      {
         "name": "sdf",
         "type": "disk",
         "size": 500107862016,
         "tran": "",
         "log-sec": 512,
         "rev": "REV1",
         "model": "Spare Drive",
         "serial": "SPARE001"
      }
   ]
}`

func TestAssignableDisksProvider_ListEnrichedSingleLSBLKCall(t *testing.T) {
	dir := t.TempDir()
	devsIniPath := filepath.Join(dir, "devs.ini")
	devsContent := `["dev1"]
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456"
sectors="23437770752"
sector_size="512"
transport="ata"

["dev2"]
device="nvme1n1"
id="Samsung_SSD_980_PRO_2TB_S5GXNX0R999999"
sectors="3907029168"
transport="nvme"

["dev3"]
name="dev3"
device="sdf"
id="Spare_Drive_SPARE001"
sectors="976773168"
transport="sas"

["empty_placeholder"]
name=""
device=""
id=""
`
	if err := os.WriteFile(devsIniPath, []byte(devsContent), 0o600); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	var lsblkCalls atomic.Int32
	provider := NewAssignableDisksProvider(AssignableDisksOptions{
		DevsIniPath: devsIniPath,
		RunLSBLK: func(_ context.Context) (string, error) {
			lsblkCalls.Add(1)
			return sampleAssignableLSBLKJSON, nil
		},
		Now: func() time.Time { return fixedNow },
	})

	list, err := provider.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}

	if got := lsblkCalls.Load(); got != 1 {
		t.Fatalf("lsblk calls = %d, want 1", got)
	}

	want := &dto.AssignableDiskList{
		Disks: []dto.AssignableDisk{
			{
				ID:               "WDC_WD120EFBX-68B0EN0_WD-WMC4N0123456",
				Name:             "dev1",
				Device:           "sde",
				Model:            "WDC WD120EFBX-68B0EN0",
				SerialNumber:     "WD-WMC4N0123456",
				Size:             12000138625024,
				InterfaceType:    "sata",
				BytesPerSector:   512,
				FirmwareRevision: "83.00A83",
				Partitions: []dto.DiskPartition{
					{
						Name:     "sde1",
						Size:     12000137576448,
						PartType: "0fc63daf-8483-4772-8e79-3d69d8477de4",
					},
				},
			},
			{
				ID:               "Samsung_SSD_980_PRO_2TB_S5GXNX0R999999",
				Name:             "dev2",
				Device:           "nvme1n1",
				Model:            "Samsung SSD 980 PRO 2TB",
				SerialNumber:     "S5GXNX0R999999",
				Size:             2000398934016,
				InterfaceType:    "nvme",
				BytesPerSector:   4096,
				FirmwareRevision: "5B2QGXA7",
				Partitions: []dto.DiskPartition{
					{
						Name:       "nvme1n1p1",
						FileSystem: "crypto_LUKS",
						Size:       2000397885440,
						PartLabel:  "vault",
						PartType:   "0fc63daf-8483-4772-8e79-3d69d8477de4",
					},
				},
			},
			{
				ID:               "Spare_Drive_SPARE001",
				Name:             "dev3",
				Device:           "sdf",
				Model:            "Spare Drive",
				SerialNumber:     "SPARE001",
				Size:             500107862016,
				InterfaceType:    "sas", // lsblk tran="" falls back to devs.ini transport="sas"
				BytesPerSector:   512,
				FirmwareRevision: "REV1",
			},
		},
		Count:     3,
		Timestamp: fixedNow,
	}

	if !reflect.DeepEqual(list, want) {
		t.Errorf("List() =\n%+v\nwant\n%+v", list, want)
	}
}

func TestAssignableDisksProvider_EmptyReadableDevsIni(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"zero byte file", ""},
		{"comments and whitespace only", "# no unassigned drives\n; empty\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			devsIniPath := filepath.Join(dir, "devs.ini")
			if err := os.WriteFile(devsIniPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			var lsblkCalls atomic.Int32
			provider := NewAssignableDisksProvider(AssignableDisksOptions{
				DevsIniPath: devsIniPath,
				RunLSBLK: func(_ context.Context) (string, error) {
					lsblkCalls.Add(1)
					return sampleAssignableLSBLKJSON, nil
				},
			})

			list, err := provider.List(context.Background())
			if err != nil {
				t.Fatalf("List() error = %v", err)
			}
			if list.Count != 0 || list.Disks == nil || len(list.Disks) != 0 {
				t.Fatalf("expected non-nil empty list, got %+v", list)
			}
			if lsblkCalls.Load() != 0 {
				t.Errorf("expected 0 lsblk calls for empty devs.ini, got %d", lsblkCalls.Load())
			}

			encoded, err := json.Marshal(list)
			if err != nil {
				t.Fatalf("marshal empty list: %v", err)
			}
			if !strings.Contains(string(encoded), `"disks":[]`) {
				t.Errorf("empty list must marshal as JSON array [], got: %s", string(encoded))
			}
		})
	}
}

func TestAssignableDisksProvider_MissingOrUnreadableDevsIni(t *testing.T) {
	provider := NewAssignableDisksProvider(AssignableDisksOptions{
		DevsIniPath: filepath.Join(t.TempDir(), "does-not-exist", "devs.ini"),
	})

	_, err := provider.List(context.Background())
	if !errors.Is(err, ErrAssignableDisksUnavailable) {
		t.Fatalf("List() error = %v, want ErrAssignableDisksUnavailable", err)
	}
}

func TestAssignableDisksProvider_GracefulDegradationOnLSBLKFailure(t *testing.T) {
	dir := t.TempDir()
	devsIniPath := filepath.Join(dir, "devs.ini")
	devsContent := `["dev1"]
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_2CGV0URP"
sectors="2000"
sector_size="512"
transport="ata"

["dev2"]
name="dev2"
device="sdf"
id="Samsung_SSD_980_PRO_S5GXNX0R"
size="1000"
sector_size="4096"
transport="nvme"

["dev3"]
name="dev3"
device="sdg"
id="Generic_Drive_ABC12345"
sectors="99999999999999999999999"
size="notanumber"
sector_size="-5"
transport="scsi"
`
	if err := os.WriteFile(devsIniPath, []byte(devsContent), 0o600); err != nil {
		t.Fatal(err)
	}

	provider := NewAssignableDisksProvider(AssignableDisksOptions{
		DevsIniPath: devsIniPath,
		RunLSBLK: func(_ context.Context) (string, error) {
			return "", errors.New("lsblk unavailable")
		},
	})

	list, err := provider.List(context.Background())
	if err != nil {
		t.Fatalf("List() error = %v, want graceful degradation", err)
	}
	if list.Count != 3 || len(list.Disks) != 3 {
		t.Fatalf("got %d disks, want 3: %+v", len(list.Disks), list)
	}

	// dev1: size from sectors * 512, transport ata -> sata, model/serial parsed from ID.
	d1 := list.Disks[0]
	if d1.Size != 2000*512 || d1.BytesPerSector != 512 || d1.InterfaceType != "sata" ||
		d1.Model != "WDC WD120EFBX-68B0EN0" || d1.SerialNumber != "2CGV0URP" {
		t.Errorf("dev1 fallback mismatch: %+v", d1)
	}

	// dev2: size from KiB * 1024, sector_size 4096, transport nvme.
	d2 := list.Disks[1]
	if d2.Size != 1000*1024 || d2.BytesPerSector != 4096 || d2.InterfaceType != "nvme" ||
		d2.Model != "Samsung SSD 980 PRO" || d2.SerialNumber != "S5GXNX0R" {
		t.Errorf("dev2 fallback mismatch: %+v", d2)
	}

	// dev3: overflow/invalid numeric fields safely become 0, scsi -> unknown.
	d3 := list.Disks[2]
	if d3.Size != 0 || d3.BytesPerSector != 0 || d3.InterfaceType != "unknown" {
		t.Errorf("dev3 invalid numeric handling mismatch: %+v", d3)
	}
}

func TestAssignableDisksProvider_CanceledContextReturnsError(t *testing.T) {
	dir := t.TempDir()
	devsIniPath := filepath.Join(dir, "devs.ini")
	devsContent := `["dev1"]
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_2CGV0URP"
sectors="2000"
sector_size="512"
transport="ata"
`
	if err := os.WriteFile(devsIniPath, []byte(devsContent), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("pre-canceled context returns context.Canceled without running lsblk", func(t *testing.T) {
		var lsblkCalls atomic.Int32
		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: devsIniPath,
			RunLSBLK: func(_ context.Context) (string, error) {
				lsblkCalls.Add(1)
				return sampleAssignableLSBLKJSON, nil
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		list, err := provider.List(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("List() err = %v, want context.Canceled", err)
		}
		if list != nil {
			t.Errorf("List() returned non-nil list on canceled context: %+v", list)
		}
		if lsblkCalls.Load() != 0 {
			t.Errorf("lsblk calls = %d, want 0", lsblkCalls.Load())
		}
	})

	t.Run("context canceled during lsblk returns context.Canceled instead of degraded list", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: devsIniPath,
			RunLSBLK: func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})

		list, err := provider.List(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("List() err = %v, want context.Canceled", err)
		}
		if list != nil {
			t.Errorf("List() returned non-nil list on canceled context: %+v", list)
		}
	})

	t.Run("deadline exceeded during lsblk returns context.DeadlineExceeded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: devsIniPath,
			RunLSBLK: func(runCtx context.Context) (string, error) {
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})

		list, err := provider.List(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("List() err = %v, want context.DeadlineExceeded", err)
		}
		if list != nil {
			t.Errorf("List() returned non-nil list on deadline exceeded: %+v", list)
		}
	})
}

func TestAssignableDisksProvider_NonRegularAndOversizedDevsIni(t *testing.T) {
	t.Run("directory path fails closed with ErrAssignableDisksUnavailable", func(t *testing.T) {
		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: t.TempDir(),
		})
		if _, err := provider.List(context.Background()); !errors.Is(err, ErrAssignableDisksUnavailable) {
			t.Fatalf("List(dir) err = %v, want ErrAssignableDisksUnavailable", err)
		}
	})

	t.Run("FIFO path fails closed without blocking", func(t *testing.T) {
		fifoPath := filepath.Join(t.TempDir(), "devs.ini.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: fifoPath,
		})

		done := make(chan error, 1)
		go func() {
			_, err := provider.List(context.Background())
			done <- err
		}()

		select {
		case err := <-done:
			if !errors.Is(err, ErrAssignableDisksUnavailable) {
				t.Fatalf("List(fifo) err = %v, want ErrAssignableDisksUnavailable", err)
			}
		case <-time.After(time.Second):
			t.Fatal("List(fifo) blocked on non-regular FIFO")
		}
	})

	t.Run("oversized devs.ini (> 1 MiB) fails closed with ErrAssignableDisksUnavailable", func(t *testing.T) {
		oversizedPath := filepath.Join(t.TempDir(), "devs.ini")
		data := strings.Repeat("# padding line\n", (1<<20)/15+100)
		if err := os.WriteFile(oversizedPath, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}

		provider := NewAssignableDisksProvider(AssignableDisksOptions{
			DevsIniPath: oversizedPath,
		})
		if _, err := provider.List(context.Background()); !errors.Is(err, ErrAssignableDisksUnavailable) {
			t.Fatalf("List(oversized) err = %v, want ErrAssignableDisksUnavailable", err)
		}
	})
}
