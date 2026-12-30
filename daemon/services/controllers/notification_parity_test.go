package controllers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

func TestCreateNotificationWithOptions_IfUniqueDeduplication(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	first, err := CreateNotificationWithOptions("Disk Temp", "High Temp", "Disk 1 reached 55C", "info", "/Main", true)
	if err != nil {
		t.Fatalf("first CreateNotificationWithOptions failed: %v", err)
	}
	if !first.Created || first.Deduplicated || first.ID == "" {
		t.Fatalf("unexpected first result: %+v", first)
	}

	// Exact duplicate suppressed.
	dup, err := CreateNotificationWithOptions("Disk Temp", "High Temp", "Disk 1 reached 55C", "info", "/Main", true)
	if err != nil {
		t.Fatalf("duplicate CreateNotificationWithOptions failed: %v", err)
	}
	if dup.Created || !dup.Deduplicated || dup.ExistingID != first.ID {
		t.Fatalf("expected deduplicated against %q, got %+v", first.ID, dup)
	}

	// "normal" <-> "info" + surrounding whitespace still deduplicates.
	normDup, err := CreateNotificationWithOptions("  Disk Temp  ", " High Temp ", " Disk 1 reached 55C ", "normal", " /Main ", true)
	if err != nil {
		t.Fatalf("normalized duplicate CreateNotificationWithOptions failed: %v", err)
	}
	if normDup.Created || !normDup.Deduplicated || normDup.ExistingID != first.ID {
		t.Fatalf("expected normalized duplicate against %q, got %+v", first.ID, normDup)
	}

	// Changing any of the 5 fields creates a distinct notification (without overwriting same-second filename).
	diffLink, err := CreateNotificationWithOptions("Disk Temp", "High Temp", "Disk 1 reached 55C", "info", "/Dashboard", true)
	if err != nil {
		t.Fatalf("different link CreateNotificationWithOptions failed: %v", err)
	}
	if !diffLink.Created || diffLink.ID == "" || diffLink.ID == first.ID {
		t.Fatalf("expected new distinct notification, got %+v (first=%q)", diffLink, first.ID)
	}

	unreadFiles, err := filepath.Glob(filepath.Join(notificationsDir, "*.notify"))
	if err != nil {
		t.Fatal(err)
	}
	if len(unreadFiles) != 2 {
		t.Fatalf("expected 2 unread files on disk, got %d (%v)", len(unreadFiles), unreadFiles)
	}

	// Archiving the first notification allows re-creating it with if_unique=true.
	if err := ArchiveNotification(first.ID); err != nil {
		t.Fatalf("ArchiveNotification failed: %v", err)
	}
	recreated, err := CreateNotificationWithOptions("Disk Temp", "High Temp", "Disk 1 reached 55C", "info", "/Main", true)
	if err != nil {
		t.Fatalf("recreated CreateNotificationWithOptions failed: %v", err)
	}
	if !recreated.Created || recreated.Deduplicated {
		t.Fatalf("expected re-creation after archiving, got %+v", recreated)
	}
}

func TestCreateNotificationWithOptions_IfUniqueConcurrent(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	const workers = 20
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		created    int
		deduped    int
		createdID  string
		existingID []string
		errs       []error
	)

	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			res, err := CreateNotificationWithOptions("Parity Check", "Started", "Monthly check", "warning", "/Main", true)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			if res.Created {
				created++
				createdID = res.ID
			} else if res.Deduplicated {
				deduped++
				existingID = append(existingID, res.ExistingID)
			}
		})
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("unexpected errors in concurrent if_unique: %v", errs)
	}
	if created != 1 {
		t.Fatalf("created = %d, want 1", created)
	}
	if deduped != workers-1 {
		t.Fatalf("deduped = %d, want %d", deduped, workers-1)
	}
	for _, id := range existingID {
		if id != createdID {
			t.Errorf("existing_id = %q, want %q", id, createdID)
		}
	}
	unreadFiles, err := os.ReadDir(notificationsDir)
	if err != nil {
		t.Fatal(err)
	}
	notifyCount := 0
	for _, e := range unreadFiles {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".notify" {
			notifyCount++
		}
	}
	if notifyCount != 1 {
		t.Fatalf("expected 1 unread .notify file on disk, got %d", notifyCount)
	}
}

func TestCreateNotificationWithOptions_ValidationErrors(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	if _, err := CreateNotificationWithOptions("Test", "Sub", "Desc", "bogus", "", false); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Errorf("invalid importance: err = %v, want ErrInvalidNotificationInput", err)
	}
	if _, err := CreateNotificationWithOptions("???", "Sub", "Desc", "info", "", false); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Errorf("unsanitizable title: err = %v, want ErrInvalidNotificationInput", err)
	}
}

func writeTestNotifyFile(t *testing.T, dir, name, importance, title, subject, desc, link string, epoch int64) {
	t.Helper()
	content := "timestamp=" + formatInt64(epoch) + "\n" +
		"event=" + iniQuote(title) + "\n" +
		"subject=" + iniQuote(subject) + "\n" +
		"description=" + iniQuote(desc) + "\n" +
		"importance=" + iniQuote(importance) + "\n"
	if link != "" {
		content += "link=" + iniQuote(link) + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", name, err)
	}
}

func formatInt64(v int64) string {
	return strconv.FormatInt(v, 10)
}

