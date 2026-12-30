// Package services provides the orchestration layer for managing collectors, API server, and application lifecycle.
package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/discovery"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/mcp"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/mqtt"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/resourceicon"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/scheduler"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

// Orchestrator coordinates the lifecycle of all collectors, API server, and handles graceful shutdown.
// It manages the initialization order, starts all components, and ensures proper cleanup on termination.
type Orchestrator struct {
	ctx              *domain.Context
	collectorManager *CollectorManager
	tokenStore       *domain.TokenStore
	mqttClient       *mqtt.Client
	discoveryService *discovery.Service
	fanController    *controllers.FanController
	cpuController    *controllers.CPUController
	tuningController *controllers.TuningController
	agentDocker      *controllers.DockerController
}

// CreateOrchestrator creates a new orchestrator with the given context.
func CreateOrchestrator(ctx *domain.Context) *Orchestrator {
	return &Orchestrator{ctx: ctx}
}

// Run starts all collectors and the API server, then waits for a termination signal.
// It ensures proper initialization order and handles graceful shutdown of all components.
func (o *Orchestrator) Run() error {
	// Top-level crash recovery — ensure the panic is logged before the process dies
	defer func() {
		if r := recover(); r != nil {
			logger.LogPanicWithStack("Agent crashing due to unrecovered panic", r)
			panic(r) // re-panic so the process exits with a non-zero status
		}
	}()

	logger.Info("Starting Unraid Management Agent v%s", o.ctx.Version)

	// WaitGroup to track all goroutines
	var wg sync.WaitGroup

	// Create context that cancels on shutdown signals
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Initialize collector manager
	o.collectorManager = NewCollectorManager(o.ctx, &sync.WaitGroup{})
	// One icon resolver serves the collectors and the API, sharing its caches.
	icons := resourceicon.NewHost()
	o.collectorManager.SetResourceIcons(icons)

	// OS-resilience: detect capabilities (OS sources and hardware, #261) and
	// wire the status-change notifier to the bus.
	refresher := o.detectCapabilities()

	// Register all collectors with their configured intervals
	o.collectorManager.RegisterAllCollectors()

	// Initialize API server FIRST so subscriptions are ready
	// Pass the collector manager for runtime control
	apiServer := api.NewServerWithCollectorManager(o.ctx, o.collectorManager)
	apiServer.SetResourceIcons(icons)

	// Start API server subscriptions and WebSocket hub
	apiServer.StartSubscriptions()

	// Wait for subscriptions to be fully wired (deterministic, replaces time.Sleep)
	<-apiServer.Ready()
	logger.Success("API server subscriptions ready")

	// Load managed scoped API token store before discovery/MCP initialization
	// so mDNS auth advertisement and network write-lock reflect active tokens.
	tokenStore := domain.NewTokenStore("")
	if err := tokenStore.Load(); err != nil {
		apiServer.Stop()
		return fmt.Errorf("failed to load auth tokens: %w", err)
	}
	o.tokenStore = tokenStore
	apiServer.SetTokenStore(tokenStore)

	// Initialize MQTT client if enabled
	if o.ctx.MQTTConfig.Enabled {
		o.initializeMQTT(ctx, &wg, apiServer)
	}

	// Advertise the agent on the local network via mDNS so integrations
	// (e.g. Home Assistant) can auto-discover it. Best-effort and optional.
	if o.ctx.DiscoveryConfig.Enabled {
		o.initializeDiscovery(ctx)
		if o.discoveryService != nil && o.tokenStore != nil {
			svc := o.discoveryService
			wg.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						logger.LogPanicWithStack("Discovery auth watcher goroutine", r)
					}
				}()
				o.watchDiscoveryAuth(ctx, svc)
			})
		}
	}

	// Initialize the MCP server for both Streamable HTTP transports
	// Uses the official MCP Go SDK for protocol compliance with Claude, ChatGPT, Cursor, Copilot, etc.
	toolPolicyStore := domain.NewToolPolicyStore("", o.ctx.ToolPolicy)
	if err := toolPolicyStore.Load(); err != nil {
		apiServer.Stop()
		return fmt.Errorf("failed to load tool policy: %w", err)
	}
	apiServer.SetToolPolicyStore(toolPolicyStore)

	mcpServer := mcp.NewServer(o.ctx, apiServer)
	mcpServer.SetToolPolicyStore(toolPolicyStore)
	mcpServer.SetNetworkWriteLockFunc(apiServer.WritesLocked)
	if err := mcpServer.Initialize(); err != nil {
		logger.Error("Failed to initialize MCP server: %v", err)
	} else {
		o.mountHTTPMCP(apiServer, mcpServer)
	}

	// Initialize alerting engine
	alertStore := alerting.NewStore("")
	alertEngine := alerting.NewEngine(alertStore, apiServer)
	apiServer.SetAlertEngine(alertEngine, alertStore)
	mcpServer.SetAlertEngine(alertEngine, alertStore)
	// Set the event bus before launching Start so the goroutine's publishWake
	// reads of the hub field don't race with a later SetEventBus write.
	// Publishing to agent_wake with no subscriber (agent disabled) is a no-op.
	alertEngine.SetEventBus(o.ctx.Hub)
	o.applyAlertFloors(alertEngine)
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Alerting engine goroutine", r)
			}
		}()
		alertEngine.Start(ctx)
	})
	logger.Success("Alerting engine started")

	// Initialize watchdog (health checks)
	watchdogStore := watchdog.NewStore("")
	watchdogRunner := watchdog.NewRunner(watchdogStore)
	watchdog.SetDockerProvider(apiServer)
	apiServer.SetWatchdog(watchdogRunner, watchdogStore)
	mcpServer.SetWatchdog(watchdogRunner, watchdogStore)
	// Set the event bus before launching Start to avoid racing with a later
	// SetEventBus write. No-op publish if the agent is disabled.
	watchdogRunner.SetEventBus(o.ctx.Hub)
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Watchdog goroutine", r)
			}
		}()
		watchdogRunner.Start(ctx)
	})
	logger.Success("Watchdog started")

	// Initialize agent (disabled by default; opt-in via agent_config.json + UMA_AGENT_API_KEY)
	agentCfg := agent.LoadConfig("")
	if agentCfg.Enabled {
		agentDocker := controllers.NewDockerController()
		agentSvc, agentErr := agent.BuildService(agentCfg, "", apiServer, agentDocker, apiServer)
		if agentErr != nil {
			logger.Warning("Agent disabled: %v", agentErr)
			_ = agentDocker.Close()
		} else if agentSvc != nil {
			o.agentDocker = agentDocker
			apiServer.SetAgent(agentSvc)
			agentSvc.SetEventBus(o.ctx.Hub)
			mcpServer.SetAgent(agentSvc)
			wg.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						logger.LogPanicWithStack("Agent trigger goroutine", r)
					}
				}()
				agentSvc.Start(ctx)
			})
			logger.Success("Agent service started (provider=%s, model=%s)", agentCfg.Provider, agentCfg.Model)
		}
	}

	// Initialize fan controller (disabled by default, enabled via config)
	fanCtrl := controllers.NewFanController()
	if err := fanCtrl.Initialize(); err != nil {
		logger.Warning("Fan controller initialization failed (fan control disabled): %v", err)
	} else {
		o.fanController = fanCtrl
		apiServer.SetFanController(fanCtrl)
		mcpServer.SetFanController(fanCtrl)
		logger.Success("Fan controller initialized")
	}

	// Initialize CPU controller (for scaling governor management)
	cpuCtrl := controllers.NewCPUController()
	if err := cpuCtrl.Initialize(); err != nil {
		logger.Warning("CPU controller initialization failed (cpufreq not available): %v", err)
	} else {
		o.cpuController = cpuCtrl
		apiServer.SetCPUController(cpuCtrl)
		mcpServer.SetCPUController(cpuCtrl)
		logger.Success("CPU controller initialized")
	}

	// Initialize tuning controller (for turbo boost, disk cache, inotify)
	tuningCtrl := controllers.NewTuningController()
	if err := tuningCtrl.Initialize(); err != nil {
		logger.Warning("Tuning controller initialization failed: %v", err)
	} else {
		o.tuningController = tuningCtrl
		apiServer.SetTuningController(tuningCtrl)
		mcpServer.SetTuningController(tuningCtrl)
		logger.Success("Tuning controller initialized")
	}

	// Apply the hardware policy to the startup snapshot before collectors start,
	// so a collector whose hardware is absent never runs; then keep capabilities
	// current in the background.
	o.startCapabilityRefresher(ctx, &wg, refresher)
	apiServer.SetCapabilityRefresher(refresher)

	// Start all enabled collectors
	enabledCount := o.collectorManager.StartAll()

	// Log status
	status := o.collectorManager.GetAllStatus()
	logger.Success("%d collectors started", enabledCount)
	if status.DisabledCount > 0 {
		var disabledNames []string
		for _, c := range status.Collectors {
			if !c.Enabled {
				disabledNames = append(disabledNames, c.Name)
			}
		}
		logger.Info("Disabled collectors: %v", disabledNames)
	}

	// Start HTTP server
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("HTTP server goroutine", r)
			}
		}()
		if err := apiServer.StartHTTP(); err != nil {
			// ErrServerClosed is the normal result of a graceful shutdown, not an error.
			if errors.Is(err, http.ErrServerClosed) {
				logger.Info("API server stopped")
			} else {
				logger.Error("API server error: %v", err)
			}
		}
	})

	scheme := "http"
	if o.ctx.TLSEnabled() {
		scheme = "https"
	}
	logger.Success("%s", o.startedMessage(scheme))
	logger.Success("Agent startup complete")

	// Wait for shutdown signal
	<-ctx.Done()
	stop() // unregister signal handler immediately

	logger.Warning("Received shutdown signal, shutting down...")

	// Graceful shutdown
	o.shutdown(apiServer, &wg)

	return nil
}

