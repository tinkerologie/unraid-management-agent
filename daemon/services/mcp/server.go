// Package mcp provides a Model Context Protocol (MCP) server implementation for the Unraid Management Agent.
// It exposes Unraid system monitoring and control capabilities to AI agents via the standardized MCP protocol.
//
// Uses the official MCP Go SDK (github.com/modelcontextprotocol/go-sdk). The SDK negotiates the
// highest mutually-supported protocol version per connection. The default stateful transport keeps
// Mcp-Session-Id sessions and currently negotiates up to 2025-11-25.
//
// The /mcp-stateless endpoint also supports 2026-07-28 discovery and per-request metadata.
// Each request gets a temporary session. GET, DELETE, and server-to-client requests are unsupported.
// GetHTTPHandler wraps the stateful SDK handler to return an explicitly framed 405 Method Not Allowed
// (Allow: POST, DELETE) for sessionless GET probes and clears server read/write deadlines via
// http.ResponseController for valid-session SSE GET streams so long-lived streams do not time out.
// Supports two transports:
//   - Streamable HTTP: for remote connections (Claude, ChatGPT, Cursor, Copilot, Codex, Windsurf, Gemini, etc.)
//   - STDIO: for local connections on the Unraid server (newline-delimited JSON over stdin/stdout)
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/remediation"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

// CacheProvider provides monitoring data from the API server.
type CacheProvider interface {
	GetSystemCache() *dto.SystemInfo
	GetArrayCache() *dto.ArrayStatus
	GetDisksCache() []dto.DiskInfo
	GetSharesCache() []dto.ShareInfo
	GetDockerCache() []dto.ContainerInfo
	GetDockerContainer(context.Context, string) (*dto.ContainerDetail, error)
	GetVMsCache() []dto.VMInfo
	GetUPSCache() *dto.UPSStatus
	GetGPUCache() []*dto.GPUMetrics
	GetNetworkCache() []dto.NetworkInfo
	GetHardwareCache() *dto.HardwareInfo
	GetRegistrationCache() *dto.Registration
	GetNotificationsCache() *dto.NotificationList
	GetZFSPoolsCache() []dto.ZFSPool
	GetZFSDatasetsCache() []dto.ZFSDataset
	GetZFSSnapshotsCache() []dto.ZFSSnapshot
	GetZFSARCStatsCache() *dto.ZFSARCStats
	GetUnassignedCache() *dto.UnassignedDeviceList
	GetNUTCache() *dto.NUTResponse
	GetParityHistoryCache() *dto.ParityCheckHistory
	GetFanControlCache() *dto.FanControlStatus
	GetTuningCache() *dto.TuningInfo
	GetDockerNetworksCache() *dto.DockerNetworkList
	GetPluginUpdatesCache() *dto.PluginList
	GetOSUpdateCache() *dto.OSUpdateStatus
	GetMoverCache() *dto.MoverStatus
	GetStorageTopologyCache() *dto.StorageTopology
	GetNICCache() *dto.NICList
	GetPSUCache() *dto.PSUStatus
	// Logs
	ListLogFiles() []dto.LogFile
	GetLogContent(path, lines, start string) (*dto.LogFileContent, error)
	// Collectors
	GetCollectorsStatus() dto.CollectorsStatusResponse
	GetCollectorStatus(name string) (*dto.CollectorStatus, error)
	EnableCollector(name string) error
	DisableCollector(name string) error
	UpdateCollectorInterval(name string, interval int) error
	// Settings
	GetSystemSettings() *dto.SystemSettings
	GetDockerSettings() *dto.DockerSettings
	GetVMSettings() *dto.VMSettings
	GetDiskSettings() *dto.DiskSettings
	GetShareConfig(name string) *dto.ShareConfig
	// Network and Health
	GetNetworkAccessURLs() *dto.NetworkAccessURLs
	GetHealthStatus() map[string]any
}

// SystemControllerInterface defines the methods required for system power operations.
type SystemControllerInterface interface {
	Reboot() error
	Shutdown() error
}

// Server represents the MCP server that exposes Unraid capabilities to AI agents.
type Server struct {
	ctx                       *domain.Context
	mcpServer                 *mcp.Server
	httpHandler               *mcp.StreamableHTTPHandler
	statelessHTTPHandler      *mcp.StreamableHTTPHandler
	cacheProvider             CacheProvider
	alertEngine               *alerting.Engine
	alertStore                *alerting.Store
	watchdogRunner            *watchdog.Runner
	watchdogStore             *watchdog.Store
	systemController          SystemControllerInterface
	fanController             *controllers.FanController
	cpuController             *controllers.CPUController
	tuningController          *controllers.TuningController
	agentSvc                  *agent.Service
	toolPolicyStore           *ToolPolicyStore
	communityAppsCatalog      *communityapps.Catalog
	communityAppsService      *communityapps.Service
	pluginLifecycleService    *controllers.PluginLifecycleService
	systemSettingsMu          sync.RWMutex
	systemSettingsController  *controllers.SystemSettingsController
	upsConfigMu               sync.RWMutex
	upsConfigController       *controllers.UPSConfigController
	flashBackupMu             sync.RWMutex
	flashBackupController     *controllers.FlashBackupController
	assignableDisksMu         sync.RWMutex
	assignableDisksProvider   *collectors.AssignableDisksProvider
	hardwareInventoryMu       sync.RWMutex
	hardwareInventoryProvider *collectors.HardwareInventoryProvider
	bootInfoMu                sync.RWMutex
	bootInfoProvider          *collectors.BootInfoProvider
	toolsListLoggedSessions   sync.Map
	// networkWriteLock makes every write tool read-only for network (HTTP)
	// clients while no API token is configured (#245). STDIO never sets it.
	networkWriteLock   bool
	networkWriteLockFn func() bool
}

// NewServer creates a new MCP server instance.
func NewServer(ctx *domain.Context, cacheProvider CacheProvider) *Server {
	var initialPolicies map[string]domain.ToolPolicyValue
	if ctx != nil {
		initialPolicies = ctx.ToolPolicy
	}
	s := &Server{
		ctx:             ctx,
		cacheProvider:   cacheProvider,
		toolPolicyStore: NewToolPolicyStore("", initialPolicies),
	}
	if apiServer, ok := cacheProvider.(*api.Server); ok {
		s.communityAppsCatalog, s.communityAppsService = apiServer.CommunityApps()
		s.pluginLifecycleService = apiServer.PluginLifecycle()
		s.systemSettingsController = apiServer.GetSystemSettingsController()
		s.upsConfigController = apiServer.GetUPSConfigController()
		s.flashBackupController = apiServer.GetFlashBackupController()
		s.assignableDisksProvider = apiServer.GetAssignableDisksProvider()
		s.hardwareInventoryProvider = apiServer.GetHardwareInventoryProvider()
		s.bootInfoProvider = apiServer.GetBootInfoProvider()
	} else {
		s.communityAppsCatalog = communityapps.NewHostCatalog()
		s.communityAppsService = communityapps.NewHostService(s.communityAppsCatalog)
		var hub *domain.EventBus
		port := 0
		if ctx != nil {
			hub = ctx.Hub
			port = ctx.Port
		}
		s.pluginLifecycleService = controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
			Hub: hub,
		})
		s.systemSettingsController = controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			AgentPort: port,
		})
		s.upsConfigController = controllers.NewUPSConfigController(controllers.UPSConfigOptions{})
		var sysFn func() *dto.SystemInfo
		if cacheProvider != nil {
			sysFn = cacheProvider.GetSystemCache
		}
		s.flashBackupController = controllers.NewFlashBackupController(controllers.FlashBackupOptions{
			SystemInfoFn: sysFn,
		})
		s.assignableDisksProvider = collectors.NewAssignableDisksProvider(collectors.AssignableDisksOptions{})
		s.hardwareInventoryProvider = collectors.NewHardwareInventoryProvider(collectors.HardwareInventoryOptions{})
		s.bootInfoProvider = collectors.NewBootInfoProvider(collectors.BootInfoOptions{})
	}
	return s
}

// SetToolPolicyStore sets the tool policy store for per-tool access control.
func (s *Server) SetToolPolicyStore(store *ToolPolicyStore) {
	if store != nil {
		s.toolPolicyStore = store
	}
}

// GetToolPolicyStore returns the tool policy store.
func (s *Server) GetToolPolicyStore() *ToolPolicyStore {
	return s.toolPolicyStore
}

// SetNetworkWriteLock locks all write tools for network clients. The HTTP boot
// path calls SetNetworkWriteLockFunc(apiServer.WritesLocked) so runtime token
// creation and revocation update the lock dynamically; the STDIO path does not.
func (s *Server) SetNetworkWriteLock(locked bool) {
	s.networkWriteLock = locked
	s.networkWriteLockFn = nil
}

// SetNetworkWriteLockFunc configures a dynamic network write-lock predicate
// evaluated on each request (e.g. apiServer.WritesLocked). Passing nil clears
// the predicate and falls back to the static networkWriteLock flag.
func (s *Server) SetNetworkWriteLockFunc(fn func() bool) {
	s.networkWriteLockFn = fn
}

func (s *Server) isNetworkWriteLocked() bool {
	if s.networkWriteLockFn != nil {
		return s.networkWriteLockFn()
	}
	return s.networkWriteLock
}

// globalReadOnly reports whether every write tool is blocked, either by
// read-only mode or by the network write lock.
func (s *Server) globalReadOnly() bool {
	return (s.ctx != nil && s.ctx.ReadOnly) || s.isNetworkWriteLocked()
}

// blockedMessage explains why a write tool with an effective read-only policy
// was blocked, naming the cause so the user knows what to change.
func (s *Server) blockedMessage(toolName string) string {
	readOnly := s.ctx != nil && s.ctx.ReadOnly
	switch {
	case s.isNetworkWriteLocked() && !readOnly:
		return writesLockedBlockedMessage
	case readOnly:
		return readOnlyBlockedMessage
	default:
		return fmt.Sprintf("Blocked by tool access policy: '%s' is set to read-only", toolName)
	}
}

// effectivePolicy returns the calculated policy for a tool, taking global ReadOnly mode into account.
func (s *Server) effectivePolicy(toolName string) domain.ToolPolicyValue {
	if s.toolPolicyStore != nil {
		return s.toolPolicyStore.GetEffectivePolicy(toolName, s.globalReadOnly())
	}
	if s.globalReadOnly() {
		return domain.PolicyReadOnly
	}
	return domain.PolicyDefault
}

// Initialize sets up the MCP server with all tools, resources, and prompts.
func (s *Server) Initialize() error {
	s.mcpServer = mcp.NewServer(
		&mcp.Implementation{
			Name:    "unraid-management-agent",
			Version: s.ctx.Version,
		},
		&mcp.ServerOptions{
			Instructions: "Unraid server management agent providing system monitoring, Docker container control, " +
				"VM management, array operations, and comprehensive diagnostics via MCP tools.",
		},
	)

	// Add receiving middleware for hidden tools and HTTP RBAC enforcement
	// (protocol compliance) and secret-safe connection/handshake diagnostics.
	s.mcpServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq.Params != nil {
					toolName := callReq.Params.Name
					if s.toolPolicyStore != nil && s.toolPolicyStore.GetEffectivePolicy(toolName, s.globalReadOnly()) == domain.PolicyHidden {
						return nil, fmt.Errorf("unknown tool %q", toolName)
					}
					if principal := mcpRequestPrincipal(req); principal != nil && !mcpToolAllowedForPrincipal(toolName, principal) {
						logger.Warning("MCP: RBAC denied tools/call %q for role=%s domains=%v", toolName, principal.Role, principal.Domains)
						return mcpPermissionDeniedResult(toolName, principal), nil
					}
				}
			}

			var clientName, clientVersion, reqProto string
			if method == "initialize" {
				if initReq, ok := req.(*mcp.InitializeRequest); ok && initReq.Params != nil {
					reqProto = initReq.Params.ProtocolVersion
					if initReq.Params.ClientInfo != nil {
						clientName = initReq.Params.ClientInfo.Name
						clientVersion = initReq.Params.ClientInfo.Version
					}
				}
				if clientName == "" {
					clientName = "unknown"
				}
				if clientVersion == "" {
					clientVersion = "unknown"
				}
			}

			res, err := next(ctx, method, req)
			if err != nil {
				if method == "initialize" {
					api.RecordMCPConnectionEvent("initialize_error")
					logger.Info("MCP session initialize failed: client=%s version=%s requested_protocol=%s category=initialize_error",
						clientName, clientVersion, reqProto)
					if s.ctx != nil && s.ctx.DiagnosticLogger != nil {
						s.ctx.DiagnosticLogger.Log(ctx, "INFO", "MCP session initialize failed", map[string]any{
							"category":           "initialize_error",
							"client_name":        clientName,
							"client_version":     clientVersion,
							"requested_protocol": reqProto,
						})
					}
				}
				return nil, err
			}

			if method == "initialize" {
				negProto := ""
				if initRes, ok := res.(*mcp.InitializeResult); ok && initRes != nil {
					negProto = initRes.ProtocolVersion
				}
				api.RecordMCPConnectionEvent("initialize_ok")
				logger.Info("MCP session initialized: client=%s version=%s requested_protocol=%s negotiated_protocol=%s category=initialize_ok",
					clientName, clientVersion, reqProto, negProto)
				if s.ctx != nil && s.ctx.DiagnosticLogger != nil {
					s.ctx.DiagnosticLogger.Log(ctx, "INFO", "MCP session initialized", map[string]any{
						"category":            "initialize_ok",
						"client_name":         clientName,
						"client_version":      clientVersion,
						"requested_protocol":  reqProto,
						"negotiated_protocol": negProto,
					})
				}
			}

			if method == "tools/list" {
				visibleCount := 0
				if lr, ok := res.(*mcp.ListToolsResult); ok && lr.Tools != nil {
					principal := mcpRequestPrincipal(req)
					globalRO := s.globalReadOnly()
					filtered := make([]*mcp.Tool, 0, len(lr.Tools))
					for _, t := range lr.Tools {
						if s.toolPolicyStore != nil && s.toolPolicyStore.GetEffectivePolicy(t.Name, globalRO) == domain.PolicyHidden {
							continue
						}
						if !mcpToolAllowedForPrincipal(t.Name, principal) {
							continue
						}
						filtered = append(filtered, t)
					}
					lr.Tools = filtered
					visibleCount = len(lr.Tools)
				}
				api.RecordMCPConnectionEvent("tools_list_ok")
				var sess mcp.Session
				var sessKey any = "default"
				if req != nil && req.GetSession() != nil {
					sess = req.GetSession()
					if id := sess.ID(); id != "" {
						sessKey = id
					} else {
						// Stateless HTTP creates a session per request. Skip the
						// log deduplication entry and its session-wait goroutine.
						if extra := req.GetExtra(); extra != nil && extra.Header != nil {
							logger.Debug("MCP stateless tools/list completed: visible_tools=%d category=tools_list_ok", visibleCount)
							return res, nil
						}
						sessKey = sess
					}
				}
				if _, loaded := s.toolsListLoggedSessions.LoadOrStore(sessKey, struct{}{}); !loaded {
					if ss, ok := sess.(*mcp.ServerSession); ok {
						go func(session *mcp.ServerSession, key any) {
							_ = session.Wait()
							s.toolsListLoggedSessions.Delete(key)
						}(ss, sessKey)
					} else {
						s.toolsListLoggedSessions.Delete(sessKey)
					}
					logger.Info("MCP session tools/list completed: visible_tools=%d category=tools_list_ok", visibleCount)
					if s.ctx != nil && s.ctx.DiagnosticLogger != nil {
						s.ctx.DiagnosticLogger.Log(ctx, "INFO", "MCP session tools/list completed", map[string]any{
							"category":      "tools_list_ok",
							"visible_tools": visibleCount,
						})
					}
				}
			}

			return res, nil
		}
	})

	// Register all tools, resources, and prompts
	s.registerMonitoringTools()
	s.registerCommunityAppsTools()
	s.registerPluginLifecycleTools()
	s.registerNewMonitoringTools()
	s.registerControlTools()
	s.registerNewControlTools()
	s.registerRemediationTools()
	s.registerResources()
	s.registerPrompts()
	s.registerAlertingTools()
	s.registerWatchdogTools()
	s.registerAgentTools()
	s.registerFanControlTools()
	s.registerCPUControlTools()
	s.registerTuningTools()
	s.registerSystemSettingsTools()
	s.registerUPSConfigTools()
	s.registerFlashBackupTools()
	s.registerAssignableDisksTools()
	s.registerHardwareInventoryTools()
	s.registerBootInfoTools()
	s.registerNotificationTools()

	// Both HTTP transports share the same tool registry and policy middleware.
	serverForRequest := func(_ *http.Request) *mcp.Server { return s.mcpServer }
	s.httpHandler = mcp.NewStreamableHTTPHandler(serverForRequest, nil)
	s.statelessHTTPHandler = mcp.NewStreamableHTTPHandler(serverForRequest, &mcp.StreamableHTTPOptions{Stateless: true})

	logger.Info("MCP server initialized with official SDK (streamable HTTP with version negotiation), tools, resources, and prompts")
	return nil
}