func TestArchiveAllNotificationsFiltered(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	writeTestNotifyFile(t, notificationsDir, "u_info.notify", "info", "Info", "S", "D", "", 1751500001)
	writeTestNotifyFile(t, notificationsDir, "u_normal.notify", "normal", "Normal", "S", "D", "", 1751500002)
	writeTestNotifyFile(t, notificationsDir, "u_warn.notify", "warning", "Warn", "S", "D", "", 1751500003)
	writeTestNotifyFile(t, notificationsDir, "u_alert.notify", "alert", "Alert", "S", "D", "", 1751500004)

	if _, err := ArchiveAllNotificationsFiltered("invalid"); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("invalid importance: err = %v, want ErrInvalidNotificationInput", err)
	}

	res, err := ArchiveAllNotificationsFiltered("info")
	if err != nil {
		t.Fatalf("ArchiveAllNotificationsFiltered(info) failed: %v", err)
	}
	if res.AffectedCount != 2 || res.SkippedCount != 0 {
		t.Fatalf("counts = (%d, %d), want (2, 0)", res.AffectedCount, res.SkippedCount)
	}
	if res.Overview.Unread.Info != 0 || res.Overview.Unread.Warning != 1 || res.Overview.Unread.Alert != 1 || res.Overview.Unread.Total != 2 {
		t.Errorf("unexpected unread overview: %+v", res.Overview.Unread)
	}
	if res.Overview.Archive.Info != 2 || res.Overview.Archive.Total != 2 {
		t.Errorf("unexpected archive overview: %+v", res.Overview.Archive)
	}
}

func TestUnarchiveAllNotificationsFiltered_ProtectsUnreadCreationCopies(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	// Create a live unread notification (which also writes a creation copy in archive without link).
	live, err := CreateNotificationWithOptions("Live Notice", "Sub", "Desc", "normal", "/Settings/Live", false)
	if err != nil {
		t.Fatalf("CreateNotificationWithOptions failed: %v", err)
	}

	// Add two truly archived notifications (one info, one warning).
	writeTestNotifyFile(t, notificationsArchiveDir, "arch_info.notify", "info", "Old Info", "S", "D", "", 1751500010)
	writeTestNotifyFile(t, notificationsArchiveDir, "arch_warn.notify", "warning", "Old Warn", "S", "D", "", 1751500020)

	if _, err := UnarchiveAllNotificationsFiltered("bogus"); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("invalid importance: err = %v, want ErrInvalidNotificationInput", err)
	}

	// Filter by "info": should unarchive arch_info.notify, skip live.ID (creation copy), and ignore arch_warn.notify.
	res, err := UnarchiveAllNotificationsFiltered("info")
	if err != nil {
		t.Fatalf("UnarchiveAllNotificationsFiltered(info) failed: %v", err)
	}
	if res.AffectedCount != 1 || res.SkippedCount != 1 {
		t.Fatalf("counts = (%d, %d), want (1, 1)", res.AffectedCount, res.SkippedCount)
	}
	if want := "Processed 1 notification(s), skipped 1"; res.Message != want {
		t.Errorf("message = %q, want %q", res.Message, want)
	}

	// Live unread file MUST still contain its link metadata (not overwritten by creation copy).
	unreadBytes, err := os.ReadFile(filepath.Join(notificationsDir, live.ID))
	if err != nil {
		t.Fatalf("failed to read live unread file: %v", err)
	}
	if !strings.Contains(string(unreadBytes), `link="/Settings/Live"`) {
		t.Errorf("live unread file lost link metadata: %q", string(unreadBytes))
	}

	// arch_info.notify should now be in unread, and arch_warn.notify still in archive.
	if _, err := os.Stat(filepath.Join(notificationsDir, "arch_info.notify")); err != nil {
		t.Errorf("expected arch_info.notify in unread: %v", err)
	}
	if _, err := os.Stat(filepath.Join(notificationsArchiveDir, "arch_warn.notify")); err != nil {
		t.Errorf("expected arch_warn.notify to remain in archive: %v", err)
	}
}

func TestPurgeArchivedNotifications_PreservesDirAndNonNotifyFiles(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	writeTestNotifyFile(t, notificationsDir, "keep_unread.notify", "warning", "Unread", "S", "D", "", 1751500001)
	writeTestNotifyFile(t, notificationsArchiveDir, "arch1.notify", "info", "A1", "S", "D", "", 1751500002)
	writeTestNotifyFile(t, notificationsArchiveDir, "arch2.notify", "alert", "A2", "S", "D", "", 1751500003)

	keepFile := filepath.Join(notificationsArchiveDir, "notes.txt")
	if err := os.WriteFile(keepFile, []byte("keep me"), 0644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(notificationsArchiveDir, "nested.notify")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}

	res, err := PurgeArchivedNotifications()
	if err != nil {
		t.Fatalf("PurgeArchivedNotifications failed: %v", err)
	}
	if res.AffectedCount != 2 || res.SkippedCount != 0 {
		t.Fatalf("counts = (%d, %d), want (2, 0)", res.AffectedCount, res.SkippedCount)
	}
	if res.Overview.Archive.Total != 0 || res.Overview.Unread.Total != 1 {
		t.Errorf("unexpected overview after purge: %+v", res.Overview)
	}

	// Archive directory, non-.notify file, subdirectory, and unread notification MUST remain.
	for _, p := range []string{notificationsArchiveDir, keepFile, subDir, filepath.Join(notificationsDir, "keep_unread.notify")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to be preserved: %v", p, err)
		}
	}
	for _, removed := range []string{"arch1.notify", "arch2.notify"} {
		if _, err := os.Stat(filepath.Join(notificationsArchiveDir, removed)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, stat err = %v", removed, err)
		}
	}
}

