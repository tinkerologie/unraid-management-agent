package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const sampleUnraidLSBLKJSON = `{
   "blockdevices": [
      {
         "name": "sda",
         "type": "disk",
         "size": 31029460992,
         "fstype": null,
         "partlabel": null,
         "parttype": null,
         "tran": "usb",
         "log-sec": 512,
         "rev": "1.00 ",
         "model": "Ultra Fit ",
         "serial": "4C530001010101010101",
         "children": [
            {
               "name": "sda1",
               "type": "part",
               "size": 31028412416,
               "fstype": "vfat",
               "partlabel": "UNRAID",
               "parttype": "0x0c"
            }
         ]
      },
      {
         "name": "sdb",
         "type": "disk",
         "size": 16000900661248,
         "fstype": null,
         "partlabel": null,
         "parttype": null,
         "tran": "sata",
         "log-sec": 512,
         "rev": "83.00A83  ",
         "model": "WDC WD160EDGZ-11B2DA0",
         "serial": "2CGV0URP",
         "children": [
            {
               "name": "sdb1",
               "type": "part",
               "size": 16000900611584,
               "fstype": null,
               "partlabel": null,
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"
            }
         ]
      },
      {
         "name": "sdc",
         "type": "disk",
         "size": "12000138625024",
         "fstype": null,
         "partlabel": null,
         "parttype": null,
         "tran": "sas",
         "log-sec": "4096",
         "rev": "SN04",
         "model": "ST12000NM0008",
         "serial": "ZHZ12345",
         "children": [
            {
               "name": "sdc1",
               "type": "part",
               "size": "12000137576448",
               "fstype": "crypto_LUKS",
               "partlabel": "encrypted-data",
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4",
               "children": [
                  {
                     "name": "md1p1",
                     "type": "crypt",
                     "size": "12000120799232",
                     "fstype": "xfs"
                  }
               ]
            },
            {
               "name": "sdc2",
               "type": "part",
               "size": "1048576",
               "fstype": "",
               "partlabel": "BIOS boot",
               "parttype": "21686148-6449-6e6f-744e-656564454649"
            }
         ]
      },
      {
         "name": "nvme0n1",
         "type": "disk",
         "size": 2000398934016,
         "fstype": null,
         "partlabel": null,
         "parttype": null,
         "tran": "nvme",
         "log-sec": 512,
         "rev": "5B2QGXA7",
         "model": "Samsung SSD 980 PRO 2TB",
         "serial": "S5GXNX0R123456",
         "children": [
            {
               "name": "nvme0n1p1",
               "type": "part",
               "size": 2000397885440,
               "fstype": "zfs_member",
               "partlabel": "cache-pool",
               "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"
            }
         ]
      },
      {
         "name": "vda",
         "type": "disk",
         "size": 107374182400,
         "fstype": null,
         "partlabel": null,
         "parttype": null,
         "tran": "virtio",
         "log-sec": 512,
         "rev": null,
         "model": "VirtIO Disk",
         "serial": null
      },
      {
         "name": "loop0",
         "type": "loop",
         "size": 21474836480,
         "fstype": "btrfs",
         "tran": null,
         "log-sec": 512
      }
   ]
}`