// SetAlertEngine sets the alerting engine and store for MCP alerting tools.
func (s *Server) SetAlertEngine(engine *alerting.Engine, store *alerting.Store) {
	s.alertEngine = engine
	s.alertStore = store
}

// SetWatchdog sets the watchdog runner and store for MCP health check tools.
func (s *Server) SetWatchdog(runner *watchdog.Runner, store *watchdog.Store) {
	s.watchdogRunner = runner
	s.watchdogStore = store
}

// SetSystemController sets the system controller for MCP power operations.
func (s *Server) SetSystemController(sc SystemControllerInterface) {
	s.systemController = sc
}

func (s *Server) getSystemController() SystemControllerInterface {
	if s.systemController != nil {
		return s.systemController
	}
	return controllers.NewSystemController(s.ctx)
}

// SetFanController sets the fan controller for MCP fan control tools.
func (s *Server) SetFanController(fc *controllers.FanController) {
	s.fanController = fc
}

// SetAgent wires the agent service for MCP agent tools.
func (s *Server) SetAgent(svc *agent.Service) { s.agentSvc = svc }

// SetCPUController sets the CPU controller for MCP CPU control tools.
func (s *Server) SetCPUController(cc *controllers.CPUController) {
	s.cpuController = cc
}

// SetTuningController sets the tuning controller for MCP tuning tools.
func (s *Server) SetTuningController(tc *controllers.TuningController) {
	s.tuningController = tc
}

// GetHTTPHandler returns the Streamable HTTP handler for the MCP endpoint.
// This single handler supports POST, GET, DELETE, and OPTIONS on the MCP endpoint,
// conforming to the MCP Streamable HTTP transport specification.
//
// For GET requests without an Mcp-Session-Id header, it immediately returns a framed
// 405 Method Not Allowed (Allow: POST, DELETE) with an explicit Content-Length so
// Streamable HTTP clients probing for a sessionless listen stream fall back to POST
// without hanging. For GET requests carrying a session ID, it clears the HTTP server's
// read and write deadlines via http.ResponseController before delegating to the SDK
// so long-lived SSE streams are not terminated after 30 seconds. POST requests get
// the bounded mcpPostWriteTimeout instead.
func (s *Server) GetHTTPHandler() http.Handler {
	if s.httpHandler == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "MCP server not initialized", http.StatusInternalServerError)
		})
	}
	handler := s.httpHandler
	return extendPostWriteDeadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); sessionID != "" {
				s.toolsListLoggedSessions.Delete(sessionID)
			}
		}
		if r.Method == http.MethodGet {
			if strings.TrimSpace(r.Header.Get("Mcp-Session-Id")) == "" {
				const body = "Method Not Allowed: initialize a session with POST before opening a GET event stream\n"
				w.Header().Set("Allow", "POST, DELETE")
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				if r.ProtoMajor == 1 {
					w.Header().Set("Connection", "keep-alive")
				}
				w.WriteHeader(http.StatusMethodNotAllowed)
				_, _ = io.WriteString(w, body)
				return
			}
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Time{})
			_ = rc.SetWriteDeadline(time.Time{})
		}
		handler.ServeHTTP(w, r)
	}))
}

// mcpPostWriteTimeout bounds POST responses, which carry tool results such as
// a forced plugin refresh that outlives the server-wide WriteTimeout. It
// applies to every POST because the tool a JSON-RPC request calls is only known
// once the SDK has read the body; the deadline stays bounded, and quick tools
// finish well within it.
var mcpPostWriteTimeout = controllers.PluginRefreshWriteTimeout

type writeDeadlineControllerKey struct{}

// extendPostWriteDeadline gives POST requests a bounded, longer write deadline
// and attaches the http.ResponseController to the request context so
// long-running tools (such as local flash backups and image pulls) can clear the write deadline
// after auth, confirmation, validation, and preflight succeed.
// Writers without deadline support keep the server default.
func extendPostWriteDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(mcpPostWriteTimeout))
			r = r.WithContext(context.WithValue(r.Context(), writeDeadlineControllerKey{}, rc))
		}
		next.ServeHTTP(w, r)
	})
}

// clearHTTPWriteDeadline removes the HTTP response write deadline attached to
// ctx by extendPostWriteDeadline, if present.
func clearHTTPWriteDeadline(ctx context.Context) {
	if rc, ok := ctx.Value(writeDeadlineControllerKey{}).(*http.ResponseController); ok && rc != nil {
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

// GetStatelessHTTPHandler returns the sessionless Streamable HTTP handler.
func (s *Server) GetStatelessHTTPHandler() http.Handler {
	if s.statelessHTTPHandler == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "MCP server not initialized", http.StatusInternalServerError)
		})
	}
	return extendPostWriteDeadline(s.statelessHTTPHandler)
}

// GetMCPServer returns the underlying MCP server instance.
// Returns nil if Initialize() has not been called.
func (s *Server) GetMCPServer() *mcp.Server {
	return s.mcpServer
}

// RunSTDIO runs the MCP server over stdin/stdout using newline-delimited JSON.
// This is the preferred transport for local AI clients (e.g., Claude Desktop) running
// directly on the Unraid server, as it requires no network overhead or authentication.
// The method blocks until the context is cancelled or the STDIO connection is closed.
func (s *Server) RunSTDIO(ctx context.Context) error {
	if s.mcpServer == nil {
		return fmt.Errorf("MCP server not initialized")
	}
	logger.Info("MCP STDIO transport starting (stdin/stdout)")
	return s.mcpServer.Run(ctx, &mcp.StdioTransport{})
}

// registerMonitoringTools registers all read-only monitoring tools.
func (s *Server) registerMonitoringTools() {
	// Self-test / OS-resilience tool
	addToolDirect(s, &mcp.Tool{
		Name:        "run_self_test",
		Description: "Run a self-test of the agent's data sources: returns the detected Unraid version, overall health, probed capabilities, and per-subsystem source status (healthy/degraded/unavailable). Use to check whether an OS update has broken any collector.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		reg := s.ctx.Platform
		if reg == nil {
			return textResult("Self-test unavailable: resilience registry not initialized"), nil, nil
		}
		return jsonResult(map[string]any{
			"unraid_version": reg.Capabilities().UnraidVersion,
			"overall_state":  reg.OverallState(),
			"capabilities":   reg.Capabilities(),
			"subsystems":     reg.Snapshot(),
		})
	})

	// System information tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_system_info",
		"Get comprehensive Unraid system information including hostname, CPU usage, RAM usage, temperatures, and uptime",
		"System information not available yet",
		func() (*dto.SystemInfo, bool) { v := s.cacheProvider.GetSystemCache(); return v, v != nil },
	)

	// Array status tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_array_status",
		"Get Unraid array status including state, capacity, parity information, and disk assignments",
		"Array status not available yet",
		func() (*dto.ArrayStatus, bool) { v := s.cacheProvider.GetArrayCache(); return v, v != nil },
	)

	// List all disks tool
	addReadTool[dto.MCPDiskArgs](s,
		"list_disks",
		"List all disks in the Unraid server including array disks, cache, and unassigned devices with their health status",
		"Disk information not available yet",
		func() ([]dto.DiskInfo, bool) { v := s.cacheProvider.GetDisksCache(); return v, v != nil },
	)

	// Get specific disk info tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_disk_info",
		Description: "Get detailed information about a specific disk including SMART data and health status",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPDiskArgs) (*mcp.CallToolResult, any, error) {
		disks := s.cacheProvider.GetDisksCache()
		if disks == nil {
			return textResult("Disk information not available yet"), nil, nil
		}
		for _, disk := range disks {
			if disk.Device == args.DiskID || disk.Name == args.DiskID || disk.ID == args.DiskID {
				return jsonResult(disk)
			}
		}
		return textResult(fmt.Sprintf("Disk '%s' not found", args.DiskID)), nil, nil
	})

	// List shares tool
	addReadTool[dto.MCPEmptyArgs](s,
		"list_shares",
		"List all network shares with settings and shared backing-storage capacity (storage_*). used_bytes is present only for measured content on awake, cache-only ZFS pools. free_bytes, total_bytes and usage_percent are deprecated storage aliases.",
		"Share information not available yet",
		func() ([]dto.ShareInfo, bool) { v := s.cacheProvider.GetSharesCache(); return v, v != nil },
	)

	// List Docker containers tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_containers",
		Description: "List Docker containers on the Unraid server with optional state filtering, exact Compose project filtering, or Compose project grouping",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerListArgs) (*mcp.CallToolResult, any, error) {
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			return textResult("Container information not available yet"), nil, nil
		}

		filtered := make([]dto.ContainerInfo, 0, len(containers))
		for _, c := range containers {
			if args.State != "" && args.State != "all" {
				matchesRunning := args.State == "running" && c.State == "running"
				matchesStopped := args.State == "stopped" && c.State != "running"
				if !matchesRunning && !matchesStopped {
					continue
				}
			}
			if args.ComposeProject != "" && c.ComposeProject != args.ComposeProject {
				continue
			}
			filtered = append(filtered, c)
		}

		if args.GroupByCompose {
			return jsonResult(lib.GroupContainersByCompose(filtered))
		}
		return jsonResult(filtered)
	})

	// List Docker Compose projects tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_compose_projects",
		Description: "Group Docker containers by their label-derived Compose project (com.docker.compose.project) and report standalone container count",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			return textResult("Container information not available yet"), nil, nil
		}
		grouped := lib.GroupContainersByCompose(containers)
		return jsonResult(dto.ComposeProjectsResponse{
			Projects:        grouped.Projects,
			ProjectCount:    len(grouped.Projects),
			StandaloneCount: len(grouped.Standalone),
		})
	})

	// Get specific container info tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_container_info",
		Description: "Get a Docker container by its current ID or name, including structured runtime health and native catalog link when available",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerArgs) (*mcp.CallToolResult, any, error) {
		detail, err := s.cacheProvider.GetDockerContainer(ctx, args.ContainerID)
		if err != nil {
			return textResult("Docker container information unavailable"), nil, nil
		}
		if detail == nil {
			return textResult(fmt.Sprintf("Container '%s' not found", args.ContainerID)), nil, nil
		}
		return jsonResult(detail)
	})

	// Get live container configuration tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_container_config",
		Description: "Get live inspected effective configuration (security controls, resolved image digest/platform, runtime health, env, labels, cmd, entrypoint, user, working_dir, normalized mounts, networks, restart_policy, healthcheck) for a running or stopped Docker container. Secret-like env vars are redacted by default unless include_secrets=true, which requires the admin role when using a scoped API token.", // pragma: allowlist secret
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args dto.MCPContainerConfigArgs) (*mcp.CallToolResult, any, error) {
		if args.ContainerID == "" {
			return textResult("container_id is required"), nil, nil
		}
		if p := mcpRequestPrincipal(req); args.IncludeSecrets && p.IsAuthenticated() && !p.IsAdmin() {
			res := textResult("Permission denied: include_secrets=true requires the admin role")
			res.IsError = true
			return res, nil, nil
		}
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.ContainerConfig(ctx, args.ContainerID, args.IncludeSecrets)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get container configuration: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// List Docker networks tool
	addReadTool[struct{}](s,
		"list_docker_networks",
		"List all Docker networks on the Unraid server with their driver, scope, IPAM settings, and connected containers",
		"Docker network information not available yet",
		func() (*dto.DockerNetworkList, bool) {
			v := s.cacheProvider.GetDockerNetworksCache()
			return v, v != nil
		},
	)

	// List VMs tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_vms",
		Description: "List all virtual machines on the Unraid server with their status and configuration",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMListArgs) (*mcp.CallToolResult, any, error) {
		vms := s.cacheProvider.GetVMsCache()
		if vms == nil {
			return textResult("VM information not available yet"), nil, nil
		}

		// Filter by state if specified
		if args.State != "" && args.State != "all" {
			filtered := make([]dto.VMInfo, 0)
			for _, vm := range vms {
				isRunning := vm.State == "running"
				if (args.State == "running" && isRunning) ||
					(args.State == "stopped" && !isRunning) {
					filtered = append(filtered, vm)
				}
			}
			return jsonResult(filtered)
		}
		return jsonResult(vms)
	})

	// Get specific VM info tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_vm_info",
		Description: "Get detailed information about a specific virtual machine",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMArgs) (*mcp.CallToolResult, any, error) {
		vms := s.cacheProvider.GetVMsCache()
		if vms == nil {
			return textResult("VM information not available yet"), nil, nil
		}
		for _, vm := range vms {
			if vm.Name == args.VMName || vm.ID == args.VMName {
				return jsonResult(vm)
			}
		}
		return textResult(fmt.Sprintf("VM '%s' not found", args.VMName)), nil, nil
	})

	// UPS status tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_ups_status",
		"Get UPS (Uninterruptible Power Supply) status including battery level, load, and runtime",
		"UPS not configured or information not available",
		func() (*dto.UPSStatus, bool) { v := s.cacheProvider.GetUPSCache(); return v, v != nil },
	)

	// GPU metrics tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_gpu_metrics",
		"Get GPU metrics including utilization, temperature, and memory usage for all GPUs",
		"No GPUs detected or GPU information not available",
		func() ([]*dto.GPUMetrics, bool) { v := s.cacheProvider.GetGPUCache(); return v, len(v) > 0 },
	)

	// Network interfaces tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_network_info",
		"Get network interface information including IP addresses, speeds, and traffic statistics",
		"Network information not available yet",
		func() ([]dto.NetworkInfo, bool) { v := s.cacheProvider.GetNetworkCache(); return v, v != nil },
	)

	// Hardware info tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_hardware_info",
		"Get detailed hardware information including motherboard, CPU, and memory details from DMI/SMBIOS",
		"Hardware information not available yet",
		func() (*dto.HardwareInfo, bool) { v := s.cacheProvider.GetHardwareCache(); return v, v != nil },
	)

	// Registration/License info tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_registration",
		"Get Unraid license/registration information including license type and key status",
		"Registration information not available yet",
		func() (*dto.Registration, bool) { v := s.cacheProvider.GetRegistrationCache(); return v, v != nil },
	)

	// Notifications tool
	addReadTool[dto.MCPNotificationArgs](s,
		"get_notifications",
		"Get system notifications including alerts, warnings, and informational messages",
		"Notifications not available yet",
		func() (*dto.NotificationList, bool) { v := s.cacheProvider.GetNotificationsCache(); return v, v != nil },
	)

	// ZFS pools tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_zfs_pools",
		Description: "Get ZFS pool information including health status, capacity, and configuration",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPZFSPoolArgs) (*mcp.CallToolResult, any, error) {
		pools := s.cacheProvider.GetZFSPoolsCache()
		if len(pools) == 0 {
			return textResult("No ZFS pools configured or ZFS information not available"), nil, nil
		}

		// Return specific pool if name provided
		if args.PoolName != "" {
			for _, pool := range pools {
				if pool.Name == args.PoolName {
					return jsonResult(pool)
				}
			}
			return textResult(fmt.Sprintf("ZFS pool '%s' not found", args.PoolName)), nil, nil
		}
		return jsonResult(pools)
	})

	// ZFS datasets tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_zfs_datasets",
		"Get ZFS dataset information including snapshots, quotas, and usage",
		"No ZFS datasets found or ZFS information not available",
		func() ([]dto.ZFSDataset, bool) { v := s.cacheProvider.GetZFSDatasetsCache(); return v, len(v) > 0 },
	)

	// ZFS snapshots tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_zfs_snapshots",
		"Get ZFS snapshot information for all pools and datasets",
		"No ZFS snapshots found or ZFS information not available",
		func() ([]dto.ZFSSnapshot, bool) { v := s.cacheProvider.GetZFSSnapshotsCache(); return v, len(v) > 0 },
	)

	// ZFS ARC stats tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_zfs_arc_stats",
		"Get ZFS ARC (Adaptive Replacement Cache) statistics including hit ratio and memory usage",
		"ZFS ARC statistics not available",
		func() (*dto.ZFSARCStats, bool) { v := s.cacheProvider.GetZFSARCStatsCache(); return v, v != nil },
	)

	// Unassigned devices tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_unassigned_devices",
		"Get information about unassigned (non-array) devices including USB drives, unassigned disks, and remote SMB/NFS/ISO shares",
		"No unassigned devices or remote shares found, or Unassigned Devices plugin not installed",
		func() (*dto.UnassignedDeviceList, bool) {
			v := s.cacheProvider.GetUnassignedCache()
			return v, v != nil && (len(v.Devices) > 0 || len(v.RemoteShares) > 0)
		},
	)

	// Remote shares tool (SMB/NFS/ISO mounts managed by Unassigned Devices)
	addReadTool[dto.MCPEmptyArgs](s,
		"get_remote_shares",
		"Get SMB/NFS/ISO remote share mount status and space usage from the Unassigned Devices plugin",
		"No remote shares found or Unassigned Devices plugin not installed",
		func() (any, bool) {
			v := s.cacheProvider.GetUnassignedCache()
			if v == nil || len(v.RemoteShares) == 0 {
				return nil, false
			}
			return v.RemoteShares, true
		},
	)

	// NUT (Network UPS Tools) status tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_nut_status",
		"Get detailed NUT (Network UPS Tools) status including all UPS variables and metrics. status is the first NUT device; statuses lists every device (e.g. several UPSes or an ATS)",
		"NUT not configured or NUT information not available",
		func() (*dto.NUTResponse, bool) { v := s.cacheProvider.GetNUTCache(); return v, v != nil },
	)

	// User scripts list tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_user_scripts",
		Description: "List all available user scripts from the User Scripts plugin",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		scripts, err := controllers.ListUserScripts()
		if err != nil {
			return textResult(fmt.Sprintf("Failed to list user scripts: %v", err)), nil, nil
		}
		if len(scripts) == 0 {
			return textResult("No user scripts found or User Scripts plugin not installed"), nil, nil
		}
		return jsonResult(scripts)
	})

	// User script inspect tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_user_script",
		Description: "Inspect a registered user script's raw body (bounded), byte size, SHA-256 hash, executable flag, last_modified timestamp, and optional last_run time without executing it. Over HTTP it needs an admin token or an operator token with the scripts domain, because script bodies can contain credentials",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPUserScriptGetArgs) (*mcp.CallToolResult, any, error) {
		if args.ScriptName == "" {
			return textResult("script_name is required"), nil, nil
		}
		detail, err := controllers.GetUserScript(args.ScriptName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get user script: %v", err)), nil, nil
		}
		return jsonResult(detail)
	})

	// Parity history tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_parity_history",
		"Get parity check history including past check dates, durations, speeds, and error counts",
		"No parity check history available",
		func() (*dto.ParityCheckHistory, bool) {
			v := s.cacheProvider.GetParityHistoryCache()
			return v, v != nil && len(v.Records) > 0
		},
	)

	// List log files tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_log_files",
		Description: "List all available log files on the Unraid server including system logs, Docker logs, and plugin logs",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logs := s.cacheProvider.ListLogFiles()
		if len(logs) == 0 {
			return textResult("No log files found"), nil, nil
		}
		return jsonResult(logs)
	})

	// Get log content tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_log_content",
		Description: "Retrieve content from a specific log file with optional line limits. Returns the last N lines (tail behavior) or specific range.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPLogArgs) (*mcp.CallToolResult, any, error) {
		if args.LogFile == "" {
			return textResult("log_file is required"), nil, nil
		}

		// Default to 100 lines, max 1000
		lines := args.Lines
		if lines <= 0 {
			lines = 100
		}
		if lines > 1000 {
			lines = 1000
		}

		content, err := s.cacheProvider.GetLogContent(args.LogFile, fmt.Sprintf("%d", lines), "")
		if err != nil {
			return textResult(fmt.Sprintf("Failed to read log: %v", err)), nil, nil
		}
		return jsonResult(content)
	})

	// Get syslog tool (convenience wrapper)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_syslog",
		Description: "Get the system log (syslog) - convenient shortcut for viewing system messages",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPLogArgs) (*mcp.CallToolResult, any, error) {
		lines := args.Lines
		if lines <= 0 {
			lines = 100
		}
		if lines > 1000 {
			lines = 1000
		}

		content, err := s.cacheProvider.GetLogContent("/var/log/syslog", fmt.Sprintf("%d", lines), "")
		if err != nil {
			return textResult(fmt.Sprintf("Failed to read syslog: %v", err)), nil, nil
		}
		return jsonResult(content)
	})

	// Get Docker log tool (convenience wrapper)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_docker_log",
		Description: "Get the Docker daemon log - useful for diagnosing container issues",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPLogArgs) (*mcp.CallToolResult, any, error) {
		lines := args.Lines
		if lines <= 0 {
			lines = 100
		}
		if lines > 1000 {
			lines = 1000
		}

		content, err := s.cacheProvider.GetLogContent("/var/log/docker.log", fmt.Sprintf("%d", lines), "")
		if err != nil {
			return textResult(fmt.Sprintf("Failed to read Docker log: %v", err)), nil, nil
		}
		return jsonResult(content)
	})

	// List collectors status tool
	addToolDirect(s, &mcp.Tool{
		Name:        "list_collectors",
		Description: "List all data collectors with their status, intervals, and runtime information",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		status := s.cacheProvider.GetCollectorsStatus()
		return jsonResult(status)
	})

	// Get specific collector status tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_collector_status",
		Description: "Get detailed status of a specific collector including enabled state, interval, last run time, and error count",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPCollectorArgs) (*mcp.CallToolResult, any, error) {
		if args.CollectorName == "" {
			return textResult("collector_name is required"), nil, nil
		}

		status, err := s.cacheProvider.GetCollectorStatus(args.CollectorName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get collector status: %v", err)), nil, nil
		}
		return jsonResult(status)
	})

	// Get system settings tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_system_settings",
		"Get system configuration settings including server name, timezone, security mode, and date/time formats",
		"System settings not available",
		func() (*dto.SystemSettings, bool) { v := s.cacheProvider.GetSystemSettings(); return v, v != nil },
	)

	// Get Docker settings tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_docker_settings",
		"Get Docker configuration settings including enabled state, image path, and network configuration",
		"Docker settings not available",
		func() (*dto.DockerSettings, bool) { v := s.cacheProvider.GetDockerSettings(); return v, v != nil },
	)

	// Get VM settings tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_vm_settings",
		"Get VM Manager configuration settings including enabled state, PCI/USB passthrough devices",
		"VM settings not available",
		func() (*dto.VMSettings, bool) { v := s.cacheProvider.GetVMSettings(); return v, v != nil },
	)

	// Get disk settings tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_disk_settings",
		"Get disk configuration settings including spindown delay, auto-start, spinup groups, and default filesystem",
		"Disk settings not available",
		func() (*dto.DiskSettings, bool) { v := s.cacheProvider.GetDiskSettings(); return v, v != nil },
	)

	// Get share config tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_share_config",
		Description: "Get detailed share configuration including allocation method, cache settings, disk inclusion/exclusion, and export settings",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPShareArgs) (*mcp.CallToolResult, any, error) {
		if args.ShareName == "" {
			return textResult("share_name is required"), nil, nil
		}
		config := s.cacheProvider.GetShareConfig(args.ShareName)
		if config == nil {
			return textResult(fmt.Sprintf("Share config not found: %s", args.ShareName)), nil, nil
		}
		return jsonResult(config)
	})

	// Get network access URLs tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_network_access_urls",
		"Get all available methods to access the Unraid server including LAN, WAN, WireGuard, mDNS, and IPv6 addresses",
		"Network access URLs not available",
		func() (*dto.NetworkAccessURLs, bool) { v := s.cacheProvider.GetNetworkAccessURLs(); return v, v != nil },
	)

	// Get health status tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_health_status",
		Description: "Get a quick health check summary of the Unraid server including API status, uptime, and basic connectivity",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		health := s.cacheProvider.GetHealthStatus()
		return jsonResult(health)
	})

	// Get notifications overview tool
	addReadTool[dto.MCPEmptyArgs](s,
		"get_notifications_overview",
		"Get a summary of notification counts by type (unread/archive) and importance level (alert/warning/info)",
		"Notifications not available",
		func() (any, bool) {
			v := s.cacheProvider.GetNotificationsCache()
			if v == nil {
				return nil, false
			}
			return v.Overview, true
		},
	)

	// Search containers tool
	addToolDirect(s, &mcp.Tool{
		Name:        "search_containers",
		Description: "Search Docker containers by name, image, or state. Returns matching containers.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSearchArgs) (*mcp.CallToolResult, any, error) {
		if args.Query == "" {
			return textResult("query is required"), nil, nil
		}
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			return textResult("No containers available"), nil, nil
		}

		query := strings.ToLower(args.Query)
		var matches []dto.ContainerInfo
		for _, c := range containers {
			if strings.Contains(strings.ToLower(c.Name), query) ||
				strings.Contains(strings.ToLower(c.Image), query) ||
				strings.Contains(strings.ToLower(c.State), query) {
				matches = append(matches, c)
			}
		}

		if len(matches) == 0 {
			return textResult(fmt.Sprintf("No containers matching '%s' found", args.Query)), nil, nil
		}
		return jsonResult(map[string]any{
			"query":   args.Query,
			"count":   len(matches),
			"results": matches,
		})
	})

	// Search VMs tool
	addToolDirect(s, &mcp.Tool{
		Name:        "search_vms",
		Description: "Search virtual machines by name or state. Returns matching VMs.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSearchArgs) (*mcp.CallToolResult, any, error) {
		if args.Query == "" {
			return textResult("query is required"), nil, nil
		}
		vms := s.cacheProvider.GetVMsCache()
		if vms == nil {
			return textResult("No VMs available"), nil, nil
		}

		query := strings.ToLower(args.Query)
		var matches []dto.VMInfo
		for _, vm := range vms {
			if strings.Contains(strings.ToLower(vm.Name), query) ||
				strings.Contains(strings.ToLower(vm.State), query) {
				matches = append(matches, vm)
			}
		}

		if len(matches) == 0 {
			return textResult(fmt.Sprintf("No VMs matching '%s' found", args.Query)), nil, nil
		}
		return jsonResult(map[string]any{
			"query":   args.Query,
			"count":   len(matches),
			"results": matches,
		})
	})

	// Get diagnostic summary tool
	addToolDirect(s, &mcp.Tool{
		Name:        "get_diagnostic_summary",
		Description: "Get a comprehensive diagnostic summary including system health, array status, recent alerts, disk health, and resource usage",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		summary := make(map[string]any)

		// System info
		if sysInfo := s.cacheProvider.GetSystemCache(); sysInfo != nil {
			summary["system"] = map[string]any{
				"hostname":    sysInfo.Hostname,
				"uptime_days": sysInfo.Uptime / 86400,
				"cpu_usage":   sysInfo.CPUUsage,
				"ram_usage":   sysInfo.RAMUsage,
				"cpu_temp":    sysInfo.CPUTemp,
			}
		}

		// Array status
		if arrayStatus := s.cacheProvider.GetArrayCache(); arrayStatus != nil {
			summary["array"] = map[string]any{
				"state":               arrayStatus.State,
				"parity_valid":        arrayStatus.ParityValid,
				"used_percent":        arrayStatus.UsedPercent,
				"parity_check_status": arrayStatus.ParityCheckStatus,
			}
		}

		// Disk issues
		disks := s.cacheProvider.GetDisksCache()
		var diskIssues []map[string]any
		for _, disk := range disks {
			if disk.HealthClass() == dto.DiskHealthWarning {
				diskIssues = append(diskIssues, map[string]any{
					"id":          disk.ID,
					"name":        disk.Name,
					"temperature": disk.Temperature,
					"status":      disk.Status,
				})
			}
		}
		summary["disk_issues"] = diskIssues
		summary["disk_issues_count"] = len(diskIssues)

		// Notifications summary
		if notifications := s.cacheProvider.GetNotificationsCache(); notifications != nil {
			summary["notifications"] = notifications.Overview
		}

		// Docker container issues (non-running when should be)
		containers := s.cacheProvider.GetDockerCache()
		var stoppedContainers []string
		for _, c := range containers {
			if c.State == "exited" {
				stoppedContainers = append(stoppedContainers, c.Name)
			}
		}
		summary["stopped_containers"] = stoppedContainers
		summary["stopped_containers_count"] = len(stoppedContainers)

		return jsonResult(summary)
	})

	logger.Debug("MCP monitoring tools registered (40 read-only tools with annotations)")
}