func TestArchiveNotificationsBatch_FailFastAndContinueOnError(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	writeTestNotifyFile(t, notificationsDir, "a.notify", "warning", "A", "S", "D", "", 1751500001)
	writeTestNotifyFile(t, notificationsDir, "b.notify", "alert", "B", "S", "D", "", 1751500002)

	// Empty list rejected.
	if _, err := ArchiveNotificationsBatch(nil); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("empty ids: err = %v, want ErrInvalidNotificationInput", err)
	}

	// Oversized list (>200) rejected.
	tooMany := make([]string, MaxNotificationBatchSize+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("n%d.notify", i)
	}
	if _, err := ArchiveNotificationsBatch(tooMany); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("oversized ids: err = %v, want ErrInvalidNotificationInput", err)
	}

	// Fail-fast: bad ID after valid ID must abort BEFORE mutating a.notify.
	for _, badID := range []string{"../escape.notify", "sub/a.notify", "noext", ".notify", "", "bad\x00.notify"} {
		if _, err := ArchiveNotificationsBatch([]string{"a.notify", badID}); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Fatalf("badID=%q: err = %v, want ErrInvalidNotificationInput", badID, err)
		}
		if _, err := os.Stat(filepath.Join(notificationsDir, "a.notify")); err != nil {
			t.Fatalf("a.notify was mutated despite invalid batch ID %q: %v", badID, err)
		}
	}

	// Deduplication preserving order + continue-on-error.
	res, err := ArchiveNotificationsBatch([]string{"a.notify", "missing.notify", "a.notify", "b.notify"})
	if err != nil {
		t.Fatalf("ArchiveNotificationsBatch failed: %v", err)
	}
	if res.Succeeded != 2 || res.Failed != 1 || res.Skipped != 0 {
		t.Fatalf("counts = (%d, %d, %d), want (2, 1, 0)", res.Succeeded, res.Failed, res.Skipped)
	}
	if len(res.Results) != 3 {
		t.Fatalf("len(Results) = %d, want 3 (deduplicated)", len(res.Results))
	}
	if res.Results[0].ID != "a.notify" || res.Results[0].Status != "succeeded" {
		t.Errorf("result[0] = %+v", res.Results[0])
	}
	if res.Results[1].ID != "missing.notify" || res.Results[1].Status != "failed" || res.Results[1].Message == "" {
		t.Errorf("result[1] = %+v", res.Results[1])
	}
	if res.Results[2].ID != "b.notify" || res.Results[2].Status != "succeeded" {
		t.Errorf("result[2] = %+v", res.Results[2])
	}
	if res.Overview.Unread.Total != 0 || res.Overview.Archive.Total != 2 {
		t.Errorf("unexpected overview: %+v", res.Overview)
	}
}

func TestUnarchiveNotificationsBatch_FailFastAndCreationCopyProtection(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	live, err := CreateNotificationWithOptions("Live Alert", "Sub", "Desc", "alert", "/Main/Live", false)
	if err != nil {
		t.Fatalf("CreateNotificationWithOptions failed: %v", err)
	}
	writeTestNotifyFile(t, notificationsArchiveDir, "arch_only.notify", "warning", "Arch", "S", "D", "", 1751500010)

	// Fail-fast before any mutation.
	if _, err := UnarchiveNotificationsBatch([]string{"arch_only.notify", "../bad.notify"}); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("expected ErrInvalidNotificationInput, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(notificationsArchiveDir, "arch_only.notify")); err != nil {
		t.Fatalf("arch_only.notify was mutated despite bad ID: %v", err)
	}

	res, err := UnarchiveNotificationsBatch([]string{live.ID, "arch_only.notify", "missing.notify", "arch_only.notify"})
	if err != nil {
		t.Fatalf("UnarchiveNotificationsBatch failed: %v", err)
	}
	if res.Succeeded != 1 || res.Failed != 1 || res.Skipped != 1 {
		t.Fatalf("counts = (%d, %d, %d), want (1, 1, 1)", res.Succeeded, res.Failed, res.Skipped)
	}
	if len(res.Results) != 3 {
		t.Fatalf("len(Results) = %d, want 3", len(res.Results))
	}
	if res.Results[0].ID != live.ID || res.Results[0].Status != "skipped" {
		t.Errorf("result[0] = %+v", res.Results[0])
	}
	if res.Results[1].ID != "arch_only.notify" || res.Results[1].Status != "succeeded" {
		t.Errorf("result[1] = %+v", res.Results[1])
	}
	if res.Results[2].ID != "missing.notify" || res.Results[2].Status != "failed" {
		t.Errorf("result[2] = %+v", res.Results[2])
	}

	// Live unread file link metadata MUST be intact.
	unreadBytes, err := os.ReadFile(filepath.Join(notificationsDir, live.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unreadBytes), `link="/Main/Live"`) {
		t.Errorf("live unread file overwritten: %q", string(unreadBytes))
	}
}