// mountHTTPMCP serves the MCP server over HTTP unless MCP is disabled (#273). A
// disabled server is still initialized: that starts no background work, and it
// fills the tool catalog the settings page reads, so saved tool policies stay
// editable and are not overwritten.
func (o *Orchestrator) mountHTTPMCP(apiServer *api.Server, mcpServer *mcp.Server) {
	if o.ctx.MCPDisabled {
		return
	}
	// Mount exact /mcp, /mcp/, and optional /mcp/<secret> routes on the stateful StreamableHTTPHandler
	apiServer.RegisterMCPRoutes(mcpServer.GetHTTPHandler())
	apiServer.RegisterMCPStatelessRoute(mcpServer.GetStatelessHTTPHandler())
	if o.ctx.MCPConnectSecret != "" {
		logger.Success("MCP server initialized at /mcp and /mcp/<redacted> (stateful through 2025-11-25)")
	} else {
		logger.Success("MCP server initialized at /mcp (stateful through 2025-11-25)")
	}
	logger.Success("MCP server initialized at /mcp-stateless (includes 2026-07-28 discovery)")
}

// startedMessage returns the startup line for the API server.
func (o *Orchestrator) startedMessage(scheme string) string {
	if o.ctx.MCPDisabled {
		return fmt.Sprintf("API server started on %s port %d", scheme, o.ctx.Port)
	}
	return fmt.Sprintf("API server started on %s port %d (MCP endpoint: %s://<host>:%d/mcp)", scheme, o.ctx.Port, scheme, o.ctx.Port)
}

