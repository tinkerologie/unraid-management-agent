package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gorilla/mux"
	httpSwagger "github.com/swaggo/http-swagger/v2"
	"golang.org/x/time/rate"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	_ "github.com/tinkerologie/unraid-management-agent/daemon/docs" // Swagger docs
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/resourceicon"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

// CollectorManagerInterface defines the methods required from CollectorManager
type CollectorManagerInterface interface {
	EnableCollector(name string) error
	DisableCollector(name string) error
	UpdateInterval(name string, intervalSeconds int) error
	GetStatus(name string) (*dto.CollectorStatus, error)
	GetAllStatus() dto.CollectorsStatusResponse
}

type collectorTriggerer interface {
	TriggerCollector(name string) bool
}

const defaultDiskArrayRefreshStopTimeout = 2 * time.Second

// MQTTClientInterface defines the methods required from MQTT client for API integration
type MQTTClientInterface interface {
	IsConnected() bool
	GetStatus() *dto.MQTTStatus
	TestConnection() error
	PublishCustom(topic string, payload any, qos *int, retained *bool) error
}

// SystemControllerInterface defines the methods required for system power operations.
type SystemControllerInterface interface {
	Reboot() error
	Shutdown() error
}

// Server represents the HTTP API server that handles REST endpoints and WebSocket connections.
// It maintains an in-memory cache of data from collectors and broadcasts updates to WebSocket clients.
type Server struct {
	ctx                   *domain.Context
	configCollector       *collectors.ConfigCollector
	networkAccess         *collectors.NetworkAccessDiscovery
	networkServicesStatus func() (*dto.NetworkServicesStatus, error)
	httpServer            *http.Server
	router                *mux.Router
	wsHub                 *WSHub
	cancelCtx             context.Context
	cancelFunc            context.CancelFunc
	ready                 chan struct{} // closed when subscriptions are fully wired
	collectorManager      CollectorManagerInterface
	// dynamic is the collector manager in Dynamic collection mode, nil in
	// Manual mode: reads refresh stale data and record demand (#280).
	dynamic          dynamicCollectors
	mqttClient       MQTTClientInterface
	systemController SystemControllerInterface
	alertEngine      *alerting.Engine
	alertStore       *alerting.Store
	watchdogRunner   *watchdog.Runner
	// capabilityRefresher serves GET /capabilities?refresh=true; nil until set.
	capabilityRefresher       CapabilityRefresher
	watchdogStore             *watchdog.Store
	fanController             *controllers.FanController
	cpuController             *controllers.CPUController
	tuningController          *controllers.TuningController
	systemSettingsMu          sync.RWMutex
	systemSettingsController  *controllers.SystemSettingsController
	upsConfigMu               sync.RWMutex
	upsConfigController       *controllers.UPSConfigController
	arraySlotMu               sync.RWMutex
	arraySlotController       *controllers.ArraySlotController
	flashBackupMu             sync.RWMutex
	flashBackupController     *controllers.FlashBackupController
	assignableDisksMu         sync.RWMutex
	assignableDisksProvider   *collectors.AssignableDisksProvider
	bootInfoMu                sync.RWMutex
	bootInfoProvider          *collectors.BootInfoProvider
	hardwareInventoryMu       sync.RWMutex
	hardwareInventoryProvider *collectors.HardwareInventoryProvider
	agentSvc                  *agent.Service
	toolPolicyStore           *domain.ToolPolicyStore
	tokenStoreMu              sync.RWMutex
	tokenStore                *domain.TokenStore

	communityAppsCatalog   *communityapps.Catalog
	communityAppsService   *communityapps.Service
	pluginLifecycleService *controllers.PluginLifecycleService
	resourceIcons          *resourceicon.Resolver

	// diskSpinFn replaces the array controller's spin calls in tests.
	diskSpinFn func(diskID string, up bool) error
	// pluginRefreshFn and pluginRefreshWriteTimeout replace the forced plugin
	// check and its response write deadline in tests.
	pluginRefreshFn           func(ctx context.Context) ([]dto.PluginInfo, error)
	pluginRefreshWriteTimeout time.Duration

	// collectDiagnosticsFn and writeArchiveFn replace bundle collection and archive creation in tests.
	collectDiagnosticsFn func(ctx context.Context, appCtx *domain.Context) (*dto.DiagnosticBundle, error)
	writeArchiveFn       func(w io.Writer, b *dto.DiagnosticBundle) error

	// Coalesced background refresh of Docker update status after container updates.
	dockerUpdatesRefreshMu      sync.Mutex
	dockerUpdatesRefreshRunning bool
	dockerUpdatesRefreshPending bool
	dockerUpdatesRefreshWG      sync.WaitGroup
	dockerUpdatesRefreshFn      func(ctx context.Context) (*dto.ContainerUpdatesResult, error)

	// Coalesced best-effort background refresh of UPS telemetry after apcupsd config updates.
	upsRefreshMu      sync.Mutex
	upsRefreshRunning bool
	upsRefreshPending bool
	upsRefreshStopped bool
	upsRefreshWG      sync.WaitGroup
	upsRefreshFn      func(ctx context.Context)

	// Coalesced best-effort background refresh of disk and array telemetry after slot changes.
	diskArrayRefreshMu          sync.Mutex
	diskArrayRefreshRunning     bool
	diskArrayRefreshPending     bool
	diskArrayRefreshStopped     bool
	diskArrayRefreshWG          sync.WaitGroup
	diskArrayRefreshFn          func(ctx context.Context)
	diskArrayRefreshStopTimeout time.Duration

	// notificationsPublishMu serializes cache installation and Hub publication
	// in RefreshNotificationsCache so concurrent refreshes never publish
	// notification snapshots out of order.
	notificationsPublishMu sync.Mutex

	// Shared SSE log-streaming concurrency limiter and test-injectable defaults.
	sseLimiterMu            sync.Mutex
	sseLimiter              *sseStreamLimiter
	sseMaxLineBytes         int
	sseHeartbeatInterval    time.Duration
	sseWriteTimeout         time.Duration
	sseRotationPollInterval time.Duration
	pluginLogsDir           string
	newLogWatcherFn         func() (*fsnotify.Watcher, error)
	openLogFileFn           func(path string) (*os.File, os.FileInfo, error)
	dockerLogStreamFn       func(ctx context.Context, containerRef string, opts controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error)

	// Embedded cache store for lock-free atomic access to collector data
	*CacheStore
}

// NewServer creates a new API server instance with the given context.
// It initializes the HTTP router, WebSocket hub, and sets up all API routes.
func NewServer(ctx *domain.Context) *Server {
	return NewServerWithCollectorManager(ctx, nil)
}

// NewServerWithCollectorManager creates a new API server with a collector manager for runtime control.
func NewServerWithCollectorManager(ctx *domain.Context, cm CollectorManagerInterface) *Server {
	cancelCtx, cancelFunc := context.WithCancel(context.Background())
	communityCatalog := communityapps.NewHostCatalog()
	s := &Server{
		ctx:              ctx,
		router:           mux.NewRouter(),
		cancelCtx:        cancelCtx,
		cancelFunc:       cancelFunc,
		ready:            make(chan struct{}),
		collectorManager: cm,
		CacheStore:       &CacheStore{registry: ctx.Platform},
		networkAccess:    collectors.NewNetworkAccessDiscovery(ctx.WANIPLookup),

		communityAppsCatalog: communityCatalog,
		communityAppsService: communityapps.NewHostService(communityCatalog),
		pluginLifecycleService: controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
			Hub: ctx.Hub,
		}),
		sseLimiter: newSSEStreamLimiter(defaultSSEMaxStreams),
	}

	s.systemSettingsController = controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		AgentPort:         ctx.Port,
		OnSettingsUpdated: s.refreshNetworkServicesCache,
	})
	s.upsConfigController = controllers.NewUPSConfigController(controllers.UPSConfigOptions{
		OnUpdated: s.TriggerUPSRefresh,
	})
	s.arraySlotController = controllers.NewArraySlotController(controllers.ArraySlotOptions{
		OnUpdated: s.TriggerDiskAndArrayRefresh,
	})
	s.flashBackupController = controllers.NewFlashBackupController(controllers.FlashBackupOptions{
		SystemInfoFn: s.GetSystemCache,
	})

	if !ctx.WebSocketDisabled {
		s.wsHub = NewWSHub()
	}

	if dc, ok := cm.(dynamicCollectors); ok && dc.Dynamic() {
		s.dynamic = dc
		if s.wsHub != nil {
			s.wsHub.demand = dc.Demand()
		}
	}

	s.setupRoutes()
	return s
}