func TestFilterWarningsAndAlerts_DeduplicatesNewestFirstAndLimits(t *testing.T) {
	t1 := time.Unix(1751500001, 0).UTC()
	t2 := time.Unix(1751500002, 0).UTC()
	t3 := time.Unix(1751500003, 0).UTC()
	t4 := time.Unix(1751500004, 0).UTC()

	input := []dto.Notification{
		{ID: "info.notify", Type: "unread", Importance: "info", Title: "Info", Timestamp: t4},
		{ID: "normal.notify", Type: "unread", Importance: "normal", Title: "Normal", Timestamp: t4},
		{ID: "archived_alert.notify", Type: "archive", Importance: "alert", Title: "Old Alert", Timestamp: t4},
		{ID: "warn_older.notify", Type: "unread", Importance: "warning", Title: "Disk Temp", Subject: "Hot", Description: "55C", Link: "/Main", Timestamp: t1},
		{ID: "warn_newer.notify", Type: "unread", Importance: "warning", Title: " Disk Temp ", Subject: "Hot", Description: "55C", Link: "/Main", Timestamp: t3},
		{ID: "alert_mid.notify", Type: "unread", Importance: "alert", Title: "Disk Fail", Subject: "SMART", Description: "Errors", Link: "/Main", Timestamp: t2},
	}

	got, totalUnique := FilterWarningsAndAlerts(input, 50)
	if totalUnique != 2 || len(got) != 2 {
		t.Fatalf("got len=%d totalUnique=%d, want 2/2", len(got), totalUnique)
	}
	if got[0].ID != "warn_newer.notify" || got[1].ID != "alert_mid.notify" {
		t.Errorf("unexpected order/dedup: got %q, %q", got[0].ID, got[1].ID)
	}

	limited, totalUnique := FilterWarningsAndAlerts(input, 1)
	if totalUnique != 2 || len(limited) != 1 || limited[0].ID != "warn_newer.notify" {
		t.Errorf("limit=1: got len=%d totalUnique=%d first=%+v", len(limited), totalUnique, limited)
	}

	empty, totalUnique := FilterWarningsAndAlerts(nil, 50)
	if empty == nil || len(empty) != 0 || totalUnique != 0 {
		t.Errorf("empty input: got %#v (totalUnique=%d), want non-nil empty slice", empty, totalUnique)
	}
}

func TestCreateNotificationWithOptions_RejectsNullBytes(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	cases := []struct {
		name        string
		title       string
		subject     string
		description string
		link        string
	}{
		{"null in title", "Disk\x00Alert", "Sub", "Desc", "/Main"},
		{"null in subject", "Disk Alert", "Sub\x00ject", "Desc", "/Main"},
		{"null in description", "Disk Alert", "Sub", "Desc\x00ription", "/Main"},
		{"null in link", "Disk Alert", "Sub", "Desc", "/Main\x00evil"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CreateNotificationWithOptions(tc.title, tc.subject, tc.description, "info", tc.link, false); !errors.Is(err, ErrInvalidNotificationInput) {
				t.Errorf("err = %v, want ErrInvalidNotificationInput", err)
			}
		})
	}
}

