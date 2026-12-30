package collectors

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// setupNotificationCollectorTestDirs overrides the package-level notification directory
// variables with temp dirs and returns a cleanup function.
func setupNotificationCollectorTestDirs(t *testing.T) (string, string, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	tmpUnread := filepath.Join(tmpDir, "notifications")
	tmpArchive := filepath.Join(tmpUnread, "archive")

	if err := os.MkdirAll(tmpUnread, 0755); err != nil {
		t.Fatalf("Failed to create temp notification dir: %v", err)
	}
	if err := os.MkdirAll(tmpArchive, 0755); err != nil {
		t.Fatalf("Failed to create temp archive dir: %v", err)
	}

	oldNotifDir := notificationsDir
	oldArchiveDir := notificationsArchiveDir
	notificationsDir = tmpUnread
	notificationsArchiveDir = tmpArchive

	return tmpUnread, tmpArchive, func() {
		notificationsDir = oldNotifDir
		notificationsArchiveDir = oldArchiveDir
	}
}

func TestNewNotificationCollector(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}

	collector := NewNotificationCollector(ctx)

	if collector == nil {
		t.Fatal("NewNotificationCollector() returned nil")
	}

	if collector.ctx != ctx {
		t.Error("NotificationCollector context not set correctly")
	}
}

func TestNotificationCollectorInit(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}

	collector := NewNotificationCollector(ctx)

	if collector == nil {
		t.Fatal("Collector should not be nil")
	}

	if collector.ctx == nil {
		t.Fatal("Collector context should not be nil")
	}

	if collector.ctx.Hub == nil {
		t.Fatal("Collector context Hub should not be nil")
	}

	// Watcher should be nil until Start is called

}

func TestNotificationCollectorRefresh(t *testing.T) {
	tmpDir := t.TempDir()
	tmpUnread := filepath.Join(tmpDir, "unread")
	tmpArchive := filepath.Join(tmpDir, "archive")

	if err := os.MkdirAll(tmpUnread, 0755); err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}
	if err := os.MkdirAll(tmpArchive, 0755); err != nil {
		t.Fatalf("Failed to create temp directory: %v", err)
	}

	// Create a mock notification file
	notificationContent := "title=Test\nsubject=Test Subject\ndescription=Test Notification\nimportance=normal\n"
	notifFile := filepath.Join(tmpUnread, "test.notification")
	if err := os.WriteFile(notifFile, []byte(notificationContent), 0644); err != nil {
		t.Fatalf("Failed to create test notification file: %v", err)
	}

	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewNotificationCollector(ctx)

	// Subscribe to notifications_update topic
	ch := hub.Sub("notifications_update")
	defer hub.Unsub(ch, "notifications_update")

	if err := collector.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-ch:
		if list, ok := msg.(*dto.NotificationList); !ok || list == nil {
			t.Fatalf("expected a notification snapshot, got %v", msg)
		}
	default:
		t.Fatal("Refresh did not publish a notification snapshot")
	}
}