func (s *Server) setupRoutes() {
	// Apply middleware
	s.router.Use(recoveryMiddleware)
	s.router.Use(securityHeadersMiddleware)
	s.router.Use(corsMiddleware(s.ctx.CORSOrigin))
	s.router.Use(csrfMiddleware(s.ctx.CORSOrigin))
	s.router.Use(bodySizeLimitMiddleware)
	// Rate limiting precedes authentication so that unauthenticated floods are
	// throttled before any credential comparison is performed.
	s.router.Use(rateLimitMiddleware(newPerClientRateLimiter(rate.Limit(rateLimitPerSecond), rateLimitBurst)))
	s.router.Use(authMiddlewareWithStore(s.ctx.APIToken, s.ctx.MCPConnectSecret, s.TokenStore))
	s.router.Use(writeLockMiddlewareDynamic(s.WritesLocked))
	s.router.Use(rbacMiddleware)
	s.router.Use(loggingMiddleware)
	s.router.Use(s.freshnessMiddleware)

	s.router.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isMCPPath(r.URL) {
			RecordMCPConnectionEvent("not_found")
			logMCPRejection("not_found", r.Method, r.URL.Path)
		}
		http.NotFound(w, r)
	})

	// Prometheus metrics endpoint (at root level, no /api/v1 prefix)
	if !s.ctx.MetricsDisabled {
		s.router.HandleFunc("/metrics", s.handleMetrics).Methods("GET")
	}

	// Swagger UI endpoint (accessible at /swagger/index.html)
	s.router.PathPrefix("/swagger/").Handler(httpSwagger.Handler(
		httpSwagger.URL("/swagger/doc.json"),
		httpSwagger.DeepLinking(true),
		httpSwagger.DocExpansion("none"),
		httpSwagger.DomID("swagger-ui"),
	))

	api := s.router.PathPrefix("/api/v1").Subrouter()

	// Authentication endpoints
	api.HandleFunc("/auth/me", s.handleAuthMe).Methods(http.MethodGet)
	api.HandleFunc("/auth/tokens", s.handleAuthTokensList).Methods(http.MethodGet)
	api.HandleFunc("/auth/tokens", s.handleAuthTokenCreate).Methods(http.MethodPost)
	api.HandleFunc("/auth/tokens/{id}", s.handleAuthTokenRevoke).Methods(http.MethodDelete)

	// Health check
	api.HandleFunc("/health", s.handleHealth).Methods("GET")
	api.HandleFunc("/health/report", s.handleHealthReport).Methods("GET")
	api.HandleFunc("/diagnostics/self-test", s.handleSelfTest).Methods("GET")
	api.HandleFunc("/capabilities", s.handleCapabilities).Methods("GET")
	api.HandleFunc("/diagnostics/bundle", s.handleDiagnosticsBundle).Methods("GET")

	// Monitoring endpoints
	api.HandleFunc("/system", s.handleSystem).Methods("GET")
	api.HandleFunc("/array", s.handleArray).Methods("GET")
	api.HandleFunc("/disks", s.handleDisks).Methods("GET")
	// Static /disks/assignable MUST stay before parameterized /disks/{id}.
	api.HandleFunc("/disks/assignable", s.handleAssignableDisks).Methods("GET")
	api.HandleFunc("/disks/{id}", s.handleDisk).Methods("GET")
	api.HandleFunc("/shares", s.handleShares).Methods("GET")
	api.HandleFunc("/docker", s.handleDockerList).Methods("GET")
	api.HandleFunc("/community-applications", s.handleCommunityAppsSearch).Methods(http.MethodGet)
	api.HandleFunc("/community-applications/install-plans", s.handleCommunityAppsPrepare).Methods(http.MethodPost)
	api.HandleFunc("/community-applications/install-plans/{id}/confirm", s.handleCommunityAppsConfirm).Methods(http.MethodPost)
	api.HandleFunc("/community-applications/install-attempts/{id}", s.handleCommunityAppsAttempt).Methods(http.MethodGet)
	api.HandleFunc("/community-applications/{reference}", s.handleCommunityAppInspection).Methods(http.MethodGet)
	api.HandleFunc("/docker/networks", s.handleDockerNetworks).Methods("GET")
	api.HandleFunc("/docker/port-conflicts", s.handleDockerPortConflicts).Methods("GET")
	api.HandleFunc("/docker/updates", s.handleDockerCheckUpdates).Methods("GET")
	api.HandleFunc("/docker/updates/refresh", s.handleDockerUpdatesRefresh).Methods("POST")
	api.HandleFunc("/docker/update", s.handleDockerBatchUpdate).Methods("POST")
	api.HandleFunc("/docker/update-all", s.handleDockerUpdateAll).Methods("POST")
	api.HandleFunc("/docker/autostart", s.handleDockerAutostartOrder).Methods("PUT")
	api.HandleFunc("/docker/{id}", s.handleDockerInfo).Methods("GET")
	api.HandleFunc("/docker/{id}/check-update", s.handleDockerCheckUpdate).Methods("GET")
	api.HandleFunc("/docker/{id}/size", s.handleDockerSize).Methods("GET")
	api.HandleFunc("/docker/{id}/logs/stream", s.handleDockerLogStream).Methods("GET")
	api.HandleFunc("/docker/{id}/logs", s.handleDockerLogs).Methods("GET")
	api.HandleFunc("/docker/{id}/icon", s.handleDockerIcon).Methods("GET")
	api.HandleFunc("/docker/{id}/update", s.handleDockerUpdate).Methods("POST")
	api.HandleFunc("/vm", s.handleVMList).Methods("GET")
	api.HandleFunc("/vm/guest", s.handleVMGuestList).Methods("GET")
	api.HandleFunc("/vm/{id}", s.handleVMInfo).Methods("GET")
	api.HandleFunc("/vm/{id}/icon", s.handleVMIcon).Methods("GET")
	api.HandleFunc("/ups", s.handleUPS).Methods("GET")
	// Read-only PSU hardware telemetry.
	api.HandleFunc("/psu", s.handlePSU).Methods("GET")
	api.HandleFunc("/nut", s.handleNUT).Methods("GET")
	api.HandleFunc("/gpu", s.handleGPU).Methods("GET")

	// System control endpoints
	api.HandleFunc("/system/reboot", s.handleSystemReboot).Methods("POST")
	api.HandleFunc("/system/shutdown", s.handleSystemShutdown).Methods("POST")
	api.HandleFunc("/system/boot", s.handleSystemBoot).Methods("GET")
	api.HandleFunc("/system/flash", s.handleFlashHealth).Methods("GET") // Issue #51
	api.HandleFunc("/system/flash/backup", s.handleFlashBackupDownload).Methods("GET")
	api.HandleFunc("/system/flash/backup", s.handleFlashBackupCreate).Methods("POST")
	api.HandleFunc("/network", s.handleNetwork).Methods("GET")
	api.HandleFunc("/network/access-urls", s.handleNetworkAccessURLs).Methods("GET")
	api.HandleFunc("/network/cards", s.handleNetworkCards).Methods("GET")

	// ZFS endpoints
	api.HandleFunc("/zfs/pools", s.handleZFSPools).Methods("GET")
	api.HandleFunc("/zfs/pools/{name}", s.handleZFSPool).Methods("GET")
	api.HandleFunc("/zfs/datasets", s.handleZFSDatasets).Methods("GET")
	api.HandleFunc("/zfs/snapshots", s.handleZFSSnapshots).Methods("GET")
	api.HandleFunc("/zfs/arc", s.handleZFSARC).Methods("GET")

	// Hardware endpoints
	api.HandleFunc("/hardware/full", s.handleHardwareFull).Methods("GET")
	api.HandleFunc("/hardware/bios", s.handleHardwareBIOS).Methods("GET")
	api.HandleFunc("/hardware/baseboard", s.handleHardwareBaseboard).Methods("GET")
	api.HandleFunc("/hardware/cpu", s.handleHardwareCPU).Methods("GET")
	api.HandleFunc("/hardware/cache", s.handleHardwareCache).Methods("GET")
	api.HandleFunc("/hardware/memory-array", s.handleHardwareMemoryArray).Methods("GET")
	api.HandleFunc("/hardware/memory-devices", s.handleHardwareMemoryDevices).Methods("GET")
	api.HandleFunc("/hardware/pci", s.handleHardwarePCI).Methods("GET")
	api.HandleFunc("/hardware/usb", s.handleHardwareUSB).Methods("GET")

	// Control endpoints
	api.HandleFunc("/docker/{id}/start", s.handleDockerStart).Methods("POST")
	api.HandleFunc("/docker/{id}/stop", s.handleDockerStop).Methods("POST")
	api.HandleFunc("/docker/{id}/restart", s.handleDockerRestart).Methods("POST")
	api.HandleFunc("/docker/{id}/pause", s.handleDockerPause).Methods("POST")
	api.HandleFunc("/docker/{id}/unpause", s.handleDockerUnpause).Methods("POST")
	api.HandleFunc("/docker/{id}/remove", s.handleDockerRemove).Methods("POST")
	api.HandleFunc("/docker/{id}/autostart", s.handleDockerAutostart).Methods("POST")
	api.HandleFunc("/docker/{id}/networks/attach", s.handleDockerAttachNetwork).Methods("POST")

	api.HandleFunc("/vm/{name}/start", s.handleVMStart).Methods("POST")
	api.HandleFunc("/vm/{name}/stop", s.handleVMStop).Methods("POST")
	api.HandleFunc("/vm/{name}/restart", s.handleVMRestart).Methods("POST")
	api.HandleFunc("/vm/{name}/pause", s.handleVMPause).Methods("POST")
	api.HandleFunc("/vm/{name}/resume", s.handleVMResume).Methods("POST")
	api.HandleFunc("/vm/{name}/hibernate", s.handleVMHibernate).Methods("POST")
	api.HandleFunc("/vm/{name}/force-stop", s.handleVMForceStop).Methods("POST")
	api.HandleFunc("/vm/{name}/reset", s.handleVMReset).Methods("POST")
	api.HandleFunc("/vm/{name}/clone", s.handleVMClone).Methods("POST")
	api.HandleFunc("/vm/{name}/snapshot", s.handleVMCreateSnapshot).Methods("POST")
	api.HandleFunc("/vm/{name}/snapshots", s.handleVMListSnapshots).Methods("GET")
	api.HandleFunc("/vm/{name}/snapshots/{snapshot_name}", s.handleVMDeleteSnapshot).Methods("DELETE")
	api.HandleFunc("/vm/{name}/snapshots/{snapshot_name}/restore", s.handleVMRestoreSnapshot).Methods("POST")

	// Array control endpoints
	api.HandleFunc("/array/start", s.handleArrayStart).Methods("POST")
	api.HandleFunc("/array/stop", s.handleArrayStop).Methods("POST")
	api.HandleFunc("/array/parity-check/start", s.handleParityCheckStart).Methods("POST")
	api.HandleFunc("/array/parity-check/stop", s.handleParityCheckStop).Methods("POST")
	api.HandleFunc("/array/parity-check/pause", s.handleParityCheckPause).Methods("POST")
	api.HandleFunc("/array/parity-check/resume", s.handleParityCheckResume).Methods("POST")
	api.HandleFunc("/array/parity-check/history", s.handleParityCheckHistory).Methods("GET")
	api.HandleFunc("/array/parity-check/schedule", s.handleParitySchedule).Methods("GET") // Issue #47
	api.HandleFunc("/array/clear-disk-stats", s.handleClearDiskStats).Methods("POST")
	api.HandleFunc("/array/slots/{slot}", s.handleAssignArraySlot).Methods("PUT")
	api.HandleFunc("/array/slots/{slot}", s.handleUnassignArraySlot).Methods("DELETE")
	api.HandleFunc("/disks/{id}/spinup", s.handleDiskSpinUp).Methods("POST")
	api.HandleFunc("/disks/{id}/spindown", s.handleDiskSpinDown).Methods("POST")

	// Configuration endpoints (read-only)
	api.HandleFunc("/shares/{name}/config", s.handleShareConfig).Methods("GET")
	api.HandleFunc("/network/{interface}/config", s.handleNetworkConfig).Methods("GET")
	api.HandleFunc("/settings/system", s.handleSystemSettings).Methods("GET")
	api.HandleFunc("/settings/docker", s.handleDockerSettings).Methods("GET")
	api.HandleFunc("/settings/vm", s.handleVMSettings).Methods("GET")
	api.HandleFunc("/settings/disks", s.handleDiskSettings).Methods("GET")
	api.HandleFunc("/settings/disk-thresholds", s.handleDiskSettingsExtended).Methods("GET") // Issue #45
	api.HandleFunc("/settings/mover", s.handleMoverSettings).Methods("GET")                  // Issue #48
	api.HandleFunc("/settings/services", s.handleServiceStatus).Methods("GET")               // Issue #49
	api.HandleFunc("/settings/network-services", s.handleNetworkServices).Methods("GET")     // Network services status
	api.HandleFunc("/settings/time", s.handleGetSystemTime).Methods("GET")                   // Issue #421
	api.HandleFunc("/settings/timezones", s.handleListTimezones).Methods("GET")              // Issue #421
	api.HandleFunc("/settings/ssh", s.handleGetSSHSettings).Methods("GET")                   // Issue #422
	api.HandleFunc("/settings/ups", s.handleGetUPSConfig).Methods("GET")                     // Issue #429

	// Plugin endpoints (Issue #52, #410)
	// Static sub-paths MUST stay before any parameterized /plugins/{name}/... routes.
	api.HandleFunc("/plugins", s.handlePluginList).Methods("GET")
	api.HandleFunc("/plugins/check-updates", s.handlePluginCheckUpdates).Methods("GET")
	api.HandleFunc("/plugins/updates/refresh", s.handlePluginUpdatesRefresh).Methods("POST")
	api.HandleFunc("/plugins/install", s.handlePluginInstall).Methods("POST")
	api.HandleFunc("/plugins/update-all", s.handlePluginUpdateAll).Methods("POST")
	api.HandleFunc("/plugins/operations", s.handlePluginOperationsList).Methods("GET")
	api.HandleFunc("/plugins/operations/{id}", s.handlePluginOperationGet).Methods("GET")
	api.HandleFunc("/plugins/operations/{id}/cancel", s.handlePluginOperationCancel).Methods("POST")
	api.HandleFunc("/plugins/{name}/update", s.handlePluginUpdate).Methods("POST")
	api.HandleFunc("/plugins/{name}", s.handlePluginRemove).Methods("DELETE")

	// Update status endpoint (Issue #50)
	api.HandleFunc("/updates", s.handleUpdateStatus).Methods("GET")

	// OS update availability (local-file only, no network calls)
	api.HandleFunc("/os/update", s.handleOSUpdate).Methods("GET")

	// Mover status (state + schedule + last-run stats from /var/log/mover.log)
	api.HandleFunc("/mover", s.handleMover).Methods("GET")

	// SAS storage topology (controllers, HBA ports, enclosures, drive paths)
	api.HandleFunc("/storage/topology", s.handleStorageTopology).Methods("GET")

	// Configuration endpoints (write)
	api.HandleFunc("/shares/{name}/config", s.handleUpdateShareConfig).Methods("POST")
	api.HandleFunc("/settings/system", s.handleUpdateSystemSettings).Methods("POST")
	api.HandleFunc("/settings/time", s.handleUpdateSystemTime).Methods("PUT")
	api.HandleFunc("/settings/ssh", s.handleUpdateSSHSettings).Methods("PUT")
	api.HandleFunc("/settings/ups", s.handleUpdateUPSConfig).Methods("PUT")

	// User Scripts endpoints
	api.HandleFunc("/user-scripts", s.handleUserScripts).Methods("GET")
	api.HandleFunc("/user-scripts/{name}/execute", s.handleUserScriptExecute).Methods("POST")

	// Registration/License endpoint
	api.HandleFunc("/registration", s.handleRegistration).Methods("GET")

	// Log file endpoints
	api.HandleFunc("/logs", s.handleLogs).Methods("GET")
	api.HandleFunc("/logs/{filename:.+}/stream", s.handleLogStream).Methods("GET")
	api.HandleFunc("/logs/{filename}", s.handleLogFile).Methods("GET")

	// Notification endpoints (monitoring)
	// Static sub-paths MUST stay before parameterized /notifications/{id}.
	api.HandleFunc("/notifications", s.handleNotifications).Methods("GET")
	api.HandleFunc("/notifications/unread", s.handleNotificationsUnread).Methods("GET")
	api.HandleFunc("/notifications/archive", s.handleNotificationsArchive).Methods("GET")
	api.HandleFunc("/notifications/overview", s.handleNotificationsOverview).Methods("GET")
	api.HandleFunc("/notifications/warnings-and-alerts", s.handleNotificationsWarningsAndAlerts).Methods("GET")
	api.HandleFunc("/notifications/{id}", s.handleNotificationByID).Methods("GET")

	// Notification endpoints (control)
	// Static sub-paths MUST stay before parameterized /notifications/{id}.
	api.HandleFunc("/notifications", s.handleCreateNotification).Methods("POST")
	api.HandleFunc("/notifications/archive/all", s.handleArchiveAllNotifications).Methods("POST")
	api.HandleFunc("/notifications/unarchive/all", s.handleUnarchiveAllNotifications).Methods("POST")
	api.HandleFunc("/notifications/archive/batch", s.handleArchiveNotificationsBatch).Methods("POST")
	api.HandleFunc("/notifications/unarchive/batch", s.handleUnarchiveNotificationsBatch).Methods("POST")
	api.HandleFunc("/notifications/archive", s.handlePurgeArchivedNotifications).Methods("DELETE")
	api.HandleFunc("/notifications/{id}/archive", s.handleArchiveNotification).Methods("POST")
	api.HandleFunc("/notifications/{id}/unarchive", s.handleUnarchiveNotification).Methods("POST")
	api.HandleFunc("/notifications/{id}", s.handleDeleteNotification).Methods("DELETE")

	// Unassigned Devices endpoints (monitoring)
	api.HandleFunc("/unassigned", s.handleUnassignedDevices).Methods("GET")
	api.HandleFunc("/unassigned/devices", s.handleUnassignedDevicesList).Methods("GET")
	api.HandleFunc("/unassigned/remote-shares", s.handleUnassignedRemoteShares).Methods("GET")
	api.HandleFunc("/unassigned/remote-shares/mount", s.handleMountRemoteShare).Methods("POST")
	api.HandleFunc("/unassigned/remote-shares/unmount", s.handleUnmountRemoteShare).Methods("POST")

	// Collectors management endpoints
	api.HandleFunc("/collectors/status", s.handleCollectorsStatus).Methods("GET")
	api.HandleFunc("/collectors/{name}/enable", s.handleCollectorEnable).Methods("POST")
	api.HandleFunc("/collectors/{name}/disable", s.handleCollectorDisable).Methods("POST")
	api.HandleFunc("/collectors/{name}/interval", s.handleCollectorInterval).Methods("PATCH")
	api.HandleFunc("/collectors/{name}", s.handleCollectorStatus).Methods("GET")

	// MQTT endpoints
	api.HandleFunc("/mqtt/status", s.handleMQTTStatus).Methods("GET")
	api.HandleFunc("/mqtt/test", s.handleMQTTTest).Methods("POST")
	api.HandleFunc("/mqtt/publish", s.handleMQTTPublish).Methods("POST")

	// Service management endpoints
	api.HandleFunc("/services", s.handleServiceList).Methods("GET")
	api.HandleFunc("/services/{name}/{action}", s.handleServiceAction).Methods("POST")

	// Process listing endpoint
	api.HandleFunc("/processes", s.handleProcessList).Methods("GET")
	api.HandleFunc("/processes/io", s.handleProcessIO).Methods("GET")

	// Health check / Watchdog endpoints
	api.HandleFunc("/healthchecks", s.handleListHealthChecks).Methods("GET")
	api.HandleFunc("/healthchecks", s.handleCreateHealthCheck).Methods("POST")
	api.HandleFunc("/healthchecks/status", s.handleHealthCheckStatus).Methods("GET")
	api.HandleFunc("/healthchecks/history", s.handleHealthCheckHistory).Methods("GET")
	api.HandleFunc("/healthchecks/{id}", s.handleGetHealthCheck).Methods("GET")
	api.HandleFunc("/healthchecks/{id}", s.handleUpdateHealthCheck).Methods("PUT")
	api.HandleFunc("/healthchecks/{id}", s.handleDeleteHealthCheck).Methods("DELETE")
	api.HandleFunc("/healthchecks/{id}/run", s.handleRunHealthCheck).Methods("POST")

	// Metrics history endpoint
	api.HandleFunc("/metrics/history", s.handleMetricHistory).Methods("GET")

	// Alerting endpoints
	api.HandleFunc("/alerts/templates", s.handleAlertTemplates).Methods("GET")
	api.HandleFunc("/alerts/templates/{id}/enable", s.handleEnableAlertTemplate).Methods("POST")
	api.HandleFunc("/alerts/rules", s.handleListAlertRules).Methods("GET")
	api.HandleFunc("/alerts/rules", s.handleCreateAlertRule).Methods("POST")
	api.HandleFunc("/alerts/rules/{id}", s.handleGetAlertRule).Methods("GET")
	api.HandleFunc("/alerts/rules/{id}", s.handleUpdateAlertRule).Methods("PUT")
	api.HandleFunc("/alerts/rules/{id}", s.handleDeleteAlertRule).Methods("DELETE")
	api.HandleFunc("/alerts/status", s.handleAlertStatus).Methods("GET")
	api.HandleFunc("/alerts/history", s.handleAlertHistory).Methods("GET")
	api.HandleFunc("/alerts/firing", s.handleFiringAlerts).Methods("GET")

	// Agent (Phase 1: on-demand sessions; Phase 2: approve/cancel)
	api.HandleFunc("/agent/sessions", s.handleAgentStartSession).Methods("POST")
	api.HandleFunc("/agent/sessions", s.handleAgentListSessions).Methods("GET")
	api.HandleFunc("/agent/sessions/{id}", s.handleAgentGetSession).Methods("GET")
	api.HandleFunc("/agent/sessions/{id}/approve", s.handleAgentApprove).Methods("POST")
	api.HandleFunc("/agent/sessions/{id}/cancel", s.handleAgentCancel).Methods("POST")
	api.HandleFunc("/agent/sessions/{id}/messages", s.handleAgentSendMessage).Methods("POST")
	api.HandleFunc("/agent/memory", s.handleAgentMemory).Methods("GET")
	api.HandleFunc("/agent/preferences/{id}/confirm", s.handleAgentConfirmPreference).Methods("POST")

	// Fan control endpoints (monitoring)
	api.HandleFunc("/fans", s.handleFanControl).Methods("GET")
	api.HandleFunc("/fans/sensors", s.handleFanSensors).Methods("GET")
	// Fan control endpoints (control)
	api.HandleFunc("/fans/speed", s.handleSetFanSpeed).Methods("POST")
	api.HandleFunc("/fans/mode", s.handleSetFanMode).Methods("POST")
	api.HandleFunc("/fans/profile", s.handleSetFanProfile).Methods("POST")
	api.HandleFunc("/fans/profile/create", s.handleCreateFanProfile).Methods("POST")
	api.HandleFunc("/fans/defaults", s.handleRestoreFanDefaults).Methods("POST")
	api.HandleFunc("/fans/config", s.handleUpdateFanConfig).Methods("PUT")

	// CPU power management endpoints
	api.HandleFunc("/cpu/governor", s.handleSetCPUGovernor).Methods("POST")

	// System tuning endpoints
	api.HandleFunc("/tuning", s.handleTuning).Methods("GET")
	api.HandleFunc("/tuning/turbo", s.handleSetTurboBoost).Methods("POST")
	api.HandleFunc("/tuning/disk-cache", s.handleSetDiskCache).Methods("POST")
	api.HandleFunc("/tuning/inotify", s.handleSetInotifyLimits).Methods("POST")

	// Docker aggregate stats
	api.HandleFunc("/docker/stats", s.handleDockerStats).Methods("GET")

	// Temperature sensors
	api.HandleFunc("/temperatures", s.handleTemperatures).Methods("GET")

	// MCP tool policy endpoints
	api.HandleFunc("/mcp/tool-policy", s.handleGetMCPToolPolicy).Methods(http.MethodGet)
	api.HandleFunc("/mcp/tool-policy", s.handleUpdateMCPToolPolicy).Methods(http.MethodPut)

	// WebSocket endpoint
	if s.wsHub != nil {
		api.HandleFunc("/ws", s.handleWebSocket)
	}
}

