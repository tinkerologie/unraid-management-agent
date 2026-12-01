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

func TestGetUserScript(t *testing.T) {
	t.Run("valid script with description, last_run, and list skipping non-scripts", func(t *testing.T) {
		scriptsRoot, tmpRoot := setupTempUserScripts(t)
		if err := os.WriteFile(filepath.Join(scriptsRoot, ".DS_Store"), []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(scriptsRoot, "empty-subdir"), 0o750); err != nil {
			t.Fatal(err)
		}

		dir := filepath.Join(scriptsRoot, "backup-media")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		body := "#!/bin/bash\necho \"$1\"\n"
		if err := os.WriteFile(filepath.Join(dir, "script"), []byte(body), 0o750); err != nil { // #nosec G306 -- test executable script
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
	})

	t.Run("truncates body at 256 KiB and bounds oversized description", func(t *testing.T) {
		scriptsRoot, _ := setupTempUserScripts(t)
		largeDir := filepath.Join(scriptsRoot, "big-script")
		if err := os.MkdirAll(largeDir, 0o750); err != nil {
			t.Fatal(err)
		}
		largeBody := strings.Repeat("a", maxUserScriptReadBytes+100)
		if err := os.WriteFile(filepath.Join(largeDir, "script"), []byte(largeBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(largeDir, "description"), []byte(strings.Repeat("d", maxUserScriptDescriptionBytes+500)), 0o600); err != nil {
			t.Fatal(err)
		}

		bigDetail, err := GetUserScript("big-script")
		if err != nil {
			t.Fatalf("GetUserScript(big-script) failed: %v", err)
		}
		if !bigDetail.Truncated || len(bigDetail.Body) != maxUserScriptReadBytes || bigDetail.Size != int64(len(largeBody)) {
			t.Fatalf("expected truncated body at %d, got truncated=%v len=%d size=%d", maxUserScriptReadBytes, bigDetail.Truncated, len(bigDetail.Body), bigDetail.Size)
		}
		if len(bigDetail.Description) != maxUserScriptDescriptionBytes {
			t.Fatalf("expected description bounded to %d, got %d", maxUserScriptDescriptionBytes, len(bigDetail.Description))
		}
	})

	errorCases := []struct {
		name       string
		scriptName string
		setup      func(t *testing.T, scriptsRoot string)
		wantErr    error
	}{
		{
			name:       "oversized file exceeds hash limit",
			scriptName: "huge-script",
			setup: func(t *testing.T, scriptsRoot string) {
				d := filepath.Join(scriptsRoot, "huge-script")
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(d, "script")
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(p, maxUserScriptHashBytes+1); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrInvalidUserScriptTarget,
		},
		{
			name:       "symlink escape outside scripts base (CWE-22)",
			scriptName: "symlink-escape",
			setup: func(t *testing.T, scriptsRoot string) {
				outside := filepath.Join(t.TempDir(), "secret.txt")
				if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
					t.Fatal(err)
				}
				d := filepath.Join(scriptsRoot, "symlink-escape")
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(d, "script")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrInvalidUserScriptTarget,
		},
		{
			name:       "FIFO rejected as non-regular file",
			scriptName: "fifo-script",
			setup: func(t *testing.T, scriptsRoot string) {
				d := filepath.Join(scriptsRoot, "fifo-script")
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(filepath.Join(d, "script"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrInvalidUserScriptTarget,
		},
		{
			name:       "path traversal script name rejected",
			scriptName: "../bad",
			wantErr:    ErrInvalidUserScriptTarget,
		},
		{
			name:       "missing script returns not found",
			scriptName: "does-not-exist",
			wantErr:    ErrUserScriptNotFound,
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			scriptsRoot, _ := setupTempUserScripts(t)
			if tc.setup != nil {
				tc.setup(t, scriptsRoot)
			}
			_, err := GetUserScript(tc.scriptName)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("GetUserScript(%q) err = %v, want %v", tc.scriptName, err, tc.wantErr)
			}
		})
	}
}

func TestExecuteUserScriptWithArgsWaitAndBackground(t *testing.T) {
	scriptsRoot, _ := setupTempUserScripts(t)

	waitDir := filepath.Join(scriptsRoot, "echo-args")
	if err := os.MkdirAll(waitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	waitScript := "#!/bin/bash\nprintf 'count=%d\\n' \"$#\"\nfor a in \"$@\"; do\n  printf 'arg=[%s]\\n' \"$a\"\ndone\n"
	if err := os.WriteFile(filepath.Join(waitDir, "script"), []byte(waitScript), 0o750); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}

	t.Run("wait mode passes positional args verbatim", func(t *testing.T) {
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
	})

	t.Run("wait mode captures non-zero exit code", func(t *testing.T) {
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
	})

	t.Run("wait mode respects canceled caller context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		resp, err := ExecuteUserScriptWithArgs(ctx, "echo-args", false, true, nil)
		if err == nil || resp.Success || resp.ExitCode == nil || *resp.ExitCode != -1 {
			t.Fatalf("expected canceled wait execution with exitCode=-1, got resp=%+v err=%v", resp, err)
		}
	})

	t.Run("background and default modes pass positional args verbatim", func(t *testing.T) {
		for _, bgFlag := range []bool{true, false} {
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
			bgResp, err := ExecuteUserScriptWithArgs(context.Background(), "bg-args", bgFlag, false, bgArgs)
			if err != nil {
				t.Fatalf("ExecuteUserScriptWithArgs(bg=%v) failed: %v", bgFlag, err)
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
		}
	})

	t.Run("wait mode handles nil caller context", func(t *testing.T) {
		//nolint:staticcheck // intentionally verify nil context fallback in executeScriptWait
		resp, err := ExecuteUserScriptWithArgs(nil, "echo-args", false, true, []string{"nilctx"})
		if err != nil || !resp.Success || resp.ExitCode == nil || *resp.ExitCode != 0 {
			t.Fatalf("expected nil context wait execution to succeed, got resp=%+v err=%v", resp, err)
		}
	})

	t.Run("background mode handles non-zero exit without panic", func(t *testing.T) {
		bgFailDir := filepath.Join(scriptsRoot, "bg-fail")
		if err := os.MkdirAll(bgFailDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bgFailDir, "script"), []byte("#!/bin/bash\nexit 5\n"), 0o750); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		resp, err := ExecuteUserScriptWithArgs(context.Background(), "bg-fail", true, false, nil)
		if err != nil || !resp.Success || resp.PID <= 0 {
			t.Fatalf("expected background launch to succeed, got resp=%+v err=%v", resp, err)
		}
		time.Sleep(150 * time.Millisecond)
	})

	t.Run("invalid argument fails before execution", func(t *testing.T) {
		if _, err := ExecuteUserScriptWithArgs(context.Background(), "echo-args", false, true, []string{"bad\x00"}); !errors.Is(err, ErrInvalidUserScriptTarget) {
			t.Fatalf("expected ErrInvalidUserScriptTarget for bad arg, got %v", err)
		}
	})
}
