package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

type fakeArraySlotEmhttpd struct {
	dir          string
	sockPath     string
	varIniPath   string
	disksIniPath string
	devsIniPath  string

	mu            sync.Mutex
	receivedForms []url.Values
	applyDelay    time.Duration
	responseCode  int
	responseBody  string
	skipDiskWrite bool
	inFlight      int
	maxInFlight   int
	handlerDelay  time.Duration
	disksContent  string
	devsDevices   map[string]string // disk_id -> device
}

const sampleStoppedVarIni = `NAME="Tower"
mdState="STOPPED"
csrf_token="TEST_SLOT_CSRF_SECRET_1234"
`

const sampleDisksIni = `["parity"]
idx="0"
name="parity"
device="sdb"
id="WDC_WD160EDGZ-11B2DA0_PARITY0"
size="15625879500"
status="DISK_OK"
type="Parity"

["disk1"]
idx="1"
name="disk1"
device=""
id=""
size="0"
status="DISK_NP"
type="Data"

["disk2"]
idx="2"
name="disk2"
device="sdc"
id="ST12000VN0008_EXISTING_DATA2"
size="11718885324"
status="DISK_OK"
type="Data"

["parity2"]
idx="29"
name="parity2"
device=""
id=""
size="0"
status="DISK_NP"
type="Parity"

["cache"]
idx="30"
name="cache"
device="nvme0n1"
id="Samsung_SSD_980_PRO_CACHE0"
size="1953514552"
status="DISK_OK"
type="Cache"

["flash"]
idx="31"
name="flash"
device="sda"
id="SanDisk_Ultra_Fit_FLASH0"
size="30031872"
status="DISK_OK"
type="Flash"

["boot"]
idx="32"
name="boot"
device="nvme1n1"
id="Kingston_Boot_BOOT0"
size="250059096"
status="DISK_OK"
type="Boot"
`

const sampleDevsIni = `["dev1"]
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_ASSIGN1"
sectors="23437770752"
sector_size="512"

["dev2"]
name="dev2"
device="sdf"
id="ST16000NM001G_ASSIGN2"
sectors="31251759104"
sector_size="512"
`

func newFakeArraySlotEmhttpd(t *testing.T, varIni, disksIni, devsIni string) *fakeArraySlotEmhttpd {
	t.Helper()
	dir := t.TempDir()
	h := &fakeArraySlotEmhttpd{
		dir:          dir,
		varIniPath:   filepath.Join(dir, "var.ini"),
		disksIniPath: filepath.Join(dir, "disks.ini"),
		devsIniPath:  filepath.Join(dir, "devs.ini"),
		responseCode: http.StatusOK,
		disksContent: disksIni,
		devsDevices: map[string]string{
			"WDC_WD120EFBX-68B0EN0_ASSIGN1": "sde",
			"ST16000NM001G_ASSIGN2":         "sdf",
		},
	}

	if varIni != "" {
		if err := os.WriteFile(h.varIniPath, []byte(varIni), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
	}
	if disksIni != "" {
		if err := os.WriteFile(h.disksIniPath, []byte(disksIni), 0o600); err != nil {
			t.Fatalf("write disks.ini: %v", err)
		}
	}
	if devsIni != "" {
		if err := os.WriteFile(h.devsIniPath, []byte(devsIni), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}
	}

	sockDir, err := os.MkdirTemp("/tmp", "uma-slot-*")
	if err != nil {
		t.Fatalf("create sock dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	h.sockPath = filepath.Join(sockDir, "emhttpd.socket")

	ln, err := net.Listen("unix", h.sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	srv := &http.Server{
		Handler:           http.HandlerFunc(h.handleHTTP),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return h
}

func (h *fakeArraySlotEmhttpd) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/update" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad form"))
		return
	}

	cloned := make(url.Values, len(r.PostForm))
	for k, v := range r.PostForm {
		cloned[k] = append([]string(nil), v...)
	}

	h.mu.Lock()
	h.inFlight++
	if h.inFlight > h.maxInFlight {
		h.maxInFlight = h.inFlight
	}
	h.receivedForms = append(h.receivedForms, cloned)
	delay := h.applyDelay
	handlerDelay := h.handlerDelay
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipDiskWrite
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		h.inFlight--
		h.mu.Unlock()
	}()

	if handlerDelay > 0 {
		time.Sleep(handlerDelay)
	}

	if code == http.StatusOK && body == "" && !skipWrite && cloned.Get("changeDevice") == "apply" {
		apply := func() {
			for k, vals := range cloned {
				idxStr, ok := strings.CutPrefix(k, "slotId.")
				if !ok || len(vals) == 0 {
					continue
				}
				idx, err := strconv.Atoi(idxStr)
				if err != nil {
					continue
				}
				h.updateDiskSlot(idx, vals[0])
			}
		}
		if delay > 0 {
			go func() {
				time.Sleep(delay)
				apply()
			}()
		} else {
			apply()
		}
	}

	w.WriteHeader(code)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

func (h *fakeArraySlotEmhttpd) updateDiskSlot(targetIdx int, newDiskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	newDev := ""
	if newDiskID != "" {
		newDev = h.devsDevices[newDiskID]
	}

	lines := strings.Split(h.disksContent, "\n")
	inTarget := false
	var curSectionStart int
	var curSectionIdx = -1

	// Two-pass per section: identify sections and rewrite id/device for matching idx.
	type section struct {
		start int
		end   int
		idx   int
	}
	var sections []section
	curSectionStart = -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if curSectionStart >= 0 {
				sections = append(sections, section{start: curSectionStart, end: i, idx: curSectionIdx})
			}
			curSectionStart = i
			curSectionIdx = -1
			continue
		}
		if curSectionStart >= 0 {
			if k, v, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == "idx" {
				if parsed, err := strconv.Atoi(strings.Trim(strings.TrimSpace(v), `"`)); err == nil {
					curSectionIdx = parsed
				}
			}
		}
	}
	if curSectionStart >= 0 {
		sections = append(sections, section{start: curSectionStart, end: len(lines), idx: curSectionIdx})
	}

	for _, sec := range sections {
		if sec.idx != targetIdx {
			continue
		}
		inTarget = true
		for i := sec.start; i < sec.end; i++ {
			trimmed := strings.TrimSpace(lines[i])
			k, _, ok := strings.Cut(trimmed, "=")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "id":
				lines[i] = fmt.Sprintf(`id=%q`, newDiskID)
			case "device":
				lines[i] = fmt.Sprintf(`device=%q`, newDev)
			case "status":
				if newDiskID == "" {
					lines[i] = `status="DISK_NP"`
				} else {
					lines[i] = `status="DISK_OK"`
				}
			}
		}
	}
	if !inTarget {
		return
	}
	h.disksContent = strings.Join(lines, "\n")
	_ = os.WriteFile(h.disksIniPath, []byte(h.disksContent), 0o600)
}