// applyAlertFloors keeps, in Dynamic mode, the collectors enabled alert
// rules read at their Manual default rate or faster (#280).
func (o *Orchestrator) applyAlertFloors(engine *alerting.Engine) {
	if o.collectorManager.Dynamic() {
		engine.SetFloorListener(o.collectorManager.SetFloors)
	}
}

// detectCapabilities takes the startup capability snapshot and wires the
// source-status notifier. It returns the refresher that keeps the snapshot current.
func (o *Orchestrator) detectCapabilities() *CapabilityRefresher {
	refresher := NewCapabilityRefresher(o.ctx.Platform, capabilityProbes)
	caps := refresher.Refresh(context.Background())
	o.ctx.Platform.SetNotifier(func(s dto.SourceStatus) {
		domain.Publish(o.ctx.Hub, constants.TopicSourceStatusChanged, s)
	})
	degraded := 0
	for _, c := range caps.Items {
		if !c.Available {
			degraded++
		}
	}
	logger.Info("Resilience: Unraid version %q, %d/%d probed capabilities unavailable",
		caps.UnraidVersion, degraded, len(caps.Items))
	return refresher
}

// startCapabilityRefresher applies the hardware collector policy to the
// current snapshot, hooks it to every refresh, and starts periodic refreshes.
// Collectors must be registered first; call it before StartAll so gated
// collectors whose hardware is absent never start.
func (o *Orchestrator) startCapabilityRefresher(ctx context.Context, wg *sync.WaitGroup, refresher *CapabilityRefresher) {
	policy := newCollectorAutoPolicy(o.collectorManager, o.ctx.LowPowerMode)
	policy.Apply(o.ctx.Platform.Capabilities())
	o.collectorManager.initializePSUAvailability()
	refresher.SetHook(policy.Apply)
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("PSU inventory watcher", r)
			}
		}()
		watchPSUInventory(ctx, refresher)
	})
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Capability refresher goroutine", r)
			}
		}()
		refresher.Start(ctx)
	})
}