// RegisterMCPRoutes mounts the Streamable HTTP MCP handler at exact "/mcp",
// "/mcp/", and (when MCPConnectSecret is configured) "/mcp/<secret>". Unmatched
// paths such as "/mcpx" or "/mcp/<wrong>" fall through to NotFoundHandler (404).
func (s *Server) RegisterMCPRoutes(handler http.Handler) {
	if handler == nil {
		return
	}
	handler = withMCPRequestCredential(handler)
	s.router.Handle("/mcp", handler)
	s.router.Handle("/mcp/", handler)
	if secret := strings.TrimSpace(s.ctx.MCPConnectSecret); secret != "" {
		s.router.Handle("/mcp/"+secret, handler)
	}
}

const mcpStatelessPath = "/mcp-stateless"

// RegisterMCPStatelessRoute mounts the sessionless MCP endpoint outside the
// connect-secret path. The router applies its normal bearer authentication.
func (s *Server) RegisterMCPStatelessRoute(handler http.Handler) {
	if handler != nil {
		s.router.Handle(mcpStatelessPath, withMCPRequestCredential(handler))
	}
}

// StartSubscriptions initializes event subscriptions and WebSocket hub.
// This should be called before collectors start to avoid race conditions.
// After calling this, use <-server.Ready() to block until subscriptions are fully wired.
func (s *Server) StartSubscriptions() {
	logger.Info("Starting API server subscriptions...")

	var subWg sync.WaitGroup
	subWg.Add(1) // subscribeToEvents

	// Subscribe to events and update cache
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Cache subscription goroutine", r)
			}
		}()
		s.subscribeToEvents(s.cancelCtx, &subWg)
	}()

	if s.wsHub != nil {
		subWg.Add(1) // broadcastEvents

		// Start WebSocket hub
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogPanicWithStack("WebSocket hub goroutine", r)
				}
			}()
			s.wsHub.Run(s.cancelCtx)
		}()

		// Broadcast events to WebSocket clients
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogPanicWithStack("WebSocket broadcast goroutine", r)
				}
			}()
			s.broadcastEvents(s.cancelCtx, &subWg)
		}()
	}

	// Wait for all subscriptions to be registered, then signal readiness
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("API readiness goroutine", r)
			}
		}()
		subWg.Wait()
		close(s.ready)
		logger.Info("API server subscriptions ready")
	}()
}