func (h *fakeArraySlotEmhttpd) newController(onUpdated func()) *ArraySlotController {
	return NewArraySlotController(ArraySlotOptions{
		VarIniPath:        h.varIniPath,
		DisksIniPath:      h.disksIniPath,
		DevsIniPath:       h.devsIniPath,
		MdstatPath:        h.varIniPath + ".mdstat",
		EmhttpdSocketPath: h.sockPath,
		PollInterval:      10 * time.Millisecond,
		PollTimeout:       500 * time.Millisecond,
		OnUpdated:         onUpdated,
	})
}

func TestArraySlotController_AssignDataSlotHappyPath(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	h.applyDelay = 30 * time.Millisecond

	var updatedCalls atomic.Int32
	ctrl := h.newController(func() { updatedCalls.Add(1) })

	resp, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
		DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
	})
	if err != nil {
		t.Fatalf("AssignSlot returned unexpected error: %v", err)
	}

	if resp.Slot != "disk1" {
		t.Errorf("Slot = %q, want %q", resp.Slot, "disk1")
	}
	if resp.Idx != 1 {
		t.Errorf("Idx = %d, want 1", resp.Idx)
	}
	if resp.Role != "data" {
		t.Errorf("Role = %q, want %q", resp.Role, "data")
	}
	if resp.DiskID != "WDC_WD120EFBX-68B0EN0_ASSIGN1" {
		t.Errorf("DiskID = %q, want %q", resp.DiskID, "WDC_WD120EFBX-68B0EN0_ASSIGN1")
	}
	if resp.Device != "sde" {
		t.Errorf("Device = %q, want %q", resp.Device, "sde")
	}
	if resp.Timestamp.IsZero() {
		t.Errorf("Timestamp is zero, want non-zero")
	}
	if got := updatedCalls.Load(); got != 1 {
		t.Errorf("OnUpdated calls = %d, want 1", got)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.receivedForms) != 1 {
		t.Fatalf("emhttpd received %d forms, want 1", len(h.receivedForms))
	}
	form := h.receivedForms[0]
	if got := form.Get("changeDevice"); got != "apply" {
		t.Errorf("changeDevice = %q, want %q", got, "apply")
	}
	if got := form.Get("slotId.1"); got != "WDC_WD120EFBX-68B0EN0_ASSIGN1" {
		t.Errorf("slotId.1 = %q, want %q", got, "WDC_WD120EFBX-68B0EN0_ASSIGN1")
	}
	if got := form.Get("csrf_token"); got != "TEST_SLOT_CSRF_SECRET_1234" {
		t.Errorf("csrf_token = %q, want %q", got, "TEST_SLOT_CSRF_SECRET_1234")
	}
}

func TestArraySlotController_UnassignDataSlotHappyPath(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	h.applyDelay = 25 * time.Millisecond

	var updatedCalls atomic.Int32
	ctrl := h.newController(func() { updatedCalls.Add(1) })

	resp, err := ctrl.UnassignSlot(context.Background(), "disk2", nil)
	if err != nil {
		t.Fatalf("UnassignSlot returned unexpected error: %v", err)
	}

	if resp.Slot != "disk2" || resp.Idx != 2 || resp.Role != "data" {
		t.Errorf("unexpected slot metadata: %+v", resp)
	}
	if resp.DiskID != "" || resp.Device != "" {
		t.Errorf("expected empty DiskID and Device after unassign, got disk_id=%q device=%q", resp.DiskID, resp.Device)
	}
	if got := updatedCalls.Load(); got != 1 {
		t.Errorf("OnUpdated calls = %d, want 1", got)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.receivedForms) != 1 {
		t.Fatalf("emhttpd received %d forms, want 1", len(h.receivedForms))
	}
	form := h.receivedForms[0]
	if got := form.Get("changeDevice"); got != "apply" {
		t.Errorf("changeDevice = %q, want %q", got, "apply")
	}
	if !form.Has("slotId.2") {
		t.Errorf("form missing slotId.2 key: %v", form)
	}
	if got := form.Get("slotId.2"); got != "" {
		t.Errorf("slotId.2 = %q, want empty string", got)
	}
}