// shutdown performs graceful shutdown of all running subsystems and waits for background goroutines.
func (o *Orchestrator) shutdown(apiServer *api.Server, wg *sync.WaitGroup) {
	// Stop accepting API requests before controllers restore hardware state.
	if apiServer != nil {
		apiServer.Stop()
	}

	// Stop fan controller (restores fans to automatic mode)
	if o.fanController != nil {
		o.fanController.Shutdown()
		logger.Info("Fan controller shut down")
	}

	// Stop CPU controller (restores original governor)
	if o.cpuController != nil {
		o.cpuController.Shutdown()
		o.cpuController = nil
		logger.Info("CPU controller shut down")
	}

	// Stop tuning controller (restores original parameters)
	if o.tuningController != nil {
		o.tuningController.Shutdown()
		o.tuningController = nil
		logger.Info("Tuning controller shut down")
	}

	// Close the agent's Docker controller if it was started
	if o.agentDocker != nil {
		if err := o.agentDocker.Close(); err != nil {
			logger.Warning("Agent Docker controller close failed: %v", err)
		}
		o.agentDocker = nil
		logger.Info("Agent Docker controller closed")
	}

	// Stop advertising via mDNS (sends goodbye packets) before other
	// services wind down so discovery clients drop the entry promptly.
	if o.discoveryService != nil {
		o.discoveryService.Shutdown()
		o.discoveryService = nil
		logger.Info("Discovery service stopped")
	}

	// Stop MQTT client if running
	if o.mqttClient != nil {
		o.mqttClient.Disconnect()
		logger.Info("MQTT client disconnected")
	}

	// Stop all collectors via manager
	if o.collectorManager != nil {
		o.shutdownCollectors()
	}

	// Wait for all goroutines to complete
	if wg != nil {
		logger.Info("Waiting for all goroutines to complete...")
		wg.Wait()
	}

	logger.Success("Shutdown complete")
}