func TestNotificationCollectorCollect(t *testing.T) {
	tmpUnread, _, cleanup := setupNotificationCollectorTestDirs(t)
	defer cleanup()

	// Create multiple notification files
	for i := 1; i <= 2; i++ {
		content := "title=Test\nsubject=Subject\nimportance=info\n"
		file := filepath.Join(tmpUnread, "test"+string(rune('0'+i))+".notify")
		if err := os.WriteFile(file, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to create notification file: %v", err)
		}
	}

	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewNotificationCollector(ctx)

	// Subscribe to get published events
	ch := hub.Sub("notifications_update")
	defer hub.Unsub(ch, "notifications_update")

	// Call collect directly
	collector.collect()

	// Check if we received a notification
	select {
	case msg := <-ch:
		notifList, ok := msg.(*dto.NotificationList)
		if !ok {
			t.Errorf("Expected *dto.NotificationList, got %T", msg)
			return
		}
		if notifList == nil {
			t.Fatal("NotificationList is nil")
		}
		if len(notifList.Notifications) == 0 {
			t.Error("Expected notifications in list")
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("Did not receive notification event within timeout")
	}
}

func TestNotificationCollectorEmptyDirectories(t *testing.T) {
	_, _, cleanup := setupNotificationCollectorTestDirs(t)
	defer cleanup()

	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewNotificationCollector(ctx)

	ch := hub.Sub("notifications_update")
	defer hub.Unsub(ch, "notifications_update")

	// Collect from empty directories
	collector.collect()

	select {
	case msg := <-ch:
		notifList, ok := msg.(*dto.NotificationList)
		if !ok {
			t.Errorf("Expected *dto.NotificationList, got %T", msg)
			return
		}
		if notifList == nil {
			t.Fatal("NotificationList is nil")
		}
		if len(notifList.Notifications) != 0 {
			t.Error("Expected zero notifications for empty directories")
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("Did not receive notification event within timeout")
	}
}

func TestParseNotificationFile(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name      string
		content   string
		checkFunc func(*dto.Notification) bool
	}{
		{
			name:    "valid notification",
			content: "event=Test\nsubject=Test Subject\ndescription=Test Desc\nimportance=info\n",
			checkFunc: func(n *dto.Notification) bool {
				return n != nil && n.Title != "" && n.Subject != ""
			},
		},
		{
			name:    "minimal valid notification",
			content: "event=Array\nsubject=Min\n",
			checkFunc: func(n *dto.Notification) bool {
				return n != nil && n.Title == "Array"
			},
		},
		{
			name:    "empty file",
			content: "",
			checkFunc: func(n *dto.Notification) bool {
				return n != nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filePath := filepath.Join(tmpDir, "test.notification")
			if err := os.WriteFile(filePath, []byte(tt.content), 0644); err != nil {
				t.Fatalf("Failed to write test file: %v", err)
			}

			notif := ParseNotificationFile(filePath, "unread")

			if !tt.checkFunc(notif) {
				t.Errorf("Notification check failed: %+v", notif)
			}

			os.Remove(filePath)
		})
	}
}

func TestCalculateOverview(t *testing.T) {
	tests := []struct {
		name     string
		unread   []dto.Notification
		archived []dto.Notification
		check    func(*dto.NotificationOverview) bool
	}{
		{
			name:     "empty notifications",
			unread:   []dto.Notification{},
			archived: []dto.Notification{},
			check: func(o *dto.NotificationOverview) bool {
				return o.Unread.Total == 0 && o.Archive.Total == 0
			},
		},
		{
			name: "with unread",
			unread: []dto.Notification{
				{Title: "System", Importance: "info"},
				{Title: "Array", Importance: "warning"},
			},
			archived: []dto.Notification{},
			check: func(o *dto.NotificationOverview) bool {
				return o.Unread.Total == 2 && o.Archive.Total == 0
			},
		},
		{
			name:   "with archived",
			unread: []dto.Notification{},
			archived: []dto.Notification{
				{Title: "Disk", Importance: "alert"},
			},
			check: func(o *dto.NotificationOverview) bool {
				return o.Archive.Total == 1 && o.Unread.Total == 0
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overview := CalculateNotificationOverview(tt.unread, tt.archived)
			if !tt.check(&overview) {
				t.Errorf("Overview check failed: %+v", overview)
			}
		})
	}
}

func TestCountByImportance(t *testing.T) {
	notifications := []dto.Notification{
		{Title: "System", Importance: "info"},
		{Title: "Array", Importance: "warning"},
		{Title: "Disk", Importance: "alert"},
		{Title: "Share", Importance: "info"},
	}

	counts := countNotificationsByImportance(notifications)

	expectedInfo := 2 // normal = info
	expectedWarning := 1
	expectedAlert := 1

	if counts.Info != expectedInfo {
		t.Errorf("Expected %d info, got %d", expectedInfo, counts.Info)
	}
	if counts.Warning != expectedWarning {
		t.Errorf("Expected %d warning, got %d", expectedWarning, counts.Warning)
	}
	if counts.Alert != expectedAlert {
		t.Errorf("Expected %d alert, got %d", expectedAlert, counts.Alert)
	}
}

func TestCountByImportanceNormal(t *testing.T) {
	notifications := []dto.Notification{
		{Importance: "normal"},
		{Importance: "normal"},
		{Importance: "warning"},
		{Importance: "alert"},
	}
	counts := countNotificationsByImportance(notifications)

	if counts.Info != 2 {
		t.Errorf("Info = %d, want 2 (normal maps to info)", counts.Info)
	}
	if counts.Warning != 1 {
		t.Errorf("Warning = %d, want 1", counts.Warning)
	}
	if counts.Alert != 1 {
		t.Errorf("Alert = %d, want 1", counts.Alert)
	}
	if counts.Total != 4 {
		t.Errorf("Total = %d, want 4", counts.Total)
	}
}

func TestResolveNotificationDirsDefault(t *testing.T) {
	// When config file doesn't exist, should return the flash default
	unread, archive := ResolveNotificationDirs("/nonexistent/dynamix.cfg")
	const base = "/boot/config/plugins/dynamix/notifications"
	if unread != base+"/unread" {
		t.Errorf("unread = %q, want %q", unread, base+"/unread")
	}
	if archive != base+"/archive" {
		t.Errorf("archive = %q, want %q", archive, base+"/archive")
	}
}

func TestResolveNotificationDirsFromCfg(t *testing.T) {
	f, err := os.CreateTemp("", "dynamix-*.cfg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString("[display]\nsome=value\n[notify]\npath=\"/tmp/custom-notifications\"\nother=setting\n"); err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}
	f.Close()

	unread, archive := ResolveNotificationDirs(f.Name())
	if unread != "/tmp/custom-notifications/unread" {
		t.Errorf("unread = %q, want /tmp/custom-notifications/unread", unread)
	}
	if archive != "/tmp/custom-notifications/archive" {
		t.Errorf("archive = %q, want /tmp/custom-notifications/archive", archive)
	}
}

