// Package mqtt provides MQTT client functionality for the Unraid Management Agent.
// It enables publishing system metrics and events to MQTT brokers for integration
// with home automation systems like Home Assistant.
package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// defaultConnectRetryInterval is the delay between initial connection attempts
// when AutoReconnect is enabled and the broker is not yet reachable.
const defaultConnectRetryInterval = 10 * time.Second

// Client represents an MQTT client that publishes Unraid metrics and events.
type Client struct {
	// PSU state ordering is independent of the bounded discovery worker.
	psuDiscoveryMu      sync.Mutex
	psuDiscoveryPending *psuDiscoveryUpdate
	psuDiscoveryRunning bool
	psuDiscoveryIDs     map[string]bool // owned exclusively by the discovery worker
	psuMu               sync.Mutex
	config              *dto.MQTTConfig
	client              pahomqtt.Client
	clientMu            sync.RWMutex
	mu                  sync.RWMutex
	connected           atomic.Bool
	startTime           time.Time
	lastConnect         *time.Time
	lastDisconn         *time.Time
	lastError           string
	msgSent             atomic.Int64
	msgErrors           atomic.Int64
	deviceInfo          *dto.HADeviceInfo
	hostname            string
	agentVersion        string
	tracker             *discoveryTracker
	domainCtx           *domain.Context // domain context for controllers (array, system)

	// Notification event tracking. seenNotifications holds IDs already
	// emitted as HA events; notifSeeded guards against replaying the
	// existing backlog as events on the first collection cycle.
	notifMu           sync.Mutex
	seenNotifications map[string]bool
	notifSeeded       bool

	// connectCancel cancels the context for goroutines spawned by handleConnect.
	// Protected by mu.
	connectCancel  context.CancelFunc
	connectContext context.Context // protected by mu; cancels work from the prior connection
	// retryCancel and retryDone manage an active background initial-connect retry loop.
	// Protected by mu.
	retryCancel          context.CancelFunc
	retryDone            chan struct{}
	connectRetryInterval time.Duration
	// zfsPublishMu orders legacy retained deletions against writes to the
	// aggregate topic that used to share the same per-pool address.
	zfsPublishMu sync.Mutex
	zfsPublished map[string]bool
	// onConnState receives every connection state change. connStateMu
	// guards it and serialises its calls, so they arrive in order.
	onConnState func(connected bool)
	connStateMu sync.Mutex

	// remoteShareSources maps a sanitized remote-share ID (used in MQTT switch
	// command topics) back to the share's source identifier so incoming
	// mount/unmount commands can be routed to the controller. Rebuilt on each
	// unassigned discovery publish.
	remoteShareMu      sync.RWMutex
	remoteShareSources map[string]string

	// remoteSharePublishMu serializes background remote-share state republishing
	// to ensure rapid command sequences (e.g. mount/unmount) publish in correct order.
	remoteSharePublishMu sync.Mutex
}

// setRemoteShareSources atomically replaces the remote-share ID→source map.
func (c *Client) setRemoteShareSources(m map[string]string) {
	c.remoteShareMu.Lock()
	c.remoteShareSources = m
	c.remoteShareMu.Unlock()
}

// lookupRemoteShareSource resolves a sanitized remote-share ID to its source,
// returning an empty string if unknown.
func (c *Client) lookupRemoteShareSource(shareID string) string {
	c.remoteShareMu.RLock()
	defer c.remoteShareMu.RUnlock()
	return c.remoteShareSources[shareID]
}

func normalizeQoS(qos int) byte {
	switch qos {
	case 0, 1, 2:
		return byte(qos)
	default:
		return 0
	}
}

// NewClient creates a new MQTT client with the given configuration.
func NewClient(config *dto.MQTTConfig, hostname, agentVersion string, domainCtx *domain.Context) *Client {
	clientConfig := *config
	clientConfig.DisabledTopics = slices.Clone(config.DisabledTopics)
	return &Client{
		config:         &clientConfig,
		hostname:       hostname,
		agentVersion:   agentVersion,
		tracker:        newDiscoveryTracker(),
		domainCtx:      domainCtx,
		connectContext: context.Background(),
		deviceInfo: &dto.HADeviceInfo{
			Identifiers:  []string{fmt.Sprintf("unraid_%s", discoveryHostID(hostname))},
			Name:         hostname,
			Manufacturer: "Lime Technology",
			Model:        "Unraid Server",
			SWVersion:    agentVersion,
		},
	}
}