// registerNewMonitoringTools registers new monitoring tools for updates, snapshots, services, and processes.
func (s *Server) registerNewMonitoringTools() {
	// Check all container updates
	addToolDirect(s, &mcp.Tool{
		Name:        "check_container_updates",
		Description: "Check all Docker containers for available image updates. Pulls latest images and compares digests.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Checking all containers for updates")
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.CheckAllContainerUpdates(ctx)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to check container updates: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Check single container update
	addToolDirect(s, &mcp.Tool{
		Name:        "check_container_update",
		Description: "Check a specific Docker container for an available image update by pulling the latest image and comparing digests.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerSizeArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Checking container '%s' for updates", args.ContainerID)
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.CheckContainerUpdate(ctx, args.ContainerID)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to check container update: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Force refresh of all container update checks and publish results
	addWriteTool(s, &mcp.Tool{
		Name:        "refresh_container_updates",
		Description: "Force an immediate registry digest re-check for all containers and publish the result (updates cache, WebSocket, and alerts).",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint:  true,
			DestructiveHint: new(false),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Refreshing container updates")
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.CheckAllContainerUpdates(ctx)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to refresh container updates: %v", err)), nil, nil
		}
		domain.Publish(s.ctx.Hub, constants.TopicDockerUpdatesUpdate, result)
		return jsonResult(result)
	})

	// Get container size
	addToolDirect(s, &mcp.Tool{
		Name:        "get_container_size",
		Description: "Get the disk size of a specific Docker container including writable layer and virtual size.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerSizeArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting container size for '%s'", args.ContainerID)
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.GetContainerSize(args.ContainerID)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get container size: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Get OS update status (local-file only, no network calls)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_os_update",
		Description: "Return the cached Unraid OS update availability. Sources local files only — no outbound network calls are made. Status is 'unknown' until the os_update collector has run.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting cached OS update status")
		if cached := s.cacheProvider.GetOSUpdateCache(); cached != nil {
			return jsonResult(cached)
		}
		return jsonResult(&dto.OSUpdateStatus{
			Status:    dto.OSUpdateStatusUnknown,
			Timestamp: time.Now(),
		})
	})

	// Get Mover status from the local collector cache.
	addToolDirect(s, &mcp.Tool{
		Name:        "get_mover_status",
		Description: "Return cached Mover activity, schedule, native live progress when available, and last-run statistics when recorded.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting cached mover status")
		if cached := s.cacheProvider.GetMoverCache(); cached != nil {
			return jsonResult(cached)
		}
		return jsonResult(&dto.MoverStatus{Timestamp: time.Now()})
	})

	// Get storage topology (cached storcli + sg_ses data)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_storage_topology",
		Description: "Return the cached SAS storage topology: RAID/HBA controllers (model, firmware, temperature, PCIe link, port link rates and widths), SES enclosures/disk shelves (power supplies, fans, temperature/voltage/current sensors, I/O modules and their firmware, cabling between controller and shelves, path redundancy, current problems) and drives (enclosure slot, Linux device, negotiated vs maximum link speed, active paths, media/other error counts, predictive failures). State is 'pending' until the storage_topology collector has run and 'unsupported' when neither storcli nor sg_ses with SES devices is available.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting cached storage topology")
		if cached := s.cacheProvider.GetStorageTopologyCache(); cached != nil {
			return jsonResult(cached)
		}
		return jsonResult(dto.NewPendingStorageTopology(time.Now()))
	})

	addReadTool[dto.MCPEmptyArgs](s, "get_psu_status",
		"Return host-visible PSU telemetry and per-device availability. Corsair RMi/HXi use kernel hwmon. DC output watts are not AC wall power; missing readings are null and load is derived from rated capacity. No PSU control operations.",
		"PSU data not available", func() (any, bool) {
			if cached := s.cacheProvider.GetPSUCache(); cached != nil {
				return cached, true
			}
			return dto.NewPSUStatus(dto.PSUStatePending, time.Now()), true
		})

	// Get network cards (cached hwmon temperatures and optic diagnostics)
	addReadTool[dto.MCPEmptyArgs](s,
		"get_network_cards",
		"Return the cached physical (PCI) network cards: per card the vendor, model, driver, firmware and hwmon temperatures (ASIC, PHY, MAC, module cages, with highest/critical limits); per port the interface, link state, speed, bond/bridge master and the plugged SFP/QSFP optic (identifier, connector, compliance, vendor name/part number, wavelength, module temperature and voltage, per-lane laser bias and TX/RX optical power in mW and dBm, active alarm/warning flags and thresholds). Serial numbers are never included. State is 'pending' until the nic collector has run.",
		"Network card data not available",
		func() (any, bool) {
			logger.Info("MCP: Getting cached network cards")
			if cached := s.cacheProvider.GetNICCache(); cached != nil {
				return cached, true
			}
			return dto.NewPendingNICList(time.Now()), true
		})

	// Check plugin updates (returns cached result)
	addToolDirect(s, &mcp.Tool{
		Name:        "check_plugin_updates",
		Description: "Return the cached plugin update status. Use refresh_plugin_updates to force a fresh check.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting cached plugin update status")
		if cached := s.cacheProvider.GetPluginUpdatesCache(); cached != nil {
			return jsonResult(cached)
		}
		return jsonResult(dto.PluginList{})
	})

	// Force refresh of all plugin update checks and publish results
	addWriteTool(s, &mcp.Tool{
		Name:        "refresh_plugin_updates",
		Description: "Force an immediate plugin update check for all installed plugins and publish the result (updates cache, WebSocket, and alerts).",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint:  true,
			DestructiveHint: new(false),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Refreshing plugin updates")
		pluginCtrl := controllers.NewPluginController()
		updates, err := pluginCtrl.CheckPluginUpdates(ctx)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to refresh plugin updates: %v", err)), nil, nil
		}
		result := &dto.PluginList{
			Plugins:          updates,
			TotalCount:       len(updates),
			UpdatesAvailable: len(updates),
			Timestamp:        time.Now(),
		}
		domain.Publish(s.ctx.Hub, constants.TopicPluginUpdatesUpdate, result)
		return jsonResult(result)
	})

	// List VM snapshots
	addToolDirect(s, &mcp.Tool{
		Name:        "list_vm_snapshots",
		Description: "List all snapshots for a specific virtual machine.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMSnapshotArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Listing snapshots for VM '%s'", args.VMName)
		vmCtrl := controllers.NewVMController()
		result, err := vmCtrl.ListSnapshots(args.VMName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to list VM snapshots: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Get service status
	addToolDirect(s, &mcp.Tool{
		Name:        "get_service_status",
		Description: "Get the running status of an Unraid system service (docker, libvirt, smb, nfs, ftp, sshd, nginx, syslog, ntpd, avahi, wireguard).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPServiceStatusArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Getting status for service '%s'", args.ServiceName)
		serviceCtrl := controllers.NewServiceController()
		running, err := serviceCtrl.GetServiceStatus(args.ServiceName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get service status: %v", err)), nil, nil
		}
		return jsonResult(map[string]any{
			"service": args.ServiceName,
			"running": running,
		})
	})

	// List all services
	addToolDirect(s, &mcp.Tool{
		Name:        "list_services",
		Description: "List all managed Unraid system services and their running status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Listing all services")
		services := controllers.NewServiceController().ListServiceStatuses()
		return jsonResult(map[string]any{
			"services": services,
			"count":    len(services),
		})
	})

	// List processes
	addToolDirect(s, &mcp.Tool{
		Name:        "list_processes",
		Description: "List running processes on the Unraid server with optional server-side filtering (name, command, pid, user), deterministic sorting (cpu, memory, pid, name), offset/limit pagination, and compact projection.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPProcessListArgs) (*mcp.CallToolResult, any, error) {
		sortBy := args.SortBy
		if sortBy == "" {
			sortBy = "cpu"
		}
		limit := args.Limit
		if limit == 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
		opts := dto.ProcessListOptions{
			SortBy:  sortBy,
			Name:    args.Name,
			Command: args.Command,
			PID:     args.PID,
			User:    args.User,
			Offset:  args.Offset,
			Limit:   limit,
			Compact: args.Compact,
		}
		logger.Info("MCP: Listing processes (sort=%s, limit=%d, offset=%d)", sortBy, limit, args.Offset)
		processCtrl := controllers.NewProcessController()
		result, err := processCtrl.ListProcessesWithOptions(opts)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to list processes: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Top processes by disk I/O (native /proc/<pid>/io sampling)
	addToolDirect(s, &mcp.Tool{
		Name:        "list_process_io",
		Description: "List the top processes by current disk I/O rate (bytes/sec), sampled from /proc. Useful for finding what is driving disk activity.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPProcessIOArgs) (*mcp.CallToolResult, any, error) {
		limit := args.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 500 {
			limit = 500
		}
		logger.Info("MCP: Listing top processes by disk I/O (limit=%d)", limit)
		processCtrl := controllers.NewProcessController()
		result, err := processCtrl.ListProcessIO(limit)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to sample process I/O: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	// Get container logs (per-container stdout/stderr)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_container_logs",
		Description: "Get stdout/stderr logs from a specific Docker container. Supports legacy tail mode and forward time-window pagination via until, contains, cursor, and limit.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerLogsArgs) (*mcp.CallToolResult, any, error) {
		if args.ContainerID == "" {
			return textResult("container_id is required"), nil, nil
		}
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck

		if args.Until != "" || args.Contains != "" || args.Cursor != "" || args.Limit > 0 {
			logger.Info("MCP: Getting windowed logs for container '%s' (since=%q until=%q limit=%d)", args.ContainerID, args.Since, args.Until, args.Limit)
			result, err := dockerCtrl.ContainerLogsWindow(ctx, args.ContainerID, controllers.ContainerLogsWindowOptions{
				Since:      args.Since,
				Until:      args.Until,
				Contains:   args.Contains,
				Cursor:     args.Cursor,
				Limit:      args.Limit,
				Timestamps: args.Timestamps,
			})
			if err != nil {
				return textResult(fmt.Sprintf("Failed to get container logs: %v", err)), nil, nil
			}
			return jsonResult(result)
		}

		tail := args.Tail
		if tail <= 0 {
			tail = 100
		}
		logger.Info("MCP: Getting logs for container '%s' (tail=%d)", args.ContainerID, tail)
		result, err := dockerCtrl.ContainerLogs(args.ContainerID, tail, args.Since, args.Timestamps)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to get container logs: %v", err)), nil, nil
		}
		return jsonResult(result)
	})

	logger.Debug("MCP new monitoring tools registered (8 additional read-only tools)")
}