func TestParseLSBLKMetadata_RealShapesAndTypes(t *testing.T) {
	got, err := parseLSBLKMetadata(sampleUnraidLSBLKJSON)
	if err != nil {
		t.Fatalf("parseLSBLKMetadata() error = %v", err)
	}

	// Non-disk loop devices are excluded from disk metadata lookup.
	if _, exists := got["loop0"]; exists {
		t.Errorf("loop0 should not be indexed as a physical disk")
	}

	// Parity disk: numeric size/log-sec, trimmed rev, raw unformatted partition preserved.
	sdb, ok := got["sdb"]
	if !ok {
		t.Fatal("missing sdb in parsed lsblk metadata")
	}
	wantSDB := lsblkDiskMeta{
		Name:             "sdb",
		Size:             16000900661248,
		Transport:        "sata",
		BytesPerSector:   512,
		FirmwareRevision: "83.00A83",
		Model:            "WDC WD160EDGZ-11B2DA0",
		SerialNumber:     "2CGV0URP",
		Partitions: []dto.DiskPartition{
			{
				Name:       "sdb1",
				FileSystem: "",
				Size:       16000900611584,
				PartLabel:  "",
				PartType:   "0fc63daf-8483-4772-8e79-3d69d8477de4",
			},
		},
	}
	if !reflect.DeepEqual(sdb, wantSDB) {
		t.Errorf("sdb =\n%+v\nwant\n%+v", sdb, wantSDB)
	}

	// String-encoded size/log-sec (older util-linux), LUKS + BIOS boot partitions,
	// non-part crypt child excluded from partitions list.
	sdc, ok := got["sdc"]
	if !ok {
		t.Fatal("missing sdc in parsed lsblk metadata")
	}
	if sdc.Size != 12000138625024 || sdc.BytesPerSector != 4096 || sdc.Transport != "sas" || sdc.FirmwareRevision != "SN04" {
		t.Errorf("sdc metadata mismatch: %+v", sdc)
	}
	wantSDCParts := []dto.DiskPartition{
		{
			Name:       "sdc1",
			FileSystem: "crypto_LUKS",
			Size:       12000137576448,
			PartLabel:  "encrypted-data",
			PartType:   "0fc63daf-8483-4772-8e79-3d69d8477de4",
		},
		{
			Name:       "sdc2",
			FileSystem: "",
			Size:       1048576,
			PartLabel:  "BIOS boot",
			PartType:   "21686148-6449-6e6f-744e-656564454649",
		},
	}
	if !reflect.DeepEqual(sdc.Partitions, wantSDCParts) {
		t.Errorf("sdc partitions =\n%+v\nwant\n%+v", sdc.Partitions, wantSDCParts)
	}

	// Trimmed trailing whitespace in model and rev on USB flash.
	sda := got["sda"]
	if sda.FirmwareRevision != "1.00" || sda.Model != "Ultra Fit" || sda.Transport != "usb" {
		t.Errorf("sda metadata mismatch: %+v", sda)
	}

	// VirtIO device with null rev/serial.
	vda := got["vda"]
	if vda.Transport != "virtio" || vda.FirmwareRevision != "" || vda.SerialNumber != "" || len(vda.Partitions) != 0 {
		t.Errorf("vda metadata mismatch: %+v", vda)
	}
}

func TestParseLSBLKMetadata_MalformedJSONReturnsError(t *testing.T) {
	if _, err := parseLSBLKMetadata("{not-valid-json"); err == nil {
		t.Fatal("expected error for malformed JSON, got nil")
	}
	if _, err := parseLSBLKMetadata(""); err == nil {
		t.Fatal("expected error for empty output, got nil")
	}
}

func TestDefaultRunLSBLK_ExactKernelOnlyFlagsAndStderrIsolation(t *testing.T) {
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "lsblk-args.txt")
	scriptPath := filepath.Join(binDir, "lsblk")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" > \"" + argsFile + "\"\n" +
		"echo 'lsblk: benign stderr warning' >&2\n" +
		"printf '%s\\n' '{\"blockdevices\":[{\"name\":\"sdb\",\"type\":\"disk\",\"size\":1024,\"tran\":\"sata\",\"log-sec\":512,\"rev\":\"1.0\"}]}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake lsblk: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	meta := loadLSBLKMetadata(context.Background(), nil)
	if len(meta) != 1 || meta["sdb"].FirmwareRevision != "1.0" || meta["sdb"].BytesPerSector != 512 {
		t.Fatalf("unexpected metadata from defaultRunLSBLK: %+v", meta)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	wantArgs := "-J -b -o NAME,TYPE,SIZE,FSTYPE,PARTLABEL,PARTTYPE,TRAN,LOG-SEC,REV,MODEL,SERIAL\n"
	if string(rawArgs) != wantArgs {
		t.Errorf("lsblk args = %q, want %q", string(rawArgs), wantArgs)
	}
}

func TestNormalizeAndResolveInterfaceType(t *testing.T) {
	tests := []struct {
		name         string
		lsblkTran    string
		iniTransport string
		want         string
	}{
		{"sata from lsblk", "sata", "ata", "sata"},
		{"ata from lsblk", "ATA", "", "sata"},
		{"sas from lsblk", "sas", "", "sas"},
		{"nvme from lsblk", "NVMe", "nvme", "nvme"},
		{"usb from lsblk", " usb ", "", "usb"},
		{"unknown transport from lsblk", "virtio", "", "unknown"},
		{"scsi transport from lsblk", "scsi", "", "unknown"},
		{"fc transport from lsblk", "fc", "", "unknown"},
		{"fallback to disks.ini ata when lsblk empty", "", "ata", "sata"},
		{"fallback to disks.ini sas when lsblk empty", "", "sas", "sas"},
		{"fallback to disks.ini nvme when lsblk empty", "", "nvme", "nvme"},
		{"fallback to disks.ini usb when lsblk empty", "", "usb", "usb"},
		{"fallback to disks.ini unknown when lsblk empty", "", "mmc", "unknown"},
		{"known ini transport refines generic lsblk unknown", "scsi", "ata", "sata"},
		{"both empty omitted", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveInterfaceType(tt.lsblkTran, tt.iniTransport); got != tt.want {
				t.Errorf("resolveInterfaceType(%q, %q) = %q, want %q", tt.lsblkTran, tt.iniTransport, got, tt.want)
			}
		})
	}
}

