package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	// UserScriptsBasePath is the base directory for user scripts
	UserScriptsBasePath = "/boot/config/plugins/user.scripts/scripts"

	maxUserScriptReadBytes        = 256 * 1024      // 256 KiB script body preview cap
	maxUserScriptHashBytes        = 8 * 1024 * 1024 // 8 MiB file hash cap
	maxUserScriptDescriptionBytes = 16 * 1024       // 16 KiB description cap
)

var (
	userScriptsBasePath = UserScriptsBasePath
	userScriptsTmpPath  = "/tmp/user.scripts/tmpScripts"

	// ErrInvalidUserScriptTarget indicates invalid script name, symlink escape, or non-regular target.
	ErrInvalidUserScriptTarget = errors.New("invalid user script target")
	// ErrUserScriptNotFound indicates the requested user script does not exist.
	ErrUserScriptNotFound = errors.New("user script not found")
)

// ListUserScripts returns a list of all available user scripts
func ListUserScripts() ([]dto.UserScriptInfo, error) {
	scripts := []dto.UserScriptInfo{}

	// Check if user scripts directory exists
	if _, err := os.Stat(userScriptsBasePath); os.IsNotExist(err) {
		logger.Warning("User scripts directory does not exist: %s", userScriptsBasePath)
		return scripts, nil
	}

	// Read all subdirectories in the user scripts directory
	entries, err := os.ReadDir(userScriptsBasePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read user scripts directory: %w", err)
	}

	for _, entry := range entries {
		// Skip files and macOS metadata files
		if !entry.IsDir() {
			continue
		}

		scriptName := entry.Name()
		scriptDir := filepath.Join(userScriptsBasePath, scriptName)
		scriptPath := filepath.Join(scriptDir, "script")
		descriptionPath := filepath.Join(scriptDir, "description")

		// Check if script file exists
		scriptInfo, err := os.Stat(scriptPath)
		if err != nil {
			logger.Debug("Script file not found for %s: %v", scriptName, err)
			continue
		}

		// Read description if it exists
		description := ""
		// #nosec G304 - descriptionPath is constructed from trusted userscripts directory
		if descData, err := os.ReadFile(descriptionPath); err == nil {
			description = strings.TrimSpace(string(descData))
		}

		// Check if script is executable (has read permission at minimum)
		executable := scriptInfo.Mode().Perm()&0400 != 0

		scripts = append(scripts, dto.UserScriptInfo{
			Name:         scriptName,
			Description:  description,
			Path:         scriptPath,
			Executable:   executable,
			LastModified: scriptInfo.ModTime(),
		})
	}

	logger.Debug("Found %d user scripts", len(scripts))
	return scripts, nil
}