// DefaultClientID is the default MQTT client ID. ResolveClientID appends the
// hostname to it so agents on several servers can share a broker.
const DefaultClientID = "unraid-management-agent"

// clientID returns the client ID sent to the broker. See ResolveClientID.
func (c *Client) clientID() string {
	return ResolveClientID(c.config.ClientID, c.hostname)
}

// ResolveClientID returns the MQTT client ID to use. A broker allows one
// connection per client ID, so agents on several servers sharing the default
// ID would keep disconnecting each other. An empty or default ID therefore
// becomes "unraid-management-agent-<hostname>", with the hostname unchanged
// so distinct hostnames never map to the same ID. Any other configured ID is
// used exactly as set.
func ResolveClientID(configured, hostname string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" && trimmed != DefaultClientID {
		return configured
	}
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return DefaultClientID
	}
	return DefaultClientID + "-" + hostname
}

// Connect establishes a connection to the MQTT broker.
// When AutoReconnect is enabled, initial connection attempts run in the
// background with a 10-second retry interval so startup never blocks while the
// broker is unavailable. When AutoReconnect is false, Connect performs a single
// attempt without holding the client mutex across network I/O.
func (c *Client) Connect(ctx context.Context) error {
	if !c.config.Enabled {
		return nil
	}

	cleanSession := c.config.CleanSession
	if !cleanSession && c.shouldReconcileRetained() {
		// MQTT 3.1.1 retained reconciliation subscribes to wildcard cleanup filters
		// without unsubscribing after replay completes, relying on CleanSession=true
		// so the broker expires those temporary subscriptions on disconnect.
		logger.Info("MQTT: Enabling clean session for retained record reconciliation (configured clean_session=false overridden)")
		cleanSession = true
	}

	opts := pahomqtt.NewClientOptions()
	opts.AddBroker(c.config.Broker)
	opts.SetClientID(c.clientID())
	opts.SetCleanSession(cleanSession)
	opts.SetAutoReconnect(c.config.AutoReconnect)
	opts.SetConnectTimeout(time.Duration(c.config.ConnectTimeout) * time.Second)
	opts.SetWriteTimeout(5 * time.Second)
	opts.SetKeepAlive(time.Duration(c.config.KeepAlive) * time.Second)

	if c.config.Username != "" {
		opts.SetUsername(c.config.Username)
	}
	if c.config.Password != "" {
		opts.SetPassword(c.config.Password)
	}

	// Set will message for availability
	availabilityTopic := c.buildTopic("availability")
	opts.SetWill(availabilityTopic, "offline", normalizeQoS(c.config.QoS), true)

	// Connection handlers
	opts.SetOnConnectHandler(func(_ pahomqtt.Client) {
		c.handleConnect()
	})

	opts.SetConnectionLostHandler(func(_ pahomqtt.Client, err error) {
		c.handleDisconnect(err)
	})

	opts.SetReconnectingHandler(func(_ pahomqtt.Client, _ *pahomqtt.ClientOptions) {
		logger.Debug("MQTT: Attempting to reconnect...")
	})

	pahoClient := pahomqtt.NewClient(opts)

	c.mu.Lock()
	if c.retryCancel != nil {
		c.retryCancel()
		c.retryCancel = nil
	}
	prevRetryDone := c.retryDone
	c.retryDone = nil
	c.clientMu.Lock()
	c.client = pahoClient
	c.clientMu.Unlock()
	c.startTime = time.Now()
	retryCtx, retryCancel := context.WithCancel(ctx)
	c.retryCancel = retryCancel

	if c.config.AutoReconnect {
		interval := c.connectRetryInterval
		if interval <= 0 {
			interval = defaultConnectRetryInterval
		}
		done := make(chan struct{})
		c.retryDone = done
		c.mu.Unlock()

		if prevRetryDone != nil {
			<-prevRetryDone
		}

		logger.Info("MQTT: Connecting to broker %s as client %q...", c.config.Broker, c.clientID())
		go c.connectWithRetry(retryCtx, pahoClient, interval, done)
		return nil
	}
	c.mu.Unlock()

	if prevRetryDone != nil {
		<-prevRetryDone
	}

	logger.Info("MQTT: Connecting to broker %s as client %q...", c.config.Broker, c.clientID())

	token := pahoClient.Connect()

	// Wait for either the broker acknowledgment or caller cancellation without holding c.mu.
	select {
	case <-retryCtx.Done():
		pahoClient.Disconnect(250)
		c.mu.Lock()
		c.lastError = retryCtx.Err().Error()
		c.mu.Unlock()
		return fmt.Errorf("connection cancelled: %w", retryCtx.Err())
	case <-token.Done():
		if token.Error() != nil {
			c.mu.Lock()
			c.lastError = token.Error().Error()
			c.mu.Unlock()
			return fmt.Errorf("failed to connect: %w", token.Error())
		}
	}

	return nil
}