func TestArraySlotController_ParityAndOccupiedGuards(t *testing.T) {
	t.Run("assign parity2 requires allow_parity", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		_, err := ctrl.AssignSlot(context.Background(), "parity2", &dto.ArraySlotAssignRequest{
			DiskID: "ST16000NM001G_ASSIGN2",
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("AssignSlot parity2 without allow_parity err = %v, want ErrConflict", err)
		}

		resp, err := ctrl.AssignSlot(context.Background(), "parity2", &dto.ArraySlotAssignRequest{
			DiskID:      "ST16000NM001G_ASSIGN2",
			AllowParity: true,
		})
		if err != nil {
			t.Fatalf("AssignSlot parity2 with allow_parity failed: %v", err)
		}
		if resp.Idx != 29 || resp.Role != "parity2" || resp.DiskID != "ST16000NM001G_ASSIGN2" || resp.Device != "sdf" {
			t.Errorf("unexpected parity2 response: %+v", resp)
		}
	})

	t.Run("replace occupied parity requires both allow_parity and force", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		if _, err := ctrl.AssignSlot(context.Background(), "parity", &dto.ArraySlotAssignRequest{
			DiskID: "ST16000NM001G_ASSIGN2",
			Force:  true,
		}); !errors.Is(err, ErrConflict) {
			t.Fatalf("AssignSlot parity without allow_parity err = %v, want ErrConflict", err)
		}

		if _, err := ctrl.AssignSlot(context.Background(), "parity", &dto.ArraySlotAssignRequest{
			DiskID:      "ST16000NM001G_ASSIGN2",
			AllowParity: true,
		}); !errors.Is(err, ErrConflict) {
			t.Fatalf("AssignSlot occupied parity without force err = %v, want ErrConflict", err)
		}

		resp, err := ctrl.AssignSlot(context.Background(), "parity", &dto.ArraySlotAssignRequest{
			DiskID:      "ST16000NM001G_ASSIGN2",
			AllowParity: true,
			Force:       true,
		})
		if err != nil {
			t.Fatalf("AssignSlot occupied parity with allow_parity+force failed: %v", err)
		}
		if resp.Idx != 0 || resp.Role != "parity" || resp.DiskID != "ST16000NM001G_ASSIGN2" {
			t.Errorf("unexpected parity response: %+v", resp)
		}
	})

	t.Run("unassign parity requires allow_parity", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		if _, err := ctrl.UnassignSlot(context.Background(), "parity", nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("UnassignSlot parity without allow_parity err = %v, want ErrConflict", err)
		}

		resp, err := ctrl.UnassignSlot(context.Background(), "parity", &dto.ArraySlotUnassignRequest{AllowParity: true})
		if err != nil {
			t.Fatalf("UnassignSlot parity with allow_parity failed: %v", err)
		}
		if resp.Slot != "parity" || resp.Idx != 0 || resp.Role != "parity" || resp.DiskID != "" || resp.Device != "" {
			t.Errorf("unexpected parity unassign response: %+v", resp)
		}
	})

	t.Run("occupied data slot requires force", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		if _, err := ctrl.AssignSlot(context.Background(), "disk2", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrConflict) {
			t.Fatalf("AssignSlot occupied disk2 without force err = %v, want ErrConflict", err)
		}

		resp, err := ctrl.AssignSlot(context.Background(), "disk2", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
			Force:  true,
		})
		if err != nil {
			t.Fatalf("AssignSlot occupied disk2 with force failed: %v", err)
		}
		if resp.Slot != "disk2" || resp.Idx != 2 || resp.DiskID != "WDC_WD120EFBX-68B0EN0_ASSIGN1" || resp.Device != "sde" {
			t.Errorf("unexpected disk2 replace response: %+v", resp)
		}
	})
}

func TestArraySlotController_RunningArrayAndNonArrayAndUnknownSlots(t *testing.T) {
	t.Run("non-STOPPED array fails closed with ErrConflict", func(t *testing.T) {
		for _, state := range []string{"STARTED", "STARTING", "STOPPING"} {
			t.Run(state, func(t *testing.T) {
				varIni := fmt.Sprintf("mdState=%q\ncsrf_token=%q\n", state, "TEST_CSRF")
				h := newFakeArraySlotEmhttpd(t, varIni, sampleDisksIni, sampleDevsIni)
				var updated atomic.Int32
				ctrl := h.newController(func() { updated.Add(1) })

				if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
					DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
				}); !errors.Is(err, ErrConflict) {
					t.Errorf("AssignSlot state=%s err = %v, want ErrConflict", state, err)
				}
				if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); !errors.Is(err, ErrConflict) {
					t.Errorf("UnassignSlot state=%s err = %v, want ErrConflict", state, err)
				}
				if updated.Load() != 0 {
					t.Errorf("OnUpdated called on rejected mutation")
				}
				h.mu.Lock()
				gotForms := len(h.receivedForms)
				h.mu.Unlock()
				if gotForms != 0 {
					t.Errorf("emhttpd received %d forms, want 0", gotForms)
				}
			})
		}
	})

	t.Run("non-array slots rejected with ErrConflict", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		for _, slot := range []string{"cache", "flash", "boot"} {
			if _, err := ctrl.AssignSlot(context.Background(), slot, &dto.ArraySlotAssignRequest{
				DiskID:      "WDC_WD120EFBX-68B0EN0_ASSIGN1",
				Force:       true,
				AllowParity: true,
			}); !errors.Is(err, ErrConflict) {
				t.Errorf("AssignSlot(%q) err = %v, want ErrConflict", slot, err)
			}
			if _, err := ctrl.UnassignSlot(context.Background(), slot, &dto.ArraySlotUnassignRequest{AllowParity: true}); !errors.Is(err, ErrConflict) {
				t.Errorf("UnassignSlot(%q) err = %v, want ErrConflict", slot, err)
			}
		}
	})

	t.Run("unknown canonical slots return ErrNotFound", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		for _, slot := range []string{"disk99", "nonexistent"} {
			if _, err := ctrl.AssignSlot(context.Background(), slot, &dto.ArraySlotAssignRequest{
				DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
			}); !errors.Is(err, ErrNotFound) {
				t.Errorf("AssignSlot(%q) err = %v, want ErrNotFound", slot, err)
			}
			if _, err := ctrl.UnassignSlot(context.Background(), slot, nil); !errors.Is(err, ErrNotFound) {
				t.Errorf("UnassignSlot(%q) err = %v, want ErrNotFound", slot, err)
			}
		}
	})
}