// shutdownCollectors bounds the wait for collector-owned resources. The
// orchestrator's separate worker group can still finish normally on timeout.
func (o *Orchestrator) shutdownCollectors() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if stopping := o.collectorManager.Shutdown(ctx); len(stopping) != 0 {
		logger.Warning("Collector shutdown timed out while stopping: %v", stopping)
	}
}

// RunMCPStdio starts the agent with MCP over STDIO transport for local AI client integration.
// It starts collectors and the API server's cache (for data) but does NOT start the HTTP server.
// The MCP server communicates exclusively via stdin/stdout using newline-delimited JSON.
// This is designed to be spawned by MCP clients like Claude Desktop running locally on the Unraid server.
func (o *Orchestrator) RunMCPStdio() error {
	logger.Info("Starting Unraid Management Agent v%s (MCP STDIO mode)", o.ctx.Version)

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize collector manager and register all collectors
	o.collectorManager = NewCollectorManager(o.ctx, &sync.WaitGroup{})
	// One icon resolver serves the collectors and the API, sharing its caches.
	icons := resourceicon.NewHost()
	o.collectorManager.SetResourceIcons(icons)

	// OS-resilience: detect capabilities (OS sources and hardware, #261) and
	// wire the status-change notifier to the bus.
	refresher := o.detectCapabilities()

	o.collectorManager.RegisterAllCollectors()

	// Initialize API server for cache/subscriptions only (no HTTP)
	apiServer := api.NewServerWithCollectorManager(o.ctx, o.collectorManager)
	apiServer.SetResourceIcons(icons)
	apiServer.StartSubscriptions()

	// Wait for subscriptions to be fully wired (deterministic, replaces time.Sleep)
	<-apiServer.Ready()
	logger.Success("API server subscriptions ready (cache mode)")

	// Apply the hardware policy, then start all enabled collectors so the cache gets populated
	o.startCapabilityRefresher(ctx, &wg, refresher)
	apiServer.SetCapabilityRefresher(refresher)
	enabledCount := o.collectorManager.StartAll()
	logger.Success("%d collectors started for MCP STDIO", enabledCount)

	// Initialize MCP server
	toolPolicyStore := domain.NewToolPolicyStore("", o.ctx.ToolPolicy)
	if err := toolPolicyStore.Load(); err != nil {
		cancel()
		apiServer.Stop()
		o.shutdownCollectors()
		wg.Wait()
		return fmt.Errorf("failed to load tool policy: %w", err)
	}
	apiServer.SetToolPolicyStore(toolPolicyStore)

	mcpServer := mcp.NewServer(o.ctx, apiServer)
	mcpServer.SetToolPolicyStore(toolPolicyStore)
	if err := mcpServer.Initialize(); err != nil {
		cancel()
		apiServer.Stop()
		o.shutdownCollectors()
		wg.Wait()
		return fmt.Errorf("failed to initialize MCP server: %w", err)
	}

	// Initialize alerting engine for STDIO mode
	alertStore := alerting.NewStore("")
	alertEngine := alerting.NewEngine(alertStore, apiServer)
	apiServer.SetAlertEngine(alertEngine, alertStore)
	mcpServer.SetAlertEngine(alertEngine, alertStore)
	o.applyAlertFloors(alertEngine)
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Alerting engine goroutine (STDIO)", r)
			}
		}()
		alertEngine.Start(ctx)
	})
	logger.Success("Alerting engine started (STDIO mode)")

	// Initialize watchdog for STDIO mode
	watchdogStore := watchdog.NewStore("")
	watchdogRunner := watchdog.NewRunner(watchdogStore)
	watchdog.SetDockerProvider(apiServer)
	apiServer.SetWatchdog(watchdogRunner, watchdogStore)
	mcpServer.SetWatchdog(watchdogRunner, watchdogStore)
	wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("Watchdog goroutine (STDIO)", r)
			}
		}()
		watchdogRunner.Start(ctx)
	})
	logger.Success("Watchdog started (STDIO mode)")

	// Initialize fan controller for STDIO mode
	fanCtrl := controllers.NewFanController()
	if err := fanCtrl.Initialize(); err != nil {
		logger.Warning("Fan controller initialization failed (STDIO mode): %v", err)
	} else {
		o.fanController = fanCtrl
		apiServer.SetFanController(fanCtrl)
		mcpServer.SetFanController(fanCtrl)
		logger.Success("Fan controller initialized (STDIO mode)")
	}

	// Initialize CPU controller for STDIO mode
	cpuCtrl := controllers.NewCPUController()
	if err := cpuCtrl.Initialize(); err != nil {
		logger.Warning("CPU controller initialization failed (STDIO mode): %v", err)
	} else {
		o.cpuController = cpuCtrl
		apiServer.SetCPUController(cpuCtrl)
		mcpServer.SetCPUController(cpuCtrl)
		logger.Success("CPU controller initialized (STDIO mode)")
	}

	// Initialize tuning controller for STDIO mode
	tuningCtrl := controllers.NewTuningController()
	if err := tuningCtrl.Initialize(); err != nil {
		logger.Warning("Tuning controller initialization failed (STDIO mode): %v", err)
	} else {
		o.tuningController = tuningCtrl
		apiServer.SetTuningController(tuningCtrl)
		mcpServer.SetTuningController(tuningCtrl)
		logger.Success("Tuning controller initialized (STDIO mode)")
	}

	// Cancel context on shutdown signals (SIGTERM, SIGINT)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Run MCP over STDIO (blocks until context cancelled or pipe closed)
	logger.Info("MCP STDIO transport ready — waiting for client")
	err := mcpServer.RunSTDIO(ctx)

	// Graceful cleanup
	logger.Info("MCP STDIO transport stopped, cleaning up...")
	// Release context-bound workers (capability refresher, alerting, watchdog)
	// before waiting for them.
	cancel()
	if o.fanController != nil {
		o.fanController.Shutdown()
	}
	apiServer.Stop()
	o.shutdownCollectors()
	wg.Wait()
	logger.Info("MCP STDIO shutdown complete")

	return err
}