// GetUserScript returns the bounded raw contents, size, SHA-256 hash,
// executable status, last_modified timestamp, and optional last_run timestamp
// for a registered User Script while preventing path traversal and symlink escapes.
func GetUserScript(scriptName string) (*dto.UserScriptDetail, error) {
	if err := lib.ValidateUserScriptName(scriptName); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidUserScriptTarget, err)
	}

	scriptPath, scriptInfo, err := resolveUserScriptFile(userScriptsBasePath, scriptName, "script")
	if err != nil {
		return nil, err
	}
	if scriptInfo.Size() > maxUserScriptHashBytes {
		return nil, fmt.Errorf("%w: script %s size (%d bytes) exceeds maximum inspect limit (%d bytes)",
			ErrInvalidUserScriptTarget, scriptName, scriptInfo.Size(), maxUserScriptHashBytes)
	}

	// #nosec G304 -- scriptPath has been validated and symlink-contained inside userScriptsBasePath.
	f, err := os.Open(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open script %s: %w", scriptName, err)
	}
	defer func() { _ = f.Close() }()

	hasher := sha256.New()
	totalBytes, err := io.Copy(hasher, io.LimitReader(f, maxUserScriptHashBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read script %s: %w", scriptName, err)
	}
	if totalBytes > maxUserScriptHashBytes {
		return nil, fmt.Errorf("%w: script %s exceeds maximum inspect limit (%d bytes)",
			ErrInvalidUserScriptTarget, scriptName, maxUserScriptHashBytes)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("failed to rewind script %s: %w", scriptName, err)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(f, maxUserScriptReadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read script body %s: %w", scriptName, err)
	}
	truncated := len(bodyBytes) > maxUserScriptReadBytes
	if truncated {
		bodyBytes = bodyBytes[:maxUserScriptReadBytes]
	}

	description := ""
	if descPath, _, descErr := resolveUserScriptFile(userScriptsBasePath, scriptName, "description"); descErr == nil {
		// #nosec G304 -- descPath validated and symlink-contained inside userScriptsBasePath.
		if descFile, openErr := os.Open(descPath); openErr == nil {
			defer func() { _ = descFile.Close() }()
			if descData, readErr := io.ReadAll(io.LimitReader(descFile, maxUserScriptDescriptionBytes)); readErr == nil {
				description = strings.TrimSpace(string(descData))
			}
		}
	}

	var lastRun *time.Time
	if _, logInfo, logErr := resolveUserScriptFile(userScriptsTmpPath, scriptName, "log.txt"); logErr == nil {
		mod := logInfo.ModTime()
		lastRun = &mod
	}

	return &dto.UserScriptDetail{
		Name:         scriptName,
		Description:  description,
		Path:         filepath.Join(userScriptsBasePath, scriptName, "script"),
		Body:         string(bodyBytes),
		Size:         scriptInfo.Size(),
		SHA256:       hex.EncodeToString(hasher.Sum(nil)),
		Truncated:    truncated,
		Executable:   scriptInfo.Mode().Perm()&0400 != 0,
		LastModified: scriptInfo.ModTime(),
		LastRun:      lastRun,
	}, nil
}

// ExecuteUserScript executes a user script without positional arguments.
func ExecuteUserScript(scriptName string, background bool, wait bool) (*dto.UserScriptExecuteResponse, error) {
	return ExecuteUserScriptWithArgs(context.Background(), scriptName, background, wait, nil)
}

// ExecuteUserScriptWithArgs executes a user script, optionally passing validated
// positional arguments as separate argv entries with zero shell interpolation.
func ExecuteUserScriptWithArgs(ctx context.Context, scriptName string, background bool, wait bool, args []string) (*dto.UserScriptExecuteResponse, error) {
	if err := lib.ValidateUserScriptName(scriptName); err != nil {
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Error:      fmt.Sprintf("Invalid script name: %v", err),
		}, fmt.Errorf("%w: %v", ErrInvalidUserScriptTarget, err)
	}

	if err := lib.ValidateUserScriptArgs(args); err != nil {
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Error:      fmt.Sprintf("Invalid script arguments: %v", err),
		}, fmt.Errorf("%w: %v", ErrInvalidUserScriptTarget, err)
	}

	argsCopy := slices.Clone(args)

	realPath, _, err := resolveUserScriptFile(userScriptsBasePath, scriptName, "script")
	if err != nil {
		errMsg := fmt.Sprintf("Script not found: %s", scriptName)
		if errors.Is(err, ErrInvalidUserScriptTarget) {
			errMsg = err.Error()
		}
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Args:       argsCopy,
			Error:      errMsg,
		}, err
	}

	// Execute script based on options
	if background && !wait {
		return executeScriptBackground(realPath, scriptName, argsCopy)
	}
	if wait {
		return executeScriptWait(ctx, realPath, scriptName, argsCopy)
	}
	return executeScriptBackground(realPath, scriptName, argsCopy)
}