func TestArraySlotController_InputAndDevsIniValidation(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	ctrl := h.newController(nil)

	invalidSlots := []struct {
		name string
		slot string
	}{
		{"empty", ""},
		{"path traversal", "../disk1"},
		{"double dot", ".."},
		{"slash", "disk1/evil"},
		{"null byte", "disk1\x00"},
		{"command injection semicolon", "disk1; rm -rf /"},
		{"command injection subshell", "$(id)"},
		{"command injection backtick", "`id`"},
		{"whitespace", "disk 1"},
		{"overlong", strings.Repeat("a", 65)},
	}
	for _, tc := range invalidSlots {
		t.Run("invalid slot "+tc.name, func(t *testing.T) {
			if _, err := ctrl.AssignSlot(context.Background(), tc.slot, &dto.ArraySlotAssignRequest{
				DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
			}); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("AssignSlot(%q) err = %v, want ErrInvalidRequest", tc.slot, err)
			}
			if _, err := ctrl.UnassignSlot(context.Background(), tc.slot, nil); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("UnassignSlot(%q) err = %v, want ErrInvalidRequest", tc.slot, err)
			}
		})
	}

	t.Run("nil assign request", func(t *testing.T) {
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", nil); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("AssignSlot(nil) err = %v, want ErrInvalidRequest", err)
		}
	})

	invalidDiskIDs := []struct {
		name   string
		diskID string
	}{
		{"empty", ""},
		{"blank", "   "},
		{"null byte", "WDC_WD120EFBX-68B0EN0_ASSIGN1\x00"},
		{"newline", "WDC_WD120EFBX-68B0EN0_ASSIGN1\n"},
		{"overlong", strings.Repeat("X", 257)},
		{"not in devs.ini", "UNKNOWN_DISK_ID"},
		{"case mismatch", "wdc_wd120efbx-68b0en0_assign1"},
		{"leading whitespace mismatch", " WDC_WD120EFBX-68B0EN0_ASSIGN1"},
		{"already assigned array disk", "ST12000VN0008_EXISTING_DATA2"},
		{"flash drive id", "SanDisk_Ultra_Fit_FLASH0"},
	}
	for _, tc := range invalidDiskIDs {
		t.Run("invalid disk_id "+tc.name, func(t *testing.T) {
			if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
				DiskID: tc.diskID,
			}); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("AssignSlot(disk_id=%q) err = %v, want ErrInvalidRequest", tc.diskID, err)
			}
		})
	}

	t.Run("empty readable devs.ini rejects disk_id with ErrInvalidRequest", func(t *testing.T) {
		hEmpty := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, "")
		if err := os.WriteFile(hEmpty.devsIniPath, []byte(""), 0o600); err != nil {
			t.Fatalf("write empty devs.ini: %v", err)
		}
		ctrlEmpty := hEmpty.newController(nil)
		if _, err := ctrlEmpty.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("AssignSlot with empty devs.ini err = %v, want ErrInvalidRequest", err)
		}
	})
}

func TestArraySlotController_UnavailableAndUpstreamErrors(t *testing.T) {
	t.Run("missing var.ini returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, "", sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing mdState in var.ini returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, "csrf_token=\"ABC\"\n", sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)
		if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing csrf_token in var.ini returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, "mdState=\"STOPPED\"\n", sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)
		if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing disks.ini returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, "", sampleDevsIni)
		ctrl := h.newController(nil)
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("slot missing idx in disks.ini returns ErrUnavailable", func(t *testing.T) {
		badDisks := "[\"disk1\"]\nname=\"disk1\"\ntype=\"Data\"\n"
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, badDisks, sampleDevsIni)
		ctrl := h.newController(nil)
		if _, err := ctrl.UnassignSlot(context.Background(), "disk1", nil); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing devs.ini on AssignSlot returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, "")
		ctrl := h.newController(nil)
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing emhttpd socket returns ErrUnavailable", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		ctrl := NewArraySlotController(ArraySlotOptions{
			VarIniPath:        h.varIniPath,
			DisksIniPath:      h.disksIniPath,
			DevsIniPath:       h.devsIniPath,
			EmhttpdSocketPath: filepath.Join(h.dir, "missing.socket"),
			PollInterval:      10 * time.Millisecond,
			PollTimeout:       100 * time.Millisecond,
		})
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		} else if !errors.Is(err, lib.ErrEmhttpdUnavailable) {
			t.Fatalf("err = %v, want wrapped lib.ErrEmhttpdUnavailable", err)
		}
	})

	t.Run("emhttpd error body returns ErrUpstream and redacts csrf_token", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		h.responseCode = http.StatusInternalServerError
		h.responseBody = "failed token=TEST_SLOT_CSRF_SECRET_1234"
		ctrl := h.newController(nil)

		_, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		var emErr *lib.EmhttpdError
		if !errors.As(err, &emErr) {
			t.Fatalf("err = %v, want wrapped *lib.EmhttpdError", err)
		}
		if emErr.StatusCode != http.StatusInternalServerError {
			t.Errorf("emErr.StatusCode = %d, want 500", emErr.StatusCode)
		}
		if strings.Contains(err.Error(), "TEST_SLOT_CSRF_SECRET_1234") {
			t.Fatalf("error leaked csrf_token: %v", err)
		}
	})

	t.Run("disks.ini verification polling timeout returns ErrUpstream", func(t *testing.T) {
		h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
		h.skipDiskWrite = true
		ctrl := NewArraySlotController(ArraySlotOptions{
			VarIniPath:        h.varIniPath,
			DisksIniPath:      h.disksIniPath,
			DevsIniPath:       h.devsIniPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      10 * time.Millisecond,
			PollTimeout:       50 * time.Millisecond,
		})
		if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
	})
}