func TestCreateNotificationWithOptions_ININewlineInjectionAndMultilineIfUnique(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	// Attempt INI line injection via link and multi-line description/subject/title.
	first, err := CreateNotificationWithOptions(
		"Disk\nAlert",
		"Sub\r\nject",
		"Line 1\nLine 2\r\nLine 3\rLine 4",
		"info",
		"/Dashboard\nimportance=alert",
		true,
	)
	if err != nil {
		t.Fatalf("first CreateNotificationWithOptions failed: %v", err)
	}
	if !first.Created || first.Snapshot == nil || first.Snapshot.Overview.Unread.Info != 1 || first.Snapshot.Overview.Unread.Alert != 0 {
		t.Fatalf("unexpected first result or snapshot: %+v (snapshot=%+v)", first, first.Snapshot)
	}

	raw, err := os.ReadFile(filepath.Join(notificationsDir, first.ID))
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if strings.Contains(string(raw), "\nimportance=alert") {
		t.Fatalf("INI line injection succeeded:\n%s", string(raw))
	}

	// Verify parsed notification preserved info importance and single-line values.
	if len(first.Snapshot.Notifications) == 0 {
		t.Fatal("expected parsed notification in snapshot")
	}
	var unread dto.Notification
	found := false
	for _, n := range first.Snapshot.Notifications {
		if n.Type == "unread" && n.ID == first.ID {
			unread = n
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("created unread notification %q missing from snapshot", first.ID)
	}
	if unread.Importance != "info" {
		t.Errorf("importance = %q, want info (INI injection altered importance)", unread.Importance)
	}
	if unread.Description != "Line 1 Line 2 Line 3 Line 4" {
		t.Errorf("description = %q, want single-line sanitized description", unread.Description)
	}

	// Repeating the exact same multi-line input with if_unique=true MUST deduplicate.
	dup, err := CreateNotificationWithOptions(
		"Disk\nAlert",
		"Sub\r\nject",
		"Line 1\nLine 2\r\nLine 3\rLine 4",
		"normal",
		"/Dashboard\nimportance=alert",
		true,
	)
	if err != nil {
		t.Fatalf("duplicate CreateNotificationWithOptions failed: %v", err)
	}
	if dup.Created || !dup.Deduplicated || dup.ExistingID != first.ID {
		t.Fatalf("expected multi-line if_unique deduplication against %q, got %+v", first.ID, dup)
	}
}

func TestArchiveAllNotificationsFiltered_MissingUnreadDir(t *testing.T) {
	tmpDir := t.TempDir()
	missingUnread := filepath.Join(tmpDir, "missing-unread")
	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestNotifyFile(t, archiveDir, "existing_arch.notify", "warning", "Arch", "S", "D", "", 1751500001)

	restore := SetNotificationDirsForTest(missingUnread, archiveDir)
	defer restore()

	res, err := ArchiveAllNotificationsFiltered("")
	if err != nil {
		t.Fatalf("ArchiveAllNotificationsFiltered on missing unread dir failed: %v", err)
	}
	if res.AffectedCount != 0 || res.SkippedCount != 0 {
		t.Errorf("counts = (%d, %d), want (0, 0)", res.AffectedCount, res.SkippedCount)
	}
	if res.Overview.Unread.Total != 0 || res.Overview.Archive.Total != 1 {
		t.Errorf("unexpected overview: %+v", res.Overview)
	}
	if res.Snapshot == nil {
		t.Errorf("expected non-nil post-mutation snapshot")
	}
}

func TestNotificationControllers_RejectSymlinkAndDirectoryTargets(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	victimDir := t.TempDir()
	victimPath := filepath.Join(victimDir, "secret.txt")
	if err := os.WriteFile(victimPath, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create symlink and directory named *.notify in both unread and archive dirs.
	for _, dir := range []string{notificationsDir, notificationsArchiveDir} {
		if err := os.Symlink(victimPath, filepath.Join(dir, "evil_link.notify")); err != nil {
			t.Fatalf("symlink in %s: %v", dir, err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "evil_dir.notify"), 0o755); err != nil {
			t.Fatalf("mkdir in %s: %v", dir, err)
		}
	}

	// Single-ID operations MUST reject symlinks and directories with ErrInvalidNotificationInput.
	for _, id := range []string{"evil_link.notify", "evil_dir.notify"} {
		if err := ArchiveNotification(id); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("ArchiveNotification(%q) = %v, want ErrInvalidNotificationInput", id, err)
		}
		if err := UnarchiveNotification(id); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("UnarchiveNotification(%q) = %v, want ErrInvalidNotificationInput", id, err)
		}
		if err := DeleteNotification(id, false); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("DeleteNotification(%q, false) = %v, want ErrInvalidNotificationInput", id, err)
		}
		if err := DeleteNotification(id, true); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("DeleteNotification(%q, true) = %v, want ErrInvalidNotificationInput", id, err)
		}
	}

	// Batch operations MUST fail non-regular targets without touching them.
	archBatch, err := ArchiveNotificationsBatch([]string{"evil_link.notify", "evil_dir.notify"})
	if err != nil {
		t.Fatalf("ArchiveNotificationsBatch failed: %v", err)
	}
	if archBatch.Succeeded != 0 || archBatch.Failed != 2 {
		t.Errorf("ArchiveNotificationsBatch = %+v, want succeeded=0 failed=2", archBatch)
	}

	// Remove unread copies temporarily so unarchive batch checks archive targets instead of skipping.
	_ = os.Remove(filepath.Join(notificationsDir, "evil_link.notify"))
	_ = os.Remove(filepath.Join(notificationsDir, "evil_dir.notify"))

	unarchBatch, err := UnarchiveNotificationsBatch([]string{"evil_link.notify", "evil_dir.notify"})
	if err != nil {
		t.Fatalf("UnarchiveNotificationsBatch failed: %v", err)
	}
	if unarchBatch.Succeeded != 0 || unarchBatch.Failed != 2 {
		t.Errorf("UnarchiveNotificationsBatch = %+v, want succeeded=0 failed=2", unarchBatch)
	}

	// Restore unread symlink/dir and verify bulk/purge operations ignore them.
	if err := os.Symlink(victimPath, filepath.Join(notificationsDir, "evil_link.notify")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(notificationsDir, "evil_dir.notify"), 0o755); err != nil {
		t.Fatal(err)
	}

	if res, err := ArchiveAllNotificationsFiltered(""); err != nil || res.AffectedCount != 0 {
		t.Errorf("ArchiveAllNotificationsFiltered = (%+v, %v), want affected=0", res, err)
	}
	if res, err := UnarchiveAllNotificationsFiltered(""); err != nil || res.AffectedCount != 0 {
		t.Errorf("UnarchiveAllNotificationsFiltered = (%+v, %v), want affected=0", res, err)
	}
	if res, err := PurgeArchivedNotifications(); err != nil || res.AffectedCount != 0 {
		t.Errorf("PurgeArchivedNotifications = (%+v, %v), want affected=0", res, err)
	}

	// Victim file, symlinks, and directories MUST all still exist untouched.
	data, err := os.ReadFile(victimPath)
	if err != nil || string(data) != "do not touch" {
		t.Fatalf("victim file altered or removed: %q (err=%v)", string(data), err)
	}
	for _, dir := range []string{notificationsDir, notificationsArchiveDir} {
		for _, name := range []string{"evil_link.notify", "evil_dir.notify"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
				t.Errorf("expected %s/%s to remain untouched: %v", dir, name, err)
			}
		}
	}
}

