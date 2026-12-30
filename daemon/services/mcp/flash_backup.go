package mcp

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// SetFlashBackupController sets the flash drive backup controller used by the
// backup_flash_drive MCP tool (primarily for tests).
func (s *Server) SetFlashBackupController(ctrl *controllers.FlashBackupController) {
	if ctrl != nil && s.cacheProvider != nil {
		ctrl.SetSystemInfoFnIfNil(s.cacheProvider.GetSystemCache)
	}
	s.flashBackupMu.Lock()
	s.flashBackupController = ctrl
	s.flashBackupMu.Unlock()
}

// GetFlashBackupController returns the shared flash drive backup controller,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetFlashBackupController() *controllers.FlashBackupController {
	s.flashBackupMu.RLock()
	ctrl := s.flashBackupController
	s.flashBackupMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.flashBackupMu.Lock()
	defer s.flashBackupMu.Unlock()
	if s.flashBackupController != nil {
		return s.flashBackupController
	}
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		if apiCtrl := apiServer.GetFlashBackupController(); apiCtrl != nil {
			s.flashBackupController = apiCtrl
			return apiCtrl
		}
	}
	var sysFn func() *dto.SystemInfo
	if s.cacheProvider != nil {
		sysFn = s.cacheProvider.GetSystemCache
	}
	s.flashBackupController = controllers.NewFlashBackupController(controllers.FlashBackupOptions{
		SystemInfoFn: sysFn,
	})
	return s.flashBackupController
}

type backupFlashDriveArgs struct {
	DestinationDir   string `json:"destination_dir" jsonschema:"Absolute path to an existing persistent directory strictly under /mnt/ (for example /mnt/user/backups/flash) where the ZIP backup archive will be saved"`
	CompressionLevel *int   `json:"compression_level,omitempty" jsonschema:"Optional ZIP compression level from 0 (store only) to 9 (maximum deflate compression); defaults to 6"`
	Confirm          bool   `json:"confirm,omitempty" jsonschema:"Required to execute this action (must be true unless tool policy is allow)"`
}

func flashBackupErrorResult(prefix string, err error) (*mcp.CallToolResult, any, error) {
	res := textResult(fmt.Sprintf("%s: %v", prefix, err))
	res.IsError = true
	return res, nil, nil
}

func checkFlashBackupHTTPAuth(callReq *mcp.CallToolRequest) *mcp.CallToolResult {
	if callReq == nil || callReq.Extra == nil || callReq.Extra.Header == nil {
		return nil
	}
	if !api.HasMCPRequestCredential(callReq.Extra.TokenInfo) {
		logger.Warning("MCP: rejected unauthenticated HTTP backup_flash_drive call")
		res := textResult("Flash backup creation over HTTP MCP requires a verified bearer API token")
		res.IsError = true
		return res
	}
	if principal := api.MCPRequestPrincipal(callReq.Extra.TokenInfo); principal != nil && !principal.IsAdmin() {
		logger.Warning("MCP: rejected non-admin HTTP backup_flash_drive call for role=%s", principal.Role)
		res := textResult("Permission denied: flash backup creation over HTTP MCP requires the admin role")
		res.IsError = true
		return res
	}
	return nil
}

// registerFlashBackupTools registers MCP tools for creating local Unraid USB
// flash drive (/boot) backups.
func (s *Server) registerFlashBackupTools() {
	addWriteTool(s, &mcp.Tool{
		Name: "backup_flash_drive",
		Description: "Create a native pure-Go ZIP backup of the Unraid USB flash drive (/boot) and atomically save it with 0600 permissions inside a validated existing directory strictly under /mnt/. " +
			"Excludes Unraid's native top-level skip list, skips symlinks and non-regular files, verifies at least 1.5x free space before writing, and returns metadata only (filename, path, size_bytes, sha256, duration_ms, timestamp)—never raw archive bytes or /boot contents. " +
			"Requires confirm=true unless tool policy is allow.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(ctx context.Context, callReq *mcp.CallToolRequest, args backupFlashDriveArgs) (*mcp.CallToolResult, any, error) {
		if denied := checkFlashBackupHTTPAuth(callReq); denied != nil {
			return denied, nil, nil
		}

		if !args.Confirm {
			return textResult("Flash drive backup requires confirm=true. This writes an unredacted ZIP backup of /boot (containing host configuration and keys) to the specified directory under /mnt/ with 0600 permissions."), nil, nil
		}

		logger.Info("MCP: backup_flash_drive(destination_dir=%q, compression_level_set=%v)", args.DestinationDir, args.CompressionLevel != nil)

		req := &dto.FlashBackupRequest{
			DestinationDir:   args.DestinationDir,
			CompressionLevel: args.CompressionLevel,
		}

		resp, err := s.GetFlashBackupController().SaveBackupWithReady(ctx, req, func() error {
			// Clear the HTTP write deadline only after verified-credential check,
			// confirm=true, input validation, single-flight lock, /boot preflight,
			// and destination free-space check all succeed.
			clearHTTPWriteDeadline(ctx)
			return nil
		})
		if err != nil {
			logger.Error("MCP: backup_flash_drive failed: %v", err)
			return flashBackupErrorResult("Failed to create flash drive backup", err)
		}
		return jsonResult(resp)
	})
}