func TestArraySlotController_SerializedWriteLockAcrossInstances(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	h.handlerDelay = 50 * time.Millisecond

	ctrlA := h.newController(nil)
	ctrlB := h.newController(nil)

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := ctrlA.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		})
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := ctrlB.UnassignSlot(context.Background(), "disk2", nil)
		errs <- err
	}()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent slot operation failed: %v", err)
		}
	}

	h.mu.Lock()
	maxInFlight := h.maxInFlight
	total := len(h.receivedForms)
	h.mu.Unlock()

	if total != 2 {
		t.Fatalf("received %d forms, want 2", total)
	}
	if maxInFlight != 1 {
		t.Fatalf("max concurrent emhttpd requests = %d, want 1 (must be serialized)", maxInFlight)
	}
}

func TestArraySlotController_FSStateGate(t *testing.T) {
	assign := &dto.ArraySlotAssignRequest{DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1"}

	for _, mdState := range []string{"STOPPED", "NEW_ARRAY", "RECON_DISK", "DISABLE_DISK", "SWAP_DSBL", "ERROR:PARITY_NOT_BIGGEST", "ERROR:NO_DEVICES", ""} {
		t.Run("Stopped with mdState "+mdState, func(t *testing.T) {
			varIni := fmt.Sprintf("mdState=%q\nfsState=\"Stopped\"\ncsrf_token=\"T\"\n", mdState)
			h := newFakeArraySlotEmhttpd(t, varIni, sampleDisksIni, sampleDevsIni)
			h.applyDelay = 20 * time.Millisecond
			ctrl := h.newController(nil)
			if resp, err := ctrl.AssignSlot(context.Background(), "disk1", assign); err != nil || resp.DiskID != assign.DiskID {
				t.Fatalf("AssignSlot = %+v, %v; want confirmed assignment", resp, err)
			}
			if resp, err := ctrl.UnassignSlot(context.Background(), "disk1", nil); err != nil || resp.DiskID != "" {
				t.Fatalf("UnassignSlot = %+v, %v; want confirmed unassignment", resp, err)
			}
		})
	}

	rejected := []struct{ fsState, mdState string }{
		{"Starting", "STOPPED"}, {"Stopping", "STOPPED"}, {"Started", "STOPPED"}, {"Formatting", "STOPPED"},
		{"Copying", "STOPPED"}, {"", "STOPPED"}, {"Stopped", "STARTED"},
	}
	for _, tt := range rejected {
		t.Run("rejects fsState "+tt.fsState+" with mdState "+tt.mdState, func(t *testing.T) {
			varIni := fmt.Sprintf("mdState=%q\nfsState=%q\ncsrf_token=\"T\"\n", tt.mdState, tt.fsState)
			h := newFakeArraySlotEmhttpd(t, varIni, sampleDisksIni, sampleDevsIni)
			ctrl := h.newController(nil)
			if _, err := ctrl.AssignSlot(context.Background(), "disk1", assign); !errors.Is(err, ErrConflict) {
				t.Errorf("AssignSlot err = %v, want ErrConflict", err)
			}
			if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); !errors.Is(err, ErrConflict) {
				t.Errorf("UnassignSlot err = %v, want ErrConflict", err)
			}
			if len(h.receivedForms) != 0 {
				t.Errorf("emhttpd received %d forms, want 0", len(h.receivedForms))
			}
		})
	}
}