// initializeDiscovery sets up mDNS/zeroconf advertising so integrations can
// auto-discover the agent. Failures are logged but never fatal — discovery is
// an optional convenience that must not block startup.
func (o *Orchestrator) initializeDiscovery(ctx context.Context) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unraid"
	}

	svc := discovery.NewService(o.ctx.DiscoveryConfig, hostname, o.ctx.Port, o.ctx.Version, o.ctx.BindAddress, o.ctx.TLSEnabled())
	authEnabled := o.ctx.AuthEnabled(o.tokenStore != nil && o.tokenStore.HasActiveTokens())
	svc.SetAuthEnabled(authEnabled)
	svc.SetMCPDisabled(o.ctx.MCPDisabled)
	if err := svc.Start(ctx); err != nil {
		logger.Warning("Discovery service disabled: %v", err)
		return
	}
	o.discoveryService = svc
}

// watchDiscoveryAuth keeps mDNS mcp_auth=bearer|none synchronized with runtime
// managed token creations, revocations, and expirations.
func (o *Orchestrator) watchDiscoveryAuth(ctx context.Context, svc *discovery.Service) {
	if svc == nil || o.tokenStore == nil {
		return
	}

	changed := make(chan struct{}, 1)
	o.tokenStore.SetOnChange(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer o.tokenStore.SetOnChange(nil)

	var (
		timer   *time.Timer
		timerCh <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerCh = nil
		}
	}
	defer stopTimer()

	syncState := func() {
		stopTimer()
		authEnabled := o.ctx.AuthEnabled(o.tokenStore.HasActiveTokens())
		svc.SetAuthEnabled(authEnabled)
		if strings.TrimSpace(o.ctx.APIToken) == "" {
			if nextExp, ok := o.tokenStore.NextExpiration(); ok {
				wait := max(time.Until(nextExp)+50*time.Millisecond, 10*time.Millisecond)
				timer = time.NewTimer(wait)
				timerCh = timer.C
			}
		}
	}

	syncState()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			syncState()
		case <-timerCh:
			timer = nil
			timerCh = nil
			syncState()
		}
	}
}