func TestResolveNotificationDirsFromStockDefaults(t *testing.T) {
	dir := t.TempDir()
	origDefaultCfg := dynamixDefaultCfg
	dynamixDefaultCfg = filepath.Join(dir, "default.cfg")
	t.Cleanup(func() { dynamixDefaultCfg = origDefaultCfg })
	if err := os.WriteFile(dynamixDefaultCfg, []byte("[notify]\nposition=\"top-right\"\npath=\"/tmp/notifications\"\n"), 0o600); err != nil {
		t.Fatalf("write default.cfg: %v", err)
	}

	tests := []struct {
		name string
		cfg  string // empty means no dynamix.cfg
		want string
	}{
		{"no dynamix.cfg", "", "/tmp/notifications"},
		{"no notify section", "[display]\npath=\"/ignored\"\n", "/tmp/notifications"},
		{"no path key", "[notify]\nposition=\"center\"\n", "/tmp/notifications"},
		{"user path wins", "[notify]\npath=\"/mnt/cache/notifications\"\n", "/mnt/cache/notifications"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "dynamix.cfg")
			if tt.cfg != "" {
				if err := os.WriteFile(cfgPath, []byte(tt.cfg), 0o600); err != nil {
					t.Fatalf("write dynamix.cfg: %v", err)
				}
			}
			unread, archive := ResolveNotificationDirs(cfgPath)
			if unread != tt.want+"/unread" || archive != tt.want+"/archive" {
				t.Errorf("ResolveNotificationDirs() = %q, %q, want base %q", unread, archive, tt.want)
			}
		})
	}
}

func TestResolveNotificationDirsEmptyPath(t *testing.T) {
	// An empty path= value should fall back to the default, not produce "/unread"
	f, err := os.CreateTemp("", "dynamix-*.cfg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString("[notify]\npath=\"\"\n"); err != nil {
		t.Fatalf("Failed to write test config: %v", err)
	}
	f.Close()

	unread, _ := ResolveNotificationDirs(f.Name())
	const base = "/boot/config/plugins/dynamix/notifications"
	if unread != base+"/unread" {
		t.Errorf("empty path= should fall back; got %q, want %q", unread, base+"/unread")
	}
}