// connectWithRetry retries the initial broker connection until it succeeds or
// ctx is cancelled, never holding c.mu while waiting on network I/O or timers.
func (c *Client) connectWithRetry(ctx context.Context, pahoClient pahomqtt.Client, interval time.Duration, done chan struct{}) {
	defer close(done)
	defer func() {
		if r := recover(); r != nil {
			logger.LogPanicWithStack("MQTT initial connect retry goroutine", r)
		}
	}()

	var lastLoggedErr string
	for {
		if ctx.Err() != nil {
			pahoClient.Disconnect(250)
			return
		}

		token := pahoClient.Connect()
		select {
		case <-ctx.Done():
			pahoClient.Disconnect(250)
			return
		case <-token.Done():
		}

		if err := token.Error(); err == nil {
			return
		} else {
			errMsg := err.Error()
			c.mu.Lock()
			c.lastError = errMsg
			c.mu.Unlock()
			if errMsg != lastLoggedErr {
				logger.Warning("MQTT: Failed to connect to broker %s (retrying every %s): %v", c.config.Broker, interval, err)
				lastLoggedErr = errMsg
			} else {
				logger.Debug("MQTT: Still unable to connect to broker %s (retrying in %s): %v", c.config.Broker, interval, err)
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			pahoClient.Disconnect(250)
			return
		case <-timer.C:
		}
	}
}

// handleConnect is called when connection is established.
func (c *Client) handleConnect() {
	c.mu.Lock()
	// Cancel any goroutines from a previous connection cycle.
	if c.connectCancel != nil {
		c.connectCancel()
	}
	c.zfsPublishMu.Lock()
	clear(c.zfsPublished)
	c.zfsPublishMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	c.connectCancel = cancel
	c.connectContext = ctx
	c.connected.Store(true)
	now := time.Now()
	c.lastConnect = &now
	c.lastError = ""
	c.mu.Unlock()
	c.notifyConnState()

	logger.Success("MQTT: Connected to broker %s", c.config.Broker)

	// Publish availability
	availabilityTopic := c.buildTopic("availability")
	_ = c.publish(availabilityTopic, "online", true)

	// Reconcile retained records and publish Home Assistant discovery if enabled
	c.clientMu.RLock()
	hasClient := c.client != nil
	c.clientMu.RUnlock()
	if hasClient && (c.config.HomeAssistantMode || c.shouldReconcileRetained()) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogPanicWithStack("MQTT HA discovery goroutine", r)
				}
			}()
			// Run reconciliation, discovery, initial states, then subscribe — sequentially —
			// so command subscriptions exist only after discovery completes.
			if ctx.Err() != nil {
				return
			}
			c.reconcileRetained(ctx)
			if ctx.Err() != nil || !c.config.HomeAssistantMode {
				return
			}
			c.publishHADiscovery()
			if ctx.Err() != nil {
				return
			}
			c.publishServiceStates(ctx)
			if ctx.Err() != nil {
				return
			}
			c.subscribeCommandTopics()
			c.refreshReadOnlyServiceStates(ctx, time.Minute)
		}()
	}
}