// registerControlTools registers tools that can modify system state.
func (s *Server) registerControlTools() {
	// Container control tool
	addWriteTool(s, &mcp.Tool{
		Name:        "container_action",
		Description: "Perform an action on a Docker container (start, stop, restart, pause, unpause, remove). The remove action requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerActionArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Container action '%s' requested for '%s'", args.Action, args.ContainerID)

		// The remove action requires explicit confirmation.
		if args.Action == "remove" && !args.Confirm {
			return textResult("Action 'remove' requires confirm=true. Set confirm to true to execute this destructive action."), nil, nil
		}

		dockerCtrl := controllers.NewDockerController()
		var err error

		switch args.Action {
		case "start":
			err = dockerCtrl.Start(args.ContainerID)
		case "stop":
			err = dockerCtrl.Stop(args.ContainerID)
		case "restart":
			err = dockerCtrl.Restart(args.ContainerID)
		case "pause":
			err = dockerCtrl.Pause(args.ContainerID)
		case "unpause":
			err = dockerCtrl.Unpause(args.ContainerID)
		case "remove":
			err = dockerCtrl.Remove(args.ContainerID, args.RemoveImage)
		default:
			return textResult(fmt.Sprintf("Unknown action: %s", args.Action)), nil, nil
		}

		if err != nil {
			logger.Error("MCP: Container action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to %s container: %v", args.Action, err)), nil, nil
		}

		return textResult(fmt.Sprintf("Successfully executed '%s' on container '%s'", args.Action, args.ContainerID)), nil, nil
	})

	// Container autostart tools (single-container + batch ordering)
	s.registerDockerAutostartTools()

	// Port-conflict detection tool (read-only)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_port_conflicts",
		Description: "List any host ports bound by more than one Docker container. Returns an empty list when no conflicts exist.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck

		conflicts, err := dockerCtrl.PortConflicts()
		if err != nil {
			return textResult(fmt.Sprintf("Failed to detect port conflicts: %v", err)), nil, nil
		}
		if len(conflicts) == 0 {
			return textResult("No port conflicts detected"), nil, nil
		}
		return jsonResult(conflicts)
	})

	// VM control tool
	addWriteTool(s, &mcp.Tool{
		Name:        "vm_action",
		Description: "Perform an action on a virtual machine (start, stop, restart, pause, resume, hibernate, force-stop, reset). The reset action requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMActionArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: VM action '%s' requested for '%s'", args.Action, args.VMName)

		// The reset action requires explicit confirmation.
		if args.Action == "reset" && !args.Confirm {
			return textResult("Action 'reset' requires confirm=true. Set confirm to true to execute this destructive action."), nil, nil
		}

		vmCtrl := controllers.NewVMController()
		var err error

		switch args.Action {
		case "start":
			err = vmCtrl.Start(args.VMName)
		case "stop":
			err = vmCtrl.Stop(args.VMName)
		case "restart":
			err = vmCtrl.Restart(args.VMName)
		case "pause":
			err = vmCtrl.Pause(args.VMName)
		case "resume":
			err = vmCtrl.Resume(args.VMName)
		case "hibernate":
			err = vmCtrl.Hibernate(args.VMName)
		case "force-stop":
			err = vmCtrl.ForceStop(args.VMName)
		case "reset":
			err = vmCtrl.Reset(args.VMName)
		default:
			return textResult(fmt.Sprintf("Unknown action: %s", args.Action)), nil, nil
		}

		if err != nil {
			logger.Error("MCP: VM action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to %s VM: %v", args.Action, err)), nil, nil
		}

		return textResult(fmt.Sprintf("Successfully executed '%s' on VM '%s'", args.Action, args.VMName)), nil, nil
	})

	// Array control tool
	addWriteTool(s, &mcp.Tool{
		Name:        "array_action",
		Description: "Start or stop the Unraid array. CAUTION: Stopping the array will make all data inaccessible. Requires confirmation.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPArrayActionArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Action not confirmed. Set 'confirm' to true to execute this action."), nil, nil
		}

		logger.Info("MCP: Array action '%s' requested (confirmed)", args.Action)

		arrayCtrl := controllers.NewArrayController(s.ctx)
		var err error

		switch args.Action {
		case "start":
			err = arrayCtrl.StartArray()
		case "stop":
			err = arrayCtrl.StopArray()
		default:
			return textResult(fmt.Sprintf("Unknown action: %s", args.Action)), nil, nil
		}

		if err != nil {
			logger.Error("MCP: Array action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to %s array: %v", args.Action, err)), nil, nil
		}

		return textResult(fmt.Sprintf("Successfully executed '%s' on array", args.Action)), nil, nil
	})

	// Remote share mount/unmount tool
	addWriteTool(s, &mcp.Tool{
		Name:        "remote_share_action",
		Description: "Mount or unmount an Unassigned Devices SMB/NFS remote share by its source (//server/share or server:/export, as reported by get_remote_shares).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPRemoteShareActionArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Remote share action requires confirm=true."), nil, nil
		}
		logger.Info("MCP: Remote share action '%s' requested for '%s'", args.Action, args.Source)

		ctrl := controllers.NewRemoteShareController()
		var err error
		switch strings.ToLower(strings.TrimSpace(args.Action)) {
		case "mount":
			err = ctrl.Mount(args.Source)
		case "unmount":
			err = ctrl.Unmount(args.Source)
		default:
			return textResult(fmt.Sprintf("Unknown action: %s (expected mount or unmount)", args.Action)), nil, nil
		}

		if err != nil {
			logger.Error("MCP: Remote share action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to %s remote share: %v", args.Action, err)), nil, nil
		}

		return textResult(fmt.Sprintf("Successfully initiated '%s' on remote share '%s'", args.Action, args.Source)), nil, nil
	})

	// Parity check tool
	addWriteTool(s, &mcp.Tool{
		Name:        "parity_check_action",
		Description: "Start a parity check operation on the Unraid array",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPParityCheckArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Parity check action requested (correcting=%v)", args.Correcting)

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.StartParityCheck(args.Correcting)

		if err != nil {
			logger.Error("MCP: Parity check action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to start parity check: %v", err)), nil, nil
		}

		checkType := "non-correcting"
		if args.Correcting {
			checkType = "correcting"
		}
		return textResult(fmt.Sprintf("Successfully started %s parity check", checkType)), nil, nil
	})

	// System reboot tool
	addWriteTool(s, &mcp.Tool{
		Name:        "system_reboot",
		Description: "Reboot the Unraid server. CAUTION: This will restart the entire system. Requires confirmation.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSystemActionArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Reboot not confirmed. Set 'confirm' to true to execute this action."), nil, nil
		}

		logger.Info("MCP: System reboot requested (confirmed)")

		systemCtrl := s.getSystemController()
		err := systemCtrl.Reboot()

		if err != nil {
			logger.Error("MCP: System reboot failed: %v", err)
			return textResult(fmt.Sprintf("Failed to initiate reboot: %v", err)), nil, nil
		}

		return textResult("System reboot initiated. The server will restart shortly."), nil, nil
	})

	// System shutdown tool
	addWriteTool(s, &mcp.Tool{
		Name:        "system_shutdown",
		Description: "Shutdown the Unraid server. CAUTION: This will power off the entire system. Requires confirmation.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSystemActionArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Shutdown not confirmed. Set 'confirm' to true to execute this action."), nil, nil
		}

		logger.Info("MCP: System shutdown requested (confirmed)")

		systemCtrl := s.getSystemController()
		err := systemCtrl.Shutdown()

		if err != nil {
			logger.Error("MCP: System shutdown failed: %v", err)
			return textResult(fmt.Sprintf("Failed to initiate shutdown: %v", err)), nil, nil
		}

		return textResult("System shutdown initiated. The server will power off shortly."), nil, nil
	})

	// Parity check stop tool
	addWriteTool(s, &mcp.Tool{
		Name:        "parity_check_stop",
		Description: "Stop a running parity check operation",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Parity check stop requested")

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.StopParityCheck()

		if err != nil {
			logger.Error("MCP: Parity check stop failed: %v", err)
			return textResult(fmt.Sprintf("Failed to stop parity check: %v", err)), nil, nil
		}

		return textResult("Parity check stopped successfully"), nil, nil
	})

	// Parity check pause tool
	addWriteTool(s, &mcp.Tool{
		Name:        "parity_check_pause",
		Description: "Pause a running parity check operation",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Parity check pause requested")

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.PauseParityCheck()

		if err != nil {
			logger.Error("MCP: Parity check pause failed: %v", err)
			return textResult(fmt.Sprintf("Failed to pause parity check: %v", err)), nil, nil
		}

		return textResult("Parity check paused successfully"), nil, nil
	})

	// Parity check resume tool
	addWriteTool(s, &mcp.Tool{
		Name:        "parity_check_resume",
		Description: "Resume a paused parity check operation",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Parity check resume requested")

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.ResumeParityCheck()

		if err != nil {
			logger.Error("MCP: Parity check resume failed: %v", err)
			return textResult(fmt.Sprintf("Failed to resume parity check: %v", err)), nil, nil
		}

		return textResult("Parity check resumed successfully"), nil, nil
	})

	// Disk spin down tool
	addWriteTool(s, &mcp.Tool{
		Name:        "disk_spin_down",
		Description: "Spin down a specific disk to save power. The disk will spin up automatically when accessed.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPDiskArgs) (*mcp.CallToolResult, any, error) {
		if args.DiskID == "" {
			return textResult("disk_id is required"), nil, nil
		}

		logger.Info("MCP: Disk spin down requested for '%s'", args.DiskID)

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.SpinDownDisk(args.DiskID)

		if err != nil {
			logger.Error("MCP: Disk spin down failed: %v", err)
			return textResult(fmt.Sprintf("Failed to spin down disk: %v", err)), nil, nil
		}

		return textResult(fmt.Sprintf("Disk '%s' spin down initiated", args.DiskID)), nil, nil
	})

	// Disk spin up tool
	addWriteTool(s, &mcp.Tool{
		Name:        "disk_spin_up",
		Description: "Spin up a specific disk that is in standby mode",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPDiskArgs) (*mcp.CallToolResult, any, error) {
		if args.DiskID == "" {
			return textResult("disk_id is required"), nil, nil
		}

		logger.Info("MCP: Disk spin up requested for '%s'", args.DiskID)

		arrayCtrl := controllers.NewArrayController(s.ctx)
		err := arrayCtrl.SpinUpDisk(args.DiskID)

		if err != nil {
			logger.Error("MCP: Disk spin up failed: %v", err)
			return textResult(fmt.Sprintf("Failed to spin up disk: %v", err)), nil, nil
		}

		return textResult(fmt.Sprintf("Disk '%s' spin up initiated", args.DiskID)), nil, nil
	})

	// Clear disk statistics tool
	addWriteTool(s, &mcp.Tool{
		Name:        "clear_disk_stats",
		Description: "Clear all array disk I/O statistics system-wide. Uses the same mechanism as the Unraid WebUI 'Clear Stats' button (emhttpd clearStatistics). Safe and reversible — counters reset to zero and resume accumulating normally. Requires the emhttpd socket.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		logger.Info("MCP: Clear disk statistics requested")

		arrayCtrl := controllers.NewArrayController(s.ctx)
		if err := arrayCtrl.ClearDiskStats(); err != nil {
			logger.Error("MCP: Failed to clear disk statistics: %v", err)
			return textResult(fmt.Sprintf("Failed to clear disk statistics: %v", err)), nil, nil
		}

		return textResult("Disk statistics cleared successfully"), nil, nil
	})

	// Execute user script tool
	addWriteTool(s, &mcp.Tool{
		Name:        "execute_user_script",
		Description: "Execute a user script from the User Scripts plugin with optional ordered positional args passed directly without shell interpolation. Requires confirmation for safety.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPUserScriptArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Script execution not confirmed. Set 'confirm' to true to execute."), nil, nil
		}

		if args.ScriptName == "" {
			return textResult("script_name is required"), nil, nil
		}

		if err := lib.ValidateUserScriptArgs(args.Args); err != nil {
			return textResult(fmt.Sprintf("Invalid script arguments: %v", err)), nil, nil
		}

		logger.Info("MCP: User script execution requested for '%s' (confirmed, args=%d)", args.ScriptName, len(args.Args))

		response, err := controllers.ExecuteUserScriptWithArgs(ctx, args.ScriptName, false, true, args.Args)
		if err != nil {
			logger.Error("MCP: User script execution failed: %v", err)
			return textResult(fmt.Sprintf("Failed to execute script: %v", err)), nil, nil
		}

		return jsonResult(response)
	})

	// Collector control tool
	addWriteTool(s, &mcp.Tool{
		Name:        "collector_action",
		Description: "Enable or disable a data collector at runtime. Note: some collectors like 'system' are required and cannot be disabled.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPCollectorControlArgs) (*mcp.CallToolResult, any, error) {
		if args.CollectorName == "" {
			return textResult("collector_name is required"), nil, nil
		}

		logger.Info("MCP: Collector action '%s' requested for '%s'", args.Action, args.CollectorName)

		var err error
		switch args.Action {
		case "enable":
			err = s.cacheProvider.EnableCollector(args.CollectorName)
		case "disable":
			err = s.cacheProvider.DisableCollector(args.CollectorName)
		default:
			return textResult(fmt.Sprintf("Unknown action: %s. Use 'enable' or 'disable'", args.Action)), nil, nil
		}

		if err != nil {
			logger.Error("MCP: Collector action failed: %v", err)
			return textResult(fmt.Sprintf("Failed to %s collector: %v", args.Action, err)), nil, nil
		}

		status, _ := s.cacheProvider.GetCollectorStatus(args.CollectorName)
		return jsonResult(map[string]any{
			"success":   true,
			"message":   fmt.Sprintf("Collector '%s' %sd successfully", args.CollectorName, args.Action),
			"collector": status,
		})
	})

	// Update collector interval tool
	addWriteTool(s, &mcp.Tool{
		Name:        "update_collector_interval",
		Description: "Update the collection interval for a specific collector. Interval must be between 5 and 86400 seconds.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPCollectorIntervalArgs) (*mcp.CallToolResult, any, error) {
		if args.CollectorName == "" {
			return textResult("collector_name is required"), nil, nil
		}

		if args.Interval < 5 || args.Interval > 86400 {
			return textResult("interval must be between 5 and 86400 seconds"), nil, nil
		}

		logger.Info("MCP: Updating collector '%s' interval to %d seconds", args.CollectorName, args.Interval)

		err := s.cacheProvider.UpdateCollectorInterval(args.CollectorName, args.Interval)
		if errors.Is(err, domain.ErrDynamicCollectionMode) {
			return textResult(fmt.Sprintf("Conflict: %v", err)), nil, nil
		}
		if err != nil {
			logger.Error("MCP: Collector interval update failed: %v", err)
			return textResult(fmt.Sprintf("Failed to update interval: %v", err)), nil, nil
		}

		status, _ := s.cacheProvider.GetCollectorStatus(args.CollectorName)
		return jsonResult(map[string]any{
			"success":   true,
			"message":   fmt.Sprintf("Collector '%s' interval updated to %d seconds", args.CollectorName, args.Interval),
			"collector": status,
		})
	})

	logger.Debug("MCP control tools registered (14 tools with safety annotations)")
}

