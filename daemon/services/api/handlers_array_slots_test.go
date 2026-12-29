package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const apiTestArraySlotToken = "array-slot-bearer-token-test"

const apiSampleStoppedVarIni = `NAME="Tower"
mdState="STOPPED"
csrf_token="API_SLOT_CSRF_SECRET_9876"
`

const apiSampleDisksIni = `["parity"]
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

const apiSampleDevsIni = `["dev1"]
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

type apiFakeArraySlotEmhttpd struct {
	dir          string
	sockPath     string
	varIniPath   string
	disksIniPath string
	devsIniPath  string

	mu            sync.Mutex
	receivedForms []url.Values
	responseCode  int
	responseBody  string
	skipDiskWrite bool
	disksContent  string
	devsDevices   map[string]string
}

func newAPIFakeArraySlotEmhttpd(t *testing.T, varIni, disksIni, devsIni string) *apiFakeArraySlotEmhttpd {
	t.Helper()
	dir := t.TempDir()
	h := &apiFakeArraySlotEmhttpd{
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

	sockDir, err := os.MkdirTemp("/tmp", "uma-api-slot-*")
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

func (h *apiFakeArraySlotEmhttpd) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/update" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	cloned := make(url.Values, len(r.PostForm))
	for k, v := range r.PostForm {
		cloned[k] = append([]string(nil), v...)
	}

	h.mu.Lock()
	h.receivedForms = append(h.receivedForms, cloned)
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipDiskWrite
	h.mu.Unlock()

	if code == http.StatusOK && body == "" && !skipWrite && cloned.Get("changeDevice") == "apply" {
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

	w.WriteHeader(code)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

func (h *apiFakeArraySlotEmhttpd) updateDiskSlot(targetIdx int, newDiskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	newDev := ""
	if newDiskID != "" {
		newDev = h.devsDevices[newDiskID]
	}

	lines := strings.Split(h.disksContent, "\n")
	type section struct {
		start int
		end   int
		idx   int
	}
	var sections []section
	curStart := -1
	curIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if curStart >= 0 {
				sections = append(sections, section{start: curStart, end: i, idx: curIdx})
			}
			curStart = i
			curIdx = -1
			continue
		}
		if curStart >= 0 {
			if k, v, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == "idx" {
				if parsed, err := strconv.Atoi(strings.Trim(strings.TrimSpace(v), `"`)); err == nil {
					curIdx = parsed
				}
			}
		}
	}
	if curStart >= 0 {
		sections = append(sections, section{start: curStart, end: len(lines), idx: curIdx})
	}

	for _, sec := range sections {
		if sec.idx != targetIdx {
			continue
		}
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
			}
		}
	}
	h.disksContent = strings.Join(lines, "\n")
	_ = os.WriteFile(h.disksIniPath, []byte(h.disksContent), 0o600)
}

func newArraySlotTestServer(t *testing.T, cfg domain.Config, h *apiFakeArraySlotEmhttpd) *Server {
	t.Helper()
	cfg.WebSocketDisabled = true
	srv := NewServer(&domain.Context{
		Config: cfg,
		Hub:    domain.NewEventBus(10),
	})
	t.Cleanup(srv.Stop)

	if h != nil {
		srv.SetArraySlotController(controllers.NewArraySlotController(controllers.ArraySlotOptions{
			VarIniPath:        h.varIniPath,
			DisksIniPath:      h.disksIniPath,
			DevsIniPath:       h.devsIniPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      10 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
		}))
	}
	return srv
}

