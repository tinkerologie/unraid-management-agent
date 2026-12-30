package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func setupNotificationParityEnv(t *testing.T) (*Server, string, string) {
	t.Helper()
	tmpDir := t.TempDir()
	unreadDir := filepath.Join(tmpDir, "unread")
	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(unreadDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	restore := controllers.SetNotificationDirsForTest(unreadDir, archiveDir)
	t.Cleanup(restore)

	server, _ := setupTestServer()
	return server, unreadDir, archiveDir
}

func writeRawNotify(t *testing.T, dir, name, importance, title, subject, desc, link string, epoch int64) {
	t.Helper()
	body := fmt.Sprintf("timestamp=%d\nevent=%q\nsubject=%q\ndescription=%q\nimportance=%q\n",
		epoch, title, subject, desc, importance)
	if link != "" {
		body += fmt.Sprintf("link=%q\n", link)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestGetNotifications_ImportanceNormalizationAndCacheImmutability(t *testing.T) {
	server, _, _ := setupNotificationParityEnv(t)

	initial := &dto.NotificationList{
		Overview: dto.NotificationOverview{
			Unread: dto.NotificationCounts{Info: 2, Warning: 1, Alert: 1, Total: 4},
		},
		Notifications: []dto.Notification{
			{ID: "n_info.notify", Type: "unread", Importance: "info", Title: "Info"},
			{ID: "n_normal.notify", Type: "unread", Importance: "normal", Title: "Normal"},
			{ID: "n_warn.notify", Type: "unread", Importance: "warning", Title: "Warn"},
			{ID: "n_alert.notify", Type: "unread", Importance: "alert", Title: "Alert"},
		},
		Timestamp: time.Now().UTC(),
	}
	server.notificationsCache.Store(initial)

	// Filter by ?importance=info matches both "info" and "normal".
	req := httptest.NewRequest(http.MethodGet, "/api/v1/notifications?importance=info", nil)
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var filtered dto.NotificationList
	if err := json.Unmarshal(rr.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Notifications) != 2 {
		t.Fatalf("filtered len = %d, want 2 (info + normal)", len(filtered.Notifications))
	}

	// Filter by ?importance=normal also matches both "info" and "normal".
	reqNorm := httptest.NewRequest(http.MethodGet, "/api/v1/notifications?importance=normal", nil)
	rrNorm := httptest.NewRecorder()
	server.router.ServeHTTP(rrNorm, reqNorm)
	if rrNorm.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rrNorm.Code)
	}
	var filteredNorm dto.NotificationList
	if err := json.Unmarshal(rrNorm.Body.Bytes(), &filteredNorm); err != nil {
		t.Fatal(err)
	}
	if len(filteredNorm.Notifications) != 2 {
		t.Fatalf("filteredNorm len = %d, want 2", len(filteredNorm.Notifications))
	}

	// Shared cached slice MUST remain intact (unfiltered request returns all 4).
	if got := len(server.GetNotificationsCache().Notifications); got != 4 {
		t.Fatalf("cached Notifications mutated in place: len = %d, want 4", got)
	}

	// Concurrent filtered and unfiltered reads must be race-free.
	var wg sync.WaitGroup
	for _, path := range []string{
		"/api/v1/notifications",
		"/api/v1/notifications?importance=info",
		"/api/v1/notifications?importance=warning",
		"/api/v1/notifications?importance=alert",
	} {
		for range 5 {
			p := path
			wg.Go(func() {
				r := httptest.NewRequest(http.MethodGet, p, nil)
				w := httptest.NewRecorder()
				server.router.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Errorf("%s status = %d", p, w.Code)
				}
			})
		}
	}
	wg.Wait()
	if got := len(server.GetNotificationsCache().Notifications); got != 4 {
		t.Fatalf("cached Notifications mutated after concurrent reads: len = %d, want 4", got)
	}
}