func resolveUserScriptFile(baseDir, scriptName, filename string) (string, os.FileInfo, error) {
	baseReal, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("%w: %s", ErrUserScriptNotFound, scriptName)
		}
		return "", nil, fmt.Errorf("failed to resolve base directory: %w", err)
	}

	logicalPath := filepath.Join(baseReal, scriptName, filename)
	if _, err := os.Lstat(logicalPath); err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("%w: %s", ErrUserScriptNotFound, scriptName)
		}
		return "", nil, fmt.Errorf("failed to stat target: %w", err)
	}

	realPath, err := filepath.EvalSymlinks(logicalPath)
	if err != nil {
		return "", nil, fmt.Errorf("failed to resolve script path: %w", err)
	}

	rel, err := filepath.Rel(baseReal, realPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", nil, fmt.Errorf("%w: script path %q escapes base directory", ErrInvalidUserScriptTarget, scriptName)
	}

	info, err := os.Stat(realPath)
	if err != nil {
		return "", nil, fmt.Errorf("failed to inspect resolved script: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%w: target %q is not a regular file (mode=%s)", ErrInvalidUserScriptTarget, scriptName, info.Mode().Type())
	}

	return realPath, info, nil
}

// executeScriptBackground executes a script in the background without waiting
// for completion. It uses os.StartProcess with direct arguments to avoid shell
// interpolation (CWE-78 prevention) and redirects stdio to /dev/null so the
// API request is not blocked.
func executeScriptBackground(scriptPath string, scriptName string, args []string) (*dto.UserScriptExecuteResponse, error) {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		err = fmt.Errorf("open %s: %w", os.DevNull, err)
		logger.Error("Failed to prepare background execution for user script %s: %v", scriptName, err)
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Args:       args,
			Error:      fmt.Sprintf("Failed to execute script: %v", err),
		}, err
	}
	defer func() {
		if closeErr := devNull.Close(); closeErr != nil {
			logger.Error("Failed to close %s for user script %s: %v", os.DevNull, scriptName, closeErr)
		}
	}()

	procAttr := &os.ProcAttr{
		Files: []*os.File{devNull, devNull, devNull},
	}

	argv := make([]string, 0, 2+len(args))
	argv = append(argv, "bash", scriptPath)
	argv = append(argv, args...)

	proc, err := os.StartProcess("/bin/bash", argv, procAttr)
	if err != nil {
		err = fmt.Errorf("start background script %s: %w", scriptName, err)
		logger.Error("Failed to execute user script %s in background: %v", scriptName, err)
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Args:       args,
			Error:      fmt.Sprintf("Failed to execute script: %v", err),
		}, err
	}

	// Reap the child in a background goroutine to prevent zombie processes.
	go func() {
		if _, err := proc.Wait(); err != nil {
			logger.Warning("Background script %s exited with error: %v", scriptName, err)
		}
	}()

	logger.Info("User script %s started in background (pid=%d, args=%d)", scriptName, proc.Pid, len(args))
	return &dto.UserScriptExecuteResponse{
		Success:    true,
		ScriptName: scriptName,
		Args:       args,
		PID:        proc.Pid,
		Message:    fmt.Sprintf("Script %s started in background", scriptName),
	}, nil
}

// executeScriptWait executes a script with optional positional arguments and waits for completion.
func executeScriptWait(ctx context.Context, scriptPath string, scriptName string, args []string) (*dto.UserScriptExecuteResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	cmdArgs := make([]string, 0, 1+len(args))
	cmdArgs = append(cmdArgs, scriptPath)
	cmdArgs = append(cmdArgs, args...)

	startTime := time.Now()
	output, err := lib.ExecCommandOutputWithContext(opCtx, "/bin/bash", cmdArgs...)
	duration := time.Since(startTime)
	output = strings.TrimSuffix(output, "\n")

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
		logger.Error("User script %s failed after %v (exit_code=%d): %v", scriptName, duration, exitCode, err)
		return &dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Args:       args,
			ExitCode:   &exitCode,
			Error:      fmt.Sprintf("Script execution failed: %v", err),
			Output:     output,
		}, err
	}

	logger.Info("User script %s completed successfully in %v (args=%d)", scriptName, duration, len(args))
	return &dto.UserScriptExecuteResponse{
		Success:    true,
		ScriptName: scriptName,
		Args:       args,
		ExitCode:   &exitCode,
		Message:    fmt.Sprintf("Script %s completed successfully", scriptName),
		Output:     output,
	}, nil
}