// handleDisconnect is called when connection is lost.
func (c *Client) handleDisconnect(err error) {
	c.mu.Lock()
	if c.client != nil && c.client.IsConnectionOpen() {
		// The library dispatches loss and reconnect callbacks independently.
		// A delayed loss callback must not cancel the open session's work.
		c.mu.Unlock()
		return
	}
	c.connected.Store(false)
	now := time.Now()
	c.lastDisconn = &now
	if err != nil {
		c.lastError = err.Error()
	}

	// Cancel any in-flight connect goroutines.
	if c.connectCancel != nil {
		c.connectCancel()
		c.connectCancel = nil
	}
	c.mu.Unlock()
	c.notifyConnState()

	if err != nil {
		logger.Warning("MQTT: Connection lost: %v", err)
	} else {
		logger.Info("MQTT: Disconnected from broker")
	}
}

// Disconnect closes the MQTT connection gracefully and stops any active
// background initial-connect retry loop.
func (c *Client) Disconnect() {
	c.mu.Lock()
	if c.retryCancel != nil {
		c.retryCancel()
		c.retryCancel = nil
	}
	retryDone := c.retryDone
	c.retryDone = nil

	// Cancel any in-flight connect goroutines.
	if c.connectCancel != nil {
		c.connectCancel()
		c.connectCancel = nil
	}

	c.clientMu.RLock()
	pahoClient := c.client
	c.clientMu.RUnlock()
	wasConnected := pahoClient != nil && pahoClient.IsConnected()
	if wasConnected {
		c.connected.Store(false)
	}
	c.mu.Unlock()

	if wasConnected {
		// Publish offline status before tearing down the socket.
		availabilityTopic := c.buildTopic("availability")
		_ = c.publish(availabilityTopic, "offline", true)
	}
	if pahoClient != nil {
		pahoClient.Disconnect(250)
	}
	if retryDone != nil {
		<-retryDone
	}
	if wasConnected {
		c.notifyConnState()
		logger.Info("MQTT: Disconnected from broker")
	}
}

// SetConnectionStateHandler registers fn, calls it with the current
// connection state and then again on every state change. Calls are
// serialised and always pass the live state, so a change racing with the
// registration cannot leave fn with a stale value. fn must not call
// SetConnectionStateHandler. Dynamic collection mode uses it to run the
// published collectors at their active rate while the broker is connected
// (#280).
func (c *Client) SetConnectionStateHandler(fn func(connected bool)) {
	c.connStateMu.Lock()
	defer c.connStateMu.Unlock()
	c.onConnState = fn
	if fn != nil {
		fn(c.connected.Load())
	}
}

// notifyConnState calls the connection-state handler with the live state,
// without holding c.mu.
func (c *Client) notifyConnState() {
	c.connStateMu.Lock()
	defer c.connStateMu.Unlock()
	if c.onConnState != nil {
		c.onConnState(c.connected.Load())
	}
}

// IsConnected returns true if the client is connected to the broker.
func (c *Client) IsConnected() bool {
	return c.connected.Load()
}

// TestConnection tests the MQTT connection by attempting a quick connect/disconnect.
func (c *Client) TestConnection() error {
	if !c.IsConnected() {
		return fmt.Errorf("MQTT client is not connected")
	}

	// Publish a test message to verify the connection is working
	testTopic := fmt.Sprintf("%s/test", c.config.TopicPrefix)
	testPayload := map[string]any{
		"test":      true,
		"timestamp": time.Now().Unix(),
	}

	if err := c.publishJSON(testTopic, testPayload); err != nil {
		return fmt.Errorf("failed to publish test message: %w", err)
	}

	return nil
}

// GetStatus returns the current MQTT client status.
func (c *Client) GetStatus() *dto.MQTTStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var uptime int64
	if !c.startTime.IsZero() && c.connected.Load() {
		uptime = int64(time.Since(c.startTime).Seconds())
	}

	return &dto.MQTTStatus{
		Connected:      c.connected.Load(),
		Enabled:        c.config.Enabled,
		Broker:         c.config.Broker,
		ClientID:       c.clientID(),
		TopicPrefix:    c.config.TopicPrefix,
		LastConnected:  c.lastConnect,
		LastDisconnect: c.lastDisconn,
		LastError:      c.lastError,
		MessagesSent:   c.msgSent.Load(),
		MessagesErrors: c.msgErrors.Load(),
		Uptime:         uptime,
		Timestamp:      time.Now(),
	}
}