func TestCreateNotification_IfUniqueAndImmediateCacheRefresh(t *testing.T) {
	server, _, _ := setupNotificationParityEnv(t)

	// Invalid importance -> 400 (not 500).
	reqBadImp := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"Test","importance":"bogus"}`))
	rrBadImp := httptest.NewRecorder()
	server.router.ServeHTTP(rrBadImp, reqBadImp)
	if rrBadImp.Code != http.StatusBadRequest {
		t.Fatalf("invalid importance status = %d, want 400 (body=%s)", rrBadImp.Code, rrBadImp.Body.String())
	}

	// Unsanitizable title -> 400.
	reqBadTitle := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"???","importance":"info"}`))
	rrBadTitle := httptest.NewRecorder()
	server.router.ServeHTTP(rrBadTitle, reqBadTitle)
	if rrBadTitle.Code != http.StatusBadRequest {
		t.Fatalf("unsanitizable title status = %d, want 400 (body=%s)", rrBadTitle.Code, rrBadTitle.Body.String())
	}

	// First create with if_unique: true -> 201 Created.
	payload := `{"title":"Disk Health","subject":"SMART","description":"Reallocated sectors","importance":"normal","link":"/Main","if_unique":true}`
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(payload))
	rr1 := httptest.NewRecorder()
	server.router.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusCreated {
		t.Fatalf("create1 status = %d, want 201 (body=%s)", rr1.Code, rr1.Body.String())
	}
	var resp1 dto.NotificationCreateResponse
	if err := json.Unmarshal(rr1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if !resp1.Created || resp1.Deduplicated || resp1.ID == "" || resp1.Message == "" {
		t.Fatalf("unexpected create1 response: %+v", resp1)
	}

	// Cache MUST be immediately refreshed without waiting for collector tick.
	reqUnread := httptest.NewRequest(http.MethodGet, "/api/v1/notifications/unread", nil)
	rrUnread := httptest.NewRecorder()
	server.router.ServeHTTP(rrUnread, reqUnread)
	if rrUnread.Code != http.StatusOK {
		t.Fatalf("unread status = %d", rrUnread.Code)
	}
	var unreadResp struct {
		Notifications []dto.Notification `json:"notifications"`
		Count         int                `json:"count"`
	}
	if err := json.Unmarshal(rrUnread.Body.Bytes(), &unreadResp); err != nil {
		t.Fatal(err)
	}
	if unreadResp.Count != 1 || unreadResp.Notifications[0].ID != resp1.ID {
		t.Fatalf("expected immediate cache refresh with %q, got %+v", resp1.ID, unreadResp)
	}

	// Equivalent request with "info" and trimmed spaces -> 200 OK deduplicated.
	dupPayload := `{"title":" Disk Health ","subject":"SMART","description":"Reallocated sectors","importance":"info","link":"/Main","if_unique":true}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(dupPayload))
	rr2 := httptest.NewRecorder()
	server.router.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("dup status = %d, want 200 (body=%s)", rr2.Code, rr2.Body.String())
	}
	var resp2 dto.NotificationCreateResponse
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.Created || !resp2.Deduplicated || resp2.ExistingID != resp1.ID {
		t.Fatalf("unexpected deduplicated response: %+v (want existing_id=%q)", resp2, resp1.ID)
	}

	// Trailing garbage JSON -> 400.
	reqTrail := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"A"}{"extra":1}`))
	rrTrail := httptest.NewRecorder()
	server.router.ServeHTTP(rrTrail, reqTrail)
	if rrTrail.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400", rrTrail.Code)
	}
}