// Ready returns a channel that is closed when all event subscriptions are fully wired.
// Use <-server.Ready() to block until the server is ready to receive events.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// StartHTTP starts the HTTP server
func (s *Server) StartHTTP() error {
	// Recover interrupted installs before accepting new confirmations.
	s.communityAppsService.StartRecovery(s.cancelCtx)

	// JoinHostPort brackets IPv6 addresses; an empty BindAddress yields
	// ":port", which preserves the bind-to-all-interfaces default.
	s.httpServer = &http.Server{
		Addr:              net.JoinHostPort(s.ctx.BindAddress, strconv.Itoa(s.ctx.Port)),
		Handler:           s.router,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	if s.ctx.TLSEnabled() {
		logger.Info("HTTPS server listening on %s", s.httpServer.Addr)
		return s.httpServer.ListenAndServeTLS(s.ctx.TLSCertFile, s.ctx.TLSKeyFile)
	}

	logger.Info("HTTP server listening on %s", s.httpServer.Addr)
	return s.httpServer.ListenAndServe()
}

// Start starts both subscriptions and HTTP server (legacy method)
func (s *Server) Start() error {
	s.StartSubscriptions()
	return s.StartHTTP()
}

// Stop gracefully shuts down the API server.
// It cancels all background goroutines and shuts down the HTTP server with a 5-second timeout.
func (s *Server) Stop() {
	// Cancel all background goroutines
	s.cancelFunc()

	// Shutdown HTTP server with timeout (only if it was started)
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := s.httpServer.Shutdown(ctx); err != nil {
			logger.Error("Server shutdown error: %v", err)
		}
	}
	s.dockerUpdatesRefreshWG.Wait()
	s.upsRefreshMu.Lock()
	s.upsRefreshStopped = true
	s.upsRefreshMu.Unlock()
	s.upsRefreshWG.Wait()
	s.diskArrayRefreshMu.Lock()
	s.diskArrayRefreshStopped = true
	s.diskArrayRefreshMu.Unlock()
	s.waitDiskArrayRefreshStop()
	s.communityAppsService.Close()
	if s.pluginLifecycleService != nil {
		s.pluginLifecycleService.Close()
	}
}

