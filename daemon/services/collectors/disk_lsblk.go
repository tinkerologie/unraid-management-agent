package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const lsblkTimeout = 10 * time.Second

// lsblkColumns selects kernel-only block device attributes that lsblk reads from
// sysfs/udev without issuing ATA/SCSI commands that could wake standby disks.
const lsblkColumns = "NAME,TYPE,SIZE,FSTYPE,PARTLABEL,PARTTYPE,TRAN,LOG-SEC,REV,MODEL,SERIAL"

// lsblkDiskMeta holds kernel-only hardware and partition metadata for one disk
// parsed from a single `lsblk -J` invocation.
type lsblkDiskMeta struct {
	Name             string
	Size             uint64
	Transport        string
	BytesPerSector   int
	FirmwareRevision string
	Model            string
	SerialNumber     string
	Partitions       []dto.DiskPartition
}

type lsblkJSONOutput struct {
	BlockDevices []lsblkJSONDevice `json:"blockdevices"`
}

type lsblkJSONDevice struct {
	Name      string            `json:"name"`
	Type      string            `json:"type"`
	Size      lsblkUint64       `json:"size"`
	FSType    string            `json:"fstype"`
	PartLabel string            `json:"partlabel"`
	PartType  string            `json:"parttype"`
	Tran      string            `json:"tran"`
	LogSec    lsblkInt          `json:"log-sec"`
	Rev       string            `json:"rev"`
	Model     string            `json:"model"`
	Serial    string            `json:"serial"`
	Children  []lsblkJSONDevice `json:"children"`
}

// lsblkUint64 unmarshals either a JSON number, a decimal JSON string (emitted
// by older util-linux versions), or null into uint64.
type lsblkUint64 uint64

func (u *lsblkUint64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*u = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*u = 0
			return nil
		}
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			*u = 0
			return nil
		}
		*u = lsblkUint64(v)
		return nil
	}
	var v uint64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		*u = 0
		return nil
	}
	*u = lsblkUint64(v)
	return nil
}

// lsblkInt unmarshals either a JSON number, a decimal JSON string, or null into
// a non-negative int (negative values collapse to 0).
type lsblkInt int

func (n *lsblkInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*n = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*n = 0
			return nil
		}
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			*n = 0
			return nil
		}
		*n = lsblkInt(v)
		return nil
	}
	var v int
	if err := json.Unmarshal(trimmed, &v); err != nil || v < 0 {
		*n = 0
		return nil
	}
	*n = lsblkInt(v)
	return nil
}

func defaultRunLSBLK(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	output, _, err := lib.ExecCommandStdoutGuarded(
		ctx,
		lsblkTimeout,
		"lsblk",
		"-J",
		"-b",
		"-o",
		lsblkColumns,
	)
	if err != nil {
		return "", err
	}
	return output, nil
}

// loadLSBLKMetadata invokes lsblk once and parses the returned JSON. Errors are
// logged at debug/warning level and result in a nil map so callers degrade gracefully.
func loadLSBLKMetadata(ctx context.Context, runner func(context.Context) (string, error)) map[string]lsblkDiskMeta {
	if runner == nil {
		runner = defaultRunLSBLK
	}
	raw, err := runner(ctx)
	if err != nil {
		logger.Debug("Disk: lsblk metadata unavailable, continuing without kernel enrichment: %v", err)
		return nil
	}
	meta, err := parseLSBLKMetadata(raw)
	if err != nil {
		logger.Warning("Disk: failed to parse lsblk JSON output: %v", err)
		return nil
	}
	return meta
}

// parseLSBLKMetadata decodes `lsblk -J -b -o ...` output into a lookup map
// keyed by normalized block device name (e.g. "sdb", "nvme0n1").
func parseLSBLKMetadata(raw string) (map[string]lsblkDiskMeta, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("empty lsblk output")
	}

	var parsed lsblkJSONOutput
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, fmt.Errorf("decode lsblk json: %w", err)
	}

	result := make(map[string]lsblkDiskMeta, len(parsed.BlockDevices))
	for _, dev := range parsed.BlockDevices {
		if !strings.EqualFold(strings.TrimSpace(dev.Type), "disk") {
			continue
		}
		name := normalizeBlockDeviceName(dev.Name)
		if name == "" {
			continue
		}

		var partitions []dto.DiskPartition
		for _, child := range dev.Children {
			if !strings.EqualFold(strings.TrimSpace(child.Type), "part") {
				continue
			}
			partName := normalizeBlockDeviceName(child.Name)
			if partName == "" {
				continue
			}
			partitions = append(partitions, dto.DiskPartition{
				Name:       partName,
				FileSystem: strings.TrimSpace(child.FSType),
				Size:       uint64(child.Size),
				PartLabel:  strings.TrimSpace(child.PartLabel),
				PartType:   strings.TrimSpace(child.PartType),
			})
		}

		result[name] = lsblkDiskMeta{
			Name:             name,
			Size:             uint64(dev.Size),
			Transport:        strings.TrimSpace(dev.Tran),
			BytesPerSector:   int(dev.LogSec),
			FirmwareRevision: strings.TrimSpace(dev.Rev),
			Model:            strings.TrimSpace(dev.Model),
			SerialNumber:     strings.TrimSpace(dev.Serial),
			Partitions:       partitions,
		}
	}

	return result, nil
}

func normalizeBlockDeviceName(dev string) string {
	dev = strings.TrimSpace(dev)
	dev = strings.TrimPrefix(dev, "/dev/")
	return dev
}

// normalizeInterfaceType maps raw kernel/INI transport names into the canonical
// API enum: sata | sas | nvme | usb | unknown (or "" when empty).
func normalizeInterfaceType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "ata", "sata":
		return "sata"
	case "sas":
		return "sas"
	case "nvme":
		return "nvme"
	case "usb":
		return "usb"
	default:
		return "unknown"
	}
}

// resolveInterfaceType prefers a specific normalized interface from lsblk, then
// falls back to disks.ini/devs.ini transport when lsblk is empty or generic.
func resolveInterfaceType(lsblkTran, iniTransport string) string {
	if t := normalizeInterfaceType(lsblkTran); t != "" && t != "unknown" {
		return t
	}
	if t := normalizeInterfaceType(iniTransport); t != "" && t != "unknown" {
		return t
	}
	if t := normalizeInterfaceType(lsblkTran); t != "" {
		return t
	}
	return normalizeInterfaceType(iniTransport)
}

func cloneDiskPartitions(parts []dto.DiskPartition) []dto.DiskPartition {
	if len(parts) == 0 {
		return nil
	}
	out := make([]dto.DiskPartition, len(parts))
	copy(out, parts)
	return out
}
