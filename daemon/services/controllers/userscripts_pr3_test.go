package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setupTempUserScripts(t *testing.T) (scriptsRoot, tmpRoot string) {
	t.Helper()
	scriptsRoot = t.TempDir()
	tmpRoot = t.TempDir()

	origBase := userScriptsBasePath
	origTmp := userScriptsTmpPath
	userScriptsBasePath = scriptsRoot
	userScriptsTmpPath = tmpRoot
	t.Cleanup(func() {
		userScriptsBasePath = origBase
		userScriptsTmpPath = origTmp
	})
	return scriptsRoot, tmpRoot
}

func TestGetUserScriptSuccessTruncationAndSecurity(t *testing.T) {
	scriptsRoot, tmpRoot := setupTempUserScripts(t)

	// Valid script with description and last_run log
	dir := filepath.Join(scriptsRoot, "backup-media")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/bash\necho \"$1\"\n"
	scriptPath := filepath.Join(dir, "script")
	if err := os.WriteFile(scriptPath, []byte(body), 0o750); err != nil { // #nosec G306 -- test executable script
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "description"), []byte("  Nightly backup script \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpLogDir := filepath.Join(tmpRoot, "backup-media")
	if err := os.MkdirAll(tmpLogDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpLogDir, "log.txt"), []byte("last run log\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	listed, err := ListUserScripts()
	if err != nil || len(listed) != 1 || listed[0].Name != "backup-media" || listed[0].Description != "Nightly backup script" {
		t.Fatalf("ListUserScripts = %+v, err=%v", listed, err)
	}

	detail, err := GetUserScript("backup-media")
	if err != nil {
		t.Fatalf("GetUserScript failed: %v", err)
	}
	wantHash := sha256.Sum256([]byte(body))
	if detail.Name != "backup-media" ||
		detail.Description != "Nightly backup script" ||
		detail.Body != body ||
		detail.Size != int64(len(body)) ||
		detail.SHA256 != hex.EncodeToString(wantHash[:]) ||
		detail.Truncated ||
		!detail.Executable ||
		detail.LastModified.IsZero() ||
		detail.LastRun == nil {
		t.Fatalf("unexpected UserScriptDetail: %+v", detail)
	}

	// Truncation when > maxUserScriptReadBytes
	largeDir := filepath.Join(scriptsRoot, "big-script")
	if err := os.MkdirAll(largeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	largeBody := strings.Repeat("a", maxUserScriptReadBytes+100)
	if err := os.WriteFile(filepath.Join(largeDir, "script"), []byte(largeBody), 0o600); err != nil {
		t.Fatal(err)
	}
	bigDetail, err := GetUserScript("big-script")
	if err != nil {
		t.Fatalf("GetUserScript(big-script) failed: %v", err)
	}
	if !bigDetail.Truncated || len(bigDetail.Body) != maxUserScriptReadBytes || bigDetail.Size != int64(len(largeBody)) {
		t.Fatalf("expected truncated body at %d, got truncated=%v len=%d size=%d", maxUserScriptReadBytes, bigDetail.Truncated, len(bigDetail.Body), bigDetail.Size)
	}

	// Oversized file > maxUserScriptHashBytes rejected cleanly
	hugeDir := filepath.Join(scriptsRoot, "huge-script")
	if err := os.MkdirAll(hugeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	hugePath := filepath.Join(hugeDir, "script")
	if err := os.WriteFile(hugePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(hugePath, maxUserScriptHashBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := GetUserScript("huge-script"); !errors.Is(err, ErrInvalidUserScriptTarget) {
		t.Fatalf("expected ErrInvalidUserScriptTarget for oversized script, got %v", err)
	}

	// Symlink escape rejected (CWE-22)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeDir := filepath.Join(scriptsRoot, "symlink-escape")
	if err := os.MkdirAll(escapeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(escapeDir, "script")); err != nil {
		t.Fatal(err)
	}
	if _, err := GetUserScript("symlink-escape"); !errors.Is(err, ErrInvalidUserScriptTarget) {
		t.Fatalf("expected ErrInvalidUserScriptTarget for symlink escape, got %v", err)
	}

	// FIFO rejected as non-regular file
	fifoDir := filepath.Join(scriptsRoot, "fifo-script")
	if err := os.MkdirAll(fifoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoDir, "script"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := GetUserScript("fifo-script"); !errors.Is(err, ErrInvalidUserScriptTarget) {
		t.Fatalf("expected ErrInvalidUserScriptTarget for FIFO, got %v", err)
	}

	// Validation & missing errors
	if _, err := GetUserScript("../bad"); !errors.Is(err, ErrInvalidUserScriptTarget) {
		t.Fatalf("expected ErrInvalidUserScriptTarget for traversal, got %v", err)
	}
	if _, err := GetUserScript("does-not-exist"); !errors.Is(err, ErrUserScriptNotFound) {
		t.Fatalf("expected ErrUserScriptNotFound for missing script, got %v", err)
	}
}

func TestExecuteUserScriptWithArgsWaitAndBackground(t *testing.T) {
	scriptsRoot, _ := setupTempUserScripts(t)

	// Wait script prints argv count and each argument separated cleanly
	waitDir := filepath.Join(scriptsRoot, "echo-args")
	if err := os.MkdirAll(waitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	waitScript := "#!/bin/bash\nprintf 'count=%d\\n' \"$#\"\nfor a in \"$@\"; do\n  printf 'arg=[%s]\\n' \"$a\"\ndone\n"
	if err := os.WriteFile(filepath.Join(waitDir, "script"), []byte(waitScript), 0o750); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}

	args := []string{"two words", "; echo INJECTED", "$(id)", `'single' & "double"`}
	resp, err := ExecuteUserScriptWithArgs(context.Background(), "echo-args", false, true, args)
	if err != nil {
		t.Fatalf("ExecuteUserScriptWithArgs(wait) failed: %v", err)
	}
	if !resp.Success || resp.ScriptName != "echo-args" || resp.ExitCode == nil || *resp.ExitCode != 0 || !slices.Equal(resp.Args, args) {
		t.Fatalf("unexpected wait response: %+v", resp)
	}
	wantOut := "count=4\narg=[two words]\narg=[; echo INJECTED]\narg=[$(id)]\narg=['single' & \"double\"]"
	if resp.Output != wantOut {
		t.Fatalf("wait output mismatch (possible shell interpolation):\ngot:  %q\nwant: %q", resp.Output, wantOut)
	}

	// Non-zero exit code captured cleanly
	failDir := filepath.Join(scriptsRoot, "fail-script")
	if err := os.MkdirAll(failDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failDir, "script"), []byte("#!/bin/bash\necho failing\nexit 7\n"), 0o750); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	failResp, failErr := ExecuteUserScriptWithArgs(context.Background(), "fail-script", false, true, []string{"p1"})
	if failErr == nil || failResp.Success || failResp.ExitCode == nil || *failResp.ExitCode != 7 || !strings.Contains(failResp.Output, "failing") {
		t.Fatalf("expected exit_code=7 and output, got resp=%+v err=%v", failResp, failErr)
	}

	// Background mode writes positional args verbatim via os.StartProcess without shell expansion.
	outFile := filepath.Join(t.TempDir(), "bg.out")
	bgDir := filepath.Join(scriptsRoot, "bg-args")
	if err := os.MkdirAll(bgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	bgScript := "#!/bin/bash\nprintf '%s|%s\\n' \"$2\" \"$3\" > \"$1\"\n"
	if err := os.WriteFile(filepath.Join(bgDir, "script"), []byte(bgScript), 0o750); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	bgArgs := []string{outFile, "hello world", "$(nope);touch /tmp/nope"}
	bgResp, err := ExecuteUserScriptWithArgs(context.Background(), "bg-args", true, false, bgArgs)
	if err != nil {
		t.Fatalf("ExecuteUserScriptWithArgs(background) failed: %v", err)
	}
	if !bgResp.Success || bgResp.PID <= 0 || !slices.Equal(bgResp.Args, bgArgs) {
		t.Fatalf("unexpected background response: %+v", bgResp)
	}

	deadline := time.Now().Add(3 * time.Second)
	var bgData []byte
	for time.Now().Before(deadline) {
		bgData, err = os.ReadFile(outFile) // #nosec G304 -- test output file
		if err == nil && len(bgData) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if string(bgData) != "hello world|$(nope);touch /tmp/nope\n" {
		t.Fatalf("background script output mismatch: got %q (err=%v)", string(bgData), err)
	}

	// Validation errors fail before execution
	if _, err := ExecuteUserScriptWithArgs(context.Background(), "echo-args", false, true, []string{"bad\x00"}); !errors.Is(err, ErrInvalidUserScriptTarget) {
		t.Fatalf("expected ErrInvalidUserScriptTarget for bad arg, got %v", err)
	}
}