// registerNewControlTools registers new control tools for updates, snapshots, services.
func (s *Server) registerNewControlTools() {
	// Update single container
	addWriteTool(s, &mcp.Tool{
		Name:        "update_container",
		Description: "Pull and/or recreate a Docker container with its existing configuration. Supports separate pull (default true), recreate (default false), force (alias for recreate), expected_digest verification, and dry_run preview.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerSingleUpdateArgs) (*mcp.CallToolResult, any, error) {
		if !args.DryRun && !args.Confirm {
			return textResult("Container update requires confirm=true (or set dry_run=true to preview without mutating). Updating replaces the container and can interrupt a running workload."), nil, nil
		}
		pull := true
		if args.Pull != nil {
			pull = *args.Pull
		}
		recreate := args.Recreate || args.Force
		if !args.DryRun {
			clearHTTPWriteDeadline(ctx)
		}
		logger.Info("MCP: Updating container '%s' (pull=%v, recreate=%v, dry_run=%v)", args.ContainerID, pull, recreate, args.DryRun)
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.UpdateContainerWithOptions(ctx, args.ContainerID, controllers.DockerUpdateOptions{
			Pull:           pull,
			Recreate:       recreate,
			DryRun:         args.DryRun,
			ExpectedDigest: args.ExpectedDigest,
		})
		if err != nil {
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to update container: %s", msg)), nil, nil
		}
		if !args.DryRun && result != nil && (result.Recreated || result.Updated || result.Pulled) {
			if apiServer, ok := s.cacheProvider.(*api.Server); ok {
				apiServer.TriggerDockerUpdatesRefresh()
			}
		}
		return jsonResult(result)
	})

	// Recreate a Compose-managed container from its label-derived Compose files
	addWriteTool(s, &mcp.Tool{
		Name:        "docker_compose_recreate",
		Description: "Recreate a single Compose-managed Docker container from its com.docker.compose.* labels after non-mutating Compose config validation. Preserves sibling services (--no-deps). Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPDockerComposeRecreateArgs) (*mcp.CallToolResult, any, error) {
		if args.ContainerID == "" {
			return textResult("container_id is required"), nil, nil
		}
		if !args.Confirm {
			return textResult("docker_compose_recreate requires confirm=true. Recreating replaces the target service container using its Compose definition."), nil, nil
		}
		logger.Info("MCP: Compose recreate requested for container '%s'", args.ContainerID)
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.ComposeRecreate(ctx, args.ContainerID)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to compose-recreate container: %v", err)), nil, nil
		}
		if apiServer, ok := s.cacheProvider.(*api.Server); ok {
			apiServer.TriggerDockerRefresh()
		}
		return jsonResult(result)
	})

	// Attach an existing container to an existing Docker network
	addWriteTool(s, &mcp.Tool{
		Name:        "attach_container_network",
		Description: "Attach an existing Docker container to an existing Docker network with optional gw_priority (nonzero values require Docker Engine API >= 1.48). Does not restart the container. Requires confirm=true.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerNetworkAttachArgs) (*mcp.CallToolResult, any, error) {
		if args.ContainerID == "" || args.Network == "" {
			return textResult("container_id and network are required"), nil, nil
		}
		if !args.Confirm {
			return textResult("attach_container_network requires confirm=true. Attaching a network modifies live container network endpoints."), nil, nil
		}
		logger.Info("MCP: Network attach requested for container '%s' -> network '%s'", args.ContainerID, args.Network)
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.AttachNetwork(ctx, args.ContainerID, args.Network, args.GwPriority)
		if err != nil {
			msg := controllers.PublicUpdateErrorMessage(err, err.Error())
			return textResult(fmt.Sprintf("Failed to attach container network: %s", msg)), nil, nil
		}
		if apiServer, ok := s.cacheProvider.(*api.Server); ok {
			apiServer.TriggerDockerRefresh()
		}
		return jsonResult(result)
	})

	// Update selected subset of containers
	s.registerDockerBatchUpdateTools()

	// Update all containers
	addWriteTool(s, &mcp.Tool{
		Name:        "update_all_containers",
		Description: "Update all Docker containers that have available image updates. Stops, pulls latest images, recreates, and starts each container.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args dto.MCPContainerUpdateArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Bulk container update requires confirm=true. This will update ALL containers with available updates."), nil, nil
		}
		clearHTTPWriteDeadline(ctx)
		logger.Info("MCP: Updating all containers")
		dockerCtrl := controllers.NewDockerController()
		defer dockerCtrl.Close() //nolint:errcheck
		result, err := dockerCtrl.UpdateAllContainers()
		if err != nil {
			return textResult(fmt.Sprintf("Failed to update containers: %v", err)), nil, nil
		}
		if result != nil && (result.Succeeded > 0 || slices.ContainsFunc(result.Results, func(r dto.ContainerUpdateResult) bool { return r.Pulled })) {
			if apiServer, ok := s.cacheProvider.(*api.Server); ok {
				apiServer.TriggerDockerUpdatesRefresh()
			}
		}
		return jsonResult(result)
	})

	// Create VM snapshot
	addWriteTool(s, &mcp.Tool{
		Name:        "create_vm_snapshot",
		Description: "Create a snapshot of a virtual machine for backup or rollback purposes.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  false,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMSnapshotArgs) (*mcp.CallToolResult, any, error) {
		snapshotName := args.SnapshotName
		if snapshotName == "" {
			snapshotName = fmt.Sprintf("snapshot-%d", time.Now().Unix())
		}
		logger.Info("MCP: Creating snapshot '%s' for VM '%s'", snapshotName, args.VMName)
		vmCtrl := controllers.NewVMController()
		err := vmCtrl.CreateSnapshot(args.VMName, snapshotName, args.Description)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to create snapshot: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Snapshot '%s' created for VM '%s'", snapshotName, args.VMName)), nil, nil
	})

	// Delete VM snapshot
	addWriteTool(s, &mcp.Tool{
		Name:        "delete_vm_snapshot",
		Description: "Delete a snapshot of a virtual machine. This cannot be undone.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMSnapshotDeleteArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Snapshot deletion requires confirm=true. WARNING: This cannot be undone."), nil, nil
		}
		if args.SnapshotName == "" {
			return textResult("snapshot_name is required"), nil, nil
		}
		logger.Info("MCP: Deleting snapshot '%s' from VM '%s'", args.SnapshotName, args.VMName)
		vmCtrl := controllers.NewVMController()
		err := vmCtrl.DeleteSnapshot(args.VMName, args.SnapshotName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to delete snapshot: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Snapshot '%s' deleted from VM '%s'", args.SnapshotName, args.VMName)), nil, nil
	})

	// Restore VM snapshot
	addWriteTool(s, &mcp.Tool{
		Name:        "restore_vm_snapshot",
		Description: "Restore a virtual machine to a previously created snapshot. WARNING: This reverts the VM to the snapshot state and the current state is lost.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMSnapshotRestoreArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Snapshot restore requires confirm=true. WARNING: This will revert the VM to the snapshot state — the current state will be lost."), nil, nil
		}
		if args.SnapshotName == "" {
			return textResult("snapshot_name is required"), nil, nil
		}
		logger.Info("MCP: Restoring snapshot '%s' for VM '%s'", args.SnapshotName, args.VMName)
		vmCtrl := controllers.NewVMController()
		err := vmCtrl.RestoreSnapshot(args.VMName, args.SnapshotName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to restore snapshot: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Snapshot '%s' restored for VM '%s' — VM has been reverted to the snapshot state", args.SnapshotName, args.VMName)), nil, nil
	})

	// Clone VM
	addWriteTool(s, &mcp.Tool{
		Name:        "clone_vm",
		Description: "Clone a virtual machine including its disk images. The source VM must be shut off.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPVMCloneArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("VM cloning requires confirm=true. The source VM must be shut off."), nil, nil
		}
		if args.CloneName == "" {
			return textResult("clone_name is required"), nil, nil
		}
		logger.Info("MCP: Cloning VM '%s' as '%s'", args.VMName, args.CloneName)
		vmCtrl := controllers.NewVMController()
		err := vmCtrl.CloneVM(args.VMName, args.CloneName)
		if err != nil {
			return textResult(fmt.Sprintf("Failed to clone VM: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("VM '%s' cloned as '%s'", args.VMName, args.CloneName)), nil, nil
	})

	// Service control
	addWriteTool(s, &mcp.Tool{
		Name:        "service_action",
		Description: "Start, stop, or restart an Unraid system service (docker, libvirt, smb, nfs, ftp, sshd, nginx, syslog, ntpd, avahi, wireguard).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPServiceActionArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Service action requires confirm=true. This will modify the running state of a system service."), nil, nil
		}
		logger.Info("MCP: Service action '%s' on '%s'", args.Action, args.ServiceName)
		serviceCtrl := controllers.NewServiceController()
		var err error
		switch args.Action {
		case "start":
			err = serviceCtrl.StartService(args.ServiceName)
		case "stop":
			err = serviceCtrl.StopService(args.ServiceName)
		case "restart":
			err = serviceCtrl.RestartService(args.ServiceName)
		default:
			return textResult(fmt.Sprintf("Unknown action: %s (use start, stop, or restart)", args.Action)), nil, nil
		}
		if err != nil {
			return textResult(fmt.Sprintf("Failed to %s service %s: %v", args.Action, args.ServiceName, err)), nil, nil
		}
		return textResult(fmt.Sprintf("Service '%s' %sed successfully", args.ServiceName, args.Action)), nil, nil
	})

	logger.Debug("MCP new control tools registered (8 additional control tools)")
}

// registerRemediationTools registers the system_health_report tool which aggregates
// health signals and optionally executes remediation actions with explicit confirm.
func (s *Server) registerRemediationTools() {
	addToolDirect(s, &mcp.Tool{
		Name: "system_health_report",
		Description: "Aggregate health signals from array, disks, containers, and firing alerts into a " +
			"prioritised list of findings with recommended actions. " +
			"Without confirm=true the tool is read-only. " +
			"To execute remediation actions set confirm=true AND provide the actions list from a previous report. " +
			"Only executor-supported actions (start/stop/restart_container, start/stop/restart/force_stop_vm) are ever executed.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  false,
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args dto.MCPHealthReportArgs) (*mcp.CallToolResult, any, error) {
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			containers = []dto.ContainerInfo{}
		}
		disks := s.cacheProvider.GetDisksCache()
		if disks == nil {
			disks = []dto.DiskInfo{}
		}

		// Gather firing alerts from the alert engine (same as the REST handler).
		var firing []dto.AlertStatus
		if s.alertEngine != nil {
			firing = s.alertEngine.GetFiringAlerts()
		}

		report := api.BuildHealthReport(containers, s.cacheProvider.GetArrayCache(), disks, firing)

		effectivePolicy := s.effectivePolicy("system_health_report")

		if effectivePolicy == domain.PolicyAllow && len(args.Actions) > 0 {
			args.Confirm = true
		}

		// Recommend-only path (no confirm or no actions).
		if !args.Confirm || len(args.Actions) == 0 {
			return jsonResult(map[string]any{
				"report":   report,
				"executed": false,
			})
		}

		// HTTP scoped token RBAC composes as most-restrictive intersection with ToolPolicy.
		if denied := checkHealthReportExecutionRBAC(req, args.Actions); denied != nil {
			logger.Warning("MCP: RBAC denied system_health_report action execution")
			return denied, nil, nil
		}

		// Read-only mode: return the report but never execute actions.
		if s.globalReadOnly() || effectivePolicy == domain.PolicyReadOnly {
			logger.Warning("MCP: blocked system_health_report action execution: read-only mode")
			return jsonResult(map[string]any{
				"report":   report,
				"executed": false,
				"note":     s.blockedMessage("system_health_report"),
			})
		}

		// Execute path — construct executor from live controllers.
		dockerCtrl := controllers.NewDockerController()
		defer func() { _ = dockerCtrl.Close() }()
		vmCtrl := controllers.NewVMController()
		exec := remediation.NewExecutor(dockerCtrl, vmCtrl)

		results := make([]dto.ActionResult, 0, len(args.Actions))
		for _, a := range args.Actions {
			logger.Info("MCP system_health_report: executing action=%s target=%s", a.Action, a.Target)
			ok, dur, err := exec.Execute(ctx, a.Action, a.Target)
			ar := dto.ActionResult{
				Action:     a.Action,
				Target:     a.Target,
				Succeeded:  ok,
				DurationMs: dur,
			}
			if err != nil {
				ar.Error = err.Error()
				logger.Warning("MCP system_health_report: action=%s target=%s failed: %v", a.Action, a.Target, err)
			}
			results = append(results, ar)
		}

		return jsonResult(map[string]any{
			"report":   report,
			"executed": true,
			"results":  results,
		})
	})

	// list_runbooks — read-only; returns the static catalogue of reviewed runbooks.
	addToolDirect(s, &mcp.Tool{
		Name:        "list_runbooks",
		Description: "List all reviewed remediation runbooks with their names, descriptions, and default step shapes.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		return jsonResult(remediation.Runbooks())
	})

	// run_runbook — executes a named runbook with optional confirm gating.
	addToolDirect(s, &mcp.Tool{
		Name: "run_runbook",
		Description: "Run a named remediation runbook. " +
			"Without confirm=true the tool is a dry-run: it returns the planned steps without executing anything. " +
			"With confirm=true, supported-action steps are executed via the executor. " +
			"For restart_unhealthy_containers supply target container IDs; if Targets is empty the tool resolves " +
			"stopped/exited containers from the cache automatically.",
		Annotations: &mcp.ToolAnnotations{
			IdempotentHint:  true,
			DestructiveHint: new(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args dto.MCPRunRunbookArgs) (*mcp.CallToolResult, any, error) {
		// Enforce HTTP scoped token RBAC before executing a confirmed runbook.
		if args.Confirm {
			if denied := checkRunbookExecutionRBAC(req, args.Name); denied != nil {
				logger.Warning("MCP: RBAC denied run_runbook %q execution", args.Name)
				return denied, nil, nil
			}
		}

		targets := args.Targets

		// Auto-resolve targets for restart_unhealthy_containers when none supplied.
		if args.Name == "restart_unhealthy_containers" && len(targets) == 0 {
			containers := s.cacheProvider.GetDockerCache()
			for _, c := range containers {
				if c.State != "running" {
					targets = append(targets, c.ID)
				}
			}
		}

		effectivePolicy := s.effectivePolicy("run_runbook")

		// Read-only mode: always behave as a dry-run, even with confirm=true.
		confirm := args.Confirm
		if effectivePolicy == domain.PolicyReadOnly || s.globalReadOnly() {
			if confirm {
				logger.Warning("MCP: blocked run_runbook execution: read-only mode")
			}
			confirm = false
		}

		dockerCtrl := controllers.NewDockerController()
		defer func() { _ = dockerCtrl.Close() }()
		vmCtrl := controllers.NewVMController()
		exec := remediation.NewExecutor(dockerCtrl, vmCtrl)
		results, steps, err := remediation.RunRunbook(ctx, exec, args.Name, confirm, targets)
		if err != nil {
			return textResult(fmt.Sprintf("run_runbook error: %v", err)), nil, nil
		}

		if !confirm {
			resp := map[string]any{
				"runbook":  args.Name,
				"executed": false,
				"steps":    steps,
			}
			if args.Confirm {
				resp["note"] = s.blockedMessage("run_runbook")
			}
			return jsonResult(resp)
		}

		logger.Info("MCP run_runbook: name=%s targets=%v confirm=%v", args.Name, targets, args.Confirm)
		return jsonResult(map[string]any{
			"runbook":  args.Name,
			"executed": true,
			"steps":    steps,
			"results":  results,
		})
	})

	// find_root_cause — read-only correlation of system signals.
	addToolDirect(s, &mcp.Tool{
		Name: "find_root_cause",
		Description: "Correlate cached system signals (CPU, array state, parity, disk temperatures, containers) " +
			"to surface the most likely root causes of degraded performance or health. " +
			"Read-only — never executes any actions.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		type rootCauseEntry struct {
			Signal  string `json:"signal"`
			Detail  string `json:"detail"`
			Suspect string `json:"suspect,omitempty"`
		}

		var causes []rootCauseEntry

		// CPU pressure: flag if system CPU > 80 %.
		if sysInfo := s.cacheProvider.GetSystemCache(); sysInfo != nil {
			if sysInfo.CPUUsage > 80 {
				entry := rootCauseEntry{
					Signal: "high_cpu",
					Detail: fmt.Sprintf("system CPU usage is %.1f%%", sysInfo.CPUUsage),
				}
				// Find the container using the most CPU.
				containers := s.cacheProvider.GetDockerCache()
				var topName string
				var topCPU float64
				for _, c := range containers {
					if c.CPUPercent > topCPU {
						topCPU = c.CPUPercent
						topName = c.Name
					}
				}
				if topName != "" {
					entry.Suspect = fmt.Sprintf("container %q at %.1f%% CPU", topName, topCPU)
				}
				causes = append(causes, entry)
			}
		}

		// Array health: flag if not Started or parity check running.
		if arrayStatus := s.cacheProvider.GetArrayCache(); arrayStatus != nil {
			if !arrayStatus.IsStarted() {
				causes = append(causes, rootCauseEntry{
					Signal: "array_not_started",
					Detail: fmt.Sprintf("array state is %q (expected Started)", arrayStatus.State),
				})
			}
			if arrayStatus.ParityCheckStatus != "" && arrayStatus.ParityCheckStatus != "idle" {
				causes = append(causes, rootCauseEntry{
					Signal:  "parity_check_running",
					Detail:  fmt.Sprintf("parity check is %q at %.1f%%", arrayStatus.ParityCheckStatus, arrayStatus.ParityCheckProgress),
					Suspect: "parity check may increase disk I/O and reduce throughput",
				})
			}
		}

		// Disk temperatures: flag any disk >= 50 °C.
		const warnTempC = 50.0
		for _, d := range s.cacheProvider.GetDisksCache() {
			if d.Temperature != nil && *d.Temperature >= warnTempC {
				causes = append(causes, rootCauseEntry{
					Signal:  "high_disk_temp",
					Detail:  fmt.Sprintf("disk %q temperature is %.1f°C", d.Name, *d.Temperature),
					Suspect: d.Name,
				})
			}
		}

		if len(causes) == 0 {
			return jsonResult(map[string]any{
				"status": "no_issues_detected",
				"causes": []rootCauseEntry{},
			})
		}

		return jsonResult(map[string]any{
			"status": "issues_detected",
			"causes": causes,
		})
	})

	logger.Debug("MCP remediation tools registered (4 tools)")
}