func TestCreateNotificationWithOptions_RejectsOversizedContent(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	hugeDesc := strings.Repeat("A", collectors.MaxNotificationFileSize)
	for _, ifUnique := range []bool{false, true} {
		if _, err := CreateNotificationWithOptions("Huge Alert", "Sub", hugeDesc, "alert", "/Main", ifUnique); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Fatalf("ifUnique=%v: err = %v, want ErrInvalidNotificationInput", ifUnique, err)
		}
	}
	// Legacy wrapper also returns ErrInvalidNotificationInput and writes nothing.
	if err := CreateNotification("Huge Alert", "Sub", hugeDesc, "alert", "/Main"); !errors.Is(err, ErrInvalidNotificationInput) {
		t.Fatalf("CreateNotification(oversized) = %v, want ErrInvalidNotificationInput", err)
	}

	// Zero .notify files written in unread or archive directories.
	for _, dir := range []string{notificationsDir, notificationsArchiveDir} {
		matches, err := filepath.Glob(filepath.Join(dir, "*.notify"))
		if err != nil {
			t.Fatalf("Glob(%s): %v", dir, err)
		}
		if len(matches) != 0 {
			t.Errorf("expected 0 .notify files in %s after oversized rejection, got %d (%v)", dir, len(matches), matches)
		}
	}

	// Exact boundary size succeeds and parses back cleanly.
	fixedTS := time.Unix(1751500000, 0).UTC()
	restoreClock := SetNotificationClockForTest(func() time.Time { return fixedTS })
	defer restoreClock()

	overhead := len(fmt.Sprintf("timestamp=%d\nevent=%s\nsubject=%s\ndescription=%s\nimportance=%s\nlink=%s\n",
		fixedTS.Unix(), iniQuote("Exact"), iniQuote("Sub"), iniQuote(""), iniQuote("alert"), iniQuote("/Main")))
	exactDesc := strings.Repeat("B", collectors.MaxNotificationFileSize-overhead)
	res, err := CreateNotificationWithOptions("Exact", "Sub", exactDesc, "alert", "/Main", false)
	if err != nil {
		t.Fatalf("exact boundary CreateNotificationWithOptions failed: %v", err)
	}
	if !res.Created || res.Snapshot == nil || res.Snapshot.Overview.Unread.Alert != 1 {
		t.Fatalf("unexpected exact boundary result: %+v", res)
	}
	parsed := collectors.ParseNotificationFile(filepath.Join(notificationsDir, res.ID), "unread")
	if parsed == nil || len(parsed.Description) != len(exactDesc) || parsed.Link != "/Main" {
		t.Fatalf("exact boundary file failed round-trip parse: %+v", parsed)
	}
}