// WaitPluginRemove blocks until a plugin remove left running by Stop has finished.
func (s *Server) WaitPluginRemove() {
	s.pluginLifecycleService.Wait()
}

func (s *Server) waitDiskArrayRefreshStop() {
	done := make(chan struct{})
	go func() {
		s.diskArrayRefreshWG.Wait()
		close(done)
	}()

	timeout := s.diskArrayRefreshStopTimeout
	if timeout <= 0 {
		timeout = defaultDiskArrayRefreshStopTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		logger.Warning("API: timed out after %v waiting for background disk/array refresh to stop", timeout)
	}
}

// TriggerDockerUpdatesRefresh starts a coalesced background refresh of the
// agent's Docker update status cache and publishes the refreshed snapshot.
// Concurrent calls while a refresh is running coalesce into one trailing run.
func (s *Server) TriggerDockerUpdatesRefresh() {
	if s == nil || s.ctx == nil || s.ctx.Hub == nil || s.cancelCtx == nil {
		return
	}
	if s.cancelCtx.Err() != nil {
		return
	}

	s.dockerUpdatesRefreshMu.Lock()
	if s.dockerUpdatesRefreshRunning {
		s.dockerUpdatesRefreshPending = true
		s.dockerUpdatesRefreshMu.Unlock()
		return
	}
	s.dockerUpdatesRefreshRunning = true
	refreshFn := s.dockerUpdatesRefreshFn
	s.dockerUpdatesRefreshWG.Add(1)
	s.dockerUpdatesRefreshMu.Unlock()

	go func() {
		defer s.dockerUpdatesRefreshWG.Done()
		for {
			if s.cancelCtx.Err() == nil {
				var (
					result *dto.ContainerUpdatesResult
					err    error
				)
				if refreshFn != nil {
					result, err = refreshFn(s.cancelCtx)
				} else {
					dc := controllers.NewDockerController()
					result, err = dc.CheckAllContainerUpdates(s.cancelCtx)
					_ = dc.Close()
				}
				if err != nil {
					logger.Warning("API: background Docker update refresh failed: %v", err)
				} else if result != nil {
					domain.Publish(s.ctx.Hub, constants.TopicDockerUpdatesUpdate, result)
				}
			}

			s.dockerUpdatesRefreshMu.Lock()
			if !s.dockerUpdatesRefreshPending || s.cancelCtx.Err() != nil {
				s.dockerUpdatesRefreshPending = false
				s.dockerUpdatesRefreshRunning = false
				s.dockerUpdatesRefreshMu.Unlock()
				return
			}
			s.dockerUpdatesRefreshPending = false
			refreshFn = s.dockerUpdatesRefreshFn
			s.dockerUpdatesRefreshMu.Unlock()
		}
	}()
}

