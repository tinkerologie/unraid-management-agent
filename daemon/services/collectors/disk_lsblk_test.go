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
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/platform"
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
	wantArgs := "--properties-by udev -J -b -o NAME,TYPE,SIZE,FSTYPE,PARTLABEL,PARTTYPE,TRAN,LOG-SEC,REV,VENDOR,MODEL,SERIAL\n"
	if string(rawArgs) != wantArgs {
		t.Errorf("lsblk args = %q, want %q", string(rawArgs), wantArgs)
	}
}

func TestDefaultRunLSBLK_FallbackToSysfsOnlyOnOlderUtilLinux(t *testing.T) {
	t.Run("rejects --properties-by and falls back to sysfs-only columns omitting FSTYPE/PARTLABEL/PARTTYPE", func(t *testing.T) {
		binDir := t.TempDir()
		argsLog := filepath.Join(binDir, "lsblk-calls.log")
		scriptPath := filepath.Join(binDir, "lsblk")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >> \"" + argsLog + "\"\n" +
			"case \"$*\" in\n" +
			"  *--properties-by*)\n" +
			"    echo \"lsblk: unrecognized option '--properties-by'\" >&2\n" +
			"    exit 1\n" +
			"    ;;\n" +
			"esac\n" +
			"printf '%s\\n' '{\"blockdevices\":[{\"name\":\"sdb\",\"type\":\"disk\",\"size\":4096,\"tran\":\"sata\",\"log-sec\":512,\"rev\":\"2.0\",\"model\":\"WDC\",\"serial\":\"SER1\"}]}'\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake lsblk: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		meta := loadLSBLKMetadata(context.Background(), nil)
		if len(meta) != 1 || meta["sdb"].FirmwareRevision != "2.0" || meta["sdb"].BytesPerSector != 512 || meta["sdb"].Transport != "sata" {
			t.Fatalf("unexpected fallback metadata: %+v", meta)
		}

		rawLog, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("read calls log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lsblk invocations (udev-only then sysfs fallback), got %d: %q", len(lines), string(rawLog))
		}
		wantFirst := "--properties-by udev -J -b -o " + lsblkColumns
		wantSecond := "-J -b -o " + lsblkSysfsColumns
		if lines[0] != wantFirst {
			t.Errorf("first call = %q, want %q", lines[0], wantFirst)
		}
		if lines[1] != wantSecond {
			t.Errorf("fallback call = %q, want %q", lines[1], wantSecond)
		}
		for _, forbidden := range []string{"FSTYPE", "PARTLABEL", "PARTTYPE", "--properties-by"} {
			if strings.Contains(lines[1], forbidden) {
				t.Errorf("fallback call must omit %q, got %q", forbidden, lines[1])
			}
		}
	})

	t.Run("non-option lsblk failure does not retry", func(t *testing.T) {
		binDir := t.TempDir()
		argsLog := filepath.Join(binDir, "lsblk-calls.log")
		scriptPath := filepath.Join(binDir, "lsblk")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >> \"" + argsLog + "\"\n" +
			"echo \"lsblk: failed to access /sys/block\" >&2\n" +
			"exit 1\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake lsblk: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		if _, err := defaultRunLSBLK(context.Background()); err == nil {
			t.Fatal("expected error on non-option lsblk failure")
		}
		rawLog, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("read calls log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected exactly 1 lsblk call on non-option failure, got %d: %q", len(lines), string(rawLog))
		}
	})
}