func TestDiskCollector_SingleCallLSBLKEnrichmentAndFallback(t *testing.T) {
	t.Run("enriches active and standby disks in a single lsblk call and preserves raw partitions", func(t *testing.T) {
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		varIniPath := filepath.Join(dir, "var.ini")

		disksContent := `["parity"]
name="parity"
device="sdb"
id="WDC_WD160EDGZ-11B2DA0_2CGV0URP"
type="Parity"
status="DISK_OK"
size="15625879552"
transport="ata"
spundown="1"
temp="*"

["disk1"]
name="disk1"
device="sdc"
id="ST12000NM0008_ZHZ12345"
type="Data"
status="DISK_OK"
size="11718885376"
fsType="xfs"
fsFree="5000000"
fsUsed="5000000"
fsSize="10000000"
transport="sas"
spundown="0"
temp="34"

["disk2"]
name="disk2"
device=""
status="DISK_NP"

["cache"]
name="cache"
device="nvme0n1"
id="Samsung_SSD_980_PRO_2TB_S5GXNX0R123456"
type="Cache"
status="DISK_OK"
size="1953514584"
fsType="zfs"
fsFree="1000000"
fsUsed="500000"
fsSize="1500000"
transport="nvme"
spundown="0"
temp="41"

["flash"]
name="flash"
device="sda"
id="SanDisk_Ultra_Fit_4C530001010101010101"
type="Flash"
status="DISK_OK"
size="30302208"
fsType="vfat"
fsFree="10000000"
fsUsed="1000000"
fsSize="11000000"
transport="usb"
spundown="0"
`
		if err := os.WriteFile(disksIniPath, []byte(disksContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(varIniPath, []byte("mdResync=0\nmdResyncPos=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		c := NewDiskCollector(&domain.Context{Hub: hub})
		c.disksIni = disksIniPath
		c.varIni = varIniPath
		c.probeSMART = func(d *dto.DiskInfo) {
			if d.SpinState == "standby" {
				// Simulate smartctl -n standby exiting 2 without waking the disk.
				d.SMARTStatus = "UNKNOWN"
				d.SMARTExitStatus = dto.SMARTExitDeviceOpen
				return
			}
			d.SMARTStatus = "PASSED"
		}
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		mockDiskMounts(t, "", nil)

		var lsblkCalls atomic.Int32
		c.runLSBLK = func(_ context.Context) (string, error) {
			lsblkCalls.Add(1)
			return sampleUnraidLSBLKJSON, nil
		}

		c.Collect()

		if got := lsblkCalls.Load(); got != 1 {
			t.Fatalf("lsblk calls = %d, want 1 per collection cycle", got)
		}

		var disks []dto.DiskInfo
		select {
		case event := <-sub:
			disks = event.([]dto.DiskInfo)
		case <-time.After(time.Second):
			t.Fatal("DiskCollector did not publish disk_list_update")
		}

		byName := make(map[string]dto.DiskInfo, len(disks))
		for _, d := range disks {
			byName[d.Name] = d
		}

		// Standby parity disk enriched with firmware, interface, sector size, and raw partition.
		parity := byName["parity"]
		if parity.SpinState != "standby" {
			t.Errorf("parity spin_state = %q, want standby", parity.SpinState)
		}
		if parity.FirmwareRevision != "83.00A83" || parity.InterfaceType != "sata" || parity.BytesPerSector != 512 {
			t.Errorf("parity metadata = %+v", parity)
		}
		if len(parity.Partitions) != 1 || parity.Partitions[0].Name != "sdb1" || parity.Partitions[0].FileSystem != "" {
			t.Errorf("parity partitions = %+v", parity.Partitions)
		}

		// Verify JSON serialization omits empty fs_type on raw partition and never leaks Transport.
		rawJSON, err := json.Marshal(parity)
		if err != nil {
			t.Fatalf("marshal parity: %v", err)
		}
		var parityMap map[string]any
		if err := json.Unmarshal(rawJSON, &parityMap); err != nil {
			t.Fatalf("unmarshal parity: %v", err)
		}
		if _, leaked := parityMap["Transport"]; leaked {
			t.Error("internal Transport field leaked into DiskInfo JSON")
		}
		partsSlice, ok := parityMap["partitions"].([]any)
		if !ok || len(partsSlice) != 1 {
			t.Fatalf("parity JSON partitions = %#v", parityMap["partitions"])
		}
		partObj := partsSlice[0].(map[string]any)
		if _, hasFS := partObj["fs_type"]; hasFS {
			t.Errorf("raw parity partition must omit empty fs_type in JSON, got %#v", partObj)
		}

		// Data disk (SAS, 4096 bytes/sector, LUKS + BIOS boot partitions).
		disk1 := byName["disk1"]
		if disk1.InterfaceType != "sas" || disk1.BytesPerSector != 4096 || disk1.FirmwareRevision != "SN04" || len(disk1.Partitions) != 2 {
			t.Errorf("disk1 metadata = %+v", disk1)
		}

		// Empty slot has no lsblk metadata.
		disk2 := byName["disk2"]
		if disk2.InterfaceType != "" || disk2.FirmwareRevision != "" || disk2.BytesPerSector != 0 || len(disk2.Partitions) != 0 {
			t.Errorf("empty slot disk2 should have no lsblk metadata: %+v", disk2)
		}

		// Cache NVMe and Flash USB.
		if byName["cache"].InterfaceType != "nvme" || byName["cache"].FirmwareRevision != "5B2QGXA7" {
			t.Errorf("cache metadata = %+v", byName["cache"])
		}
		if byName["flash"].InterfaceType != "usb" || byName["flash"].FirmwareRevision != "1.00" {
			t.Errorf("flash metadata = %+v", byName["flash"])
		}
	})

	t.Run("degrades gracefully on lsblk failure and falls back to disks.ini transport", func(t *testing.T) {
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		varIniPath := filepath.Join(dir, "var.ini")

		disksContent := `["disk1"]
name="disk1"
device="sdb"
id="WDC_WD160EDGZ_2CGV0URP"
type="Data"
status="DISK_OK"
size="15625879552"
transport="ata"
spundown="1"

["cache"]
name="cache"
device="nvme0n1"
id="Samsung_980_PRO_S5GX"
type="Cache"
status="DISK_OK"
size="1953514584"
transport="nvme"
spundown="0"
`
		if err := os.WriteFile(disksIniPath, []byte(disksContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(varIniPath, []byte("mdResync=0\nmdResyncPos=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		c := NewDiskCollector(&domain.Context{Hub: hub})
		c.disksIni = disksIniPath
		c.varIni = varIniPath
		c.probeSMART = func(*dto.DiskInfo) {}
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		mockDiskMounts(t, "", nil)
		c.runLSBLK = func(_ context.Context) (string, error) {
			return "", errors.New("lsblk: executable file not found in $PATH")
		}

		c.Collect()

		var disks []dto.DiskInfo
		select {
		case event := <-sub:
			disks = event.([]dto.DiskInfo)
		case <-time.After(time.Second):
			t.Fatal("DiskCollector did not publish on lsblk failure")
		}

		byName := make(map[string]dto.DiskInfo, len(disks))
		for _, d := range disks {
			byName[d.Name] = d
		}
		if byName["disk1"].InterfaceType != "sata" {
			t.Errorf("disk1 fallback interface_type = %q, want sata", byName["disk1"].InterfaceType)
		}
		if byName["cache"].InterfaceType != "nvme" {
			t.Errorf("cache fallback interface_type = %q, want nvme", byName["cache"].InterfaceType)
		}
		if byName["disk1"].FirmwareRevision != "" || byName["disk1"].BytesPerSector != 0 || len(byName["disk1"].Partitions) != 0 {
			t.Errorf("disk1 should omit unavailable lsblk fields: %+v", byName["disk1"])
		}
	})
}

func TestDiskCollector_CollectWithContext(t *testing.T) {
	newTestDiskCollector := func(t *testing.T) (*DiskCollector, chan any) {
		t.Helper()
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		varIniPath := filepath.Join(dir, "var.ini")
		disksContent := `["disk1"]
name="disk1"
device="sdb"
id="WDC_WD160EDGZ_2CGV0URP"
type="Data"
status="DISK_OK"
size="15625879552"
transport="ata"
spundown="0"
`
		if err := os.WriteFile(disksIniPath, []byte(disksContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(varIniPath, []byte("mdResync=0\nmdResyncPos=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		c := NewDiskCollector(&domain.Context{Hub: hub})
		c.disksIni = disksIniPath
		c.varIni = varIniPath
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		mockDiskMounts(t, "", nil)
		return c, sub
	}

	t.Run("pre-canceled context skips collection, probes, and publish", func(t *testing.T) {
		c, sub := newTestDiskCollector(t)
		var lsblkCalls, smartCalls, dockerCalls atomic.Int32
		c.runLSBLK = func(context.Context) (string, error) {
			lsblkCalls.Add(1)
			return sampleUnraidLSBLKJSON, nil
		}
		c.probeSMART = func(*dto.DiskInfo) { smartCalls.Add(1) }
		c.probeDockerDisk = func() *dto.DiskInfo {
			dockerCalls.Add(1)
			return nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		c.CollectWithContext(ctx)

		if lsblkCalls.Load() != 0 || smartCalls.Load() != 0 || dockerCalls.Load() != 0 {
			t.Fatalf("expected zero calls on pre-canceled ctx, got lsblk=%d smart=%d docker=%d",
				lsblkCalls.Load(), smartCalls.Load(), dockerCalls.Load())
		}
		select {
		case ev := <-sub:
			t.Fatalf("unexpected publish on pre-canceled ctx: %+v", ev)
		default:
		}
	})

	t.Run("nil context defaults to Background and collects", func(t *testing.T) {
		c, sub := newTestDiskCollector(t)
		c.probeSMART = func(*dto.DiskInfo) {}
		c.runLSBLK = func(context.Context) (string, error) { return sampleUnraidLSBLKJSON, nil }

		var nilCtx context.Context
		c.CollectWithContext(nilCtx)

		select {
		case <-sub:
		case <-time.After(time.Second):
			t.Fatal("expected publish for nil context")
		}
	})

	t.Run("cancellation during in-flight lsblk skips remaining probes and publish", func(t *testing.T) {
		c, sub := newTestDiskCollector(t)
		var smartCalls, dockerCalls atomic.Int32
		started := make(chan struct{})
		c.runLSBLK = func(ctx context.Context) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		}
		c.probeSMART = func(*dto.DiskInfo) { smartCalls.Add(1) }
		c.probeDockerDisk = func() *dto.DiskInfo {
			dockerCalls.Add(1)
			return nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.CollectWithContext(ctx)
		}()

		<-started
		cancel()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("CollectWithContext did not exit promptly after context cancellation")
		}

		if smartCalls.Load() != 0 || dockerCalls.Load() != 0 {
			t.Fatalf("expected probes skipped after cancellation, got smart=%d docker=%d",
				smartCalls.Load(), dockerCalls.Load())
		}
		select {
		case ev := <-sub:
			t.Fatalf("unexpected publish after context cancellation: %+v", ev)
		default:
		}
	})

	t.Run("cancellation aborts real blocking lsblk subprocess promptly", func(t *testing.T) {
		binDir := t.TempDir()
		markerPath := filepath.Join(binDir, "lsblk-started")
		scriptPath := filepath.Join(binDir, "lsblk")
		script := "#!/bin/sh\necho started > \"" + markerPath + "\"\nexec sleep 30\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake lsblk: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		c, sub := newTestDiskCollector(t)
		c.probeSMART = func(*dto.DiskInfo) {}
		// Keep default c.runLSBLK so real defaultRunLSBLK runs fake lsblk.

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			c.CollectWithContext(ctx)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(markerPath); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(markerPath); err != nil {
			cancel()
			<-done
			t.Fatalf("fake lsblk did not start: %v", err)
		}

		startCancel := time.Now()
		cancel()

		select {
		case <-done:
			if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
				t.Errorf("CollectWithContext took %v after cancel, want prompt exit", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("CollectWithContext blocked on lsblk subprocess after cancellation")
		}

		select {
		case ev := <-sub:
			t.Fatalf("unexpected publish after lsblk subprocess cancellation: %+v", ev)
		default:
		}
	})
}