// registerAlertingTools registers MCP tools for alert rule management and monitoring.
func (s *Server) registerAlertingTools() {
	// List alert rules
	addToolDirect(s, &mcp.Tool{
		Name:        "list_alert_rules",
		Description: "List all configured alert rules with their expressions, severity, channels, and enabled state",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.alertStore == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		rules := s.alertStore.GetRules()
		if len(rules) == 0 {
			return textResult("No alert rules configured"), nil, nil
		}
		return jsonResult(rules)
	})

	// Get alert rule by ID
	addToolDirect(s, &mcp.Tool{
		Name:        "get_alert_rule",
		Description: "Get details of a specific alert rule by ID",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPAlertRuleIDArgs) (*mcp.CallToolResult, any, error) {
		if s.alertStore == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		rule, err := s.alertStore.GetRule(args.RuleID)
		if err != nil {
			return textResult(fmt.Sprintf("Alert rule not found: %s", args.RuleID)), nil, nil
		}
		return jsonResult(rule)
	})

	// Create alert rule
	addWriteTool(s, &mcp.Tool{
		Name:        "create_alert_rule",
		Description: "Create a new alert rule with an expr-lang expression that evaluates against system metrics. Available variables: CPU, RAMUsedPct, CPUTemp, MotherboardTemp, ArrayState, ArrayUsedPct, ParityValid, ContainerCount, RunningContainers, StoppedContainers, VMCount, RunningVMs, MaxDiskTemp, MaxDiskUsedPct, TotalDiskErrors, UPSStatus, UPSBatteryCharge, UPSLoadPercent, UPSRuntimeLeft. MotherboardTemp, MaxDiskTemp, MaxGPUTemp, TotalGPUPower and UPS readings are nil when not measured; use guards such as MaxDiskTemp != nil && MaxDiskTemp > 55. UPS readings are nil when there is no UPS or it does not report the value, so guard them, e.g. UPSLoadPercent != nil && UPSLoadPercent > 80",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  false,
		},
	}, func(_ context.Context, req *mcp.CallToolRequest, args dto.MCPCreateAlertRuleArgs) (*mcp.CallToolResult, any, error) {
		if s.alertStore == nil || s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}

		if args.ID == "" || args.Name == "" || args.Expression == "" {
			return textResult("id, name, and expression are required"), nil, nil
		}
		if denied := checkAlertChannelsMCP(req, args.Channels); denied != nil {
			return denied, nil, nil
		}
		if denied := s.alertActionsDenied(args.Channels); denied != nil {
			return denied, nil, nil
		}

		rule := dto.AlertRule{
			ID:              args.ID,
			Name:            args.Name,
			Expression:      args.Expression,
			Severity:        args.Severity,
			DurationSeconds: args.DurationSeconds,
			CooldownMinutes: args.CooldownMinutes,
			Channels:        args.Channels,
			Enabled:         args.Enabled,
		}

		if rule.Severity == "" {
			rule.Severity = "warning"
		}

		if err := s.alertStore.CreateRule(rule); err != nil {
			return textResult(fmt.Sprintf("Failed to create alert rule: %v", err)), nil, nil
		}

		s.alertEngine.RecompileRules()
		return textResult(fmt.Sprintf("Alert rule '%s' created successfully", args.Name)), nil, nil
	})

	// Delete alert rule
	addWriteTool(s, &mcp.Tool{
		Name:        "delete_alert_rule",
		Description: "Delete an alert rule by ID. Requires confirm=true to proceed.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPDeleteAlertRuleArgs) (*mcp.CallToolResult, any, error) {
		if s.alertStore == nil || s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}

		if !args.Confirm {
			return textResult("Deletion not confirmed. Set confirm=true to delete the rule."), nil, nil
		}

		if err := s.alertStore.DeleteRule(args.RuleID); err != nil {
			return textResult(fmt.Sprintf("Failed to delete alert rule: %v", err)), nil, nil
		}

		s.alertEngine.RecompileRules()
		return textResult(fmt.Sprintf("Alert rule '%s' deleted successfully", args.RuleID)), nil, nil
	})

	// Get alert status
	addToolDirect(s, &mcp.Tool{
		Name:        "get_alert_status",
		Description: "Get the current evaluation status of all enabled alert rules (ok, pending, firing)",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		statuses := s.alertEngine.GetStatuses()
		if len(statuses) == 0 {
			return textResult("No enabled alert rules to report status for"), nil, nil
		}
		return jsonResult(dto.AlertsStatusResponse{Statuses: statuses})
	})

	// Get firing alerts
	addToolDirect(s, &mcp.Tool{
		Name:        "get_firing_alerts",
		Description: "Get only alert rules that are currently in the firing (triggered) state",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		firing := s.alertEngine.GetFiringAlerts()
		if len(firing) == 0 {
			return textResult("No alerts are currently firing"), nil, nil
		}
		return jsonResult(firing)
	})

	// Get alert history
	addToolDirect(s, &mcp.Tool{
		Name:        "get_alert_history",
		Description: "Get recent alert events (last 100), including firing and resolved transitions",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		events := s.alertEngine.GetHistory()
		if len(events) == 0 {
			return textResult("No alert events in history"), nil, nil
		}
		return jsonResult(dto.AlertHistoryResponse{Events: events, Total: len(events)})
	})

	// List alert rule templates
	addToolDirect(s, &mcp.Tool{
		Name:        "list_alert_templates",
		Description: "List curated, disabled-by-default alert rule templates that use trend/predictive metrics (array fill ETA, disk temp slope, container restarts, reallocated sectors, disk errors). Users can review and enable these rules.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		return jsonResult(alerting.AlertRuleTemplates())
	})

	// Enable alert rule template (idempotent upsert)
	addWriteTool(s, &mcp.Tool{
		Name:        "enable_alert_template",
		Description: "Enable a curated alert rule template by ID. Creates the alert rule if it does not exist, or updates it if it does (idempotent). Optional channels override the default 'unraid' system notification. Template IDs: tmpl-array-fill, tmpl-disk-temp-climb, tmpl-container-flapping, tmpl-smart-reallocated, tmpl-disk-errors-rising.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, req *mcp.CallToolRequest, args dto.MCPEnableAlertTemplateArgs) (*mcp.CallToolResult, any, error) {
		if s.alertStore == nil || s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		if denied := checkAlertChannelsMCP(req, args.Channels); denied != nil {
			return denied, nil, nil
		}

		rule, ok := alerting.RuleFromTemplate(args.TemplateID, args.Channels)
		if !ok {
			return textResult(fmt.Sprintf("unknown template: %s", args.TemplateID)), nil, nil
		}
		if denied := checkAlertChannelsMCP(req, rule.Channels); denied != nil {
			return denied, nil, nil
		}
		if denied := s.alertActionsDenied(rule.Channels); denied != nil {
			return denied, nil, nil
		}

		// Idempotent upsert: update if rule already exists, otherwise create.
		if existing, err := s.alertStore.GetRule(rule.ID); err == nil {
			if denied := checkAlertChannelsMCP(req, existing.Channels); denied != nil {
				return denied, nil, nil
			}
			if err := s.alertStore.UpdateRule(rule); err != nil {
				return textResult(fmt.Sprintf("Failed to update alert rule: %v", err)), nil, nil
			}
		} else {
			if err := s.alertStore.CreateRule(rule); err != nil {
				return textResult(fmt.Sprintf("Failed to create alert rule: %v", err)), nil, nil
			}
		}

		s.alertEngine.RecompileRules()
		return jsonResult(rule)
	})

	// Query metric history
	addToolDirect(s, &mcp.Tool{
		Name:        "query_metric_history",
		Description: "Query the in-memory ring-buffer history for a named metric series. Returns all buffered samples plus summary statistics (slope per second, min, max, average, last value). Global metrics (no entity): cpu_temp, array_used_pct. Per-entity metrics (provide entity id): disk_temp, disk_used_pct, disk_errors, reallocated, pending, restart_count.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPMetricHistoryArgs) (*mcp.CallToolResult, any, error) {
		if s.alertEngine == nil {
			return textResult("Alerting engine not initialized"), nil, nil
		}
		if args.Metric == "" {
			return textResult("metric is required"), nil, nil
		}
		return jsonResult(s.alertEngine.QueryHistory(args.Metric, args.Entity))
	})

	logger.Debug("MCP alerting tools registered (10 tools)")
}

// registerWatchdogTools registers MCP tools for health check management and monitoring.
func (s *Server) registerWatchdogTools() {
	// List health checks
	addToolDirect(s, &mcp.Tool{
		Name:        "list_health_checks",
		Description: "List all configured health check probes with their type, target, interval, and enabled state",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogStore == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		checks := s.watchdogStore.GetChecks()
		if len(checks) == 0 {
			return textResult("No health checks configured"), nil, nil
		}
		return jsonResult(checks)
	})

	// Get health check by ID
	addToolDirect(s, &mcp.Tool{
		Name:        "get_health_check",
		Description: "Get details of a specific health check by ID",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPHealthCheckIDArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogStore == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		check, err := s.watchdogStore.GetCheck(args.CheckID)
		if err != nil {
			return textResult(err.Error()), nil, nil
		}
		return jsonResult(check)
	})

	// Create health check
	addWriteTool(s, &mcp.Tool{
		Name:        "create_health_check",
		Description: "Create a new health check probe (HTTP, TCP, or container state). Probes run at configurable intervals with optional remediation actions on failure (notify, restart container, or webhook).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, req *mcp.CallToolRequest, args dto.MCPCreateHealthCheckArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogStore == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		if args.ID == "" || args.Name == "" || args.Type == "" || args.Target == "" {
			return textResult("id, name, type, and target are required"), nil, nil
		}
		if denied := checkWatchdogOnFailMCP(req, args.OnFail); denied != nil {
			return denied, nil, nil
		}
		if denied := s.onFailActionDenied(args.OnFail); denied != nil {
			return denied, nil, nil
		}
		checkType := dto.HealthCheckType(args.Type)
		if checkType != dto.HealthCheckHTTP && checkType != dto.HealthCheckTCP && checkType != dto.HealthCheckContainer {
			return textResult("type must be http, tcp, or container"), nil, nil
		}
		enabled := args.Enabled
		if args.ID != "" && !args.Enabled {
			enabled = true // Default to enabled when creating
		}
		check := dto.HealthCheck{
			ID:              args.ID,
			Name:            args.Name,
			Type:            checkType,
			Target:          args.Target,
			IntervalSeconds: args.IntervalSeconds,
			TimeoutSeconds:  args.TimeoutSeconds,
			SuccessCode:     args.SuccessCode,
			OnFail:          args.OnFail,
			Enabled:         enabled,
		}
		if err := s.watchdogStore.CreateCheck(check); err != nil {
			return textResult(fmt.Sprintf("Failed to create health check: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Health check '%s' created (%s probe for %s)", args.ID, args.Type, args.Target)), nil, nil
	})

	// Delete health check
	addWriteTool(s, &mcp.Tool{
		Name:        "delete_health_check",
		Description: "Delete a health check by ID. Requires confirm=true to proceed.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPDeleteHealthCheckArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogStore == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		if !args.Confirm {
			return textResult("Set confirm=true to delete health check"), nil, nil
		}
		if err := s.watchdogStore.DeleteCheck(args.CheckID); err != nil {
			return textResult(fmt.Sprintf("Failed to delete: %v", err)), nil, nil
		}
		if s.watchdogRunner != nil {
			s.watchdogRunner.CleanupCheck(args.CheckID)
		}
		return textResult(fmt.Sprintf("Health check '%s' deleted", args.CheckID)), nil, nil
	})

	// Get health check status
	addToolDirect(s, &mcp.Tool{
		Name:        "get_health_check_status",
		Description: "Get the current status of all health checks including healthy/unhealthy state, consecutive failures, and last check time",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogRunner == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		statuses := s.watchdogRunner.GetStatuses()
		if len(statuses) == 0 {
			return textResult("No health check results yet"), nil, nil
		}
		return jsonResult(dto.HealthChecksStatusResponse{Checks: statuses})
	})

	// Run health check manually
	addWriteTool(s, &mcp.Tool{
		Name:        "run_health_check",
		Description: "Manually trigger a specific health check probe and return the immediate result",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
			IdempotentHint:  true,
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args dto.MCPHealthCheckIDArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogRunner == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		var savedCheck *dto.HealthCheck
		if s.watchdogStore != nil {
			savedCheck, _ = s.watchdogStore.GetCheck(args.CheckID)
		} else {
			savedCheck, _ = s.watchdogRunner.GetCheck(args.CheckID)
		}
		if savedCheck != nil {
			if denied := checkWatchdogOnFailMCP(req, savedCheck.OnFail); denied != nil {
				return denied, nil, nil
			}
			if denied := s.onFailActionDenied(savedCheck.OnFail); denied != nil {
				return denied, nil, nil
			}
		}
		status, err := s.watchdogRunner.RunSingleCheck(ctx, args.CheckID)
		if err != nil {
			return textResult(fmt.Sprintf("Failed: %v", err)), nil, nil
		}
		if status == nil {
			return textResult("Check executed but no status recorded"), nil, nil
		}
		return jsonResult(status)
	})

	// Get health check history
	addToolDirect(s, &mcp.Tool{
		Name:        "get_health_check_history",
		Description: "Get recent health check state change events (up to 100), including transitions between healthy and unhealthy states and any remediation actions taken",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.watchdogRunner == nil {
			return textResult("Watchdog not initialized"), nil, nil
		}
		events := s.watchdogRunner.GetHistory()
		if len(events) == 0 {
			return textResult("No health check events in history"), nil, nil
		}
		return jsonResult(dto.HealthCheckHistoryResponse{Events: events})
	})

	logger.Debug("MCP watchdog tools registered (7 tools)")
}