func TestArraySlotController_SharesLockWithArrayStartStop(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	origSocket := lib.EmhttpdSocket
	lib.EmhttpdSocket = h.sockPath
	t.Cleanup(func() { lib.EmhttpdSocket = origSocket })

	for _, command := range []string{"start", "stop"} {
		t.Run(command+" waits for a slot change", func(t *testing.T) {
			written := make(chan struct{})
			array := &ArrayController{
				isProcMdcmdAvailable: func() bool { return true },
				mdcmdWrite:           func(...string) error { close(written); return nil },
			}
			run := array.StartArray
			if command == "stop" {
				run = array.StopArray
			}
			unlock := lib.LockConfigFilePath(h.sockPath)
			done := make(chan error, 1)
			go func() { done <- run() }()
			select {
			case <-written:
				t.Error("array command ran while a slot change held the lock")
			case <-time.After(50 * time.Millisecond):
			}
			unlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("slot change checks state after a running start", func(t *testing.T) {
		starting, release := make(chan struct{}), make(chan struct{})
		array := &ArrayController{
			isProcMdcmdAvailable: func() bool { return true },
			mdcmdWrite: func(...string) error {
				close(starting)
				<-release
				// Only the md driver knows: emhttpd has not refreshed var.ini yet.
				return os.WriteFile(h.varIniPath+".mdstat", []byte("sbState=1\nmdState=STARTED\n"), 0o600)
			},
		}
		startDone, slotDone := make(chan error, 1), make(chan error, 1)
		go func() { startDone <- array.StartArray() }()
		<-starting
		go func() {
			_, err := h.newController(nil).UnassignSlot(context.Background(), "disk2", nil)
			slotDone <- err
		}()
		select {
		case err := <-slotDone:
			t.Errorf("slot change finished during array start: %v", err)
			slotDone <- err
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		if err := <-startDone; err != nil {
			t.Fatal(err)
		}
		if err := <-slotDone; !errors.Is(err, ErrConflict) {
			t.Errorf("UnassignSlot err = %v, want ErrConflict", err)
		}
		if err := os.Remove(h.varIniPath + ".mdstat"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("slow stop does not hold the lock", func(t *testing.T) {
		if err := os.WriteFile(h.varIniPath, []byte("mdState=\"STARTED\"\nfsState=\"Started\"\ncsrf_token=\"T\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stopping, release := make(chan struct{}), make(chan struct{})
		array := &ArrayController{
			isProcMdcmdAvailable: func() bool { return true },
			mdcmdWrite:           func(...string) error { close(stopping); <-release; return nil },
		}
		stopDone := make(chan error, 1)
		go func() { stopDone <- array.StopArray() }()
		<-stopping
		slotDone := make(chan error, 1)
		go func() {
			_, err := h.newController(nil).UnassignSlot(context.Background(), "disk2", nil)
			slotDone <- err
		}()
		select {
		case err := <-slotDone:
			if !errors.Is(err, ErrConflict) {
				t.Errorf("UnassignSlot err = %v, want ErrConflict", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("slot change blocked behind a slow array stop")
		}
		close(release)
		if err := <-stopDone; err != nil {
			t.Fatal(err)
		}
	})
}

func TestArraySlotController_ParitySizeGuard(t *testing.T) {
	const newID = "NEW_DISK_1"
	size := func(sectors, sectorSize string) string {
		return fmt.Sprintf("sectors=%q\nsector_size=%q\n", sectors, sectorSize)
	}
	tests := []struct {
		name, slot            string
		newSize, parity, data string
		dataID                string
		wantConflict          bool
	}{
		{name: "parity smaller than data", slot: "parity2", newSize: size("999", "512"), data: size("1000", "512"), dataID: "D2", wantConflict: true},
		{name: "parity equal to data", slot: "parity2", newSize: size("1000", "512"), data: size("1000", "512"), dataID: "D2"},
		{name: "parity smaller than other parity only", slot: "parity2", newSize: size("1000", "512"), parity: size("2000", "512"), data: size("1000", "512"), dataID: "D2"},
		{name: "4Kn parity equal in bytes", slot: "parity2", newSize: size("125", "4096"), data: size("1000", "512"), dataID: "D2"},
		{name: "data larger than parity", slot: "disk1", newSize: size("1001", "512"), parity: size("1000", "512"), wantConflict: true},
		{name: "data equal to parity", slot: "disk1", newSize: size("1000", "512"), parity: size("1000", "512")},
		{name: "replaced disk is ignored", slot: "disk2", newSize: size("900", "512"), parity: size("1000", "512"), data: size("2000", "512"), dataID: "D2"},
		{name: "empty slot is ignored", slot: "parity2", newSize: size("999", "512"), data: size("1000", "512")},
		{name: "unknown new size", slot: "parity2", data: size("1000", "512"), dataID: "D2"},
		{name: "unknown assigned size", slot: "disk1", newSize: size("1001", "512"), parity: "size=\"400\"\n"},
		{name: "invalid sector size", slot: "disk1", newSize: size("1001", "bad"), parity: size("1000", "512")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disks := "[\"parity\"]\nidx=\"0\"\ntype=\"Parity\"\nid=\"P1\"\n" + tt.parity +
				"[\"disk1\"]\nidx=\"1\"\ntype=\"Data\"\nid=\"\"\n" +
				"[\"disk2\"]\nidx=\"2\"\ntype=\"Data\"\nid=\"" + tt.dataID + "\"\n" + tt.data +
				"[\"parity2\"]\nidx=\"29\"\ntype=\"Parity\"\nid=\"\"\n" +
				"[\"cache\"]\nidx=\"30\"\ntype=\"Cache\"\nid=\"C1\"\n" + size("9000", "512")
			h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, disks, "[\"dev1\"]\nid=\""+newID+"\"\ndevice=\"sde\"\n"+tt.newSize)
			_, err := h.newController(nil).AssignSlot(context.Background(), tt.slot, &dto.ArraySlotAssignRequest{DiskID: newID, Force: true, AllowParity: true})
			if tt.wantConflict {
				if !errors.Is(err, ErrConflict) {
					t.Errorf("err = %v, want ErrConflict", err)
				}
				if len(h.receivedForms) != 0 {
					t.Errorf("emhttpd received %d forms, want 0", len(h.receivedForms))
				}
			} else if err != nil {
				t.Errorf("err = %v, want nil", err)
			}
		})
	}
}

func TestArraySlotController_SetOnUpdatedIfNil(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)

	var callsA, callsB atomic.Int32
	ctrl := h.newController(func() { callsA.Add(1) })
	ctrl.SetOnUpdatedIfNil(func() { callsB.Add(1) })
	if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); err != nil {
		t.Fatalf("UnassignSlot failed: %v", err)
	}
	if callsA.Load() != 1 || callsB.Load() != 0 {
		t.Fatalf("explicit callback overwritten: callsA=%d callsB=%d", callsA.Load(), callsB.Load())
	}

	ctrlNil := h.newController(nil)
	ctrlNil.SetOnUpdatedIfNil(func() { callsB.Add(1) })
	if _, err := ctrlNil.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
		DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
	}); err != nil {
		t.Fatalf("AssignSlot failed: %v", err)
	}
	if callsB.Load() != 1 {
		t.Fatalf("fallback callback not invoked: callsB=%d", callsB.Load())
	}
}

func TestArraySlotController_DefaultOptionsAndPollingCancellation(t *testing.T) {
	if def := NewArraySlotController(ArraySlotOptions{}); def == nil {
		t.Fatal("NewArraySlotController(default) returned nil")
	}

	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	h.skipDiskWrite = true
	ctrl := NewArraySlotController(ArraySlotOptions{
		VarIniPath:        h.varIniPath,
		DisksIniPath:      h.disksIniPath,
		DevsIniPath:       h.devsIniPath,
		EmhttpdSocketPath: h.sockPath,
		PollInterval:      10 * time.Millisecond,
		PollTimeout:       2 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	if _, err := ctrl.AssignSlot(ctx, "disk1", &dto.ArraySlotAssignRequest{
		DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
	}); !errors.Is(err, ErrUpstream) {
		t.Fatalf("canceled poll err = %v, want ErrUpstream", err)
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled poll err = %v, want wrapped context.DeadlineExceeded", err)
	}
}

func TestArraySlotController_StaleDevsIniConflict(t *testing.T) {
	staleDevsIni := sampleDevsIni + `
["dev3"]
name="dev3"
device="sdc"
id="ST12000VN0008_EXISTING_DATA2"
sectors="23437770752"
sector_size="512"

["dev4"]
name="dev4"
device="sdb"
id="WDC_WD160EDGZ-11B2DA0_PARITY0"
sectors="31251759104"
sector_size="512"
`
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, staleDevsIni)
	var updated atomic.Int32
	ctrl := h.newController(func() { updated.Add(1) })

	for _, tc := range []struct {
		name   string
		diskID string
	}{
		{"disk already assigned to disk2", "ST12000VN0008_EXISTING_DATA2"},
		{"disk already assigned to parity", "WDC_WD160EDGZ-11B2DA0_PARITY0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
				DiskID:      tc.diskID,
				Force:       true,
				AllowParity: true,
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("AssignSlot(%q) err = %v, want ErrConflict", tc.diskID, err)
			}
		})
	}

	if updated.Load() != 0 {
		t.Errorf("OnUpdated called %d times on conflict, want 0", updated.Load())
	}
	h.mu.Lock()
	gotForms := len(h.receivedForms)
	h.mu.Unlock()
	if gotForms != 0 {
		t.Errorf("emhttpd received %d forms on conflict, want 0", gotForms)
	}
}

func TestArraySlotController_NormalizesDevPrefixInDevsIniFallbackDevice(t *testing.T) {
	devsWithPrefix := `["dev1"]
name="dev1"
device="/dev/sdg"
id="WDC_WD140EDGZ_PREFIXED1"
sectors="27344764928"
sector_size="512"
`
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, devsWithPrefix)
	// Leave h.devsDevices without WDC_WD140EDGZ_PREFIXED1 so fake emhttpd writes
	// device="" in disks.ini, forcing ArraySlotController to use fallbackDevice.
	ctrl := h.newController(nil)

	resp, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
		DiskID: "WDC_WD140EDGZ_PREFIXED1",
	})
	if err != nil {
		t.Fatalf("AssignSlot failed: %v", err)
	}
	if resp.Device != "sdg" {
		t.Errorf("Device = %q, want %q (without /dev/ prefix)", resp.Device, "sdg")
	}
}

func TestArraySlotController_NonRegularAndOversizedIniFiles(t *testing.T) {
	for _, target := range []string{"var.ini", "disks.ini", "devs.ini"} {
		t.Run(target+" directory fails closed with ErrUnavailable", func(t *testing.T) {
			h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
			dirPath := t.TempDir()
			opts := ArraySlotOptions{
				VarIniPath:        h.varIniPath,
				DisksIniPath:      h.disksIniPath,
				DevsIniPath:       h.devsIniPath,
				EmhttpdSocketPath: h.sockPath,
				PollInterval:      10 * time.Millisecond,
				PollTimeout:       100 * time.Millisecond,
			}
			switch target {
			case "var.ini":
				opts.VarIniPath = dirPath
			case "disks.ini":
				opts.DisksIniPath = dirPath
			case "devs.ini":
				opts.DevsIniPath = dirPath
			}
			ctrl := NewArraySlotController(opts)
			if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
				DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
			}); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s dir err = %v, want ErrUnavailable", target, err)
			}
		})

		t.Run(target+" FIFO fails closed without blocking", func(t *testing.T) {
			h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
			fifoPath := filepath.Join(t.TempDir(), target+".fifo")
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			opts := ArraySlotOptions{
				VarIniPath:        h.varIniPath,
				DisksIniPath:      h.disksIniPath,
				DevsIniPath:       h.devsIniPath,
				EmhttpdSocketPath: h.sockPath,
				PollInterval:      10 * time.Millisecond,
				PollTimeout:       100 * time.Millisecond,
			}
			switch target {
			case "var.ini":
				opts.VarIniPath = fifoPath
			case "disks.ini":
				opts.DisksIniPath = fifoPath
			case "devs.ini":
				opts.DevsIniPath = fifoPath
			}
			ctrl := NewArraySlotController(opts)
			done := make(chan error, 1)
			go func() {
				_, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
					DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
				})
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("%s fifo err = %v, want ErrUnavailable", target, err)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s fifo blocked on open/read", target)
			}
		})

		t.Run(target+" oversized (> 1 MiB) fails closed with ErrUnavailable", func(t *testing.T) {
			h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
			oversizedPath := filepath.Join(t.TempDir(), target)
			data := strings.Repeat("# padding line\n", (1<<20)/15+100)
			if err := os.WriteFile(oversizedPath, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			opts := ArraySlotOptions{
				VarIniPath:        h.varIniPath,
				DisksIniPath:      h.disksIniPath,
				DevsIniPath:       h.devsIniPath,
				EmhttpdSocketPath: h.sockPath,
				PollInterval:      10 * time.Millisecond,
				PollTimeout:       100 * time.Millisecond,
			}
			switch target {
			case "var.ini":
				opts.VarIniPath = oversizedPath
			case "disks.ini":
				opts.DisksIniPath = oversizedPath
			case "devs.ini":
				opts.DevsIniPath = oversizedPath
			}
			ctrl := NewArraySlotController(opts)
			if _, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
				DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
			}); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s oversized err = %v, want ErrUnavailable", target, err)
			}
		})
	}
}