// TriggerDockerRefresh requests an immediate refresh of the Docker container and
// network collectors. In Manual mode it uses the collector manager's runners.
func (s *Server) TriggerDockerRefresh() {
	if s == nil {
		return
	}
	if s.dynamic != nil {
		s.dynamic.RequestRefresh("docker")
		s.dynamic.RequestRefresh("docker_networks")
		return
	}
	if tr, ok := s.collectorManager.(collectorTriggerer); ok {
		tr.TriggerCollector("docker")
		tr.TriggerCollector("docker_networks")
	}
}

// TriggerUPSRefresh requests a best-effort asynchronous refresh of the UPS
// collector after apcupsd configuration changes. In Dynamic mode it delegates
// to the collector manager when active; otherwise it runs a coalesced
// background collection pass so the HTTP response is never blocked.
func (s *Server) TriggerUPSRefresh() {
	if s == nil {
		return
	}
	if s.dynamic != nil {
		if _, ok := s.dynamic.RequestRefresh("ups"); ok {
			return
		}
	}
	if s.ctx == nil || s.ctx.Hub == nil || s.cancelCtx == nil {
		return
	}

	s.upsRefreshMu.Lock()
	if s.upsRefreshStopped || s.cancelCtx.Err() != nil {
		s.upsRefreshMu.Unlock()
		return
	}
	if s.upsRefreshRunning {
		s.upsRefreshPending = true
		s.upsRefreshMu.Unlock()
		return
	}
	s.upsRefreshRunning = true
	refreshFn := s.upsRefreshFn
	s.upsRefreshWG.Add(1)
	s.upsRefreshMu.Unlock()

	go func() {
		defer s.upsRefreshWG.Done()
		for {
			if s.cancelCtx.Err() == nil {
				func() {
					defer func() {
						if r := recover(); r != nil {
							logger.LogPanicWithStack("UPS background refresh", r)
						}
					}()
					if refreshFn != nil {
						refreshFn(s.cancelCtx)
					} else {
						collectors.NewUPSCollector(s.ctx).CollectWithContext(s.cancelCtx)
					}
				}()
			}

			s.upsRefreshMu.Lock()
			if !s.upsRefreshPending || s.upsRefreshStopped || s.cancelCtx.Err() != nil {
				s.upsRefreshPending = false
				s.upsRefreshRunning = false
				s.upsRefreshMu.Unlock()
				return
			}
			s.upsRefreshPending = false
			refreshFn = s.upsRefreshFn
			s.upsRefreshMu.Unlock()
		}
	}()
}

// TriggerDiskAndArrayRefresh requests best-effort asynchronous refreshes of the
// disk and array collectors after array slot assignment changes. When a
// collector manager is wired, refreshes are routed through the single managed
// collector runners (in both Dynamic and Manual modes) so scheduled runs and
// post-mutation refreshes remain serialized. Only when no collector manager is
// wired (or when diskArrayRefreshFn is injected in tests) does it run a
// coalesced background collection pass.
func (s *Server) TriggerDiskAndArrayRefresh() {
	if s == nil {
		return
	}
	if s.diskArrayRefreshFn == nil {
		if s.dynamic != nil {
			s.dynamic.RequestRefresh("disk")
			s.dynamic.RequestRefresh("array")
			return
		}
		if tr, ok := s.collectorManager.(collectorTriggerer); ok {
			tr.TriggerCollector("disk")
			tr.TriggerCollector("array")
			return
		}
		if s.collectorManager != nil {
			return
		}
	}
	if s.ctx == nil || s.ctx.Hub == nil || s.cancelCtx == nil {
		return
	}

	s.diskArrayRefreshMu.Lock()
	if s.diskArrayRefreshStopped || s.cancelCtx.Err() != nil {
		s.diskArrayRefreshMu.Unlock()
		return
	}
	if s.diskArrayRefreshRunning {
		s.diskArrayRefreshPending = true
		s.diskArrayRefreshMu.Unlock()
		return
	}
	s.diskArrayRefreshRunning = true
	refreshFn := s.diskArrayRefreshFn
	s.diskArrayRefreshWG.Add(1)
	s.diskArrayRefreshMu.Unlock()

	go func() {
		defer s.diskArrayRefreshWG.Done()
		for {
			if s.cancelCtx.Err() == nil {
				func() {
					defer func() {
						if r := recover(); r != nil {
							logger.LogPanicWithStack("Disk/Array background refresh", r)
						}
					}()
					if refreshFn != nil {
						refreshFn(s.cancelCtx)
						return
					}
					if s.cancelCtx.Err() == nil {
						collectors.NewDiskCollector(s.ctx).CollectWithContext(s.cancelCtx)
					}
					if s.cancelCtx.Err() == nil {
						collectors.NewArrayCollector(s.ctx).Collect()
					}
				}()
			}

			s.diskArrayRefreshMu.Lock()
			if !s.diskArrayRefreshPending || s.diskArrayRefreshStopped || s.cancelCtx.Err() != nil {
				s.diskArrayRefreshPending = false
				s.diskArrayRefreshRunning = false
				s.diskArrayRefreshMu.Unlock()
				return
			}
			s.diskArrayRefreshPending = false
			refreshFn = s.diskArrayRefreshFn
			s.diskArrayRefreshMu.Unlock()
		}
	}()
}

func (s *Server) subscribeToEvents(ctx context.Context, readyWg *sync.WaitGroup) {
	logger.Info("Cache: Subscribing to event topics...")

	bindings := cacheBindings()
	topics := make([]string, len(bindings))
	for i, b := range bindings {
		topics[i] = b.topicName
	}
	ch := s.ctx.Hub.Sub(topics...)
	dispatch := buildCacheDispatch(bindings)
	typeToTopic := buildTypeToTopicMap()

	logger.Info("Cache: Subscription ready (%d topics), waiting for events...", len(bindings))
	readyWg.Done()

	for {
		select {
		case <-ctx.Done():
			logger.Info("Cache subscription stopping due to context cancellation")
			s.ctx.Hub.Unsub(ch)
			return
		case msg := <-ch:
			if handler, ok := dispatch[reflect.TypeOf(msg)]; ok {
				if handler(s.CacheStore, msg) {
					s.markInstalled(typeToTopic[reflect.TypeOf(msg)], time.Now())
					logger.Debug("Cache: Updated %T", msg)
				}
			} else {
				logger.Warning("Cache: Received unknown event type: %T", msg)
			}
		}
	}
}