// initializeMQTT sets up the MQTT client and starts publishing events.
func (o *Orchestrator) initializeMQTT(ctx context.Context, wg *sync.WaitGroup, apiServer *api.Server) {
	// Get hostname for MQTT client
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unraid"
	}

	// Convert domain config to DTO config
	mqttConfig := o.ctx.MQTTConfig.ToDTOConfig()

	// Create MQTT client
	o.mqttClient = mqtt.NewClient(mqttConfig, hostname, o.ctx.Version, o.ctx)

	// Always expose the MQTT client to the API server and wire the event
	// subscriber whenever MQTT is enabled, even if the broker is not reachable
	// yet at boot (#387). While disconnected, the subscriber skips publishes and
	// Dynamic-mode demand remains inactive until handleConnect() fires.
	apiServer.SetMQTTClient(o.mqttClient)

	ready := make(chan struct{})
	var readyOnce sync.Once
	signalReady := func() { readyOnce.Do(func() { close(ready) }) }
	wg.Go(func() {
		defer signalReady()
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("MQTT subscriber goroutine", r)
			}
		}()
		o.subscribeMQTTEvents(ctx, apiServer, signalReady)
	})
	select {
	case <-ready:
	case <-ctx.Done():
		return
	}

	// Connect to broker (background retry when AutoReconnect is enabled).
	if err := o.mqttClient.Connect(ctx); err != nil {
		logger.Error("Failed to connect to MQTT broker: %v", err)
		return
	}

	logger.Info("MQTT client connecting to %s", o.ctx.MQTTConfig.Broker)
}

// mqttBinding connects a topic to its MQTT publish function.
type mqttBinding struct {
	telemetry []string
	topicName string
	msgType   reflect.Type
	handle    func(any)
}

// mqttBind creates a type-safe mqttBinding using generics.
func mqttBind[T any](topic domain.Topic[T], fn func(T) error, telemetry ...string) mqttBinding {
	return mqttBinding{
		telemetry: telemetry,
		topicName: topic.Name,
		msgType:   reflect.TypeFor[T](),
		handle: func(v any) {
			if err := fn(v.(T)); err != nil {
				logger.Debug("MQTT: Failed to publish %T: %v", v, err)
			}
		},
	}
}

// mqttDemand returns the MQTT connection-state handler of Dynamic mode: the
// collectors MQTT publishes are active while the broker is connected.
func mqttDemand(demand *scheduler.Demand, bound map[string]bool) func(connected bool) {
	return func(connected bool) { demand.SetMQTT(connected, bound) }
}