// registerAgentTools registers tools that drive the embedded autonomous agent.
func (s *Server) registerAgentTools() {
	type startArgs struct {
		Goal string `json:"goal" jsonschema:"The goal or question for the agent to investigate or remediate"`
	}
	addWriteTool(s, &mcp.Tool{
		Name: "agent_start_session",
		Description: "Start an autonomous agent session to investigate or remediate a goal. " +
			"May return status 'awaiting_approval' if the agent requests approval for a tool call.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args startArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil || !s.agentSvc.Enabled() {
			return textResult("Agent is disabled."), nil, nil
		}
		if args.Goal == "" {
			return textResult("Error: 'goal' is required."), nil, nil
		}
		ctx = agent.WithCallerPrincipal(ctx, mcpRequestPrincipal(req))
		sess, err := s.agentSvc.StartSession(ctx, args.Goal)
		if err != nil {
			if errors.Is(err, agent.ErrForbidden) {
				res := textResult("Permission denied: " + err.Error())
				res.IsError = true
				return res, nil, nil
			}
			return textResult("Error: " + err.Error()), nil, nil
		}
		return jsonResult(sess)
	})

	type idArgs struct {
		SessionID string `json:"session_id" jsonschema:"The session id"`
	}
	addToolDirect(s, &mcp.Tool{
		Name:        "agent_get_session",
		Description: "Get a single agent session (status, steps, pending approval, answer).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args idArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil {
			return textResult("Agent is disabled."), nil, nil
		}
		sess, ok := s.agentSvc.GetSession(args.SessionID)
		if !ok {
			return textResult(fmt.Sprintf("Session %q not found.", args.SessionID)), nil, nil
		}
		return jsonResult(sess)
	})

	addToolDirect(s, &mcp.Tool{
		Name:        "agent_list_sessions",
		Description: "List all agent sessions, newest first.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil {
			return textResult("Agent is disabled."), nil, nil
		}
		return jsonResult(s.agentSvc.ListSessions())
	})

	type approveArgs struct {
		SessionID string `json:"session_id" jsonschema:"The session id"`
		ActionID  string `json:"action_id" jsonschema:"The pending approval action id"`
		Approve   bool   `json:"approve" jsonschema:"True to approve, false to deny"`
	}
	addWriteTool(s, &mcp.Tool{
		Name:        "agent_approve_action",
		Description: "Approve or deny a pending Agent Core tool call and resume its session.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args approveArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil || !s.agentSvc.Enabled() {
			return textResult("Agent is disabled."), nil, nil
		}
		ctx = agent.WithCallerPrincipal(ctx, mcpRequestPrincipal(req))
		sess, err := s.agentSvc.ApproveAction(ctx, args.SessionID, args.ActionID, args.Approve)
		if err != nil {
			if errors.Is(err, agent.ErrForbidden) {
				res := textResult("Permission denied: " + err.Error())
				res.IsError = true
				return res, nil, nil
			}
			return textResult("Error: " + err.Error()), nil, nil
		}
		return jsonResult(sess)
	})

	type sendArgs struct {
		SessionID string `json:"session_id" jsonschema:"The session id to continue"`
		Message   string `json:"message" jsonschema:"The follow-up message for the agent"`
	}
	addWriteTool(s, &mcp.Tool{
		Name:        "agent_send_message",
		Description: "Continue a finished agent session with a follow-up message, then run it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args sendArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil || !s.agentSvc.Enabled() {
			return textResult("Agent is disabled."), nil, nil
		}
		ctx = agent.WithCallerPrincipal(ctx, mcpRequestPrincipal(req))
		sess, err := s.agentSvc.SendMessage(ctx, args.SessionID, args.Message)
		if err != nil {
			if errors.Is(err, agent.ErrForbidden) {
				res := textResult("Permission denied: " + err.Error())
				res.IsError = true
				return res, nil, nil
			}
			return textResult("Error: " + err.Error()), nil, nil
		}
		return jsonResult(sess)
	})

	addToolDirect(s, &mcp.Tool{
		Name:        "agent_get_memory",
		Description: "Get the agent's episodic incidents and learned preferences.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil {
			return textResult("Agent is disabled."), nil, nil
		}
		return jsonResult(map[string]any{
			"incidents":   s.agentSvc.MemoryIncidents(),
			"preferences": s.agentSvc.MemoryPreferences(),
		})
	})

	type confirmArgs struct {
		PreferenceID string `json:"preference_id" jsonschema:"The preference id to confirm"`
	}
	addWriteTool(s, &mcp.Tool{
		Name:        "agent_confirm_preference",
		Description: "Confirm (activate) a pending learned preference.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args confirmArgs) (*mcp.CallToolResult, any, error) {
		if s.agentSvc == nil || !s.agentSvc.Enabled() {
			return textResult("Agent is disabled."), nil, nil
		}
		ctx = agent.WithCallerPrincipal(ctx, mcpRequestPrincipal(req))
		if err := s.agentSvc.ConfirmPreference(ctx, args.PreferenceID); err != nil {
			if errors.Is(err, agent.ErrForbidden) {
				res := textResult("Permission denied: " + err.Error())
				res.IsError = true
				return res, nil, nil
			}
			return textResult("Error: " + err.Error()), nil, nil
		}
		return textResult("Preference confirmed."), nil, nil
	})

	logger.Debug("MCP agent tools registered (7 tools)")
}

// registerResources registers MCP resources for real-time data access.
func (s *Server) registerResources() {
	// System resource
	s.addResource(&mcp.Resource{
		URI:         "unraid://system",
		Name:        "system-info",
		Description: "Real-time Unraid system information",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		info := s.cacheProvider.GetSystemCache()
		if info == nil {
			return resourceResult("unraid://system", `{"error": "System information not available"}`)
		}
		data, _ := json.Marshal(info)
		return resourceResult("unraid://system", string(data))
	})

	// Array resource
	s.addResource(&mcp.Resource{
		URI:         "unraid://array",
		Name:        "array-status",
		Description: "Real-time Unraid array status",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		status := s.cacheProvider.GetArrayCache()
		if status == nil {
			return resourceResult("unraid://array", `{"error": "Array status not available"}`)
		}
		data, _ := json.Marshal(status)
		return resourceResult("unraid://array", string(data))
	})

	// Containers resource
	s.addResource(&mcp.Resource{
		URI:         "unraid://containers",
		Name:        "docker-containers",
		Description: "Real-time Docker container list and status",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			return resourceResult("unraid://containers", `{"error": "Container information not available"}`)
		}
		data, _ := json.Marshal(containers)
		return resourceResult("unraid://containers", string(data))
	})

	// VMs resource
	s.addResource(&mcp.Resource{
		URI:         "unraid://vms",
		Name:        "virtual-machines",
		Description: "Real-time virtual machine list and status",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		vms := s.cacheProvider.GetVMsCache()
		if vms == nil {
			return resourceResult("unraid://vms", `{"error": "VM information not available"}`)
		}
		data, _ := json.Marshal(vms)
		return resourceResult("unraid://vms", string(data))
	})

	// Disks resource
	s.addResource(&mcp.Resource{
		URI:         "unraid://disks",
		Name:        "disk-status",
		Description: "Real-time disk information and health status",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		disks := s.cacheProvider.GetDisksCache()
		if disks == nil {
			return resourceResult("unraid://disks", `{"error": "Disk information not available"}`)
		}
		data, _ := json.Marshal(disks)
		return resourceResult("unraid://disks", string(data))
	})

	logger.Debug("MCP resources registered (5 resources)")
}

// registerPrompts registers MCP prompts for guided interactions.
func (s *Server) registerPrompts() {
	// Disk health diagnostic prompt (replaces analyze_disk_health with richer analysis)
	s.addPrompt(&mcp.Prompt{
		Name:        "diagnose_disk_health",
		Description: "Walk through SMART data, temperatures, error rates, and power-on hours to produce a plain-English health verdict per disk",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		disks := s.cacheProvider.GetDisksCache()
		if disks == nil {
			return &mcp.GetPromptResult{
				Description: "Disk health diagnosis",
				Messages: []*mcp.PromptMessage{{
					Role:    "assistant",
					Content: &mcp.TextContent{Text: "Disk information is not available. Please wait for the system to collect disk data."},
				}},
			}, nil
		}

		data, _ := json.MarshalIndent(disks, "", "  ")
		return &mcp.GetPromptResult{
			Description: "Disk health diagnosis",
			Messages: []*mcp.PromptMessage{{
				Role: "user",
				Content: &mcp.TextContent{Text: fmt.Sprintf(`Analyze the following Unraid disk data and produce a structured health report.

For EACH disk, evaluate:
1. **SMART Status** — Check overall SMART pass/fail, reallocated sector count (ID 5), current pending sectors (ID 197), offline uncorrectable (ID 198), and UltraDMA CRC errors (ID 199). Flag any non-zero raw values.
2. **Temperature** — Is the disk within safe operating range (under 45°C normal, 45-50°C caution, over 50°C warning)? Note any disks that are significantly hotter than peers.
3. **Error Rates** — Check smart_errors count. Any disk with errors > 0 needs investigation.
4. **Age & Wear** — Review power_on_hours. Disks over 40,000 hours (≈4.5 years) should be flagged for proactive replacement planning.
5. **I/O Health** — Check io_utilization_percent for any disks under sustained heavy load.

Output format:
- Per-disk verdict: ✅ Healthy / ⚠️ Caution / 🔴 Warning / 🚨 Critical
- Overall array health summary
- Prioritized action items (e.g., "Replace disk2 within 30 days", "Monitor disk3 temperature")

Disk Data:
%s`, string(data))},
			}},
		}, nil
	})

	// Performance issue diagnostic prompt
	s.addPrompt(&mcp.Prompt{
		Name:        "diagnose_performance_issue",
		Description: "Correlate CPU, RAM, Docker resource usage, and VM count to identify performance bottlenecks",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		system := s.cacheProvider.GetSystemCache()
		containers := s.cacheProvider.GetDockerCache()
		vms := s.cacheProvider.GetVMsCache()
		array := s.cacheProvider.GetArrayCache()

		perfData := map[string]any{
			"system":     system,
			"array":      array,
			"containers": containers,
			"vms":        vms,
			"timestamp":  time.Now(),
		}

		data, _ := json.MarshalIndent(perfData, "", "  ")
		return &mcp.GetPromptResult{
			Description: "Performance issue diagnosis",
			Messages: []*mcp.PromptMessage{{
				Role: "user",
				Content: &mcp.TextContent{Text: fmt.Sprintf(`Analyze the following Unraid system data to identify performance bottlenecks.

Evaluate these areas:

1. **CPU Pressure** — Is overall CPU usage high (>80%%)? Check per-core usage for hotspots. Identify which containers or VMs are consuming the most CPU.
2. **Memory Pressure** — Is RAM usage high (>85%%)? Calculate available memory (free + buffers + cached). Check if any single container uses a disproportionate amount.
3. **Docker Resource Usage** — List the top 5 containers by CPU and memory. Flag any containers using >25%% CPU or >4GB RAM. Note any stopped containers that should be running.
4. **VM Resource Contention** — How many VMs are running? Total vCPUs allocated vs physical cores available. Total VM memory allocated vs system RAM.
5. **Array Status** — Is a parity check running? Active parity checks significantly impact disk I/O and can cause system slowness.
6. **I/O Bottleneck Indicators** — Check disk I/O utilization for signs of disk-bound workloads.

Output:
- Identified bottleneck(s) with severity
- Root cause analysis
- Specific remediation steps (e.g., "Reduce Plex transcoding threads", "Add RAM", "Migrate VM to SSD-backed storage")

System Data:
%s`, string(data))},
			}},
		}, nil
	})

	// Maintenance suggestion prompt
	s.addPrompt(&mcp.Prompt{
		Name:        "suggest_maintenance",
		Description: "Review parity history, disk ages, array errors, and temperatures to generate a prioritized maintenance checklist",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		disks := s.cacheProvider.GetDisksCache()
		array := s.cacheProvider.GetArrayCache()
		system := s.cacheProvider.GetSystemCache()
		parityHistory := s.cacheProvider.GetParityHistoryCache()
		notifications := s.cacheProvider.GetNotificationsCache()

		maintData := map[string]any{
			"disks":          disks,
			"array":          array,
			"system":         system,
			"parity_history": parityHistory,
			"notifications":  notifications,
			"timestamp":      time.Now(),
		}

		data, _ := json.MarshalIndent(maintData, "", "  ")
		return &mcp.GetPromptResult{
			Description: "Maintenance suggestions",
			Messages: []*mcp.PromptMessage{{
				Role: "user",
				Content: &mcp.TextContent{Text: fmt.Sprintf(`Review the following Unraid system data and generate a prioritized maintenance checklist.

Evaluate:

1. **Parity Check Status** — When was the last parity check? Was it successful? Any errors found? If the last check was >30 days ago, recommend scheduling one. Review parity check history for trends (increasing errors, slower speeds).
2. **Disk Health & Age** — Check power_on_hours across all disks. Flag disks approaching end-of-life (>40,000 hours). Check for any disks with SMART warnings or reallocated sectors.
3. **Array Errors** — Is parity valid? Any disks showing errors? Any disks in a degraded state?
4. **Temperature Trends** — Are any disks consistently running hot? Are fans operating normally?
5. **System Uptime** — Has the server been running for an extended period without a reboot? (>90 days may warrant a maintenance reboot)
6. **Notifications** — Are there any unresolved system notifications that need attention?

Output a prioritized checklist:
- 🔴 **Critical** — Must address immediately (data at risk)
- 🟡 **Recommended** — Address within the next week
- 🟢 **Routine** — Schedule during next maintenance window
- Each item should include: what to do, why, and estimated time/effort

System Data:
%s`, string(data))},
			}},
		}, nil
	})

	// Array state explanation prompt
	s.addPrompt(&mcp.Prompt{
		Name:        "explain_array_state",
		Description: "Translate raw array status into human-readable context with recommended actions",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		array := s.cacheProvider.GetArrayCache()
		disks := s.cacheProvider.GetDisksCache()
		parityHistory := s.cacheProvider.GetParityHistoryCache()

		stateData := map[string]any{
			"array":          array,
			"disks":          disks,
			"parity_history": parityHistory,
			"timestamp":      time.Now(),
		}

		data, _ := json.MarshalIndent(stateData, "", "  ")
		return &mcp.GetPromptResult{
			Description: "Array state explanation",
			Messages: []*mcp.PromptMessage{{
				Role: "user",
				Content: &mcp.TextContent{Text: fmt.Sprintf(`Explain the current Unraid array state in plain English for a non-technical user.

Translate the following data into clear, actionable information:

1. **Array State** — What does the current state mean? (Started = normal operation, Stopped = array is offline, etc.)
2. **Parity Status** — Is parity valid? What does this mean for data protection? If a parity check/sync is running, explain why it might be running and how long it typically takes.
3. **Parity Check Progress** — If a check is in progress, what percentage is complete? Is it a scheduled check or was it triggered by an event?
4. **Disk States** — Are all disks healthy and online? Explain any disks in unusual states (disabled, missing, emulated, etc.)
5. **Capacity** — How much space is used vs available? Is the array approaching full? (>85%% warrants attention, >95%% is critical)
6. **Data Protection Level** — How many parity disks protect the array? What level of disk failure can it survive?

Use simple language. Avoid jargon. If something needs user action, clearly state what to do and how urgent it is.

Array Data:
%s`, string(data))},
			}},
		}, nil
	})

	// System overview prompt
	s.addPrompt(&mcp.Prompt{
		Name:        "system_overview",
		Description: "Get a comprehensive overview of the Unraid system status",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		system := s.cacheProvider.GetSystemCache()
		array := s.cacheProvider.GetArrayCache()
		containers := s.cacheProvider.GetDockerCache()
		vms := s.cacheProvider.GetVMsCache()

		containerCount := 0
		if containers != nil {
			containerCount = len(containers)
		}
		vmCount := 0
		if vms != nil {
			vmCount = len(vms)
		}

		overview := map[string]any{
			"system":     system,
			"array":      array,
			"containers": containerCount,
			"vms":        vmCount,
			"timestamp":  time.Now(),
		}

		data, _ := json.MarshalIndent(overview, "", "  ")
		return &mcp.GetPromptResult{
			Description: "System overview",
			Messages: []*mcp.PromptMessage{{
				Role: "user",
				Content: &mcp.TextContent{Text: fmt.Sprintf(`Please provide a summary of the following Unraid system status:
1. System health and resource usage
2. Array status and capacity
3. Running services (containers and VMs)
4. Any issues or recommendations

System Data:
%s`, string(data))},
			}},
		}, nil
	})

	// Troubleshooting prompt
	s.addPrompt(&mcp.Prompt{
		Name:        "troubleshoot_issue",
		Description: "Help troubleshoot common Unraid issues",
	}, func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{
			Description: "Troubleshooting assistant",
			Messages: []*mcp.PromptMessage{{
				Role: "assistant",
				Content: &mcp.TextContent{Text: `I'm here to help troubleshoot your Unraid server. To get started, please describe:

1. What issue are you experiencing?
2. When did it start?
3. Any recent changes to the system?

I can help with:
- Array issues (parity errors, disk problems)
- Docker container issues
- VM problems
- Network connectivity
- Performance issues
- Temperature/hardware concerns

Please describe your issue and I'll gather the relevant system information to help diagnose it.`},
			}},
		}, nil
	})

	logger.Debug("MCP prompts registered (6 prompts)")
}