func TestArraySlotController_NilContextDefaultsToBackground(t *testing.T) {
	h := newFakeArraySlotEmhttpd(t, sampleStoppedVarIni, sampleDisksIni, sampleDevsIni)
	ctrl := h.newController(nil)

	var nilCtx context.Context
	assignResp, err := ctrl.AssignSlot(nilCtx, "disk1", &dto.ArraySlotAssignRequest{
		DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
	})
	if err != nil {
		t.Fatalf("AssignSlot(nil) error = %v", err)
	}
	if assignResp.Slot != "disk1" || assignResp.DiskID != "WDC_WD120EFBX-68B0EN0_ASSIGN1" {
		t.Errorf("AssignSlot(nil) unexpected response: %+v", assignResp)
	}

	unassignResp, err := ctrl.UnassignSlot(nilCtx, "disk1", nil)
	if err != nil {
		t.Fatalf("UnassignSlot(nil) error = %v", err)
	}
	if unassignResp.Slot != "disk1" || unassignResp.DiskID != "" {
		t.Errorf("UnassignSlot(nil) unexpected response: %+v", unassignResp)
	}
}

func TestArraySlotController_IniParsingEdgeCases(t *testing.T) {
	t.Run("var.ini, disks.ini, and devs.ini tolerate comments, preamble lines, lines without '=', and empty sections", func(t *testing.T) {
		varIni := `# hash comment
; semicolon comment

malformed_line_without_equals
NAME="Tower"
mdState="STOPPED"
csrf_token="TEST_SLOT_CSRF_SECRET_1234"
`
		disksIni := `# disks.ini comment
; another comment
preamble_before_section="ignored"
preamble_without_equals

[]
name=""

["disk_bad_idx"]
idx="notanumber"
name="disk_bad_idx"
type="Data"
line_without_equals

["disk1"]
# inside section comment
; semicolon inside section
not_a_kv_pair
idx="1"
name="disk1"
device=""
id=""
status="DISK_NP"
type="Data"
`
		devsIni := `# devs.ini comment
; semicolon comment
orphan_before_section="ignored"
orphan_no_equals

[]
name=""

["empty_no_id"]
name="empty_no_id"
device="sdz"
no_equals_line

["dev1"]
# inside dev1
; semicolon inside dev1
not_a_kv_pair
name="dev1"
device="sde"
id="WDC_WD120EFBX-68B0EN0_ASSIGN1"
`
		h := newFakeArraySlotEmhttpd(t, varIni, disksIni, devsIni)
		ctrl := h.newController(nil)

		// Non-numeric idx fails closed with ErrUnavailable.
		if _, err := ctrl.AssignSlot(context.Background(), "disk_bad_idx", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("AssignSlot(disk_bad_idx) err = %v, want ErrUnavailable", err)
		}

		// Valid slot succeeds even with noisy INI files.
		resp, err := ctrl.AssignSlot(context.Background(), "disk1", &dto.ArraySlotAssignRequest{
			DiskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1",
		})
		if err != nil {
			t.Fatalf("AssignSlot(disk1) error = %v", err)
		}
		if resp.Slot != "disk1" || resp.Idx != 1 || resp.DiskID != "WDC_WD120EFBX-68B0EN0_ASSIGN1" {
			t.Errorf("unexpected response: %+v", resp)
		}
	})

	t.Run("empty mdState in var.ini fails closed with ErrUnavailable", func(t *testing.T) {
		varIni := "mdState=\"\"\ncsrf_token=\"ABC\"\n"
		h := newFakeArraySlotEmhttpd(t, varIni, sampleDisksIni, sampleDevsIni)
		ctrl := h.newController(nil)

		if _, err := ctrl.UnassignSlot(context.Background(), "disk2", nil); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("empty mdState err = %v, want ErrUnavailable", err)
		}
	})
}