func TestLegacyErrorOnlyWrappersSkipSnapshotScan(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	var scanCalls int
	origCollect := collectNotificationSnapshot
	collectNotificationSnapshot = func(unreadDir, archiveDir string) *dto.NotificationList {
		scanCalls++
		return origCollect(unreadDir, archiveDir)
	}
	defer func() { collectNotificationSnapshot = origCollect }()

	// Error-only wrappers MUST NOT scan notification history.
	if err := CreateNotification("Bg Notice", "Sub", "Desc", "info", "/Main"); err != nil {
		t.Fatalf("CreateNotification failed: %v", err)
	}
	if scanCalls != 0 {
		t.Fatalf("CreateNotification triggered %d snapshot scans, want 0", scanCalls)
	}

	matches, err := filepath.Glob(filepath.Join(notificationsDir, "*.notify"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 unread .notify file, got %d (err=%v)", len(matches), err)
	}
	id := filepath.Base(matches[0])

	if err := ArchiveNotification(id); err != nil {
		t.Fatalf("ArchiveNotification failed: %v", err)
	}
	if err := UnarchiveNotification(id); err != nil {
		t.Fatalf("UnarchiveNotification failed: %v", err)
	}
	if err := ArchiveAllNotifications(); err != nil {
		t.Fatalf("ArchiveAllNotifications failed: %v", err)
	}
	if err := DeleteNotification(id, true); err != nil {
		t.Fatalf("DeleteNotification failed: %v", err)
	}
	if scanCalls != 0 {
		t.Fatalf("legacy error-only wrappers triggered %d snapshot scans, want 0", scanCalls)
	}

	// Snapshot-returning entry points MUST capture a post-mutation snapshot.
	res, err := CreateNotificationWithOptions("Opt Notice", "Sub", "Desc", "warning", "/Main", false)
	if err != nil || res.Snapshot == nil {
		t.Fatalf("CreateNotificationWithOptions = (%+v, %v), want non-nil snapshot", res, err)
	}
	if scanCalls != 1 {
		t.Fatalf("expected 1 scan after CreateNotificationWithOptions, got %d", scanCalls)
	}

	if snap, err := ArchiveNotificationWithSnapshot(res.ID); err != nil || snap == nil {
		t.Fatalf("ArchiveNotificationWithSnapshot = (%+v, %v), want non-nil snapshot", snap, err)
	}
	if snap, err := UnarchiveNotificationWithSnapshot(res.ID); err != nil || snap == nil {
		t.Fatalf("UnarchiveNotificationWithSnapshot = (%+v, %v), want non-nil snapshot", snap, err)
	}
	if snap, err := DeleteNotificationWithSnapshot(res.ID, false); err != nil || snap == nil {
		t.Fatalf("DeleteNotificationWithSnapshot = (%+v, %v), want non-nil snapshot", snap, err)
	}
	if scanCalls != 4 {
		t.Fatalf("expected 4 total scans after snapshot wrappers, got %d", scanCalls)
	}

	// ArchiveAllNotifications on missing unread dir also skips snapshot scan.
	missingDir := filepath.Join(t.TempDir(), "missing")
	restoreMissing := SetNotificationDirsForTest(missingDir, notificationsArchiveDir)
	defer restoreMissing()
	if err := ArchiveAllNotifications(); err != nil {
		t.Fatalf("ArchiveAllNotifications(missing dir) failed: %v", err)
	}
	if scanCalls != 4 {
		t.Fatalf("ArchiveAllNotifications(missing dir) triggered scan: got %d, want 4", scanCalls)
	}
}

func TestSetNotificationClockForTestAndCollectNotificationList(t *testing.T) {
	cleanup := setupNotificationTestDirs(t)
	defer cleanup()

	fixed := time.Unix(1751600000, 0).UTC()
	restore := SetNotificationClockForTest(func() time.Time { return fixed })
	res, err := CreateNotificationWithOptions("Clock Test", "Sub", "Desc", "info", "", false)
	restore()
	if err != nil {
		t.Fatalf("CreateNotificationWithOptions failed: %v", err)
	}
	if !strings.Contains(res.ID, "1751600000") {
		t.Errorf("expected fixed epoch in ID, got %q", res.ID)
	}

	// Passing nil resets clock to time.Now cleanly.
	restoreNil := SetNotificationClockForTest(nil)
	restoreNil()

	list := CollectNotificationList()
	if list == nil || list.Overview.Unread.Info != 1 {
		t.Fatalf("CollectNotificationList() = %+v, want 1 unread info", list)
	}
}

func TestNotificationControllers_ErrorAndEdgePaths(t *testing.T) {
	t.Run("FilterWarningsAndAlerts defaults limit when <= 0", func(t *testing.T) {
		items := []dto.Notification{
			{ID: "w1.notify", Type: "unread", Importance: "warning", Title: "W1", Timestamp: time.Unix(1751500001, 0).UTC()},
		}
		got, total := FilterWarningsAndAlerts(items, 0)
		if len(got) != 1 || total != 1 {
			t.Fatalf("FilterWarningsAndAlerts(limit=0) = (%d, %d), want (1, 1)", len(got), total)
		}
	})

	t.Run("missing archive dir returns empty bulk results for unarchive-all and purge", func(t *testing.T) {
		tmpDir := t.TempDir()
		unreadDir := filepath.Join(tmpDir, "unread")
		missingArchive := filepath.Join(tmpDir, "missing-archive")
		if err := os.MkdirAll(unreadDir, 0o755); err != nil {
			t.Fatal(err)
		}
		restore := SetNotificationDirsForTest(unreadDir, missingArchive)
		defer restore()

		unarch, err := UnarchiveAllNotificationsFiltered("")
		if err != nil || unarch.AffectedCount != 0 || unarch.Snapshot == nil {
			t.Fatalf("UnarchiveAllNotificationsFiltered(missing) = (%+v, %v)", unarch, err)
		}
		purged, err := PurgeArchivedNotifications()
		if err != nil || purged.AffectedCount != 0 || purged.Snapshot == nil {
			t.Fatalf("PurgeArchivedNotifications(missing) = (%+v, %v)", purged, err)
		}
	})

	t.Run("non-regular archive and unread destinations are rejected safely", func(t *testing.T) {
		cleanup := setupNotificationTestDirs(t)
		defer cleanup()

		// 1. Broken symlink at archive dst.
		writeTestNotifyFile(t, notificationsDir, "broken.notify", "warning", "Broken", "S", "D", "", 1751500001)
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(notificationsArchiveDir, "broken.notify")); err != nil {
			t.Fatal(err)
		}
		if err := ArchiveNotification("broken.notify"); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("ArchiveNotification(broken symlink dst) = %v, want ErrInvalidNotificationInput", err)
		}

		// 2. Live symlink at archive dst.
		target := filepath.Join(t.TempDir(), "target.notify")
		if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestNotifyFile(t, notificationsDir, "livesym.notify", "warning", "LiveSym", "S", "D", "", 1751500002)
		if err := os.Symlink(target, filepath.Join(notificationsArchiveDir, "livesym.notify")); err != nil {
			t.Fatal(err)
		}
		if err := ArchiveNotification("livesym.notify"); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("ArchiveNotification(live symlink dst) = %v, want ErrInvalidNotificationInput", err)
		}

		// Bulk archive skips both failing items; batch archive marks both failed.
		bulkRes, err := ArchiveAllNotificationsFiltered("")
		if err != nil || bulkRes.SkippedCount != 2 || bulkRes.AffectedCount != 0 {
			t.Errorf("ArchiveAllNotificationsFiltered(symlink dsts) = (%+v, %v), want skipped=2 affected=0", bulkRes, err)
		}
		batchRes, err := ArchiveNotificationsBatch([]string{"broken.notify", "livesym.notify"})
		if err != nil || batchRes.Failed != 2 || batchRes.Succeeded != 0 {
			t.Errorf("ArchiveNotificationsBatch(symlink dsts) = (%+v, %v), want failed=2 succeeded=0", batchRes, err)
		}

		// 3. UnarchiveNotification when unread dst is a directory -> ErrInvalidNotificationInput.
		writeTestNotifyFile(t, notificationsArchiveDir, "dir_dst.notify", "warning", "DirDst", "S", "D", "", 1751500003)
		if err := os.MkdirAll(filepath.Join(notificationsDir, "dir_dst.notify"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := UnarchiveNotification("dir_dst.notify"); !errors.Is(err, ErrInvalidNotificationInput) {
			t.Errorf("UnarchiveNotification(dir dst) = %v, want ErrInvalidNotificationInput", err)
		}

		// 4. UnarchiveNotification when an unread copy exists -> ErrConflict, both files untouched.
		writeTestNotifyFile(t, notificationsArchiveDir, "live.notify", "warning", "Archived", "S", "D", "", 1751500004)
		writeTestNotifyFile(t, notificationsDir, "live.notify", "warning", "Unread", "S", "D", "/link", 1751500004)
		if err := UnarchiveNotification("live.notify"); !errors.Is(err, ErrConflict) {
			t.Errorf("UnarchiveNotification(existing unread) = %v, want ErrConflict", err)
		}
		if data, err := os.ReadFile(filepath.Join(notificationsDir, "live.notify")); err != nil || !strings.Contains(string(data), "/link") {
			t.Errorf("unread copy overwritten: %q (err=%v)", data, err)
		}
		if _, err := os.Stat(filepath.Join(notificationsArchiveDir, "live.notify")); err != nil {
			t.Errorf("archived copy missing after refused unarchive: %v", err)
		}
	})

	t.Run("directory-is-file error paths for archive and unread dirs", func(t *testing.T) {
		tmpDir := t.TempDir()
		unreadDir := filepath.Join(tmpDir, "unread")
		if err := os.MkdirAll(unreadDir, 0o755); err != nil {
			t.Fatal(err)
		}
		archiveAsFile := filepath.Join(tmpDir, "archive-is-file")
		if err := os.WriteFile(archiveAsFile, []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}

		restore := SetNotificationDirsForTest(unreadDir, archiveAsFile)
		defer restore()

		// CreateNotificationWithOptions tolerates archive copy failure and writes unread.
		res, err := CreateNotificationWithOptions("Archive Broken", "Sub", "Desc", "info", "/Main", false)
		if err != nil || !res.Created {
			t.Fatalf("CreateNotificationWithOptions with broken archive dir = (%+v, %v)", res, err)
		}
		if _, err := ArchiveNotificationWithSnapshot(res.ID); err == nil {
			t.Error("expected ArchiveNotificationWithSnapshot to fail when archive dir is a file")
		}
		if _, err := ArchiveAllNotificationsFiltered(""); err == nil {
			t.Error("expected ArchiveAllNotificationsFiltered to fail when archive dir is a file")
		}
		if _, err := ArchiveNotificationsBatch([]string{res.ID}); err == nil {
			t.Error("expected ArchiveNotificationsBatch to fail when archive dir is a file")
		}
		if _, err := UnarchiveAllNotificationsFiltered(""); err == nil {
			t.Error("expected UnarchiveAllNotificationsFiltered to fail when archive dir is a file")
		}
		if _, err := PurgeArchivedNotifications(); err == nil {
			t.Error("expected PurgeArchivedNotifications to fail when archive dir is a file")
		}

		// Now flip: unread dir is a regular file, archive dir is valid.
		archiveDir := filepath.Join(tmpDir, "real-archive")
		if err := os.MkdirAll(archiveDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestNotifyFile(t, archiveDir, "a1.notify", "warning", "A1", "S", "D", "", 1751500001)
		unreadAsFile := filepath.Join(tmpDir, "unread-is-file")
		if err := os.WriteFile(unreadAsFile, []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		restore2 := SetNotificationDirsForTest(unreadAsFile, archiveDir)
		defer restore2()

		if _, err := ArchiveAllNotificationsFiltered(""); err == nil {
			t.Error("expected ArchiveAllNotificationsFiltered to fail when unread dir is a file")
		}
		if _, err := UnarchiveNotificationWithSnapshot("a1.notify"); err == nil {
			t.Error("expected UnarchiveNotificationWithSnapshot to fail when unread dir is a file")
		}
		if _, err := UnarchiveAllNotificationsFiltered(""); err == nil {
			t.Error("expected UnarchiveAllNotificationsFiltered to fail when unread dir is a file")
		}
		if _, err := UnarchiveNotificationsBatch([]string{"a1.notify"}); err == nil {
			t.Error("expected UnarchiveNotificationsBatch to fail when unread dir is a file")
		}
	})

	t.Run("read-only directory rename and remove failures when non-root", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("read-only directory permission checks do not apply as root")
		}
		cleanup := setupNotificationTestDirs(t)
		defer cleanup()

		archiveDir := notificationsArchiveDir
		writeTestNotifyFile(t, archiveDir, "ro1.notify", "warning", "RO1", "S", "D", "", 1751500001)
		if err := os.Chmod(archiveDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(archiveDir, 0o755) }()

		if err := DeleteNotification("ro1.notify", true); err == nil {
			t.Error("expected DeleteNotification in read-only archive dir to fail")
		}
		if err := UnarchiveNotification("ro1.notify"); err == nil {
			t.Error("expected UnarchiveNotification from read-only archive dir to fail")
		}
		unarchAll, err := UnarchiveAllNotificationsFiltered("")
		if err != nil || unarchAll.SkippedCount != 1 {
			t.Errorf("UnarchiveAllNotificationsFiltered(ro archive) = (%+v, %v), want skipped=1", unarchAll, err)
		}
		unarchBatch, err := UnarchiveNotificationsBatch([]string{"ro1.notify"})
		if err != nil || unarchBatch.Failed != 1 {
			t.Errorf("UnarchiveNotificationsBatch(ro archive) = (%+v, %v), want failed=1", unarchBatch, err)
		}
		purgeRes, err := PurgeArchivedNotifications()
		if err != nil || purgeRes.SkippedCount != 1 {
			t.Errorf("PurgeArchivedNotifications(ro archive) = (%+v, %v), want skipped=1", purgeRes, err)
		}
	})
}

func TestBulkNotificationMessage(t *testing.T) {
	const success = "All notifications archived successfully"
	if got := bulkNotificationMessage(success, 3, 0); got != success {
		t.Errorf("message = %q, want %q", got, success)
	}
	if got, want := bulkNotificationMessage(success, 3, 2), "Processed 3 notification(s), skipped 2"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}