// readOnlyBlockedMessage is returned for every write tool call while the
// agent runs in read-only mode.
const readOnlyBlockedMessage = "This operation is blocked: the agent is running in read-only mode"

// writesLockedBlockedMessage is returned for every write tool call from a
// network client while no API token is configured (#245).
const writesLockedBlockedMessage = "This operation is blocked: write access is disabled because no API token is configured. " +
	"Set API_TOKEN in the plugin settings (or the API_TOKEN environment variable) and connect with 'Authorization: Bearer <token>'"

// setConfirmField attempts to set a "Confirm" boolean field to val on args if present.
func setConfirmField(args any, val bool) {
	if args == nil {
		return
	}
	v := reflect.ValueOf(args)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		f := v.FieldByName("Confirm")
		if f.IsValid() && f.CanSet() && f.Kind() == reflect.Bool {
			f.SetBool(val)
		}
	}
}

// isConfirmed checks whether the caller confirmed the action, either via the
// typed args struct Confirm field or via raw JSON arguments.
func isConfirmed(raw json.RawMessage, args any) bool {
	if args != nil {
		v := reflect.ValueOf(args)
		if v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		if v.Kind() == reflect.Struct {
			f := v.FieldByName("Confirm")
			if f.IsValid() && f.Kind() == reflect.Bool && f.Bool() {
				return true
			}
		}
	}
	if len(raw) > 0 {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil {
			if c, ok := m["confirm"]; ok {
				if b, ok := c.(bool); ok && b {
					return true
				}
			}
		}
	}
	return false
}

// addToolDirect registers a tool into the MCP server and registers its metadata
// into the tool policy store catalog.
func addToolDirect[In, Out any](s *Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	destructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
	if s.toolPolicyStore != nil {
		s.toolPolicyStore.RegisterTool(tool.Name, tool.Description, readOnly, destructive)
	}
	if _, ok := readCollectors[tool.Name]; ok {
		inner := handler
		handler = func(ctx context.Context, req *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
			s.ensureFresh(ctx, tool.Name)
			return inner(ctx, req, args)
		}
	}
	mcp.AddTool(s.mcpServer, tool, handler)
}

// addWriteTool registers a state-changing MCP tool with per-tool access policy
// and read-only mode guards.
func addWriteTool[In any](s *Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, any]) {
	addToolDirect(s, tool, func(ctx context.Context, req *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		effectivePolicy := s.effectivePolicy(tool.Name)

		switch effectivePolicy {
		case domain.PolicyReadOnly:
			msg := s.blockedMessage(tool.Name)
			logger.Warning("MCP: blocked write tool '%s': %s", tool.Name, msg)
			return textResult(msg), nil, nil

		case domain.PolicyAsk:
			var raw json.RawMessage
			if req != nil && req.Params != nil {
				raw = req.Params.Arguments
			}
			if !isConfirmed(raw, &args) {
				return textResult(fmt.Sprintf("Confirmation required: tool '%s' has access policy 'ask'. Set confirm=true to execute.", tool.Name)), nil, nil
			}
			setConfirmField(&args, true)

		case domain.PolicyAllow:
			// Explicit operator choice: bypass confirm gate even if tool is destructive
			setConfirmField(&args, true)

		default:
			// PolicyDefault: if destructive, handler checks args.Confirm; non-destructive tools proceed.
		}

		return handler(ctx, req, args)
	})
}

// addReadTool registers a read-only monitoring tool that returns a cached
// snapshot. The get closure returns the payload and whether it is available;
// when unavailable, emptyMsg is returned as plain text.
func addReadTool[In, T any](s *Server, name, description, emptyMsg string, get func() (T, bool)) {
	addToolDirect(s, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ In) (*mcp.CallToolResult, any, error) {
		data, ok := get()
		if !ok {
			return textResult(emptyMsg), nil, nil
		}
		return jsonResult(data)
	})
}

// textResult creates a tool result with text content.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

// jsonResult creates a tool result with JSON-formatted text content.
func jsonResult(data any) (*mcp.CallToolResult, any, error) {
	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Error formatting response: %v", err)}},
			IsError: true,
		}, nil, nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(jsonData)}},
	}, nil, nil
}

// resourceResult creates a resource read result with text content.
func resourceResult(uri, text string) (*mcp.ReadResourceResult, error) {
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     text,
		}},
	}, nil
}

// registerFanControlTools registers MCP tools for fan monitoring and control.
func (s *Server) registerFanControlTools() {
	// Get fan control status (monitoring)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_fan_status",
		Description: "Get fan control status including all fan speeds, modes, profiles, and configuration",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		cache := s.cacheProvider.GetFanControlCache()
		if cache == nil {
			return textResult("Fan control information not available yet"), nil, nil
		}
		return jsonResult(cache)
	})

	// Get available fan-curve temperature sources (monitoring)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_fan_sensors",
		Description: "List available hwmon temperature sensors and drives that can be used as fan-curve temperature sources",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}
		return jsonResult(s.fanController.GetSensorCatalog())
	})

	// Set fan speed (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_fan_speed",
		Description: "Set the PWM speed for a specific fan. Requires fan control to be enabled. Speed is clamped to safety minimums.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPFanSpeedArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Setting fan speed requires confirm=true."), nil, nil
		}
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}
		logger.Info("MCP: Set fan speed requested for '%s' to %d%%", args.FanID, args.PWMPercent)
		if err := s.fanController.SetSpeed(args.FanID, args.PWMPercent); err != nil {
			return textResult(fmt.Sprintf("Failed to set fan speed: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Fan %s speed set to %d%%", args.FanID, args.PWMPercent)), nil, nil
	})

	// Set fan mode (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_fan_mode",
		Description: "Set the control mode for a specific fan (automatic = BIOS-controlled, manual = software-controlled)",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPFanModeArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Setting fan mode requires confirm=true."), nil, nil
		}
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}
		logger.Info("MCP: Set fan mode requested for '%s' to '%s'", args.FanID, args.Mode)
		if err := s.fanController.SetMode(args.FanID, args.Mode); err != nil {
			return textResult(fmt.Sprintf("Failed to set fan mode: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Fan %s mode set to %s", args.FanID, args.Mode)), nil, nil
	})

	// Assign fan profile (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_fan_profile",
		Description: "Assign a temperature curve profile to a fan. Built-in profiles: quiet, balanced, performance. Set source_type='hwmon' with temp_sensor_path, OR source_type='drives' with drive_ids (+ optional fallback_sensor_path) to curve on the max temperature of selected drives.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPFanProfileArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Setting fan profile requires confirm=true."), nil, nil
		}
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}
		// Infer drives source when drive_ids are given without an explicit type.
		if args.SourceType == "" && len(args.DriveIDs) > 0 {
			args.SourceType = string(dto.FanTempSourceDrives)
		}
		var source dto.FanTempSource
		switch args.SourceType {
		case string(dto.FanTempSourceDrives):
			source = dto.FanTempSource{Type: dto.FanTempSourceDrives, DriveIDs: args.DriveIDs, FallbackSensorPath: args.FallbackSensorPath}
		case "", string(dto.FanTempSourceHwmon):
			source = dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: args.TempSensorPath}
		default:
			return textResult(fmt.Sprintf("unknown source_type %q; valid values: hwmon, drives", args.SourceType)), nil, nil
		}
		if err := lib.ValidateFanTempSource(source); err != nil {
			return textResult(fmt.Sprintf("Invalid temperature source: %v", err)), nil, nil
		}
		logger.Info("MCP: Set fan profile '%s' for '%s' (source=%s)", args.ProfileName, args.FanID, source.Type)
		if err := s.fanController.SetProfile(args.FanID, args.ProfileName, source); err != nil {
			return textResult(fmt.Sprintf("Failed to assign fan profile: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Profile %s assigned to fan %s", args.ProfileName, args.FanID)), nil, nil
	})

	// Create custom fan profile (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "create_fan_profile",
		Description: "Create a custom temperature curve profile. Provide curve_points as a JSON array of {\"temp_celsius\": N, \"speed_percent\": N} objects.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPCreateFanProfileArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Creating fan profile requires confirm=true."), nil, nil
		}
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}

		var points []dto.FanCurvePoint
		if err := json.Unmarshal([]byte(args.CurvePoints), &points); err != nil {
			return textResult(fmt.Sprintf("Invalid curve_points JSON: %v", err)), nil, nil
		}

		profile := dto.FanProfile{
			Name:        args.Name,
			Description: args.Description,
			CurvePoints: points,
		}

		logger.Info("MCP: Create fan profile '%s' with %d curve points", args.Name, len(points))
		if err := s.fanController.CreateProfile(profile); err != nil {
			return textResult(fmt.Sprintf("Failed to create fan profile: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Profile %s created with %d curve points", args.Name, len(points))), nil, nil
	})

	// Restore fan defaults (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "restore_fan_defaults",
		Description: "Restore all fans to automatic (BIOS-controlled) mode. Safe operation that returns control to hardware.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPRestoreFanDefaultsArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Restoring fan defaults requires confirm=true. WARNING: This will reset all fans to automatic (BIOS-controlled) mode."), nil, nil
		}
		if s.fanController == nil {
			return textResult("Fan controller not initialized"), nil, nil
		}
		logger.Info("MCP: Restore fan defaults requested")
		if err := s.fanController.RestoreDefaults(); err != nil {
			return textResult(fmt.Sprintf("Failed to restore fan defaults: %v", err)), nil, nil
		}
		return textResult("All fans restored to automatic (BIOS-controlled) mode"), nil, nil
	})

	logger.Debug("MCP fan control tools registered (7 tools)")
}

// registerCPUControlTools registers MCP tools for CPU power management and Docker stats.
func (s *Server) registerCPUControlTools() {
	// Set CPU scaling governor (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_cpu_governor",
		Description: "Set the CPU scaling governor for all cores. Common governors: performance (max speed), powersave (power saving), ondemand/schedutil (dynamic). Equivalent to Unraid Tips & Tweaks CPU governor setting.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSetCPUGovernorArgs) (*mcp.CallToolResult, any, error) {
		if s.cpuController == nil {
			return textResult("CPU controller not initialized — cpufreq may not be available on this system"), nil, nil
		}
		logger.Info("MCP: Set CPU governor requested: %s", args.Governor)
		if err := s.cpuController.SetGovernor(args.Governor); err != nil {
			return textResult(fmt.Sprintf("Failed to set CPU governor: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("CPU governor set to '%s' on all cores", args.Governor)), nil, nil
	})

	// Get Docker aggregate stats (monitoring)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_docker_stats",
		Description: "Get aggregate CPU and memory statistics across all running Docker containers, including total CPU%, total memory usage (bytes and MB), and per-container breakdown",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		containers := s.cacheProvider.GetDockerCache()
		if containers == nil {
			return textResult("Docker information not available yet"), nil, nil
		}

		var stats dto.DockerAggregateStats
		for i := range containers {
			c := &containers[i]
			stats.TotalContainers++
			if c.State == "running" {
				stats.RunningContainers++
				stats.TotalCPUPercent += c.CPUPercent
				stats.TotalMemoryUsage += c.MemoryUsage
				stats.TotalMemoryUsageMB += c.MemoryUsageMB
				stats.TotalMemoryLimit += c.MemoryLimit
			}
		}
		if stats.TotalMemoryLimit > 0 {
			stats.MemoryUsagePercent = float64(stats.TotalMemoryUsage) / float64(stats.TotalMemoryLimit) * 100
		}
		stats.Timestamp = time.Now()
		return jsonResult(stats)
	})

	// Get all temperature sensors (monitoring)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_temperatures",
		Description: "Get all detected temperature sensor readings including CPU, motherboard, chipset, and other sensors from hwmon",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		sys := s.cacheProvider.GetSystemCache()
		if sys == nil {
			return textResult("System information not available yet"), nil, nil
		}
		if len(sys.Temperatures) == 0 {
			return textResult("No temperature sensors detected"), nil, nil
		}
		return jsonResult(sys.Temperatures)
	})

	logger.Debug("MCP CPU control tools registered (3 tools)")
}

// registerTuningTools registers MCP tools for system tuning (turbo boost, disk cache, inotify).
func (s *Server) registerTuningTools() {
	// Get system tuning status (monitoring)
	addToolDirect(s, &mcp.Tool{
		Name:        "get_tuning_status",
		Description: "Get system tuning parameters including turbo boost state, disk cache (vm.dirty_*), inotify limits, NIC offloads, and ring buffers. Equivalent to Unraid Tips & Tweaks overview.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ dto.MCPEmptyArgs) (*mcp.CallToolResult, any, error) {
		tuning := s.cacheProvider.GetTuningCache()
		if tuning == nil {
			return textResult("Tuning information not available yet"), nil, nil
		}
		return jsonResult(tuning)
	})

	// Set turbo boost (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_turbo_boost",
		Description: "Enable or disable Intel Turbo Boost / AMD Performance Boost. Affects CPU maximum frequency.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSetTurboBoostArgs) (*mcp.CallToolResult, any, error) {
		if s.tuningController == nil {
			return textResult("Tuning controller not initialized — turbo boost control may not be available"), nil, nil
		}
		if !args.Confirm {
			return textResult("Please set confirm=true to apply turbo boost changes"), nil, nil
		}
		logger.Info("MCP: Set turbo boost requested: enabled=%v", args.Enabled)
		if err := s.tuningController.SetTurboBoost(args.Enabled); err != nil {
			return textResult(fmt.Sprintf("Failed to set turbo boost: %v", err)), nil, nil
		}
		state := "enabled"
		if !args.Enabled {
			state = "disabled"
		}
		return textResult(fmt.Sprintf("Turbo boost %s", state)), nil, nil
	})

	// Set disk cache parameters (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_disk_cache",
		Description: "Set Linux disk cache parameters (vm.dirty_*). Controls how aggressively dirty pages are written to disk. Higher ratios = more caching = better performance but more data at risk.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSetDiskCacheArgs) (*mcp.CallToolResult, any, error) {
		if s.tuningController == nil {
			return textResult("Tuning controller not initialized"), nil, nil
		}
		if !args.Confirm {
			return textResult("Please set confirm=true to apply disk cache changes"), nil, nil
		}
		logger.Info("MCP: Set disk cache requested: bg=%d, ratio=%d, wb=%d, expire=%d",
			args.DirtyBackgroundRatio, args.DirtyRatio, args.DirtyWritebackCenti, args.DirtyExpireCenti)
		if err := s.tuningController.SetDiskCache(
			args.DirtyBackgroundRatio, args.DirtyRatio,
			args.DirtyWritebackCenti, args.DirtyExpireCenti,
		); err != nil {
			return textResult(fmt.Sprintf("Failed to set disk cache: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Disk cache updated: bg_ratio=%d%%, ratio=%d%%, writeback=%dcs, expire=%dcs",
			args.DirtyBackgroundRatio, args.DirtyRatio, args.DirtyWritebackCenti, args.DirtyExpireCenti)), nil, nil
	})

	// Set inotify limits (control)
	addWriteTool(s, &mcp.Tool{
		Name:        "set_inotify_limits",
		Description: "Set Linux inotify kernel limits. Increase max_user_watches if applications report 'too many open files' or inotify watch limit errors.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
			IdempotentHint:  true,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args dto.MCPSetInotifyLimitsArgs) (*mcp.CallToolResult, any, error) {
		if s.tuningController == nil {
			return textResult("Tuning controller not initialized"), nil, nil
		}
		if !args.Confirm {
			return textResult("Please set confirm=true to apply inotify limits changes"), nil, nil
		}
		logger.Info("MCP: Set inotify limits requested: watches=%d, instances=%d, events=%d",
			args.MaxUserWatches, args.MaxUserInstances, args.MaxQueuedEvents)
		if err := s.tuningController.SetInotifyLimits(
			args.MaxUserWatches, args.MaxUserInstances, args.MaxQueuedEvents,
		); err != nil {
			return textResult(fmt.Sprintf("Failed to set inotify limits: %v", err)), nil, nil
		}
		return textResult(fmt.Sprintf("Inotify limits updated: watches=%d, instances=%d, events=%d",
			args.MaxUserWatches, args.MaxUserInstances, args.MaxQueuedEvents)), nil, nil
	})

	logger.Debug("MCP tuning tools registered (4 tools)")
}