// GetConfig returns the current MQTT configuration (without password).
func (c *Client) GetConfig() *dto.MQTTConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()

	// Return a copy without the password
	return &dto.MQTTConfig{
		Enabled:           c.config.Enabled,
		Broker:            c.config.Broker,
		ClientID:          c.config.ClientID,
		Username:          c.config.Username,
		TopicPrefix:       c.config.TopicPrefix,
		QoS:               c.config.QoS,
		RetainMessages:    c.config.RetainMessages,
		DisableCommands:   c.config.DisableCommands,
		DisabledTopics:    slices.Clone(c.config.DisabledTopics),
		ConnectTimeout:    c.config.ConnectTimeout,
		KeepAlive:         c.config.KeepAlive,
		CleanSession:      c.config.CleanSession,
		AutoReconnect:     c.config.AutoReconnect,
		HomeAssistantMode: c.config.HomeAssistantMode,
		HADiscoveryPrefix: c.config.HADiscoveryPrefix,
	}
}

// GetTopics returns the MQTT topics used by the client.
func (c *Client) GetTopics() *dto.MQTTTopics {
	return &dto.MQTTTopics{
		Status:            c.buildTopic("status"),
		System:            c.buildTopic("system"),
		Array:             c.buildTopic("array"),
		Disks:             c.buildTopic("disks"),
		Containers:        c.buildTopic("docker/containers"),
		VMs:               c.buildTopic("vm/list"),
		UPS:               c.buildTopic("ups"),
		GPU:               c.buildTopic("gpu"),
		Network:           c.buildTopic("network"),
		Shares:            c.buildTopic("shares"),
		Notification:      c.buildTopic("notifications"),
		NotificationEvent: c.buildTopic("notifications/event"),
		ZFSPools:          c.buildTopic("zfs/pools"),
		Availability:      c.buildTopic("availability"),
		NUT:               c.buildTopic("nut/status"),
		Hardware:          c.buildTopic("hardware"),
		Registration:      c.buildTopic("registration"),
		Unassigned:        c.buildTopic("unassigned/devices"),
		ZFSDatasets:       c.buildTopic("zfs/datasets"),
		ZFSSnapshots:      c.buildTopic("zfs/snapshots"),
		ZFSARC:            c.buildTopic("zfs/arc"),
	}
}

// PublishSystemInfo publishes system information to MQTT.
func (c *Client) PublishSystemInfo(info *dto.SystemInfo) error {
	if !c.shouldPublishTopic(TopicSystem) {
		return nil
	}
	if err := c.publishJSON(c.buildTopic("system"), info); err != nil {
		return err
	}
	if info == nil {
		return nil
	}
	go c.publishFanDiscovery(info.Fans)
	return nil
}

// PublishArrayStatus publishes array status to MQTT.
func (c *Client) PublishArrayStatus(status *dto.ArrayStatus) error {
	if !c.shouldPublishTopic(TopicArray) {
		return nil
	}
	return c.publishJSON(c.buildTopic("array"), status)
}

// PublishDisks publishes disk information to MQTT.
func (c *Client) PublishDisks(disks []dto.DiskInfo) error {
	if !c.shouldPublishTopic(TopicDisks) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("disks"), disks)
	// Publish per-disk topics and HA discovery
	go c.publishDiskDiscovery(disks)
	return err
}

// PublishContainers publishes Docker container information to MQTT.
func (c *Client) PublishContainers(containers []dto.ContainerInfo) error {
	if !c.shouldPublishTopic(TopicContainers) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("docker/containers"), containers)
	// Publish per-container topics and HA discovery
	go c.publishContainerDiscovery(containers)
	return err
}