func (s *Server) broadcastEvents(ctx context.Context, readyWg *sync.WaitGroup) {
	ch := s.ctx.Hub.Sub(broadcastTopicNames()...)
	typeToTopic := buildTypeToTopicMap()
	readyWg.Done()

	var lastNotificationsTS time.Time
	for {
		select {
		case <-ctx.Done():
			logger.Info("WebSocket broadcast stopping due to context cancellation")
			s.ctx.Hub.Unsub(ch)
			return
		case msg := <-ch:
			if list, ok := msg.(*dto.NotificationList); ok {
				if !s.acceptNotificationBroadcast(list, &lastNotificationsTS) {
					continue
				}
			}
			topic := "update"
			if t, ok := typeToTopic[reflect.TypeOf(msg)]; ok {
				topic = t
			}
			s.wsHub.Broadcast(topic, msg)
		}
	}
}

// acceptNotificationBroadcast drops nil or out-of-order notification snapshots
// before they are broadcast to WebSocket clients. A snapshot is rejected if its
// timestamp is strictly older than either the currently cached snapshot or the
// most recently broadcast notification snapshot.
func (s *Server) acceptNotificationBroadcast(list *dto.NotificationList, lastTS *time.Time) bool {
	if list == nil {
		return false
	}
	if cur := s.GetNotificationsCache(); cur != nil && !cur.Timestamp.IsZero() && !list.Timestamp.IsZero() && list.Timestamp.Before(cur.Timestamp) {
		return false
	}
	if !lastTS.IsZero() && !list.Timestamp.IsZero() && list.Timestamp.Before(*lastTS) {
		return false
	}
	if !list.Timestamp.IsZero() {
		*lastTS = list.Timestamp
	}
	return true
}

// ListLogFiles returns a list of available log files.
func (s *Server) ListLogFiles() []dto.LogFile {
	return s.listLogFiles()
}

// GetLogContent retrieves log file content with optional pagination.
func (s *Server) GetLogContent(path, lines, start string) (*dto.LogFileContent, error) {
	return s.getLogContent(path, lines, start)
}

// GetCollectorsStatus returns the status of all collectors.
func (s *Server) GetCollectorsStatus() dto.CollectorsStatusResponse {
	if s.collectorManager == nil {
		return dto.CollectorsStatusResponse{}
	}
	return s.collectorManager.GetAllStatus()
}

// GetCollectorStatus returns the status of a specific collector.
func (s *Server) GetCollectorStatus(name string) (*dto.CollectorStatus, error) {
	if s.collectorManager == nil {
		return nil, fmt.Errorf("collector manager not available")
	}
	return s.collectorManager.GetStatus(name)
}

// EnableCollector enables a collector at runtime.
func (s *Server) EnableCollector(name string) error {
	if s.collectorManager == nil {
		return fmt.Errorf("collector manager not available")
	}
	return s.collectorManager.EnableCollector(name)
}

// DisableCollector disables a collector at runtime.
func (s *Server) DisableCollector(name string) error {
	if s.collectorManager == nil {
		return fmt.Errorf("collector manager not available")
	}
	return s.collectorManager.DisableCollector(name)
}

// UpdateCollectorInterval updates the collection interval for a collector.
func (s *Server) UpdateCollectorInterval(name string, interval int) error {
	if s.collectorManager == nil {
		return fmt.Errorf("collector manager not available")
	}
	return s.collectorManager.UpdateInterval(name, interval)
}

// GetRouter returns the HTTP router for external integration.
func (s *Server) GetRouter() *mux.Router {
	return s.router
}

// GetContext returns the domain context for external access.
func (s *Server) GetContext() *domain.Context {
	return s.ctx
}

// getConfigCollector returns the configured boot config collector, defaulting
// to the production /boot/config collector when none has been injected.
func (s *Server) getConfigCollector() *collectors.ConfigCollector {
	if s.configCollector != nil {
		return s.configCollector
	}
	return collectors.NewConfigCollector()
}

// GetSystemSettings returns system settings from config collector.
func (s *Server) GetSystemSettings() *dto.SystemSettings {
	settings, err := s.getConfigCollector().GetSystemSettings()
	if err != nil {
		logger.Error("Failed to get system settings: %v", err)
		return nil
	}
	return settings
}

// GetDockerSettings returns Docker daemon settings from config collector.
func (s *Server) GetDockerSettings() *dto.DockerSettings {
	settings, err := s.getConfigCollector().GetDockerSettings()
	if err != nil {
		logger.Error("Failed to get Docker settings: %v", err)
		return nil
	}
	return settings
}

// GetVMSettings returns VM manager settings from config collector.
func (s *Server) GetVMSettings() *dto.VMSettings {
	settings, err := s.getConfigCollector().GetVMSettings()
	if err != nil {
		logger.Error("Failed to get VM settings: %v", err)
		return nil
	}
	return settings
}

// GetDiskSettings returns disk settings from config collector.
func (s *Server) GetDiskSettings() *dto.DiskSettings {
	settings, err := s.getConfigCollector().GetDiskSettings()
	if err != nil {
		logger.Error("Failed to get disk settings: %v", err)
		return nil
	}
	return settings
}

// GetShareConfig returns configuration for a specific share.
func (s *Server) GetShareConfig(name string) *dto.ShareConfig {
	config, err := s.getConfigCollector().GetShareConfig(name)
	if err != nil {
		logger.Error("Failed to get share config for %s: %v", name, err)
		return nil
	}
	return config
}

// GetNetworkAccessURLs returns all network access URLs for the server. When the
// agent serves HTTPS the URLs are rewritten to https:// with the configured
// port, so clients are pointed at the scheme the server actually listens on.
func (s *Server) GetNetworkAccessURLs() *dto.NetworkAccessURLs {
	accessURLs := s.networkAccess.Collect()
	if s.ctx.TLSEnabled() {
		accessURLs.URLs = collectors.GetHTTPSURLs(accessURLs.URLs, s.ctx.Port)
	}
	return accessURLs
}

// GetHealthStatus returns a map with system health metrics.
func (s *Server) GetHealthStatus() map[string]any {
	health := make(map[string]any)

	// System health
	if sysInfo := s.GetSystemCache(); sysInfo != nil {
		health["cpu_usage"] = sysInfo.CPUUsage
		health["ram_usage"] = sysInfo.RAMUsage
		health["cpu_temp"] = sysInfo.CPUTemp
		health["uptime"] = sysInfo.Uptime
	}

	// Array health
	if arrayStatus := s.GetArrayCache(); arrayStatus != nil {
		health["array_state"] = arrayStatus.State
		health["parity_valid"] = arrayStatus.ParityValid
		health["array_used_percent"] = arrayStatus.UsedPercent
	}

	// Disk health summary; excluded entries are not counted.
	disks := s.GetDisksCache()
	healthyDisks := 0
	warningDisks := 0
	unknownDisks := 0
	for _, disk := range disks {
		switch disk.HealthClass() {
		case dto.DiskHealthHealthy:
			healthyDisks++
		case dto.DiskHealthWarning:
			warningDisks++
		case dto.DiskHealthUnknown:
			unknownDisks++
		}
	}
	health["healthy_disks"] = healthyDisks
	health["warning_disks"] = warningDisks
	health["unknown_disks"] = unknownDisks

	// Container health
	containers := s.GetDockerCache()
	runningContainers := 0
	for _, c := range containers {
		if c.State == "running" {
			runningContainers++
		}
	}
	health["running_containers"] = runningContainers
	health["total_containers"] = len(containers)

	// VM health
	vms := s.GetVMsCache()
	runningVMs := 0
	for _, vm := range vms {
		if vm.State == "running" {
			runningVMs++
		}
	}
	health["running_vms"] = runningVMs
	health["total_vms"] = len(vms)

	return health
}

// SetConfigCollector injects the boot config collector used by config endpoints
// and settings methods. Passing nil reverts to the default /boot/config collector.
func (s *Server) SetConfigCollector(cc *collectors.ConfigCollector) {
	s.configCollector = cc
}