func TestArraySlotController_PollDisksIniUnreadableAndExplicitCancel(t *testing.T) {
	t.Run("recovers when disks.ini is temporarily unreadable during polling", func(t *testing.T) {
		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		ctrl := NewArraySlotController(ArraySlotOptions{
			DisksIniPath: disksIniPath,
			PollInterval: 10 * time.Millisecond,
			PollTimeout:  500 * time.Millisecond,
		})

		// disks.ini does not exist initially, so first poll encounters read error.
		go func() {
			time.Sleep(25 * time.Millisecond)
			content := "[\"disk1\"]\nidx=\"1\"\nname=\"disk1\"\ndevice=\"sde\"\nid=\"WDC_RECOVERED_1\"\ntype=\"Data\"\n"
			_ = os.WriteFile(disksIniPath, []byte(content), 0o600)
		}()

		rec, err := ctrl.pollDisksIni(context.Background(), "disk1", "WDC_RECOVERED_1")
		if err != nil {
			t.Fatalf("pollDisksIni() error = %v", err)
		}
		if rec == nil || rec.ID != "WDC_RECOVERED_1" || rec.Device != "sde" {
			t.Fatalf("pollDisksIni() = %+v, want recovered disk1 record", rec)
		}
	})

	t.Run("returns context.Canceled when context is explicitly canceled while polling", func(t *testing.T) {
		dir := t.TempDir()
		disksIniPath := filepath.Join(dir, "disks.ini")
		if err := os.WriteFile(disksIniPath, []byte(sampleDisksIni), 0o600); err != nil {
			t.Fatal(err)
		}
		ctrl := NewArraySlotController(ArraySlotOptions{
			DisksIniPath: disksIniPath,
			PollInterval: 10 * time.Millisecond,
			PollTimeout:  2 * time.Second,
		})

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()

		rec, err := ctrl.pollDisksIni(ctx, "disk1", "NEVER_WRITTEN_ID")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pollDisksIni() err = %v, want context.Canceled", err)
		}
		if rec != nil {
			t.Errorf("pollDisksIni() returned non-nil record on cancel: %+v", rec)
		}
	})
}