// PublishVMs publishes VM information to MQTT.
func (c *Client) PublishVMs(vms []dto.VMInfo) error {
	if !c.shouldPublishTopic(TopicVMs) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("vm/list"), vms)
	// Publish per-VM topics and HA discovery
	go c.publishVMDiscovery(vms)
	return err
}

// PublishUPSStatus publishes UPS status to MQTT.
func (c *Client) PublishUPSStatus(ups *dto.UPSStatus) error {
	if !c.shouldPublishTopic(TopicUPS) {
		return nil
	}
	return c.publishJSON(c.buildTopic("ups"), ups)
}

// PublishGPUMetrics publishes GPU metrics to MQTT.
func (c *Client) PublishGPUMetrics(gpus []*dto.GPUMetrics) error {
	if !c.shouldPublishTopic(TopicGPU) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("gpu"), gpus)
	// Publish per-GPU topics and HA discovery
	go c.publishGPUDiscovery(gpus)
	return err
}

// PublishNetworkInfo publishes network information to MQTT.
func (c *Client) PublishNetworkInfo(network []dto.NetworkInfo) error {
	if !c.shouldPublishTopic(TopicNetwork) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("network"), network)
	// Publish per-interface topics and HA discovery
	go c.publishNetworkDiscovery(network)
	return err
}

// PublishShares publishes share information to MQTT.
func (c *Client) PublishShares(shares []dto.ShareInfo) error {
	if !c.shouldPublishTopic(TopicShares) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("shares"), shares)
	// Publish per-share topics and HA discovery
	go c.publishShareDiscovery(shares)
	return err
}

// PublishNotifications publishes notifications to MQTT.
func (c *Client) PublishNotifications(notifications *dto.NotificationList) error {
	if !c.shouldPublishTopic(TopicNotifications, TopicNotificationEvent) {
		return nil
	}
	if c.TelemetryEnabled(TopicNotifications) {
		if err := c.publishJSON(c.buildTopic(TopicNotifications), notifications); err != nil {
			return err
		}
	}
	if notifications != nil && c.TelemetryEnabled(TopicNotificationEvent) {
		c.publishNewNotificationEvents(notifications.Notifications)
	}
	return nil
}

// publishNewNotificationEvents emits an HA event payload for each notification
// not previously seen. On the first cycle it seeds the seen-set without firing,
// so an agent restart does not replay the existing notification backlog as events.
func (c *Client) publishNewNotificationEvents(notifications []dto.Notification) {
	c.notifMu.Lock()
	if c.seenNotifications == nil {
		c.seenNotifications = make(map[string]bool)
	}

	var toFire []map[string]any

	for _, n := range notifications {
		// Only fire on active (unread) notifications with a stable ID.
		if n.ID == "" || n.Type == "archive" {
			continue
		}
		if c.seenNotifications[n.ID] {
			continue
		}
		c.seenNotifications[n.ID] = true

		if !c.notifSeeded {
			continue // seeding pass — record but don't fire
		}

		importance := n.Importance
		if importance != "alert" && importance != "warning" && importance != "info" {
			importance = "info"
		}
		// event_type selects the HA event class; all notification details are
		// carried as event attributes so automations have the full context.
		payload := map[string]any{
			"event_type":          importance,
			"id":                  n.ID,
			"title":               n.Title,
			"subject":             n.Subject,
			"description":         n.Description,
			"importance":          n.Importance,
			"type":                n.Type,
			"link":                n.Link,
			"timestamp":           n.Timestamp.Format(time.RFC3339),
			"formatted_timestamp": n.FormattedTimestamp,
		}
		toFire = append(toFire, payload)
	}
	c.notifSeeded = true
	c.notifMu.Unlock()

	topic := c.buildTopic("notifications/event")
	for _, p := range toFire {
		data, err := json.Marshal(p)
		if err != nil {
			logger.Warning("MQTT: Failed to marshal notification event: %v", err)
			continue
		}
		// Never retain event payloads — HA must not replay the last event on reconnect.
		if err := c.publish(topic, string(data), false); err != nil {
			logger.Warning("MQTT: Failed to publish notification event: %v", err)
		}
	}
}