// TestParseNotificationFile_StockFormat verifies the parser understands the
// stock notify script format (unquoted unix-epoch timestamp, backslash-escaped
// quoted values) while still parsing the legacy quoted-datetime format written
// by older agent versions (issue #134).
func TestParseNotificationFile_StockFormat(t *testing.T) {
	tmpDir := t.TempDir()

	tests := []struct {
		name      string
		content   string
		checkFunc func(*dto.Notification) bool
	}{
		{
			name:    "unquoted epoch timestamp",
			content: "timestamp=1751500000\nevent=\"Test\"\nsubject=\"S\"\ndescription=\"D\"\nimportance=\"warning\"\nlink=\"\"\n",
			checkFunc: func(n *dto.Notification) bool {
				// Host-independent literal: timestamps are stored as UTC so
				// every parse path renders the same Z-suffixed RFC3339 form.
				return n != nil && n.Timestamp.Unix() == 1751500000 &&
					n.FormattedTimestamp == "2025-07-02T23:46:40Z"
			},
		},
		{
			name:    "legacy quoted datetime timestamp",
			content: "event=\"Test\"\nsubject=\"S\"\ndescription=\"D\"\nimportance=\"warning\"\ntimestamp=\"2026-07-03 15:20:00\"\nlink=\"\"\n",
			checkFunc: func(n *dto.Notification) bool {
				want, _ := time.Parse("2006-01-02 15:04:05", "2026-07-03 15:20:00")
				return n != nil && n.Timestamp.Equal(want)
			},
		},
		{
			name:    "escaped quotes and backslashes in values",
			content: "timestamp=1751500000\nevent=\"Test\"\nsubject=\"Say \\\"hi\\\"\"\ndescription=\"back\\\\slash\"\nimportance=\"warning\"\nlink=\"\"\n",
			checkFunc: func(n *dto.Notification) bool {
				return n != nil && n.Subject == `Say "hi"` && n.Description == `back\slash`
			},
		},
		{
			// A millisecond epoch (or any value past year 9999) must fall back
			// to the file's mtime: a time.Time outside years [0,9999] fails
			// JSON marshaling and would kill the whole NotificationList.
			name:    "out-of-range epoch falls back to mtime",
			content: "timestamp=1751500000000\nevent=\"Test\"\nsubject=\"S\"\ndescription=\"D\"\nimportance=\"warning\"\nlink=\"\"\n",
			checkFunc: func(n *dto.Notification) bool {
				st, err := os.Stat(filepath.Join(tmpDir, "stock-format-test.notify"))
				return err == nil && n != nil && n.Timestamp.Equal(st.ModTime())
			},
		},
		{
			// 9999-12-31T23:59:59Z. MarshalJSON validates the year in the
			// time's own location, so whatever the host timezone, an accepted
			// epoch must produce a marshalable notification.
			name:    "epoch at the marshalable boundary",
			content: "timestamp=253402300799\nevent=\"Test\"\nsubject=\"S\"\ndescription=\"D\"\nimportance=\"warning\"\nlink=\"\"\n",
			checkFunc: func(n *dto.Notification) bool {
				if n == nil || n.Timestamp.Unix() != 253402300799 {
					return false
				}
				_, err := json.Marshal(n)
				return err == nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filePath := filepath.Join(tmpDir, "stock-format-test.notify")
			if err := os.WriteFile(filePath, []byte(tt.content), 0644); err != nil {
				t.Fatalf("Failed to write test file: %v", err)
			}
			defer os.Remove(filePath) //nolint:errcheck

			notif := ParseNotificationFile(filePath, "unread")

			if !tt.checkFunc(notif) {
				t.Errorf("Notification check failed: %+v", notif)
			}
		})
	}
}