func TestArraySlotEndpoints_StrictBearerAuthMatrix(t *testing.T) {
	cases := []struct {
		name       string
		cfg        domain.Config
		authHeader string
		method     string
		slot       string
		body       string
		wantStatus int
	}{
		{
			name:       "PUT rejected with 403 when ALLOW_UNAUTHENTICATED_WRITES=true and no API_TOKEN",
			cfg:        domain.Config{AllowUnauthenticatedWrites: true},
			method:     http.MethodPut,
			slot:       "disk1",
			body:       `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "DELETE rejected with 403 when ALLOW_UNAUTHENTICATED_WRITES=true and no API_TOKEN",
			cfg:        domain.Config{AllowUnauthenticatedWrites: true},
			method:     http.MethodDelete,
			slot:       "disk2",
			body:       "",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "PUT rejected with 403 when writes locked",
			cfg:        domain.Config{AllowUnauthenticatedWrites: false},
			method:     http.MethodPut,
			slot:       "disk1",
			body:       `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "DELETE rejected with 403 when writes locked",
			cfg:        domain.Config{AllowUnauthenticatedWrites: false},
			method:     http.MethodDelete,
			slot:       "disk2",
			body:       "",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "PUT rejected with 401 when API_TOKEN set and no Authorization header",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken},
			method:     http.MethodPut,
			slot:       "disk1",
			body:       `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "DELETE rejected with 401 when API_TOKEN set and wrong bearer token",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken},
			authHeader: "Bearer wrong-token",
			method:     http.MethodDelete,
			slot:       "disk2",
			body:       "",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "PUT rejected with 403 in ReadOnly mode even with verified bearer token",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken, ReadOnly: true},
			authHeader: "Bearer " + apiTestArraySlotToken,
			method:     http.MethodPut,
			slot:       "disk1",
			body:       `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "DELETE rejected with 403 in ReadOnly mode even with verified bearer token",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken, ReadOnly: true},
			authHeader: "Bearer " + apiTestArraySlotToken,
			method:     http.MethodDelete,
			slot:       "disk2",
			body:       "",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "PUT allowed with verified bearer token",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken},
			authHeader: "Bearer " + apiTestArraySlotToken,
			method:     http.MethodPut,
			slot:       "disk1",
			body:       `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "DELETE allowed with verified bearer token",
			cfg:        domain.Config{APIToken: apiTestArraySlotToken},
			authHeader: "Bearer " + apiTestArraySlotToken,
			method:     http.MethodDelete,
			slot:       "disk2",
			body:       "",
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, apiSampleDevsIni)
			srv := newArraySlotTestServer(t, tc.cfg, h)

			var refreshed atomic.Int32
			srv.diskArrayRefreshFn = func(context.Context) { refreshed.Add(1) }

			req := httptest.NewRequest(tc.method, "/api/v1/array/slots/"+tc.slot, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			srv.router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}

			if tc.wantStatus == http.StatusOK {
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want %q", got, "no-store")
				}
			}
			if tc.wantStatus == http.StatusForbidden && !tc.cfg.WritesLocked() {
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want %q", got, "no-store")
				}
			}
		})
	}
}

func TestArraySlotEndpoints_EndToEndGuardrailsAndPayloads(t *testing.T) {
	authCfg := domain.Config{APIToken: apiTestArraySlotToken}

	send := func(srv *Server, method, slot, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/array/slots/"+slot, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestArraySlotToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec
	}

	t.Run("PUT assign disk1 returns verified response and triggers disk+array refresh", func(t *testing.T) {
		h := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, apiSampleDevsIni)
		srv := newArraySlotTestServer(t, authCfg, h)

		refreshCh := make(chan struct{}, 1)
		srv.diskArrayRefreshFn = func(context.Context) {
			select {
			case refreshCh <- struct{}{}:
			default:
			}
		}

		rec := send(srv, http.MethodPut, "disk1", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		var resp dto.ArraySlotAssignmentResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Slot != "disk1" || resp.Idx != 1 || resp.Role != "data" || resp.DiskID != "WDC_WD120EFBX-68B0EN0_ASSIGN1" || resp.Device != "sde" || resp.Timestamp.IsZero() {
			t.Fatalf("unexpected response: %+v", resp)
		}

		select {
		case <-refreshCh:
		case <-time.After(time.Second):
			t.Fatalf("expected disk+array refresh to be triggered after successful assign")
		}
	})

	t.Run("DELETE unassign parity enforces allow_parity and accepts JSON body", func(t *testing.T) {
		h := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, apiSampleDevsIni)
		srv := newArraySlotTestServer(t, authCfg, h)
		srv.diskArrayRefreshFn = func(context.Context) {}

		rec := send(srv, http.MethodDelete, "parity", "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("DELETE parity without allow_parity: status = %d, want 409", rec.Code)
		}

		rec = send(srv, http.MethodDelete, "parity", `{"allow_parity":true}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE parity with allow_parity: status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw response: %v", err)
		}
		if raw["slot"] != "parity" || raw["role"] != "parity" || raw["disk_id"] != "" || raw["device"] != "" {
			t.Fatalf("unexpected raw DELETE response: %v", raw)
		}
	})

	t.Run("HTTP status mapping for 400, 404, 409, 413, 502, 503", func(t *testing.T) {
		h := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, apiSampleDevsIni)
		srv := newArraySlotTestServer(t, authCfg, h)
		srv.diskArrayRefreshFn = func(context.Context) {}

		// 400: empty disk_id, unknown field, invalid JSON, not in devs.ini, DELETE unknown field
		for _, tc := range []struct {
			method string
			slot   string
			body   string
		}{
			{http.MethodPut, "disk1", `{"disk_id":""}`},
			{http.MethodPut, "disk1", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1","unknown":true}`},
			{http.MethodPut, "disk1", `{bad json`},
			{http.MethodPut, "disk1", `{"disk_id":"NOT_IN_DEVS_INI"}`},
			{http.MethodDelete, "disk2", `{"bogus":1}`},
			{http.MethodDelete, "disk2", `{"allow_parity":false} trailing`},
		} {
			if rec := send(srv, tc.method, tc.slot, tc.body); rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s body=%s: status = %d, want 400", tc.method, tc.slot, tc.body, rec.Code)
			}
		}

		// 413: oversized body (> 1 MiB)
		oversized := `{"disk_id":"` + strings.Repeat("a", 1<<20+1024) + `"}`
		if rec := send(srv, http.MethodPut, "disk1", oversized); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized PUT: status = %d, want 413", rec.Code)
		}
		oversizedDel := `{"allow_parity":true` + strings.Repeat(" ", 1<<20+1024) + `}`
		if rec := send(srv, http.MethodDelete, "disk2", oversizedDel); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized DELETE: status = %d, want 413", rec.Code)
		}

		// 404: unknown slot
		if rec := send(srv, http.MethodPut, "disk99", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`); rec.Code != http.StatusNotFound {
			t.Errorf("unknown slot PUT: status = %d, want 404", rec.Code)
		}
		if rec := send(srv, http.MethodDelete, "disk99", ""); rec.Code != http.StatusNotFound {
			t.Errorf("unknown slot DELETE: status = %d, want 404", rec.Code)
		}

		// 409: non-array slots, occupied slot without force, parity without allow_parity
		for _, slot := range []string{"flash", "boot", "cache"} {
			if rec := send(srv, http.MethodPut, slot, `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1","force":true,"allow_parity":true}`); rec.Code != http.StatusConflict {
				t.Errorf("non-array slot %s PUT: status = %d, want 409", slot, rec.Code)
			}
		}
		if rec := send(srv, http.MethodPut, "disk2", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`); rec.Code != http.StatusConflict {
			t.Errorf("occupied disk2 without force: status = %d, want 409", rec.Code)
		}
		if rec := send(srv, http.MethodPut, "parity2", `{"disk_id":"ST16000NM001G_ASSIGN2"}`); rec.Code != http.StatusConflict {
			t.Errorf("parity2 without allow_parity: status = %d, want 409", rec.Code)
		}

		// 502: emhttpd upstream error (must not leak csrf_token)
		h.mu.Lock()
		h.responseCode = http.StatusInternalServerError
		h.responseBody = "emhttpd error token=API_SLOT_CSRF_SECRET_9876"
		h.mu.Unlock()
		rec := send(srv, http.MethodPut, "disk1", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("emhttpd error: status = %d, want 502; body = %s", rec.Code, rec.Body.String())
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("API_SLOT_CSRF_SECRET_9876")) {
			t.Errorf("response body leaked csrf_token: %s", rec.Body.String())
		}

		// 503: missing devs.ini
		hMissing := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, "")
		srvMissing := newArraySlotTestServer(t, authCfg, hMissing)
		if rec := send(srvMissing, http.MethodPut, "disk1", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("missing devs.ini: status = %d, want 503", rec.Code)
		}

		// 409: running array
		hStarted := newAPIFakeArraySlotEmhttpd(t, "mdState=\"STARTED\"\ncsrf_token=\"TOK\"\n", apiSampleDisksIni, apiSampleDevsIni)
		srvStarted := newArraySlotTestServer(t, authCfg, hStarted)
		if rec := send(srvStarted, http.MethodPut, "disk1", `{"disk_id":"WDC_WD120EFBX-68B0EN0_ASSIGN1"}`); rec.Code != http.StatusConflict {
			t.Errorf("running array PUT: status = %d, want 409", rec.Code)
		}

		// 409: stale devs.ini containing disk already assigned to another slot in disks.ini
		staleDevs := apiSampleDevsIni + "\n[\"dev3\"]\nname=\"dev3\"\ndevice=\"sdc\"\nid=\"ST12000VN0008_EXISTING_DATA2\"\n"
		hStale := newAPIFakeArraySlotEmhttpd(t, apiSampleStoppedVarIni, apiSampleDisksIni, staleDevs)
		srvStale := newArraySlotTestServer(t, authCfg, hStale)
		if rec := send(srvStale, http.MethodPut, "disk1", `{"disk_id":"ST12000VN0008_EXISTING_DATA2","force":true}`); rec.Code != http.StatusConflict {
			t.Errorf("stale devs.ini PUT: status = %d, want 409; body = %s", rec.Code, rec.Body.String())
		}
	})
}

func TestTriggerDiskAndArrayRefresh_LifecycleAndCoalescing(t *testing.T) {
	t.Run("dynamic mode requests disk and array refreshes", func(t *testing.T) {
		srv, fake := newDynamicServer(t)
		t.Cleanup(srv.Stop)

		srv.TriggerDiskAndArrayRefresh()

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if fake.runs.Load() >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := fake.runs.Load(); got < 2 {
			t.Fatalf("expected dynamic refreshes for disk and array (>=2 runs), got %d", got)
		}
	})

	t.Run("manual mode coalesces concurrent triggers and recovers from panics", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		t.Cleanup(srv.Stop)

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var calls atomic.Int32
		srv.diskArrayRefreshFn = func(context.Context) {
			n := calls.Add(1)
			if n == 1 {
				started <- struct{}{}
				<-release
			}
			if n == 2 {
				panic("simulated refresh panic")
			}
		}

		srv.TriggerDiskAndArrayRefresh()
		<-started

		// Queue multiple triggers while the first run is in flight; they must coalesce into one trailing run.
		srv.TriggerDiskAndArrayRefresh()
		srv.TriggerDiskAndArrayRefresh()
		srv.TriggerDiskAndArrayRefresh()
		close(release)

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if calls.Load() >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("coalesced calls = %d, want 2", got)
		}

		// Subsequent trigger must still work after panic recovery.
		srv.TriggerDiskAndArrayRefresh()
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if calls.Load() >= 3 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls after panic recovery = %d, want 3", got)
		}
	})

	t.Run("concurrent TriggerDiskAndArrayRefresh with Stop never panics or runs after Stop", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		var calls atomic.Int32
		srv.diskArrayRefreshFn = func(context.Context) {
			calls.Add(1)
			time.Sleep(5 * time.Millisecond)
		}

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 10 {
					srv.TriggerDiskAndArrayRefresh()
				}
			}()
		}
		srv.Stop()
		wg.Wait()

		afterStop := calls.Load()
		srv.TriggerDiskAndArrayRefresh()
		time.Sleep(20 * time.Millisecond)
		if got := calls.Load(); got != afterStop {
			t.Fatalf("TriggerDiskAndArrayRefresh ran after Stop(): before=%d after=%d", afterStop, got)
		}
	})

	t.Run("Server.Stop cancels in-flight TriggerDiskAndArrayRefresh context promptly", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		started := make(chan struct{})
		var observedCanceled atomic.Bool
		srv.diskArrayRefreshFn = func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			observedCanceled.Store(true)
		}

		srv.TriggerDiskAndArrayRefresh()
		<-started

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			srv.Stop()
		}()

		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Server.Stop() blocked on in-flight disk+array refresh")
		}
		if !observedCanceled.Load() {
			t.Fatal("expected refresh context to be canceled by Server.Stop()")
		}
	})

	t.Run("nil and zero server TriggerDiskAndArrayRefresh are safe no-ops", func(t *testing.T) {
		var nilServer *Server
		nilServer.TriggerDiskAndArrayRefresh()

		zeroServer := &Server{}
		zeroServer.TriggerDiskAndArrayRefresh()
	})

	t.Run("GetArraySlotController lazily initializes default controller", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		t.Cleanup(srv.Stop)

		srv.SetArraySlotController(nil)
		first := srv.GetArraySlotController()
		second := srv.GetArraySlotController()
		if first == nil || first != second {
			t.Fatalf("expected stable lazily initialized controller, got %p and %p", first, second)
		}
	})

	t.Run("manual mode routes refresh through collector manager TriggerCollector without spawning duplicate collector", func(t *testing.T) {
		triggerCM := &fakeManualTriggerManager{mockCollectorManager: newMockCollectorManager()}
		srv := NewServerWithCollectorManager(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		}, triggerCM)
		t.Cleanup(srv.Stop)

		srv.TriggerDiskAndArrayRefresh()

		triggerCM.mu.Lock()
		got := append([]string(nil), triggerCM.triggered...)
		triggerCM.mu.Unlock()
		if len(got) != 2 || got[0] != "disk" || got[1] != "array" {
			t.Fatalf("triggered collectors = %v, want [disk array]", got)
		}

		// Ensure no background fallback worker was spawned.
		srv.diskArrayRefreshMu.Lock()
		running := srv.diskArrayRefreshRunning
		srv.diskArrayRefreshMu.Unlock()
		if running {
			t.Fatal("manual mode with CollectorManager must not spawn unmanaged background refresh worker")
		}
	})

	t.Run("manual mode with non-triggering CollectorManager does not spawn unmanaged duplicate collector", func(t *testing.T) {
		cm := newMockCollectorManager()
		srv := NewServerWithCollectorManager(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		}, cm)
		t.Cleanup(srv.Stop)

		srv.TriggerDiskAndArrayRefresh()

		srv.diskArrayRefreshMu.Lock()
		running := srv.diskArrayRefreshRunning
		srv.diskArrayRefreshMu.Unlock()
		if running {
			t.Fatal("CollectorManager without TriggerCollector must still not spawn unmanaged duplicate collector")
		}
	})

	t.Run("Server.Stop returns promptly within bounded wait when refresh stalls ignoring context", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		srv.diskArrayRefreshStopTimeout = 50 * time.Millisecond

		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		srv.diskArrayRefreshFn = func(context.Context) {
			close(started)
			<-release // simulate a blocking probe ignoring ctx.Done()
		}

		srv.TriggerDiskAndArrayRefresh()
		<-started

		startStop := time.Now()
		srv.Stop()
		elapsed := time.Since(startStop)

		if elapsed < 40*time.Millisecond {
			t.Errorf("Server.Stop returned too early (%v), expected wait up to bounded timeout", elapsed)
		}
		if elapsed > time.Second {
			t.Errorf("Server.Stop blocked for %v, expected prompt return after bounded 50ms timeout", elapsed)
		}
	})

	t.Run("standalone server without CollectorManager runs default fallback collectors cleanly", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{WebSocketDisabled: true},
			Hub:    domain.NewEventBus(10),
		})
		srv.TriggerDiskAndArrayRefresh()
		srv.Stop()
	})
}

type fakeManualTriggerManager struct {
	*mockCollectorManager
	mu        sync.Mutex
	triggered []string
}

func (f *fakeManualTriggerManager) TriggerCollector(name string) bool {
	f.mu.Lock()
	f.triggered = append(f.triggered, name)
	f.mu.Unlock()
	return true
}
