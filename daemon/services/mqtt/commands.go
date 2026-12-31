// Package mqtt provides MQTT client functionality for the Unraid Management Agent.
package mqtt

import (
	"encoding/json"
	"fmt"
	"strings"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// subscribeCommandTopics subscribes to all command topics for switches and buttons.
// Uses a combination of wildcard subscriptions for per-entity commands and
// direct subscriptions for fixed-path commands.
func (c *Client) subscribeCommandTopics() {
	if c.config.DisableCommands || c.client == nil || !c.client.IsConnected() {
		return
	}

	// Subscribe to all commands under cmd/# using the wildcard router
	cmdTopic := c.buildTopic("cmd/#")
	token := c.client.Subscribe(cmdTopic, normalizeQoS(c.config.QoS), func(_ pahomqtt.Client, msg pahomqtt.Message) {
		c.handleCommand(msg)
	})
	token.Wait()
	if token.Error() != nil {
		logger.Error("MQTT: Failed to subscribe to command topics: %v", token.Error())
		return
	}

	logger.Success("MQTT: Subscribed to command topic %s", cmdTopic)
}

// buildCommandTopic constructs a command topic for a specific entity.
func (c *Client) buildCommandTopic(parts ...string) string {
	suffix := "cmd/" + strings.Join(parts, "/")
	return c.buildTopic(suffix)
}

// handleCommand routes incoming MQTT command messages to the appropriate handler.
func (c *Client) handleCommand(msg pahomqtt.Message) {
	if c.config.DisableCommands {
		return
	}
	// The broker replays a retained message on every reconnect; a command
	// must act once, when it is sent.
	if msg.Retained() {
		logger.Warning("MQTT: Ignored a retained command message; publish commands without the retain flag")
		return
	}
	defer func() {
		if r := recover(); r != nil {
			logger.LogPanicWithStack("MQTT command handler", r)
		}
	}()

	topic := msg.Topic()
	payload := strings.TrimSpace(string(msg.Payload()))
	prefix := c.buildTopic("cmd/")

	if !strings.HasPrefix(topic, prefix) {
		return
	}

	// Strip prefix to get relative path: "docker/plex/set", "array/set", etc.
	relative := topic[len(prefix):]
	parts := strings.Split(relative, "/")

	logger.Info("MQTT: Command received: %s → %s", relative, payload)

	var err error

	switch {
	// Docker: docker/{name}/set (switch), docker/{name}/{action} (button)
	case len(parts) == 3 && parts[0] == "docker" && parts[2] == "set":
		err = c.execDockerSwitch(parts[1], payload)
	case len(parts) == 3 && parts[0] == "docker":
		err = c.execDockerButton(parts[1], parts[2])

	// VM: vm/{name}/set (switch), vm/{name}/{action} (button)
	case len(parts) == 3 && parts[0] == "vm" && parts[2] == "set":
		err = c.execVMSwitch(parts[1], payload)
	case len(parts) == 3 && parts[0] == "vm":
		err = c.execVMButton(parts[1], parts[2])

	// Array: array/set (switch)
	case len(parts) == 2 && parts[0] == "array" && parts[1] == "set":
		err = c.execArraySwitch(payload)

	// Parity: array/parity/{action} (buttons)
	case len(parts) == 3 && parts[0] == "array" && parts[1] == "parity":
		err = c.execParityButton(parts[2])

	// Disk: disk/{name}/spin_up, disk/{name}/spin_down (buttons)
	case len(parts) == 3 && parts[0] == "disk" && parts[2] == "spin_up":
		err = c.execDiskSpin(parts[1], "up")
	case len(parts) == 3 && parts[0] == "disk" && parts[2] == "spin_down":
		err = c.execDiskSpin(parts[1], "down")

	// Service: service/{name}/set (switch)
	case len(parts) == 3 && parts[0] == "service" && parts[2] == "set":
		err = c.execServiceSwitch(parts[1], payload)

	// Remote share: unassigned/remote/{id}/set (switch → mount/unmount)
	case len(parts) == 4 && parts[0] == "unassigned" && parts[1] == "remote" && parts[3] == "set":
		err = c.execRemoteShareSwitch(parts[2], payload)

	// System: system/reboot, system/shutdown (buttons)
	case len(parts) == 2 && parts[0] == "system":
		err = c.execSystemButton(parts[1])

	// Notifications: notifications/archive_all (button)
	case len(parts) == 2 && parts[0] == "notifications" && parts[1] == "archive_all":
		err = c.execArchiveAllNotifications()

	default:
		logger.Debug("MQTT: Unhandled command topic: %s", relative)
		return
	}

	// Publish result
	c.publishCommandResult(topic, err)
}

// publishCommandResult publishes a success/error result on the command topic.
func (c *Client) publishCommandResult(topic string, err error) {
	result := map[string]any{"success": err == nil}
	if err != nil {
		result["error"] = err.Error()
		logger.Error("MQTT: Command failed on %s: %v", topic, err)
	}
	data, jsonErr := json.Marshal(result)
	if jsonErr != nil {
		return
	}
	_ = c.publish(topic+"/result", string(data), false)
}

// --- Docker ---

func (c *Client) execDockerSwitch(nameID, payload string) error {
	ctrl := controllers.NewDockerController()
	defer func() {
		if err := ctrl.Close(); err != nil {
			logger.Debug("MQTT: Failed to close Docker controller: %v", err)
		}
	}()

	switch strings.ToUpper(payload) {
	case "ON":
		logger.Info("MQTT: Starting container %s", nameID)
		return ctrl.Start(nameID)
	case "OFF":
		logger.Info("MQTT: Stopping container %s", nameID)
		return ctrl.Stop(nameID)
	default:
		return fmt.Errorf("invalid docker switch payload: %s (expected ON/OFF)", payload)
	}
}

func (c *Client) execDockerButton(nameID, action string) error {
	ctrl := controllers.NewDockerController()
	defer func() {
		if err := ctrl.Close(); err != nil {
			logger.Debug("MQTT: Failed to close Docker controller: %v", err)
		}
	}()

	switch action {
	case "restart":
		logger.Info("MQTT: Restarting container %s", nameID)
		return ctrl.Restart(nameID)
	case "pause":
		logger.Info("MQTT: Pausing container %s", nameID)
		return ctrl.Pause(nameID)
	case "unpause":
		logger.Info("MQTT: Unpausing container %s", nameID)
		return ctrl.Unpause(nameID)
	default:
		return fmt.Errorf("unknown docker button action: %s", action)
	}
}

// --- VM ---

func (c *Client) execVMSwitch(nameID, payload string) error {
	ctrl := controllers.NewVMController()

	switch strings.ToUpper(payload) {
	case "ON":
		logger.Info("MQTT: Starting VM %s", nameID)
		return ctrl.Start(nameID)
	case "OFF":
		logger.Info("MQTT: Stopping VM %s", nameID)
		return ctrl.Stop(nameID)
	default:
		return fmt.Errorf("invalid VM switch payload: %s (expected ON/OFF)", payload)
	}
}

func (c *Client) execVMButton(nameID, action string) error {
	ctrl := controllers.NewVMController()

	switch action {
	case "restart":
		logger.Info("MQTT: Restarting VM %s", nameID)
		return ctrl.Restart(nameID)
	case "pause":
		logger.Info("MQTT: Pausing VM %s", nameID)
		return ctrl.Pause(nameID)
	case "resume":
		logger.Info("MQTT: Resuming VM %s", nameID)
		return ctrl.Resume(nameID)
	case "hibernate":
		logger.Info("MQTT: Hibernating VM %s", nameID)
		return ctrl.Hibernate(nameID)
	case "force_stop":
		logger.Info("MQTT: Force-stopping VM %s", nameID)
		return ctrl.ForceStop(nameID)
	default:
		return fmt.Errorf("unknown VM button action: %s", action)
	}
}

// --- Array ---

func (c *Client) execArraySwitch(payload string) error {
	if c.domainCtx == nil {
		return fmt.Errorf("domain context not available for array control")
	}
	ctrl := controllers.NewArrayController(c.domainCtx)

	switch strings.ToUpper(payload) {
	case "ON":
		logger.Info("MQTT: Starting array")
		return ctrl.StartArray()
	case "OFF":
		logger.Info("MQTT: Stopping array")
		return ctrl.StopArray()
	default:
		return fmt.Errorf("invalid array switch payload: %s (expected ON/OFF)", payload)
	}
}

func (c *Client) execParityButton(action string) error {
	if c.domainCtx == nil {
		return fmt.Errorf("domain context not available for parity control")
	}
	ctrl := controllers.NewArrayController(c.domainCtx)

	switch action {
	case "start":
		logger.Info("MQTT: Starting parity check")
		return ctrl.StartParityCheck(false)
	case "stop":
		logger.Info("MQTT: Stopping parity check")
		return ctrl.StopParityCheck()
	case "pause":
		logger.Info("MQTT: Pausing parity check")
		return ctrl.PauseParityCheck()
	case "resume":
		logger.Info("MQTT: Resuming parity check")
		return ctrl.ResumeParityCheck()
	default:
		return fmt.Errorf("unknown parity action: %s", action)
	}
}

func (c *Client) execDiskSpin(nameID, direction string) error {
	if c.domainCtx == nil {
		return fmt.Errorf("domain context not available for disk control")
	}
	ctrl := controllers.NewArrayController(c.domainCtx)

	switch direction {
	case "up":
		logger.Info("MQTT: Spinning up disk %s", nameID)
		return ctrl.SpinUpDisk(nameID)
	case "down":
		logger.Info("MQTT: Spinning down disk %s", nameID)
		return ctrl.SpinDownDisk(nameID)
	default:
		return fmt.Errorf("unknown spin direction: %s", direction)
	}
}

// --- Services ---

func (c *Client) execServiceSwitch(nameID, payload string) error {
	ctrl := controllers.NewServiceController()

	var err error
	switch strings.ToUpper(payload) {
	case "ON":
		logger.Info("MQTT: Starting service %s", nameID)
		err = ctrl.StartService(nameID)
	case "OFF":
		logger.Info("MQTT: Stopping service %s", nameID)
		err = ctrl.StopService(nameID)
	default:
		return fmt.Errorf("invalid service switch payload: %s (expected ON/OFF)", payload)
	}

	// Publish updated service states so HA switches reflect the change
	if err == nil {
		c.mu.RLock()
		ctx := c.connectContext
		c.mu.RUnlock()
		go c.publishServiceStates(ctx)
	}

	return err
}

// --- Remote shares ---

func indexRemoteShareSources(shares []dto.UnassignedRemoteShare) map[string]string {
	sources := make(map[string]string, len(shares))
	for _, share := range shares {
		if share.MountPoint == "" || share.Source == "" || share.Type == "iso" {
			continue
		}
		id := sanitizeID(share.MountPoint)
		if prior, exists := sources[id]; exists && prior != share.Source {
			sources[id] = "" // An ambiguous ID must never reach the controller.
			continue
		}
		sources[id] = share.Source
	}
	return sources
}

func (c *Client) execRemoteShareSwitch(shareID, payload string) error {
	source := c.lookupRemoteShareSource(shareID)
	if source == "" && c.domainCtx != nil && !c.TelemetryEnabled(TopicUnassigned) {
		// The MQTT collector binding is off, so resolve a direct command
		// against the current mounts instead of relying on discovery's cache.
		shares := collectors.NewUnassignedCollector(c.domainCtx).CollectRemoteShares()
		source = indexRemoteShareSources(shares)[shareID]
	}
	if source == "" {
		return fmt.Errorf("unknown remote share id: %s", shareID)
	}

	ctrl := controllers.NewRemoteShareController()
	switch strings.ToUpper(payload) {
	case "ON":
		logger.Info("MQTT: Mounting remote share %s", source)
		if err := ctrl.Mount(source); err != nil {
			return fmt.Errorf("mounting remote share %s: %w", source, err)
		}
		go c.safePublishRemoteShareStates()
		return nil
	case "OFF":
		logger.Info("MQTT: Unmounting remote share %s", source)
		if err := ctrl.Unmount(source); err != nil {
			return fmt.Errorf("unmounting remote share %s: %w", source, err)
		}
		go c.safePublishRemoteShareStates()
		return nil
	default:
		return fmt.Errorf("invalid remote share switch payload: %s (expected ON/OFF)", payload)
	}
}

func (c *Client) safePublishRemoteShareStates() {
	defer func() {
		if r := recover(); r != nil {
			logger.LogPanicWithStack("MQTT publishRemoteShareStates", r)
		}
	}()
	c.remoteSharePublishMu.Lock()
	defer c.remoteSharePublishMu.Unlock()
	c.publishRemoteShareStates()
}

// --- System ---

func (c *Client) execSystemButton(action string) error {
	if c.domainCtx == nil {
		return fmt.Errorf("domain context not available for system control")
	}
	ctrl := controllers.NewSystemController(c.domainCtx)

	switch action {
	case "reboot":
		logger.Info("MQTT: Initiating system reboot")
		return ctrl.Reboot()
	case "shutdown":
		logger.Info("MQTT: Initiating system shutdown")
		return ctrl.Shutdown()
	default:
		return fmt.Errorf("unknown system action: %s", action)
	}
}

// --- Notifications ---

func (c *Client) execArchiveAllNotifications() error {
	logger.Info("MQTT: Archiving all notifications")
	return controllers.ArchiveAllNotifications()
}