// PublishZFSPools publishes ZFS pool information to MQTT.
func (c *Client) PublishZFSPools(pools []dto.ZFSPool) error {
	if !c.shouldPublishTopic(TopicZFSPools) {
		return nil
	}
	err := c.publishJSON(c.buildTopic(TopicZFSPools), pools)
	// Publish per-pool topics and HA discovery
	go c.publishZFSDiscovery(pools)
	return err
}

// PublishNUTStatus publishes NUT UPS status to MQTT.
func (c *Client) PublishNUTStatus(data *dto.NUTResponse) error {
	if !c.shouldPublishTopic(TopicNUT) {
		return nil
	}
	return c.publishJSON(c.buildTopic("nut/status"), data)
}

// PublishHardwareInfo publishes hardware information to MQTT.
func (c *Client) PublishHardwareInfo(info *dto.HardwareInfo) error {
	if !c.shouldPublishTopic(TopicHardware) {
		return nil
	}
	return c.publishJSON(c.buildTopic("hardware"), info)
}

// PublishRegistration publishes registration/license information to MQTT.
func (c *Client) PublishRegistration(reg *dto.Registration) error {
	if !c.shouldPublishTopic(TopicRegistration) {
		return nil
	}
	return c.publishJSON(c.buildTopic("registration"), reg)
}

// PublishUnassignedDevices publishes unassigned device information to MQTT.
func (c *Client) PublishUnassignedDevices(list *dto.UnassignedDeviceList) error {
	if !c.shouldPublishTopic(TopicUnassigned) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("unassigned/devices"), list)
	go c.publishUnassignedDiscovery(list)
	return err
}

// PublishZFSDatasets publishes ZFS dataset information to MQTT.
func (c *Client) PublishZFSDatasets(datasets []dto.ZFSDataset) error {
	if !c.shouldPublishTopic(TopicZFSDatasets) {
		return nil
	}
	err := c.publishJSON(c.buildTopic(TopicZFSDatasets), datasets)
	go c.publishZFSDatasetDiscovery(datasets)
	return err
}

// PublishZFSSnapshots publishes ZFS snapshot list to MQTT.
func (c *Client) PublishZFSSnapshots(snapshots []dto.ZFSSnapshot) error {
	if !c.shouldPublishTopic(TopicZFSSnapshots) {
		return nil
	}
	return c.publishJSON(c.buildTopic(TopicZFSSnapshots), snapshots)
}

// PublishZFSARCStats publishes ZFS ARC statistics to MQTT.
func (c *Client) PublishZFSARCStats(stats dto.ZFSARCStats) error {
	if !c.shouldPublishTopic(TopicZFSARC) {
		return nil
	}
	return c.publishJSON(c.buildTopic(TopicZFSARC), stats)
}

// PublishFanControlStatus publishes fan control status to MQTT.
func (c *Client) PublishFanControlStatus(status *dto.FanControlStatus) error {
	if !c.shouldPublishTopic(TopicFanControl) {
		return nil
	}
	err := c.publishJSON(c.buildTopic("fancontrol"), status)
	if status != nil {
		go c.publishFanControlDiscovery(status)
	}
	return err
}

// PublishCustom publishes a custom message to the specified topic. A nil qos or
// retained uses the configured default.
func (c *Client) PublishCustom(topic string, payload any, qos *int, retained *bool) error {
	if !c.shouldPublish() {
		return fmt.Errorf("MQTT client not connected")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		c.msgErrors.Add(1)
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}
	if qos == nil {
		qos = &c.config.QoS
	}
	if retained == nil {
		retained = &c.config.RetainMessages
	}
	return c.publishWithQoS(c.buildTopic(topic), string(data), normalizeQoS(*qos), *retained)
}

// shouldPublish checks if the client is ready to publish.
func (c *Client) shouldPublish() bool {
	return c.config.Enabled && c.connected.Load() && c.client != nil
}

// publish publishes a string payload to the specified topic.
func (c *Client) publish(topic, payload string, retained bool) error {
	return c.publishWithQoS(topic, payload, normalizeQoS(c.config.QoS), retained)
}