// subscribeMQTTEvents subscribes to collector events and publishes them via MQTT.
func (o *Orchestrator) subscribeMQTTEvents(ctx context.Context, _ *api.Server, subscribed ...func()) {
	if o.mqttClient == nil {
		logger.Debug("MQTT: Skipping event subscription — client is nil")
		return
	}

	logger.Info("MQTT: Starting event subscription...")

	bindings := []mqttBinding{
		mqttBind(constants.TopicSystemUpdate, o.mqttClient.PublishSystemInfo, mqtt.TopicSystem),
		mqttBind(constants.TopicArrayStatusUpdate, o.mqttClient.PublishArrayStatus, mqtt.TopicArray),
		mqttBind(constants.TopicDiskListUpdate, o.mqttClient.PublishDisks, mqtt.TopicDisks),
		mqttBind(constants.TopicShareListUpdate, o.mqttClient.PublishShares, mqtt.TopicShares),
		mqttBind(constants.TopicContainerListUpdate, func(v []*dto.ContainerInfo) error {
			containers := make([]dto.ContainerInfo, len(v))
			for i, c := range v {
				containers[i] = *c
			}
			return o.mqttClient.PublishContainers(containers)
		}, mqtt.TopicContainers),
		mqttBind(constants.TopicVMListUpdate, func(v []*dto.VMInfo) error {
			vms := make([]dto.VMInfo, len(v))
			for i, vm := range v {
				vms[i] = *vm
			}
			return o.mqttClient.PublishVMs(vms)
		}, mqtt.TopicVMs),
		mqttBind(constants.TopicPSUStatusUpdate, o.mqttClient.PublishPSUStatus, mqtt.TopicPSU),
		mqttBind(constants.TopicUPSStatusUpdate, o.mqttClient.PublishUPSStatus, mqtt.TopicUPS),
		mqttBind(constants.TopicGPUMetricsUpdate, o.mqttClient.PublishGPUMetrics, mqtt.TopicGPU),
		mqttBind(constants.TopicNetworkListUpdate, o.mqttClient.PublishNetworkInfo, mqtt.TopicNetwork),
		mqttBind(constants.TopicNotificationsUpdate, o.mqttClient.PublishNotifications, mqtt.TopicNotifications, mqtt.TopicNotificationEvent),
		mqttBind(constants.TopicZFSPoolsUpdate, o.mqttClient.PublishZFSPools, mqtt.TopicZFSPools),
		mqttBind(constants.TopicNUTStatusUpdate, o.mqttClient.PublishNUTStatus, mqtt.TopicNUT),
		mqttBind(constants.TopicHardwareUpdate, o.mqttClient.PublishHardwareInfo, mqtt.TopicHardware),
		mqttBind(constants.TopicRegistrationUpdate, o.mqttClient.PublishRegistration, mqtt.TopicRegistration),
		mqttBind(constants.TopicUnassignedDevicesUpdate, o.mqttClient.PublishUnassignedDevices, mqtt.TopicUnassigned),
		mqttBind(constants.TopicZFSDatasetsUpdate, o.mqttClient.PublishZFSDatasets, mqtt.TopicZFSDatasets),
		mqttBind(constants.TopicZFSSnapshotsUpdate, o.mqttClient.PublishZFSSnapshots, mqtt.TopicZFSSnapshots),
		mqttBind(constants.TopicZFSARCStatsUpdate, o.mqttClient.PublishZFSARCStats, mqtt.TopicZFSARC),
		mqttBind(constants.TopicFanControlUpdate, o.mqttClient.PublishFanControlStatus, mqtt.TopicFanControl),
	}

	topics := make([]string, 0, len(bindings))
	dispatch := make(map[reflect.Type]func(any), len(bindings))
	bound := map[string]bool{}
	for _, b := range bindings {
		if !o.mqttClient.TelemetryEnabled(b.telemetry...) {
			continue
		}
		topics = append(topics, b.topicName)
		dispatch[b.msgType] = b.handle
		if name, ok := scheduler.CollectorForTopic(b.topicName); ok {
			bound[name] = true
		}
	}

	// In Dynamic mode the collectors MQTT publishes are active while the
	// broker is connected.
	if o.collectorManager != nil && o.collectorManager.Dynamic() {
		// Registration delivers the current state, ordered with later changes.
		o.mqttClient.SetConnectionStateHandler(mqttDemand(o.collectorManager.Demand(), bound))
	}

	ch := o.ctx.Hub.Sub(topics...)
	defer o.ctx.Hub.Unsub(ch)
	if len(subscribed) > 0 {
		subscribed[0]()
	}

	for {
		select {
		case <-ctx.Done():
			logger.Info("MQTT: Event subscription stopping")
			return
		case msg := <-ch:
			if o.mqttClient == nil || !o.mqttClient.IsConnected() {
				continue
			}
			if handler, ok := dispatch[reflect.TypeOf(msg)]; ok {
				handler(msg)
			}
		}
	}
}