func TestCollectNotificationList_ReadsUnreadAndArchiveWithOverview(t *testing.T) {
	tmpDir := t.TempDir()
	unreadDir := filepath.Join(tmpDir, "unread")
	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(unreadDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Subdirectory named *.notify should be ignored.
	if err := os.MkdirAll(filepath.Join(unreadDir, "sub.notify"), 0755); err != nil {
		t.Fatal(err)
	}
	// Non-.notify file should be ignored.
	if err := os.WriteFile(filepath.Join(unreadDir, "notes.txt"), []byte("ignored"), 0644); err != nil {
		t.Fatal(err)
	}

	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	write(unreadDir, "u_normal.notify", "timestamp=1751500010\nevent=\"Normal\"\nsubject=\"S1\"\ndescription=\"D1\"\nimportance=\"normal\"\nlink=\"/a\"\n")
	write(unreadDir, "u_warn.notify", "timestamp=1751500020\nevent=\"Warn\"\nsubject=\"S2\"\ndescription=\"D2\"\nimportance=\"warning\"\nlink=\"/b\"\n")
	write(archiveDir, "a_alert.notify", "timestamp=1751500030\nevent=\"Alert\"\nsubject=\"S3\"\ndescription=\"D3\"\nimportance=\"alert\"\n")

	list := CollectNotificationList(unreadDir, archiveDir)
	if list == nil {
		t.Fatal("CollectNotificationList returned nil")
	}
	if list.Overview.Unread.Info != 1 || list.Overview.Unread.Warning != 1 || list.Overview.Unread.Alert != 0 || list.Overview.Unread.Total != 2 {
		t.Errorf("unexpected unread overview: %+v", list.Overview.Unread)
	}
	if list.Overview.Archive.Info != 0 || list.Overview.Archive.Warning != 0 || list.Overview.Archive.Alert != 1 || list.Overview.Archive.Total != 1 {
		t.Errorf("unexpected archive overview: %+v", list.Overview.Archive)
	}
	if len(list.Notifications) != 3 {
		t.Fatalf("len(Notifications) = %d, want 3", len(list.Notifications))
	}
	// Unread should be sorted newest-first before archived.
	if list.Notifications[0].ID != "u_warn.notify" || list.Notifications[1].ID != "u_normal.notify" || list.Notifications[2].ID != "a_alert.notify" {
		t.Errorf("unexpected order: %q, %q, %q", list.Notifications[0].ID, list.Notifications[1].ID, list.Notifications[2].ID)
	}
}

func TestParseNotificationFile_RejectsSymlinkDirectoryAndBoundsSize(t *testing.T) {
	tmpDir := t.TempDir()

	// Target file outside the notification directory.
	targetDir := t.TempDir()
	targetFile := filepath.Join(targetDir, "target.notify")
	if err := os.WriteFile(targetFile, []byte("timestamp=1751500000\nevent=\"Secret\"\nimportance=\"alert\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink named *.notify must be rejected by ParseNotificationFile and CollectNotificationsFromDir.
	symlinkPath := filepath.Join(tmpDir, "evil_link.notify")
	if err := os.Symlink(targetFile, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if got := ParseNotificationFile(symlinkPath, "unread"); got != nil {
		t.Errorf("ParseNotificationFile(symlink) = %+v, want nil", got)
	}

	// Directory named *.notify must be rejected.
	dirPath := filepath.Join(tmpDir, "evil_dir.notify")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ParseNotificationFile(dirPath, "unread"); got != nil {
		t.Errorf("ParseNotificationFile(dir) = %+v, want nil", got)
	}

	// CollectNotificationsFromDir skips both symlink and directory.
	if list := CollectNotificationsFromDir(tmpDir, "unread"); len(list) != 0 {
		t.Errorf("CollectNotificationsFromDir returned %d items, want 0", len(list))
	}

	// Nonexistent file returns nil.
	if got := ParseNotificationFile(filepath.Join(tmpDir, "does_not_exist.notify"), "unread"); got != nil {
		t.Errorf("ParseNotificationFile(missing) = %+v, want nil", got)
	}

	// Unreadable regular file returns nil (when running non-root).
	if os.Geteuid() != 0 {
		unreadablePath := filepath.Join(tmpDir, "unreadable.notify")
		if err := os.WriteFile(unreadablePath, []byte("timestamp=1751500000\nevent=\"NoRead\"\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadablePath, 0o644) })
		if got := ParseNotificationFile(unreadablePath, "unread"); got != nil {
			t.Errorf("ParseNotificationFile(unreadable) = %+v, want nil", got)
		}
		_ = os.Remove(unreadablePath)
	}

	// Oversized file (>MaxNotificationFileSize) MUST return nil rather than a
	// truncated partial notification.
	bigPath := filepath.Join(tmpDir, "big.notify")
	bigContent := "timestamp=1751500000\nevent=\"Big\"\nimportance=\"warning\"\ndescription=\"" +
		strings.Repeat("x", MaxNotificationFileSize+4096) + "\"\nlink=\"/AfterLimit\"\n"
	if err := os.WriteFile(bigPath, []byte(bigContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ParseNotificationFile(bigPath, "unread"); got != nil {
		t.Errorf("ParseNotificationFile(oversized) = %+v, want nil", got)
	}
	if list := CollectNotificationsFromDir(tmpDir, "unread"); len(list) != 0 {
		t.Errorf("CollectNotificationsFromDir included oversized file: got %d items, want 0", len(list))
	}

	// Exact boundary (len == MaxNotificationFileSize) MUST parse completely.
	exactPath := filepath.Join(tmpDir, "exact.notify")
	prefix := "timestamp=1751500000\nevent=\"Exact\"\nimportance=\"alert\"\ndescription=\""
	suffix := "\"\nlink=\"/Boundary\"\n"
	padLen := MaxNotificationFileSize - len(prefix) - len(suffix)
	exactContent := prefix + strings.Repeat("a", padLen) + suffix
	if len(exactContent) != MaxNotificationFileSize {
		t.Fatalf("exactContent len = %d, want %d", len(exactContent), MaxNotificationFileSize)
	}
	if err := os.WriteFile(exactPath, []byte(exactContent), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ParseNotificationFile(exactPath, "unread")
	if got == nil {
		t.Fatal("ParseNotificationFile(exact boundary) returned nil, want parsed notification")
	}
	if got.Title != "Exact" || got.Importance != "alert" || got.Link != "/Boundary" || len(got.Description) != padLen {
		t.Errorf("unexpected exact-boundary parsed notification: title=%q imp=%q link=%q descLen=%d",
			got.Title, got.Importance, got.Link, len(got.Description))
	}
}