func (c *Client) publishWithQoS(topic, payload string, qos byte, retained bool) error {
	c.clientMu.RLock()
	pahoClient := c.client
	c.clientMu.RUnlock()
	if pahoClient == nil {
		return fmt.Errorf("MQTT client not initialized")
	}

	_, shared := sharedZFSPoolID(strings.TrimPrefix(topic, c.buildTopic("")))
	trackAggregate := retained && shared && !c.TelemetryEnabled(TopicZFSPools)
	if trackAggregate {
		c.zfsPublishMu.Lock()
		defer c.zfsPublishMu.Unlock()
	}

	token := pahoClient.Publish(topic, qos, retained, payload)
	completed := token.WaitTimeout(5 * time.Second)
	if trackAggregate && (!completed || token.Error() == nil) {
		// A timed-out write may still reach the broker. Protect the aggregate
		// from an older retained deletion unless the write definitely failed.
		if c.zfsPublished == nil {
			c.zfsPublished = make(map[string]bool)
		}
		c.zfsPublished[topic] = true
	}
	if !completed {
		c.msgErrors.Add(1)
		logger.Debug("MQTT: Publish to %s timed out after 5s", topic)
		return fmt.Errorf("MQTT publish to %s timed out after 5s", topic)
	}

	if token.Error() != nil {
		c.msgErrors.Add(1)
		logger.Debug("MQTT: Failed to publish to %s: %v", topic, token.Error())
		return token.Error()
	}

	c.msgSent.Add(1)
	logger.Debug("MQTT: Published to %s", topic)
	return nil
}

// publishJSON publishes a JSON-encoded payload to the specified topic.
func (c *Client) publishJSON(topic string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		c.msgErrors.Add(1)
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}

	return c.publish(topic, string(data), c.config.RetainMessages)
}

// buildTopic constructs a full topic path with the configured prefix.
func (c *Client) buildTopic(suffix string) string {
	if c.config.TopicPrefix == "" {
		return suffix
	}
	return fmt.Sprintf("%s/%s", c.config.TopicPrefix, suffix)
}

// NOTE: publishHADiscovery, publishHAEntity, and all per-item discovery
// methods are in ha_discovery.go

// TestConnection tests connectivity to an MQTT broker.
func TestConnection(broker, username, password, clientID string, timeout time.Duration) *dto.MQTTTestResponse {
	start := time.Now()

	if clientID == "" {
		clientID = "unraid-mqtt-test"
	}

	opts := pahomqtt.NewClientOptions()
	opts.AddBroker(broker)
	opts.SetClientID(clientID)
	opts.SetConnectTimeout(timeout)
	opts.SetCleanSession(true)
	opts.SetAutoReconnect(false)

	if username != "" {
		opts.SetUsername(username)
	}
	if password != "" {
		opts.SetPassword(password)
	}

	client := pahomqtt.NewClient(opts)
	token := client.Connect()
	token.Wait()

	latency := time.Since(start).Milliseconds()

	if token.Error() != nil {
		return &dto.MQTTTestResponse{
			Success:   false,
			Message:   fmt.Sprintf("Connection failed: %v", token.Error()),
			Latency:   latency,
			Timestamp: time.Now(),
		}
	}

	client.Disconnect(100)

	tlsEnabled := strings.HasPrefix(broker, "ssl://") || strings.HasPrefix(broker, "tls://")

	return &dto.MQTTTestResponse{
		Success:     true,
		Message:     "Connection successful",
		Latency:     latency,
		TLSEnabled:  tlsEnabled,
		ProtocolVer: "3.1.1",
		Timestamp:   time.Now(),
	}
}

// DefaultConfig returns the default MQTT configuration.
func DefaultConfig() *dto.MQTTConfig {
	return &dto.MQTTConfig{
		Enabled:           false,
		Broker:            "tcp://localhost:1883",
		ClientID:          DefaultClientID,
		TopicPrefix:       "unraid",
		QoS:               1,
		RetainMessages:    true,
		ConnectTimeout:    30,
		KeepAlive:         60,
		CleanSession:      true,
		AutoReconnect:     true,
		HomeAssistantMode: true,
		HADiscoveryPrefix: "homeassistant",
	}
}