func TestLSBLKInflightGuard_SkipsStuckAndConcurrentProbes(t *testing.T) {
	t.Run("stuck done channel skips subsequent probes until previous child exits", func(t *testing.T) {
		stuckDone := make(chan struct{})
		var calls atomic.Int32
		g := &lsblkInflightGuard{
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				n := calls.Add(1)
				if n == 1 {
					return "", stuckDone, errors.New("command lsblk did not finish within 10s: context deadline exceeded")
				}
				closed := make(chan struct{})
				close(closed)
				return `{"blockdevices":[{"name":"sdb","type":"disk","size":1024,"log-sec":512}]}`, closed, nil
			},
		}

		// First probe times out leaving child stuck (stuckDone open).
		if _, err := g.run(context.Background()); err == nil {
			t.Fatal("expected timeout error on first probe")
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}

		// Second probe while child is still stuck must skip without invoking execFn.
		if _, err := g.run(context.Background()); !errors.Is(err, errLSBLKInFlight) {
			t.Fatalf("second probe err = %v, want errLSBLKInFlight", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("stuck child must prevent second subprocess, got calls = %d", calls.Load())
		}

		// Once stuck child exits, the next probe runs normally.
		close(stuckDone)
		out, err := g.run(context.Background())
		if err != nil {
			t.Fatalf("third probe after child exit err = %v", err)
		}
		if !strings.Contains(out, `"sdb"`) || calls.Load() != 2 {
			t.Fatalf("unexpected recovery result: calls=%d out=%q", calls.Load(), out)
		}
	})

	t.Run("concurrent invocation skips while first probe is actively executing", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		g := &lsblkInflightGuard{
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				calls.Add(1)
				close(started)
				<-release
				closed := make(chan struct{})
				close(closed)
				return `{"blockdevices":[]}`, closed, nil
			},
		}

		firstDone := make(chan error, 1)
		go func() {
			_, err := g.run(context.Background())
			firstDone <- err
		}()

		<-started
		if _, err := g.run(context.Background()); !errors.Is(err, errLSBLKInFlight) {
			t.Fatalf("concurrent probe err = %v, want errLSBLKInFlight", err)
		}
		close(release)
		if err := <-firstDone; err != nil {
			t.Fatalf("first probe err = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
	})

	t.Run("stuck child on option-like error does not spawn fallback probe", func(t *testing.T) {
		stuckDone := make(chan struct{})
		var calls atomic.Int32
		g := &lsblkInflightGuard{
			execFn: func(_ context.Context, _ time.Duration, _ string, _ ...string) (string, <-chan struct{}, error) {
				calls.Add(1)
				return "", stuckDone, errors.New("unrecognized option '--properties-by'")
			},
		}

		if _, err := g.run(context.Background()); !errors.Is(err, errLSBLKInFlight) {
			t.Fatalf("err = %v, want errLSBLKInFlight when fallback sees stuck first child", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		close(stuckDone)
	})

	t.Run("zero-value guard defaults execFn to ExecCommandStdoutGuarded", func(t *testing.T) {
		binDir := t.TempDir()
		script := "#!/bin/sh\nprintf '%s\\n' '{\"blockdevices\":[]}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "lsblk"), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake lsblk: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		var g lsblkInflightGuard
		out, err := g.run(context.Background())
		if err != nil || !strings.Contains(out, "blockdevices") {
			t.Fatalf("zero-value guard got out=%q err=%v", out, err)
		}
	})

	t.Run("isLSBLKUnsupportedPropertiesBy classifies errors accurately", func(t *testing.T) {
		if isLSBLKUnsupportedPropertiesBy(nil) {
			t.Error("nil error should be false")
		}
		if isLSBLKUnsupportedPropertiesBy(errors.New("permission denied")) {
			t.Error("unrelated error should be false")
		}
		if isLSBLKUnsupportedPropertiesBy(errors.New("properties-by timed out")) {
			t.Error("non-option properties-by error should be false")
		}
		for _, msg := range []string{
			"command failed: exit status 1: lsblk: unrecognized option '--properties-by'",
			"lsblk: invalid option '--properties-by'",
			"lsblk: unknown option '--properties-by'",
			"lsblk: illegal option '--properties-by'",
		} {
			if !isLSBLKUnsupportedPropertiesBy(errors.New(msg)) {
				t.Errorf("expected true for %q", msg)
			}
		}
	})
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
		t.Cleanup(func() {
			defaultLSBLKGuard.mu.Lock()
			inFlightDone := defaultLSBLKGuard.done
			defaultLSBLKGuard.mu.Unlock()
			if inFlightDone != nil {
				select {
				case <-inFlightDone:
				case <-time.After(3 * time.Second):
					t.Errorf("timed out waiting for canceled fake lsblk subprocess to reap")
				}
			}
		})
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

func TestLSBLKNumericUnmarshalAndParseEdgeCases(t *testing.T) {
	t.Run("lsblkUint64 and lsblkInt handle null, empty, non-numeric, negative, boolean, and object JSON values", func(t *testing.T) {
		raw := `{
			"blockdevices": [
				{"name": "sdnull", "type": "disk", "size": null, "log-sec": null},
				{"name": "sdempty", "type": "disk", "size": "", "log-sec": "   "},
				{"name": "sdalpha", "type": "disk", "size": "abc", "log-sec": "xyz"},
				{"name": "sdnegstr", "type": "disk", "size": "-5", "log-sec": "-5"},
				{"name": "sdnegnum", "type": "disk", "size": -5, "log-sec": -5},
				{"name": "sdbool", "type": "disk", "size": true, "log-sec": false},
				{"name": "sdobj", "type": "disk", "size": {"nested": 1}, "log-sec": {"nested": 2}},
				{"name": "", "type": "disk", "size": 1024, "log-sec": 512},
				{"name": "/dev/", "type": "disk", "size": 1024, "log-sec": 512},
				{
					"name": "/dev/sdparts",
					"type": "disk",
					"size": 4096,
					"log-sec": 512,
					"children": [
						{"name": "vg0-lv0", "type": "lvm", "size": 2048},
						{"name": "", "type": "part", "size": 1024},
						{"name": "/dev/", "type": "part", "size": 1024},
						{"name": "/dev/sdparts1", "type": "part", "size": 2048, "fstype": "xfs"}
					]
				}
			]
		}`

		got, err := parseLSBLKMetadata(raw)
		if err != nil {
			t.Fatalf("parseLSBLKMetadata() error = %v", err)
		}

		for _, name := range []string{"sdnull", "sdempty", "sdalpha", "sdnegstr", "sdnegnum", "sdbool", "sdobj"} {
			meta, ok := got[name]
			if !ok {
				t.Fatalf("missing expected disk %q", name)
			}
			if meta.Size != 0 || meta.BytesPerSector != 0 {
				t.Errorf("%s: got size=%d log-sec=%d, want 0/0", name, meta.Size, meta.BytesPerSector)
			}
		}

		if _, exists := got[""]; exists {
			t.Errorf("empty disk name should not be indexed")
		}

		sdparts, ok := got["sdparts"]
		if !ok {
			t.Fatal("missing sdparts")
		}
		if len(sdparts.Partitions) != 1 || sdparts.Partitions[0].Name != "sdparts1" || sdparts.Partitions[0].FileSystem != "xfs" {
			t.Errorf("sdparts partitions = %+v, want single sdparts1 partition", sdparts.Partitions)
		}
	})

	t.Run("direct UnmarshalJSON handles empty bytes and malformed quoted strings", func(t *testing.T) {
		var u lsblkUint64 = 99
		if err := u.UnmarshalJSON([]byte("   ")); err != nil || u != 0 {
			t.Errorf("lsblkUint64 empty bytes: val=%d err=%v, want 0/nil", u, err)
		}
		if err := u.UnmarshalJSON([]byte(`"unterminated`)); err == nil {
			t.Errorf("lsblkUint64 malformed quoted string: expected error, got nil")
		}

		var n lsblkInt = 99
		if err := n.UnmarshalJSON([]byte("   ")); err != nil || n != 0 {
			t.Errorf("lsblkInt empty bytes: val=%d err=%v, want 0/nil", n, err)
		}
		if err := n.UnmarshalJSON([]byte(`"unterminated`)); err == nil {
			t.Errorf("lsblkInt malformed quoted string: expected error, got nil")
		}
	})

	t.Run("parseLSBLKMetadata rejects whitespace-only input and loadLSBLKMetadata degrades on bad JSON", func(t *testing.T) {
		if _, err := parseLSBLKMetadata("   \n\t  "); err == nil {
			t.Fatal("expected error for whitespace-only input, got nil")
		}

		meta := loadLSBLKMetadata(context.Background(), func(context.Context) (string, error) {
			return "{invalid-json", nil
		})
		if meta != nil {
			t.Errorf("loadLSBLKMetadata with bad JSON = %+v, want nil", meta)
		}
	})

	t.Run("cloneDiskPartitions handles nil, empty, and non-empty slices", func(t *testing.T) {
		if got := cloneDiskPartitions(nil); got != nil {
			t.Errorf("cloneDiskPartitions(nil) = %+v, want nil", got)
		}
		if got := cloneDiskPartitions([]dto.DiskPartition{}); got != nil {
			t.Errorf("cloneDiskPartitions(empty) = %+v, want nil", got)
		}
		orig := []dto.DiskPartition{{Name: "sdb1", Size: 1024}}
		cloned := cloneDiskPartitions(orig)
		if !reflect.DeepEqual(cloned, orig) {
			t.Fatalf("cloned = %+v, want %+v", cloned, orig)
		}
		cloned[0].Name = "mutated"
		if orig[0].Name != "sdb1" {
			t.Errorf("mutating clone modified original: %+v", orig)
		}
	})
}

func TestDefaultRunLSBLK_NilAndCanceledContext(t *testing.T) {
	t.Run("nil context defaults to Background", func(t *testing.T) {
		binDir := t.TempDir()
		scriptPath := filepath.Join(binDir, "lsblk")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"blockdevices\":[{\"name\":\"sdb\",\"type\":\"disk\",\"size\":2048,\"log-sec\":512}]}'\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake lsblk: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		var nilCtx context.Context
		out, err := defaultRunLSBLK(nilCtx)
		if err != nil {
			t.Fatalf("defaultRunLSBLK(nil) error = %v", err)
		}
		meta, err := parseLSBLKMetadata(out)
		if err != nil || meta["sdb"].Size != 2048 {
			t.Fatalf("unexpected parsed metadata: %+v err=%v", meta, err)
		}
	})

	t.Run("already-canceled context returns error and loadLSBLKMetadata degrades to nil", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := defaultRunLSBLK(ctx); err == nil {
			t.Fatal("defaultRunLSBLK(canceled) expected error, got nil")
		}
		if meta := loadLSBLKMetadata(ctx, nil); meta != nil {
			t.Errorf("loadLSBLKMetadata(canceled, nil) = %+v, want nil", meta)
		}
	})
}

func TestDiskCollector_UnreadableDisksIniPlatformAndCancellation(t *testing.T) {
	t.Run("unreadable disks.ini with Platform reports SourceUnavailable and does not publish", func(t *testing.T) {
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		registry := platform.NewRegistry()
		c := NewDiskCollector(&domain.Context{Hub: hub, Platform: registry})
		c.disksIni = filepath.Join(t.TempDir(), "missing-disks.ini")
		c.varIni = filepath.Join(t.TempDir(), "missing-var.ini")
		c.probeSMART = func(*dto.DiskInfo) {}
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		c.runLSBLK = func(context.Context) (string, error) { return "", nil }

		c.CollectWithContext(context.Background())

		st := registry.StatusFor("disk")
		if st == nil || st.State != dto.SourceUnavailable {
			t.Fatalf("Platform status = %+v, want SourceUnavailable", st)
		}
		select {
		case ev := <-sub:
			t.Fatalf("unexpected publish when disks.ini unreadable: %+v", ev)
		default:
		}
	})

	t.Run("unreadable disks.ini with nil Platform returns cleanly without publishing", func(t *testing.T) {
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		c := NewDiskCollector(&domain.Context{Hub: hub})
		c.disksIni = filepath.Join(t.TempDir(), "missing-disks.ini")
		c.varIni = filepath.Join(t.TempDir(), "missing-var.ini")
		c.probeSMART = func(*dto.DiskInfo) {}
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		c.runLSBLK = func(context.Context) (string, error) { return "", nil }

		c.CollectWithContext(context.Background())

		select {
		case ev := <-sub:
			t.Fatalf("unexpected publish when disks.ini unreadable: %+v", ev)
		default:
		}
	})

	t.Run("Platform reports SourceDegraded for empty disks.ini and healthy when disks present", func(t *testing.T) {
		hub := domain.NewEventBus(8)
		sub := hub.Sub(constants.TopicDiskListUpdate.Name)
		t.Cleanup(func() { hub.Unsub(sub) })

		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		varIniPath := filepath.Join(dir, "var.ini")
		if err := os.WriteFile(disksIniPath, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(varIniPath, []byte("mdResync=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		registry := platform.NewRegistry()
		c := NewDiskCollector(&domain.Context{Hub: hub, Platform: registry})
		c.disksIni = disksIniPath
		c.varIni = varIniPath
		c.probeSMART = func(*dto.DiskInfo) {}
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		c.runLSBLK = func(context.Context) (string, error) { return sampleUnraidLSBLKJSON, nil }
		mockDiskMounts(t, "", nil)

		c.CollectWithContext(context.Background())
		select {
		case <-sub:
		case <-time.After(time.Second):
			t.Fatal("expected publish for empty disks.ini")
		}

		// Write a disk and re-collect to verify Healthy reporting and nil Hub safety.
		diskContent := "[\"disk1\"]\nname=\"disk1\"\ndevice=\"sdb\"\nid=\"WDC_WD160_2CGV0URP\"\ntype=\"Data\"\nstatus=\"DISK_OK\"\n"
		if err := os.WriteFile(disksIniPath, []byte(diskContent), 0o600); err != nil {
			t.Fatal(err)
		}
		c.CollectWithContext(context.Background())
		select {
		case <-sub:
		case <-time.After(time.Second):
			t.Fatal("expected publish for populated disks.ini")
		}
		if st := registry.StatusFor("disk"); st != nil {
			t.Errorf("expected healthy (nil status) after populated collect, got %+v", st)
		}

		// Nil Hub should complete cleanly without panicking.
		cNoHub := NewDiskCollector(&domain.Context{})
		cNoHub.disksIni = disksIniPath
		cNoHub.varIni = varIniPath
		cNoHub.probeSMART = func(*dto.DiskInfo) {}
		cNoHub.probeDockerDisk = func() *dto.DiskInfo { return nil }
		cNoHub.runLSBLK = func(context.Context) (string, error) { return sampleUnraidLSBLKJSON, nil }
		cNoHub.CollectWithContext(context.Background())
	})

	t.Run("collectDisks and enrichDisks stop promptly on mid-run cancellation", func(t *testing.T) {
		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		varIniPath := filepath.Join(dir, "var.ini")
		disksContent := `["disk1"]
name="disk1"
device="sdb"
id="WDC_WD160EDGZ_2CGV0URP"
type="Data"
status="DISK_OK"
spundown="0"

["disk2"]
name="disk2"
device="sdc"
id="ST12000NM0008_ZHZ12345"
type="Data"
status="DISK_OK"
spundown="0"
`
		if err := os.WriteFile(disksIniPath, []byte(disksContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(varIniPath, []byte("mdResync=0\nmdResyncPos=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mockDiskMounts(t, "", nil)

		// Pre-canceled collectDisks and enrichDisks return immediately.
		canceledCtx, cancelNow := context.WithCancel(context.Background())
		cancelNow()

		c := NewDiskCollector(&domain.Context{})
		c.disksIni = disksIniPath
		c.varIni = varIniPath
		var smartCalls atomic.Int32
		c.probeSMART = func(*dto.DiskInfo) { smartCalls.Add(1) }
		c.probeDockerDisk = func() *dto.DiskInfo { return nil }
		c.runLSBLK = func(context.Context) (string, error) { return sampleUnraidLSBLKJSON, nil }

		if _, err := c.collectDisks(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Errorf("collectDisks(canceled) err = %v, want context.Canceled", err)
		}
		c.enrichDisks(canceledCtx, []dto.DiskInfo{{Name: "disk1", Device: "sdb"}}, true)
		if smartCalls.Load() != 0 {
			t.Errorf("enrichDisks(canceled) invoked probeSMART %d times, want 0", smartCalls.Load())
		}

		// Cancel during first disk's SMART probe: second disk is skipped.
		ctxSmart, cancelSmart := context.WithCancel(context.Background())
		var probed int
		c.probeSMART = func(*dto.DiskInfo) {
			probed++
			cancelSmart()
		}
		if _, err := c.collectDisks(ctxSmart); !errors.Is(err, context.Canceled) {
			t.Errorf("collectDisks canceled during SMART err = %v, want context.Canceled", err)
		}
		if probed != 1 {
			t.Errorf("probed %d disks before cancel, want 1", probed)
		}

		// Cancel during probeDockerDisk: collectDisks returns context.Canceled.
		ctxDocker, cancelDocker := context.WithCancel(context.Background())
		c.probeSMART = func(*dto.DiskInfo) {}
		c.probeDockerDisk = func() *dto.DiskInfo {
			cancelDocker()
			return nil
		}
		if _, err := c.collectDisks(ctxDocker); !errors.Is(err, context.Canceled) {
			t.Errorf("collectDisks canceled during probeDockerDisk err = %v, want context.Canceled", err)
		}
	})
}

func TestDiskCollector_ZFSPoolUsageTimeoutAndCancellation(t *testing.T) {
	origBin := zpoolListBin
	origTimeout := zpoolListTimeout
	t.Cleanup(func() {
		zpoolListBin = origBin
		zpoolListTimeout = origTimeout
	})

	scriptPath := filepath.Join(t.TempDir(), "fake-zpool")
	script := "#!/bin/sh\nexec sleep 30\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake zpool: %v", err)
	}
	zpoolListBin = scriptPath

	c := NewDiskCollector(&domain.Context{})

	t.Run("enforces bounded command timeout even with context.Background()", func(t *testing.T) {
		zpoolListTimeout = 120 * time.Millisecond
		start := time.Now()
		got := c.getZFSPoolUsages(context.Background())
		elapsed := time.Since(start)
		if got != nil {
			t.Fatalf("expected nil on zpool timeout, got %+v", got)
		}
		if elapsed > 3*time.Second {
			t.Errorf("getZFSPoolUsages took %v, expected bounded timeout", elapsed)
		}
	})

	t.Run("caller cancellation cancels stalled zpool immediately", func(t *testing.T) {
		zpoolListTimeout = 30 * time.Second
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(80*time.Millisecond, cancel)

		start := time.Now()
		got := c.getZFSPoolUsages(ctx)
		elapsed := time.Since(start)
		if got != nil {
			t.Fatalf("expected nil on canceled zpool, got %+v", got)
		}
		if elapsed > 3*time.Second {
			t.Errorf("getZFSPoolUsages took %v after cancel, want immediate cancellation", elapsed)
		}
	})

	t.Run("nil and pre-canceled contexts are handled safely", func(t *testing.T) {
		zpoolListTimeout = 80 * time.Millisecond
		var nilCtx context.Context
		if got := c.getZFSPoolUsages(nilCtx); got != nil {
			t.Errorf("nil ctx got %+v, want nil", got)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		if got := c.getZFSPoolUsages(ctx); got != nil {
			t.Errorf("pre-canceled ctx got %+v, want nil", got)
		}
		if time.Since(start) > time.Second {
			t.Errorf("pre-canceled ctx should return immediately")
		}
	})
}

func TestDiskCollector_SMARTCancellation(t *testing.T) {
	binDir := t.TempDir()
	marker := filepath.Join(binDir, "smartctl-started")
	script := "#!/bin/sh\necho started > \"" + marker + "\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(binDir, "smartctl"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake smartctl: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	c := NewDiskCollector(&domain.Context{})
	disk := &dto.DiskInfo{Device: "null", SMARTStatus: "PASSED", SMARTExitStatus: 128}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.enrichDiskSMART(ctx, disk, true, make(map[diskIdentity]diskSMARTSample))
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		cancel()
		<-done
		t.Fatalf("fake smartctl did not start: %v", err)
	}

	startCancel := time.Now()
	cancel()

	select {
	case <-done:
		if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
			t.Errorf("enrichWithSMARTData took %v after cancel, want prompt exit", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("enrichWithSMARTData blocked on smartctl after cancellation")
	}
	if disk.SMARTStatus != "UNKNOWN" || disk.SMARTExitStatus != 128 {
		t.Errorf("canceled SMART probe left unexpected state: status=%q exit=%d", disk.SMARTStatus, disk.SMARTExitStatus)
	}

	// Pre-canceled context skips smartctl completely.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	diskSkipped := &dto.DiskInfo{Device: "null", SMARTStatus: "PASSED"}
	c.enrichWithSMARTData(canceledCtx, diskSkipped)
	if diskSkipped.SMARTStatus != "PASSED" {
		t.Errorf("pre-canceled SMART probe modified disk: %+v", diskSkipped)
	}

	// Nil context defaults to Background cleanly (nonexistent device returns early).
	var nilCtx context.Context
	c.enrichWithSMARTData(nilCtx, &dto.DiskInfo{Device: "does-not-exist-uma-test"})
	if c.isUSBDevice(canceledCtx, "sda") {
		t.Error("pre-canceled isUSBDevice should return false")
	}
	if c.isUSBDevice(nilCtx, "does-not-exist-uma-test") {
		t.Error("nil-ctx isUSBDevice for nonexistent device should return false")
	}
}

func TestLSBLKSATADiskBehindSASHBA(t *testing.T) {
	out := `{"blockdevices":[
		{"name":"sdb","type":"disk","tran":"sas","vendor":"ATA     "},
		{"name":"sdc","type":"disk","tran":"sas","vendor":"SEAGATE "}]}`
	meta := loadLSBLKMetadata(context.Background(), func(context.Context) (string, error) { return out, nil })
	for name, want := range map[string]string{"sdb": "sata", "sdc": "sas"} {
		if got := resolveInterfaceType(meta[name].Transport, ""); got != want {
			t.Errorf("%s interface = %q, want %q", name, got, want)
		}
	}
}