// SetResourceIcons sets the resolver shared with the Docker and VM collectors.
func (s *Server) SetResourceIcons(icons *resourceicon.Resolver) {
	s.resourceIcons = icons
}

// SetMQTTClient sets the MQTT client for API integration.
func (s *Server) SetMQTTClient(client MQTTClientInterface) {
	s.mqttClient = client
}

// SetAlertEngine sets the alerting engine and store for alert API endpoints.
func (s *Server) SetAlertEngine(engine *alerting.Engine, store *alerting.Store) {
	s.alertEngine = engine
	s.alertStore = store
}

// SetWatchdog sets the watchdog runner and store for health check API endpoints.
func (s *Server) SetWatchdog(runner *watchdog.Runner, store *watchdog.Store) {
	s.watchdogRunner = runner
	s.watchdogStore = store
}

// SetFanController sets the fan controller for fan control API endpoints.
func (s *Server) SetFanController(fc *controllers.FanController) {
	s.fanController = fc
}

// SetSystemController injects the system controller for power operations.
func (s *Server) SetSystemController(sc SystemControllerInterface) {
	s.systemController = sc
}

// SetCPUController injects the CPU controller after initialization.
func (s *Server) SetCPUController(cc *controllers.CPUController) {
	s.cpuController = cc
}

// SetTuningController injects the tuning controller after initialization.
func (s *Server) SetTuningController(tc *controllers.TuningController) {
	s.tuningController = tc
}

// SetSystemSettingsController injects the controller used by persistent system
// time and SSH configuration endpoints and MCP tools.
func (s *Server) SetSystemSettingsController(ctrl *controllers.SystemSettingsController) {
	if ctrl != nil {
		ctrl.SetOnSettingsUpdatedIfNil(s.refreshNetworkServicesCache)
	}
	s.systemSettingsMu.Lock()
	s.systemSettingsController = ctrl
	s.systemSettingsMu.Unlock()
}

// GetSystemSettingsController returns the shared system settings controller,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetSystemSettingsController() *controllers.SystemSettingsController {
	s.systemSettingsMu.RLock()
	ctrl := s.systemSettingsController
	s.systemSettingsMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.systemSettingsMu.Lock()
	defer s.systemSettingsMu.Unlock()
	if s.systemSettingsController == nil {
		port := 0
		if s.ctx != nil {
			port = s.ctx.Port
		}
		s.systemSettingsController = controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			AgentPort:         port,
			OnSettingsUpdated: s.refreshNetworkServicesCache,
		})
	}
	return s.systemSettingsController
}

func (s *Server) refreshNetworkServicesCache() {
	s.RefreshNetworkServicesCache(s.networkServicesStatus)
}

// SetUPSConfigController injects the controller used by built-in apcupsd UPS
// configuration endpoints and MCP tools.
func (s *Server) SetUPSConfigController(ctrl *controllers.UPSConfigController) {
	if ctrl != nil {
		ctrl.SetOnUpdatedIfNil(s.TriggerUPSRefresh)
	}
	s.upsConfigMu.Lock()
	s.upsConfigController = ctrl
	s.upsConfigMu.Unlock()
}

// GetUPSConfigController returns the shared apcupsd UPS configuration
// controller, lazily initializing a single instance if none is currently set.
func (s *Server) GetUPSConfigController() *controllers.UPSConfigController {
	s.upsConfigMu.RLock()
	ctrl := s.upsConfigController
	s.upsConfigMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.upsConfigMu.Lock()
	defer s.upsConfigMu.Unlock()
	if s.upsConfigController == nil {
		s.upsConfigController = controllers.NewUPSConfigController(controllers.UPSConfigOptions{
			OnUpdated: s.TriggerUPSRefresh,
		})
	}
	return s.upsConfigController
}

// SetArraySlotController injects the controller used by guarded array slot
// assignment REST endpoints.
func (s *Server) SetArraySlotController(ctrl *controllers.ArraySlotController) {
	if ctrl != nil {
		ctrl.SetOnUpdatedIfNil(s.TriggerDiskAndArrayRefresh)
	}
	s.arraySlotMu.Lock()
	s.arraySlotController = ctrl
	s.arraySlotMu.Unlock()
}

// GetArraySlotController returns the shared array slot assignment controller,
// lazily initializing a single instance if none is currently set.
func (s *Server) GetArraySlotController() *controllers.ArraySlotController {
	s.arraySlotMu.RLock()
	ctrl := s.arraySlotController
	s.arraySlotMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.arraySlotMu.Lock()
	defer s.arraySlotMu.Unlock()
	if s.arraySlotController == nil {
		s.arraySlotController = controllers.NewArraySlotController(controllers.ArraySlotOptions{
			OnUpdated: s.TriggerDiskAndArrayRefresh,
		})
	}
	return s.arraySlotController
}

// SetFlashBackupController injects the controller used by flash drive backup
// REST endpoints and MCP tools.
func (s *Server) SetFlashBackupController(ctrl *controllers.FlashBackupController) {
	if ctrl != nil {
		ctrl.SetSystemInfoFnIfNil(s.GetSystemCache)
	}
	s.flashBackupMu.Lock()
	s.flashBackupController = ctrl
	s.flashBackupMu.Unlock()
}

// GetFlashBackupController returns the shared flash backup controller, lazily
// initializing a single instance if none is currently set.
func (s *Server) GetFlashBackupController() *controllers.FlashBackupController {
	s.flashBackupMu.RLock()
	ctrl := s.flashBackupController
	s.flashBackupMu.RUnlock()
	if ctrl != nil {
		return ctrl
	}

	s.flashBackupMu.Lock()
	defer s.flashBackupMu.Unlock()
	if s.flashBackupController == nil {
		s.flashBackupController = controllers.NewFlashBackupController(controllers.FlashBackupOptions{
			SystemInfoFn: s.GetSystemCache,
		})
	}
	return s.flashBackupController
}

// SetAgent wires the agent service into the API server.
func (s *Server) SetAgent(svc *agent.Service) {
	s.agentSvc = svc
}

// SetToolPolicyStore injects the tool policy store for per-tool access control.
func (s *Server) SetToolPolicyStore(tps *domain.ToolPolicyStore) {
	s.toolPolicyStore = tps
}

// SetTokenStore injects the managed API token store for scoped token auth and management.
func (s *Server) SetTokenStore(ts *domain.TokenStore) {
	s.tokenStoreMu.Lock()
	s.tokenStore = ts
	s.tokenStoreMu.Unlock()
}

// TokenStore returns the managed API token store, or nil if none is configured.
func (s *Server) TokenStore() *domain.TokenStore {
	s.tokenStoreMu.RLock()
	ts := s.tokenStore
	s.tokenStoreMu.RUnlock()
	return ts
}

// AuthActive reports whether bearer authentication is currently enforced via
// either the legacy API_TOKEN or at least one non-revoked managed token.
func (s *Server) AuthActive() bool {
	hasManaged := false
	if ts := s.TokenStore(); ts != nil {
		hasManaged = ts.RequiresAuth()
	}
	if s.ctx == nil {
		return hasManaged
	}
	return s.ctx.AuthEnabled(hasManaged)
}

// WritesLocked reports whether unauthenticated network writes are currently
// locked (ADR 0005), accounting dynamically for managed tokens.
func (s *Server) WritesLocked() bool {
	hasManaged := false
	if ts := s.TokenStore(); ts != nil {
		hasManaged = ts.RequiresAuth()
	}
	if s.ctx == nil {
		return !hasManaged
	}
	return s.ctx.WritesLockedWithManagedTokens(hasManaged)
}

// BroadcastAgentEvent implements agent.Broadcaster: streams agent events to WS clients
// subscribed to the "agent_stream" topic.
func (s *Server) BroadcastAgentEvent(event dto.WSEvent) {
	if s.wsHub != nil {
		s.wsHub.Broadcast("agent_stream", event)
	}
}