func TestCreateNotification_IfUniqueConcurrentHTTP(t *testing.T) {
	server, unreadDir, _ := setupNotificationParityEnv(t)

	const workers = 16
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		created     int
		deduped     int
		createdID   string
		existingIDs []string
	)
	start := make(chan struct{})
	payload := `{"title":"UPS Battery","subject":"On Battery","description":"Power outage","importance":"alert","link":"/Settings/UPS","if_unique":true}`

	for range workers {
		wg.Go(func() {
			<-start
			req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			var res dto.NotificationCreateResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
				t.Errorf("unmarshal failed (status=%d body=%s): %v", rr.Code, rr.Body.String(), err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch rr.Code {
			case http.StatusCreated:
				created++
				createdID = res.ID
			case http.StatusOK:
				if res.Deduplicated {
					deduped++
					existingIDs = append(existingIDs, res.ExistingID)
				} else {
					t.Errorf("200 OK without deduplicated=true: %+v", res)
				}
			default:
				t.Errorf("unexpected status %d: %s", rr.Code, rr.Body.String())
			}
		})
	}
	close(start)
	wg.Wait()

	if created != 1 || deduped != workers-1 {
		t.Fatalf("created=%d deduped=%d, want 1 and %d", created, deduped, workers-1)
	}
	for _, id := range existingIDs {
		if id != createdID {
			t.Errorf("existing_id = %q, want %q", id, createdID)
		}
	}
	files, err := filepath.Glob(filepath.Join(unreadDir, "*.notify"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected 1 unread .notify file, got %d (err=%v)", len(files), err)
	}
}

func TestBulkArchiveUnarchiveAndPurgeEndpoints(t *testing.T) {
	server, unreadDir, archiveDir := setupNotificationParityEnv(t)

	writeRawNotify(t, unreadDir, "u_info.notify", "info", "Info", "S", "D", "/i", 1751500001)
	writeRawNotify(t, unreadDir, "u_normal.notify", "normal", "Normal", "S", "D", "/n", 1751500002)
	writeRawNotify(t, unreadDir, "u_warn.notify", "warning", "Warn", "S", "D", "/w", 1751500003)
	// Also write creation copy for u_warn in archive to verify unarchive/all skips it.
	writeRawNotify(t, archiveDir, "u_warn.notify", "warning", "Warn", "S", "D", "", 1751500003)

	// Invalid importance -> 400.
	for _, tc := range []struct {
		name string
		url  string
		body string
	}{
		{"invalid query", "/api/v1/notifications/archive/all?importance=bogus", ""},
		{"invalid body", "/api/v1/notifications/archive/all", `{"importance":"bogus"}`},
		{"conflict query vs body", "/api/v1/notifications/archive/all?importance=warning", `{"importance":"alert"}`},
		{"malformed json", "/api/v1/notifications/archive/all", `{bad`},
		{"unknown field", "/api/v1/notifications/archive/all", `{"unknown":true}`},
		{"unarchive conflict", "/api/v1/notifications/unarchive/all?importance=info", `{"importance":"warning"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
			}
		})
	}

	// Normalized query+body agreement (?importance=info + {"importance":"normal"}) -> 200 OK.
	reqArch := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/all?importance=info", strings.NewReader(`{"importance":"normal"}`))
	rrArch := httptest.NewRecorder()
	server.router.ServeHTTP(rrArch, reqArch)
	if rrArch.Code != http.StatusOK {
		t.Fatalf("archive/all status = %d, want 200 (body=%s)", rrArch.Code, rrArch.Body.String())
	}
	var archResp dto.NotificationBulkResponse
	if err := json.Unmarshal(rrArch.Body.Bytes(), &archResp); err != nil {
		t.Fatal(err)
	}
	if archResp.AffectedCount != 2 || archResp.SkippedCount != 0 || archResp.Message == "" {
		t.Fatalf("unexpected archive/all response: %+v", archResp)
	}
	if archResp.Overview.Unread.Total != 1 || archResp.Overview.Archive.Info != 2 {
		t.Errorf("unexpected overview after archive/all: %+v", archResp.Overview)
	}
	// Cache must reflect fresh counts immediately.
	if cached := server.GetNotificationsCache(); cached == nil || cached.Overview.Unread.Total != 1 {
		t.Fatalf("cache not refreshed after archive/all: %+v", cached)
	}

	// Unarchive/all (unfiltered): should unarchive u_info + u_normal (2), skip u_warn creation copy (1).
	reqUnarch := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/unarchive/all", nil)
	rrUnarch := httptest.NewRecorder()
	server.router.ServeHTTP(rrUnarch, reqUnarch)
	if rrUnarch.Code != http.StatusOK {
		t.Fatalf("unarchive/all status = %d, want 200 (body=%s)", rrUnarch.Code, rrUnarch.Body.String())
	}
	var unarchResp dto.NotificationBulkResponse
	if err := json.Unmarshal(rrUnarch.Body.Bytes(), &unarchResp); err != nil {
		t.Fatal(err)
	}
	if unarchResp.AffectedCount != 2 || unarchResp.SkippedCount != 1 {
		t.Fatalf("unexpected unarchive/all response: %+v", unarchResp)
	}
	warnBytes, err := os.ReadFile(filepath.Join(unreadDir, "u_warn.notify"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(warnBytes), `link="/w"`) {
		t.Errorf("u_warn.notify link was clobbered by creation copy: %q", string(warnBytes))
	}

	// Add non-.notify file to archive and purge DELETE /api/v1/notifications/archive.
	keepPath := filepath.Join(archiveDir, "readme.txt")
	if err := os.WriteFile(keepPath, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	reqPurge := httptest.NewRequest(http.MethodDelete, "/api/v1/notifications/archive", nil)
	rrPurge := httptest.NewRecorder()
	server.router.ServeHTTP(rrPurge, reqPurge)
	if rrPurge.Code != http.StatusOK {
		t.Fatalf("DELETE /notifications/archive status = %d, want 200 (body=%s)", rrPurge.Code, rrPurge.Body.String())
	}
	var purgeResp dto.NotificationBulkResponse
	if err := json.Unmarshal(rrPurge.Body.Bytes(), &purgeResp); err != nil {
		t.Fatal(err)
	}
	if purgeResp.AffectedCount != 1 || purgeResp.SkippedCount != 0 || purgeResp.Overview.Archive.Total != 0 {
		t.Fatalf("unexpected purge response: %+v", purgeResp)
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Errorf("non-.notify file removed during purge: %v", err)
	}
	if cached := server.GetNotificationsCache(); cached == nil || cached.Overview.Archive.Total != 0 {
		t.Fatalf("cache not refreshed after purge: %+v", cached)
	}
}

func TestBatchArchiveAndUnarchiveEndpoints(t *testing.T) {
	server, unreadDir, archiveDir := setupNotificationParityEnv(t)

	writeRawNotify(t, unreadDir, "a.notify", "info", "A", "S", "D", "/a", 1751500001)
	writeRawNotify(t, unreadDir, "b.notify", "warning", "B", "S", "D", "/b", 1751500002)

	// Fail-fast on any bad ID: zero mutations!
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/batch", strings.NewReader(`{"ids":["a.notify","../passwd.notify"]}`))
	rrBad := httptest.NewRecorder()
	server.router.ServeHTTP(rrBad, reqBad)
	if rrBad.Code != http.StatusBadRequest {
		t.Fatalf("bad batch status = %d, want 400", rrBad.Code)
	}
	if _, err := os.Stat(filepath.Join(unreadDir, "a.notify")); err != nil {
		t.Fatalf("a.notify should not have been archived on fail-fast batch error: %v", err)
	}

	// Empty ids -> 400.
	reqEmpty := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/batch", strings.NewReader(`{"ids":[]}`))
	rrEmpty := httptest.NewRecorder()
	server.router.ServeHTTP(rrEmpty, reqEmpty)
	if rrEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty batch status = %d, want 400", rrEmpty.Code)
	}

	// Valid batch archive with duplicate ID + missing ID.
	reqArch := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/batch", strings.NewReader(`{"ids":["a.notify","missing.notify","a.notify"]}`))
	rrArch := httptest.NewRecorder()
	server.router.ServeHTTP(rrArch, reqArch)
	if rrArch.Code != http.StatusOK {
		t.Fatalf("archive/batch status = %d, want 200 (body=%s)", rrArch.Code, rrArch.Body.String())
	}
	var archResp dto.NotificationBatchResponse
	if err := json.Unmarshal(rrArch.Body.Bytes(), &archResp); err != nil {
		t.Fatal(err)
	}
	if archResp.Succeeded != 1 || archResp.Failed != 1 || archResp.Skipped != 0 || len(archResp.Results) != 2 {
		t.Fatalf("unexpected archive/batch response: %+v", archResp)
	}
	if cached := server.GetNotificationsCache(); cached == nil || cached.Overview.Archive.Total != 1 || cached.Overview.Unread.Total != 1 {
		t.Fatalf("cache not refreshed after archive/batch: %+v", cached)
	}

	// Add creation copy for b.notify in archive to verify unarchive/batch skips it.
	writeRawNotify(t, archiveDir, "b.notify", "warning", "B", "S", "D", "", 1751500002)

	reqUnarch := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/unarchive/batch", strings.NewReader(`{"ids":["b.notify","a.notify","missing.notify"]}`))
	rrUnarch := httptest.NewRecorder()
	server.router.ServeHTTP(rrUnarch, reqUnarch)
	if rrUnarch.Code != http.StatusOK {
		t.Fatalf("unarchive/batch status = %d, want 200 (body=%s)", rrUnarch.Code, rrUnarch.Body.String())
	}
	var unarchResp dto.NotificationBatchResponse
	if err := json.Unmarshal(rrUnarch.Body.Bytes(), &unarchResp); err != nil {
		t.Fatal(err)
	}
	if unarchResp.Succeeded != 1 || unarchResp.Failed != 1 || unarchResp.Skipped != 1 {
		t.Fatalf("unexpected unarchive/batch response: %+v", unarchResp)
	}
	if cached := server.GetNotificationsCache(); cached == nil || cached.Overview.Unread.Total != 2 {
		t.Fatalf("cache not refreshed after unarchive/batch: %+v", cached)
	}
}

func TestSingleMutationsImmediatelyRefreshCache(t *testing.T) {
	server, unreadDir, _ := setupNotificationParityEnv(t)
	writeRawNotify(t, unreadDir, "single.notify", "warning", "Single", "S", "D", "/s", 1751500001)
	server.RefreshNotificationsCache()

	// Archive single.
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/single.notify/archive", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("archive status = %d", rr.Code)
	}
	if c := server.GetNotificationsCache(); c == nil || c.Overview.Unread.Total != 0 || c.Overview.Archive.Total != 1 {
		t.Fatalf("cache stale after single archive: %+v", c)
	}

	// Unarchive single is refused while an unread copy exists.
	writeRawNotify(t, unreadDir, "single.notify", "warning", "Single", "S", "D", "/s", 1751500001)
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/single.notify/unarchive", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("unarchive over unread copy status = %d, want 409", rr.Code)
	}
	if err := os.Remove(filepath.Join(unreadDir, "single.notify")); err != nil {
		t.Fatal(err)
	}

	// Unarchive single.
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/single.notify/unarchive", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("unarchive status = %d", rr.Code)
	}
	if c := server.GetNotificationsCache(); c == nil || c.Overview.Unread.Total != 1 || c.Overview.Archive.Total != 0 {
		t.Fatalf("cache stale after single unarchive: %+v", c)
	}

	// Delete single.
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/v1/notifications/single.notify", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("delete status = %d", rr.Code)
	}
	if c := server.GetNotificationsCache(); c == nil || c.Overview.Unread.Total != 0 || c.Overview.Archive.Total != 0 {
		t.Fatalf("cache stale after single delete: %+v", c)
	}
}

func TestWarningsAndAlertsEndpoint(t *testing.T) {
	server, unreadDir, archiveDir := setupNotificationParityEnv(t)

	// Nil cache returns empty non-null array.
	rrNil := httptest.NewRecorder()
	server.router.ServeHTTP(rrNil, httptest.NewRequest(http.MethodGet, "/api/v1/notifications/warnings-and-alerts", nil))
	if rrNil.Code != http.StatusOK {
		t.Fatalf("nil cache status = %d, want 200", rrNil.Code)
	}
	if bytes.Contains(rrNil.Body.Bytes(), []byte(`"notifications":null`)) {
		t.Fatalf("expected non-null notifications array, got %s", rrNil.Body.String())
	}

	// Populate unread + archive files and refresh cache.
	writeRawNotify(t, unreadDir, "info.notify", "info", "Info", "S", "D", "", 1751500050)
	writeRawNotify(t, unreadDir, "normal.notify", "normal", "Normal", "S", "D", "", 1751500050)
	writeRawNotify(t, archiveDir, "arch_alert.notify", "alert", "Old Alert", "S", "D", "", 1751500060)
	writeRawNotify(t, unreadDir, "warn_old.notify", "warning", "Disk Temp", "Hot", "55C", "/Main", 1751500010)
	writeRawNotify(t, unreadDir, "warn_new.notify", "warning", " Disk Temp ", "Hot", "55C", "/Main", 1751500030)
	writeRawNotify(t, unreadDir, "alert_mid.notify", "alert", "Disk Fail", "SMART", "Errors", "/Main", 1751500020)
	server.RefreshNotificationsCache()

	// Invalid ?limit= values -> 400.
	for _, bad := range []string{"0", "-1", "201", "abc", ""} {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/notifications/warnings-and-alerts?limit="+bad, nil))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("limit=%q status = %d, want 400", bad, rr.Code)
		}
	}

	// Valid request with limit=1.
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/notifications/warnings-and-alerts?limit=1", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	var resp dto.WarningsAndAlertsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 1 || resp.TotalUnique != 2 || len(resp.Notifications) != 1 || resp.Notifications[0].ID != "warn_new.notify" {
		t.Fatalf("unexpected warnings-and-alerts response: %+v", resp)
	}
}

func TestNotificationWriteEndpoints_ObeyADR0005WriteLock(t *testing.T) {
	tmpDir := t.TempDir()
	unreadDir := filepath.Join(tmpDir, "unread")
	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(unreadDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	restore := controllers.SetNotificationDirsForTest(unreadDir, archiveDir)
	t.Cleanup(restore)

	writeRawNotify(t, unreadDir, "u1.notify", "warning", "W", "S", "D", "", 1751500001)
	writeRawNotify(t, archiveDir, "a1.notify", "info", "I", "S", "D", "", 1751500002)

	// No APIToken and AllowUnauthenticatedWrites=false => WritesLocked() == true.
	ctx := &domain.Context{
		Hub: domain.NewEventBus(10),
		Config: domain.Config{
			Port:                       8043,
			AllowUnauthenticatedWrites: false,
		},
	}
	server := NewServer(ctx)
	server.RefreshNotificationsCache()

	writeRequests := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/notifications", `{"title":"Blocked","importance":"info"}`},
		{http.MethodPost, "/api/v1/notifications/archive/all", ``},
		{http.MethodPost, "/api/v1/notifications/unarchive/all", ``},
		{http.MethodPost, "/api/v1/notifications/archive/batch", `{"ids":["u1.notify"]}`},
		{http.MethodPost, "/api/v1/notifications/unarchive/batch", `{"ids":["a1.notify"]}`},
		{http.MethodDelete, "/api/v1/notifications/archive", ``},
		{http.MethodPost, "/api/v1/notifications/u1.notify/archive", ``},
		{http.MethodPost, "/api/v1/notifications/a1.notify/unarchive", ``},
		{http.MethodDelete, "/api/v1/notifications/u1.notify", ``},
	}

	for _, tc := range writeRequests {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rr.Code != http.StatusForbidden {
			t.Errorf("%s %s under write lock: status = %d, want 403", tc.method, tc.path, rr.Code)
		}
	}

	// Read routes remain accessible.
	for _, path := range []string{"/api/v1/notifications", "/api/v1/notifications/warnings-and-alerts"} {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Errorf("GET %s under write lock: status = %d, want 200", path, rr.Code)
		}
	}
}

func TestCreateNotification_StrictJSONAndNullByteRejection(t *testing.T) {
	server, _, _ := setupNotificationParityEnv(t)

	// Unknown JSON field (e.g. camelCase ifUnique instead of if_unique) -> 400 Bad Request.
	reqUnknown := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"x","ifUnique":true}`))
	rrUnknown := httptest.NewRecorder()
	server.router.ServeHTTP(rrUnknown, reqUnknown)
	if rrUnknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400 (body=%s)", rrUnknown.Code, rrUnknown.Body.String())
	}

	// Null byte in field -> 400 Bad Request.
	reqNull := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"title":"Test","description":"bad\u0000desc","importance":"info"}`))
	rrNull := httptest.NewRecorder()
	server.router.ServeHTTP(rrNull, reqNull)
	if rrNull.Code != http.StatusBadRequest {
		t.Fatalf("null byte status = %d, want 400 (body=%s)", rrNull.Code, rrNull.Body.String())
	}
}

func TestSingleNotificationMutations_InvalidIDReturns400(t *testing.T) {
	server, _, _ := setupNotificationParityEnv(t)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/notifications/missing-ext/archive"},
		{http.MethodPost, "/api/v1/notifications/missing-ext/unarchive"},
		{http.MethodDelete, "/api/v1/notifications/missing-ext"},
		{http.MethodPost, "/api/v1/notifications/.notify/archive"},
		{http.MethodPost, "/api/v1/notifications/.notify/unarchive"},
		{http.MethodDelete, "/api/v1/notifications/.notify"},
	}
	for _, tc := range cases {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s %s status = %d, want 400 (body=%s)", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}
}

func TestArchiveAllNotifications_MissingUnreadDirReturns200(t *testing.T) {
	tmpDir := t.TempDir()
	missingUnread := filepath.Join(tmpDir, "does-not-exist")
	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	restore := controllers.SetNotificationDirsForTest(missingUnread, archiveDir)
	t.Cleanup(restore)

	server, _ := setupTestServer()
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/all", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	var resp dto.NotificationBulkResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AffectedCount != 0 || resp.SkippedCount != 0 {
		t.Errorf("unexpected counts: %+v", resp)
	}
}

func TestRefreshNotificationsCache_PublishesToHubAndGuardsStaleOverwrite(t *testing.T) {
	server, _, _ := setupNotificationParityEnv(t)
	if server.ctx.Hub == nil {
		server.ctx.Hub = domain.NewEventBus(16)
	}

	sub := server.ctx.Hub.Sub(constants.TopicNotificationsUpdate.Name)
	defer server.ctx.Hub.Unsub(sub)

	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)
	t3 := t2.Add(5 * time.Second)

	newer := &dto.NotificationList{
		Overview:      dto.NotificationOverview{Unread: dto.NotificationCounts{Alert: 1, Total: 1}},
		Notifications: []dto.Notification{{ID: "new.notify", Type: "unread", Importance: "alert"}},
		Timestamp:     t2,
	}
	stale := &dto.NotificationList{
		Overview:      dto.NotificationOverview{Unread: dto.NotificationCounts{Info: 1, Total: 1}},
		Notifications: []dto.Notification{{ID: "old.notify", Type: "unread", Importance: "info"}},
		Timestamp:     t1,
	}
	newest := &dto.NotificationList{
		Overview:      dto.NotificationOverview{Unread: dto.NotificationCounts{Warning: 1, Total: 1}},
		Notifications: []dto.Notification{{ID: "newest.notify", Type: "unread", Importance: "warning"}},
		Timestamp:     t3,
	}

	// Installing a precomputed snapshot stores it immediately without re-scanning disk
	// and publishes it to TopicNotificationsUpdate for WebSocket consumers.
	got := server.RefreshNotificationsCache(newer)
	if got != newer || server.GetNotificationsCache() != newer {
		t.Fatalf("expected RefreshNotificationsCache to install provided snapshot pointer directly")
	}
	select {
	case msg := <-sub:
		published, ok := msg.(*dto.NotificationList)
		if !ok || published != newer {
			t.Fatalf("unexpected Hub event: %#v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("expected RefreshNotificationsCache to publish to TopicNotificationsUpdate")
	}

	// A stale pre-mutation collector snapshot must NOT overwrite the newer cached snapshot.
	if stored := server.StoreNotificationsCache(stale); stored {
		t.Fatal("expected stale snapshot to be rejected")
	}
	if cur := server.GetNotificationsCache(); cur != newer {
		t.Fatalf("stale snapshot overwrote cache: got %+v, want %+v", cur, newer)
	}

	// A strictly newer collector snapshot MUST replace the cached snapshot.
	if stored := server.StoreNotificationsCache(newest); !stored {
		t.Fatal("expected newer snapshot to be stored")
	}
	if cur := server.GetNotificationsCache(); cur != newest {
		t.Fatalf("newer snapshot not stored: got %+v, want %+v", cur, newest)
	}

	// Nil and identical-pointer stores return false without overwriting.
	if server.StoreNotificationsCache(nil) {
		t.Fatal("expected StoreNotificationsCache(nil) to return false")
	}
	if server.StoreNotificationsCache(newest) {
		t.Fatal("expected StoreNotificationsCache(same pointer) to return false")
	}
}

func TestCreateNotification_OversizedContentReturns400AndWritesNothing(t *testing.T) {
	server, unreadDir, archiveDir := setupNotificationParityEnv(t)

	body := fmt.Sprintf(`{"title":"Big Alert","subject":"Sub","description":%q,"importance":"alert","link":"/Main"}`,
		strings.Repeat("X", collectors.MaxNotificationFileSize))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("oversized notification status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}

	for _, dir := range []string{unreadDir, archiveDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		if len(entries) != 0 {
			t.Errorf("expected 0 files in %s after 400 rejection, got %d", dir, len(entries))
		}
	}
}

func TestNotificationEvents_StaleDroppedFromCacheAndWebSocketBroadcast(t *testing.T) {
	ctx := &domain.Context{
		Hub: domain.NewEventBus(64),
		Config: domain.Config{
			Port:                       8043,
			AllowUnauthenticatedWrites: true,
		},
	}
	server := NewServer(ctx)
	server.StartSubscriptions()
	t.Cleanup(server.Stop)
	<-server.Ready()

	client := &WSClient{
		hub:  server.wsHub,
		send: make(chan dto.WSEvent, 32),
	}
	server.wsHub.register <- client
	t.Cleanup(func() { server.wsHub.unregister <- client })

	// Wait until client is registered in WSHub.
	deadline := time.Now().Add(time.Second)
	for server.wsHub.ClientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if server.wsHub.ClientCount() == 0 {
		t.Fatal("WSClient did not register in time")
	}

	t1 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)
	t3 := t2.Add(5 * time.Second)

	newer := &dto.NotificationList{
		Notifications: []dto.Notification{{ID: "newer.notify", Type: "unread", Importance: "alert"}},
		Timestamp:     t2,
	}
	stale := &dto.NotificationList{
		Notifications: []dto.Notification{{ID: "stale.notify", Type: "unread", Importance: "info"}},
		Timestamp:     t1,
	}
	newest := &dto.NotificationList{
		Notifications: []dto.Notification{{ID: "newest.notify", Type: "unread", Importance: "warning"}},
		Timestamp:     t3,
	}

	// 1. Install newer via RefreshNotificationsCache -> WS client receives newer.
	server.RefreshNotificationsCache(newer)
	select {
	case ev := <-client.send:
		got, ok := ev.Data.(*dto.NotificationList)
		if !ok || got != newer {
			t.Fatalf("first WS event = %#v, want newer", ev.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for newer WS broadcast")
	}

	// 2. Publish stale directly to Hub (simulating an in-flight collector scan).
	// It MUST NOT overwrite the cache AND MUST NOT be broadcast to WS clients.
	domain.Publish(ctx.Hub, constants.TopicNotificationsUpdate, stale)

	// 3. Publish newest directly to Hub -> the very next WS event MUST be newest (stale dropped).
	domain.Publish(ctx.Hub, constants.TopicNotificationsUpdate, newest)
	select {
	case ev := <-client.send:
		got, ok := ev.Data.(*dto.NotificationList)
		if !ok || got != newest {
			t.Fatalf("second WS event = %#v, want newest (stale should have been dropped)", ev.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for newest WS broadcast")
	}

	// Wait briefly for subscribeToEvents to catch up and confirm cache holds newest.
	deadline = time.Now().Add(time.Second)
	for server.GetNotificationsCache() != newest && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if cur := server.GetNotificationsCache(); cur != newest {
		t.Fatalf("cache = %+v, want newest", cur)
	}

	// Direct unit checks on acceptNotificationBroadcast edge cases.
	var lastTS time.Time
	if server.acceptNotificationBroadcast(nil, &lastTS) {
		t.Error("expected acceptNotificationBroadcast(nil) to return false")
	}
	lastTS = t3
	// Even with empty cache, strictly older than lastTS is rejected.
	emptyServer, _ := setupTestServer()
	if emptyServer.acceptNotificationBroadcast(stale, &lastTS) {
		t.Error("expected acceptNotificationBroadcast(stale < lastTS) to return false")
	}
}

func TestRefreshNotificationsCache_ConcurrentOrderingPreservesMonotonicity(t *testing.T) {
	ctx := &domain.Context{
		Hub: domain.NewEventBus(128),
		Config: domain.Config{
			Port:                       8043,
			AllowUnauthenticatedWrites: true,
		},
	}
	server := NewServer(ctx)
	hubSub := ctx.Hub.Sub(constants.TopicNotificationsUpdate.Name)
	defer ctx.Hub.Unsub(hubSub)

	const count = 32
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	snapshots := make([]*dto.NotificationList, count)
	for i := range count {
		snapshots[i] = &dto.NotificationList{
			Notifications: []dto.Notification{{ID: fmt.Sprintf("n%d.notify", i), Type: "unread", Importance: "info"}},
			Timestamp:     base.Add(time.Duration(i) * time.Second),
		}
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range count {
		// Interleave arrival order so older and newer snapshots race concurrently.
		idx := (i * 7) % count
		snap := snapshots[idx]
		wg.Go(func() {
			<-start
			server.RefreshNotificationsCache(snap)
		})
	}
	close(start)
	wg.Wait()

	// Cache MUST hold the snapshot with the maximum timestamp.
	maxSnap := snapshots[count-1]
	if cur := server.GetNotificationsCache(); cur != maxSnap {
		t.Fatalf("final cache timestamp = %v, want max %v", cur.Timestamp, maxSnap.Timestamp)
	}

	// Every published Hub event MUST be strictly monotonically non-decreasing in timestamp,
	// ending at maxSnap.
	var (
		prevTS  time.Time
		lastMsg *dto.NotificationList
		seen    int
	)
	for {
		select {
		case raw := <-hubSub:
			ev, ok := raw.(*dto.NotificationList)
			if !ok {
				t.Fatalf("unexpected hub payload type %T", raw)
			}
			if !prevTS.IsZero() && ev.Timestamp.Before(prevTS) {
				t.Fatalf("out-of-order Hub publish detected: %v followed %v", ev.Timestamp, prevTS)
			}
			prevTS = ev.Timestamp
			lastMsg = ev
			seen++
		default:
			goto done
		}
	}
done:
	if seen == 0 {
		t.Fatal("expected at least one Hub notification publish")
	}
	if lastMsg != maxSnap {
		t.Fatalf("last published snapshot = %v, want max %v", lastMsg.Timestamp, maxSnap.Timestamp)
	}
}

func TestNotificationHandlers_ErrorAndEdgePaths(t *testing.T) {
	server, unreadDir, _ := setupNotificationParityEnv(t)

	// 1. Warnings-and-alerts with zero Timestamp on cached NotificationList fills in non-zero Timestamp.
	server.notificationsCache.Store(&dto.NotificationList{
		Notifications: []dto.Notification{
			{ID: "w1.notify", Type: "unread", Importance: "warning", Title: "W1"},
		},
	})
	rrZeroTS := httptest.NewRecorder()
	server.router.ServeHTTP(rrZeroTS, httptest.NewRequest(http.MethodGet, "/api/v1/notifications/warnings-and-alerts", nil))
	if rrZeroTS.Code != http.StatusOK {
		t.Fatalf("warnings-and-alerts zero-ts status = %d, want 200", rrZeroTS.Code)
	}
	var waResp dto.WarningsAndAlertsResponse
	if err := json.Unmarshal(rrZeroTS.Body.Bytes(), &waResp); err != nil {
		t.Fatal(err)
	}
	if waResp.Timestamp.IsZero() || waResp.Count != 1 {
		t.Fatalf("unexpected warnings-and-alerts zero-ts response: %+v", waResp)
	}

	// 2. parseOptionalBulkImportance: trailing JSON -> 400, oversized body -> 413, read error -> 400.
	rrTrail := httptest.NewRecorder()
	server.router.ServeHTTP(rrTrail, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/all", strings.NewReader(`{"importance":"info"}{"extra":1}`)))
	if rrTrail.Code != http.StatusBadRequest {
		t.Errorf("bulk trailing JSON status = %d, want 400", rrTrail.Code)
	}

	oversizedBody := `{"importance":"` + strings.Repeat("a", int(maxStrictJSONBodyBytes)+64) + `"}`
	rrBig := httptest.NewRecorder()
	reqBig := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/all", strings.NewReader(oversizedBody))
	server.handleArchiveAllNotifications(rrBig, reqBig)
	if rrBig.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("bulk oversized body status = %d, want 413 (body=%s)", rrBig.Code, rrBig.Body.String())
	}

	rrReadErr := httptest.NewRecorder()
	reqReadErr := httptest.NewRequest(http.MethodPost, "/api/v1/notifications/archive/all", iotest.ErrReader(errors.New("boom")))
	server.handleArchiveAllNotifications(rrReadErr, reqReadErr)
	if rrReadErr.Code != http.StatusBadRequest {
		t.Errorf("bulk read error status = %d, want 400", rrReadErr.Code)
	}

	// 3. Batch archive/unarchive invalid JSON -> 400, invalid ID on unarchive -> 400.
	for _, path := range []string{"/api/v1/notifications/archive/batch", "/api/v1/notifications/unarchive/batch"} {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{invalid`)))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s invalid JSON status = %d, want 400", path, rr.Code)
		}
	}
	rrBadUnarch := httptest.NewRecorder()
	server.router.ServeHTTP(rrBadUnarch, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/unarchive/batch", strings.NewReader(`{"ids":["../evil.notify"]}`)))
	if rrBadUnarch.Code != http.StatusBadRequest {
		t.Errorf("unarchive/batch invalid ID status = %d, want 400", rrBadUnarch.Code)
	}

	// 4. Internal server errors (500) when notification dirs are invalid (regular files).
	tmpDir := t.TempDir()
	archiveAsFile := filepath.Join(tmpDir, "archive-file")
	if err := os.WriteFile(archiveAsFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	restoreBrokenArchive := controllers.SetNotificationDirsForTest(unreadDir, archiveAsFile)
	defer restoreBrokenArchive()

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/notifications/archive/all", ""},
		{http.MethodPost, "/api/v1/notifications/unarchive/all", ""},
		{http.MethodPost, "/api/v1/notifications/archive/batch", `{"ids":["a.notify"]}`},
		{http.MethodDelete, "/api/v1/notifications/archive", ""},
	} {
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if rr.Code != http.StatusInternalServerError {
			t.Errorf("%s %s with broken archive dir: status = %d, want 500 (body=%s)", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}

	unreadAsFile := filepath.Join(tmpDir, "unread-file")
	if err := os.WriteFile(unreadAsFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	restoreBrokenUnread := controllers.SetNotificationDirsForTest(unreadAsFile, tmpDir)
	defer restoreBrokenUnread()

	rrUnarchBatch500 := httptest.NewRecorder()
	server.router.ServeHTTP(rrUnarchBatch500, httptest.NewRequest(http.MethodPost, "/api/v1/notifications/unarchive/batch", strings.NewReader(`{"ids":["a.notify"]}`)))
	if rrUnarchBatch500.Code != http.StatusInternalServerError {
		t.Errorf("unarchive/batch with broken unread dir: status = %d, want 500 (body=%s)", rrUnarchBatch500.Code, rrUnarchBatch500.Body.String())
	}
}
