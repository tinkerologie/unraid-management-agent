// Package api provides HTTP REST API handlers and WebSocket functionality for the Unraid Management Agent.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// handleHealth godoc
//
//	@Summary		Health check
//	@Description	Check if the API server is running and healthy
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	map[string]string	"Server is healthy"
//	@Router			/health [get]
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleSystem godoc
//
//	@Summary		Get system information
//	@Description	Read system metrics for CPU, RAM, temperatures, and uptime
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.SystemInfo	"System information"
//	@Router			/system [get]
func (s *Server) handleSystem(w http.ResponseWriter, _ *http.Request) {
	// Get latest system info from cache
	info := s.GetSystemCache()

	if info == nil {
		info = &dto.SystemInfo{
			Hostname:  "unknown",
			Version:   s.ctx.Version,
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, info)
}

// handleSystemReboot godoc
//
//	@Summary		Reboot system
//	@Description	Reboot the system
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Reboot initiated"
func (s *Server) getSystemController() SystemControllerInterface {
	if s.systemController != nil {
		return s.systemController
	}
	return controllers.NewSystemController(s.ctx)
}

// handleSystemReboot godoc
//
//	@Summary		Reboot system
//	@Description	Reboot the system
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Reboot initiated"
//	@Failure		500	{object}	dto.Response	"Failed to initiate reboot"
//	@Router			/system/reboot [post]
func (s *Server) handleSystemReboot(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: System reboot requested")

	systemCtrl := s.getSystemController()
	err := systemCtrl.Reboot()

	if err != nil {
		logger.Error("API: Failed to initiate reboot: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to initiate reboot",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Server reboot initiated",
		Timestamp: time.Now(),
	})
}

// handleSystemShutdown godoc
//
//	@Summary		Shutdown system
//	@Description	Shut down the system
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Shutdown initiated"
//	@Failure		500	{object}	dto.Response	"Failed to initiate shutdown"
//	@Router			/system/shutdown [post]
func (s *Server) handleSystemShutdown(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: System shutdown requested")

	systemCtrl := s.getSystemController()
	err := systemCtrl.Shutdown()

	if err != nil {
		logger.Error("API: Failed to initiate shutdown: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to initiate shutdown",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Server shutdown initiated",
		Timestamp: time.Now(),
	})
}

// handleArray godoc
//
//	@Summary		Get array status
//	@Description	Read Unraid array status including parity information
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.ArrayStatus	"Array status"
//	@Router			/array [get]
func (s *Server) handleArray(w http.ResponseWriter, _ *http.Request) {
	// Get latest array status from cache
	status := s.GetArrayCache()

	if status == nil {
		status = &dto.ArrayStatus{
			State:     "unknown",
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, status)
}

// handleDisks godoc
//
//	@Summary		Get all disks
//	@Description	Read information about all disks including SMART data
//	@Tags			Disks
//	@Produce		json
//	@Success		200	{array}	dto.DiskInfo	"List of disks"
//	@Router			/disks [get]
func (s *Server) handleDisks(w http.ResponseWriter, _ *http.Request) {
	// Get latest disk list from cache
	disks := s.GetDisksCache()

	if disks == nil {
		disks = []dto.DiskInfo{}
	}

	respondJSON(w, http.StatusOK, disks)
}

// handleDisk godoc
//
//	@Summary		Get specific disk
//	@Description	Read information about a specific disk by ID, device name, or name
//	@Tags			Disks
//	@Produce		json
//	@Param			id	path		string	true	"Disk ID, device name (e.g., sda), or disk name (e.g., disk1)"
//	@Success		200	{object}	dto.DiskInfo	"Disk information"
//	@Failure		404	{object}	dto.Response	"Disk not found"
//	@Router			/disks/{id} [get]
func (s *Server) handleDisk(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	diskID := vars["id"]
	logger.Debug("API: Getting disk info for %s", diskID)

	disks := s.GetDisksCache()

	// Find disk by ID
	for _, disk := range disks {
		if disk.ID == diskID || disk.Device == diskID || disk.Name == diskID {
			respondJSON(w, http.StatusOK, disk)
			return
		}
	}

	// Disk not found
	respondJSON(w, http.StatusNotFound, dto.Response{
		Success:   false,
		Message:   fmt.Sprintf("Disk not found: %s", diskID),
		Timestamp: time.Now(),
	})
}

// handleShares godoc
//
//	@Summary		Get all shares
//	@Description	Read information about all user shares
//	@Tags			Shares
//	@Produce		json
//	@Success		200	{array}	dto.ShareInfo	"List of shares"
//	@Router			/shares [get]
func (s *Server) handleShares(w http.ResponseWriter, _ *http.Request) {
	// Get latest share list from cache
	shares := s.GetSharesCache()

	if shares == nil {
		shares = []dto.ShareInfo{}
	}

	respondJSON(w, http.StatusOK, shares)
}

// handleDockerList godoc
//
//	@Summary		Get all Docker containers
//	@Description	Read information about all Docker containers including statistics
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{array}	dto.ContainerInfo	"List of containers"
//	@Router			/docker [get]
func (s *Server) handleDockerList(w http.ResponseWriter, _ *http.Request) {
	// Get latest container list from cache
	containers := s.GetDockerCache()

	if containers == nil {
		containers = []dto.ContainerInfo{}
	}

	respondJSON(w, http.StatusOK, containers)
}

// handleDockerInfo godoc
//
//	@Summary		Get specific Docker container
//	@Description	Resolve the live Docker container by ID or name and show its native catalog link when available
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID or name"
//	@Success		200	{object}	dto.ContainerDetail	"Container information"
//	@Failure		404	{object}	dto.Response		"Container not found"
//	@Failure		503	{object}	dto.Response		"Docker container information unavailable"
//	@Router			/docker/{id} [get]
func (s *Server) handleDockerInfo(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerID := vars["id"]
	logger.Debug("API: Getting container info for %s", containerID)

	detail, err := s.GetDockerContainer(r.Context(), containerID)
	if err != nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success: false, Message: "Docker container information unavailable", Timestamp: time.Now(),
		})
		return
	}
	if detail != nil {
		respondJSON(w, http.StatusOK, detail)
		return
	}

	respondJSON(w, http.StatusNotFound, dto.Response{
		Success:   false,
		Message:   fmt.Sprintf("Container not found: %s", containerID),
		Timestamp: time.Now(),
	})
}

// handleVMList godoc
//
//	@Summary		Get all VMs
//	@Description	Read information about all virtual machines
//	@Tags			VMs
//	@Produce		json
//	@Success		200	{array}	dto.VMInfo	"List of VMs"
//	@Router			/vm [get]
func (s *Server) handleVMList(w http.ResponseWriter, _ *http.Request) {
	// Get latest VM list from cache
	vms := s.GetVMsCache()

	if vms == nil {
		vms = []dto.VMInfo{}
	}

	respondJSON(w, http.StatusOK, vms)
}

// handleVMGuestList godoc
//
//	@Summary		Get data read inside VMs
//	@Description	Read GPU, disk, filesystem, and custom sensor data through the QEMU guest agent. The vm_guest_agent setting lists the VMs to read. If a VM is off, its last known GPUs, disks, and sensors have null readings.
//	@Tags			VMs
//	@Produce		json
//	@Success		200	{array}	dto.VMGuestInfo	"Guest data per configured VM"
//	@Router			/vm/guest [get]
func (s *Server) handleVMGuestList(w http.ResponseWriter, _ *http.Request) {
	guests := s.GetVMGuestCache()
	if guests == nil {
		guests = []*dto.VMGuestInfo{}
	}
	respondJSON(w, http.StatusOK, guests)
}

// handleVMInfo godoc
//
//	@Summary		Get specific VM
//	@Description	Read information about a specific virtual machine by ID or name
//	@Tags			VMs
//	@Produce		json
//	@Param			id	path		string	true	"VM ID or name"
//	@Success		200	{object}	dto.VMInfo		"VM information"
//	@Failure		404	{object}	dto.Response	"VM not found"
//	@Router			/vm/{id} [get]
func (s *Server) handleVMInfo(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmID := vars["id"]
	logger.Debug("API: Getting VM info for %s", vmID)

	vms := s.GetVMsCache()

	// Find VM by ID or name
	for _, vm := range vms {
		if vm.ID == vmID || vm.Name == vmID {
			respondJSON(w, http.StatusOK, vm)
			return
		}
	}

	// VM not found
	respondJSON(w, http.StatusNotFound, dto.Response{
		Success:   false,
		Message:   fmt.Sprintf("VM not found: %s", vmID),
		Timestamp: time.Now(),
	})
}

// handleUPS godoc
//
//	@Summary		Get UPS status
//	@Description	Read UPS status information from apcupsd
//	@Tags			UPS
//	@Produce		json
//	@Success		200	{object}	dto.UPSStatus	"UPS status"
//	@Router			/ups [get]
func (s *Server) handleUPS(w http.ResponseWriter, _ *http.Request) {
	// Get latest UPS status from cache
	ups := s.GetUPSCache()

	if ups == nil {
		ups = &dto.UPSStatus{
			Connected: false,
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, ups)
}

// handleNUT godoc
//
//	@Summary		Get NUT status
//	@Description	Read Network UPS Tools (NUT) status information
//	@Tags			UPS
//	@Produce		json
//	@Success		200	{object}	dto.NUTResponse	"NUT status"
//	@Router			/nut [get]
func (s *Server) handleNUT(w http.ResponseWriter, _ *http.Request) {
	// Get latest NUT status from cache
	nut := s.GetNUTCache()

	if nut == nil {
		nut = &dto.NUTResponse{
			Installed: false,
			Running:   false,
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, nut)
}

// handleGPU godoc
//
//	@Summary		Get GPU metrics
//	@Description	Read GPU metrics for NVIDIA and AMD GPUs
//	@Tags			GPU
//	@Produce		json
//	@Success		200	{array}	dto.GPUMetrics	"List of GPU metrics"
//	@Router			/gpu [get]
func (s *Server) handleGPU(w http.ResponseWriter, _ *http.Request) {
	// Get latest GPU metrics from cache
	gpus := s.GetGPUCache()

	if gpus == nil {
		gpus = []*dto.GPUMetrics{}
	}

	respondJSON(w, http.StatusOK, gpus)
}

// handleNetwork godoc
//
//	@Summary		Get network interfaces
//	@Description	Read information about all network interfaces
//	@Tags			Network
//	@Produce		json
//	@Success		200	{array}	dto.NetworkInfo	"List of network interfaces"
//	@Router			/network [get]
func (s *Server) handleNetwork(w http.ResponseWriter, _ *http.Request) {
	// Get latest network interfaces from cache
	interfaces := s.GetNetworkCache()

	if interfaces == nil {
		interfaces = []dto.NetworkInfo{}
	}

	respondJSON(w, http.StatusOK, interfaces)
}

// handleNetworkAccessURLs godoc
//
//	@Summary		Get network access URLs
//	@Description	Returns all methods to access the Unraid server including LAN IP, mDNS hostname, WireGuard VPN IPs, WAN IP, and IPv6 addresses
//	@Tags			Network
//	@Produce		json
//	@Success		200	{object}	dto.NetworkAccessURLs	"Network access URLs"
//	@Router			/network/access-urls [get]
func (s *Server) handleNetworkAccessURLs(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, s.GetNetworkAccessURLs())
}

// Generic Docker operation handler to reduce code duplication
//
//nolint:dupl // Similar to handleVMOperation but serves different purpose (Docker vs VM)
func (s *Server) handleDockerOperation(w http.ResponseWriter, r *http.Request, operation string, operationFunc func(string) error) {
	vars := mux.Vars(r)
	containerID := vars["id"]

	// Validate container ID format
	if err := lib.ValidateContainerID(containerID); err != nil {
		logger.Warning("Invalid container ID for %s operation: %s - %v", operation, containerID, err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("%s container %s", operation, containerID)

	if err := operationFunc(containerID); err != nil {
		logger.Error("Failed to %s container %s: %v", operation, containerID, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to %s container", operation),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Container %s", operation),
		Timestamp: time.Now(),
	})
}

// Generic VM operation handler to reduce code duplication
//
//nolint:dupl // Similar to handleDockerOperation but serves different purpose (VM vs Docker)
func (s *Server) handleVMOperation(w http.ResponseWriter, r *http.Request, operation string, operationFunc func(string) error) {
	vars := mux.Vars(r)
	vmName := vars["name"]

	// Validate VM name format
	if err := lib.ValidateVMName(vmName); err != nil {
		logger.Warning("Invalid VM name for %s operation: %s - %v", operation, vmName, err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("%s VM %s", operation, vmName)

	if err := operationFunc(vmName); err != nil {
		logger.Error("Failed to %s VM %s: %v", operation, vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to %s VM", operation),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("VM %s", operation),
		Timestamp: time.Now(),
	})
}

// handleDockerRemove godoc
//
//	@Summary		Remove Docker container
//	@Description	Permanently remove a Docker container (force-stopped if running). Requires confirm=true in the request body.
//	@Tags			Docker
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string						true	"Container ID or name"
//	@Param			request	body		dto.ContainerRemoveRequest	true	"Confirm flag and optional remove_image flag"
//	@Success		200		{object}	dto.Response				"Container removed"
//	@Failure		400		{object}	dto.Response				"Invalid container ID or missing confirmation"
//	@Failure		500		{object}	dto.Response				"Failed to remove container"
//	@Router			/docker/{id}/remove [post]
func (s *Server) handleDockerRemove(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerID := vars["id"]

	if err := lib.ValidateContainerID(containerID); err != nil {
		logger.Warning("Invalid container ID for remove operation: %s - %v", containerID, err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.ContainerRemoveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	if !req.Confirm {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "confirm must be set to true to remove a container",
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("Removing container %s (remove_image=%v)", containerID, req.RemoveImage)

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	if err := controller.Remove(containerID, req.RemoveImage); err != nil {
		logger.Error("Failed to remove container %s: %v", containerID, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to remove container",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Container removed",
		Timestamp: time.Now(),
	})
}

// handleDockerAutostart godoc
//
//	@Summary		Set container autostart
//	@Description	Enable or disable autostart for a Docker container with an optional post-start wait delay (0..3600s). Uses the Unraid autostart file (/var/lib/docker/unraid-autostart). When enabled=true and wait_seconds is omitted, preserves any existing wait delay; passing wait_seconds=0 clears it.
//	@Tags			Docker
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string							true	"Container ID or name"
//	@Param			request	body		dto.ContainerAutostartRequest	true	"Enabled flag and optional wait_seconds (0..3600)"
//	@Success		200		{object}	dto.Response					"Autostart updated"
//	@Failure		400		{object}	dto.Response					"Invalid container reference, request body, or wait_seconds out of range"
//	@Failure		404		{object}	dto.Response					"Container not found"
//	@Failure		500		{object}	dto.Response					"Failed to update autostart"
//	@Router			/docker/{id}/autostart [post]
func (s *Server) handleDockerAutostart(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerID := vars["id"]

	if err := lib.ValidateContainerRef(containerID); err != nil {
		logger.Warning("Invalid container reference for autostart operation: %s - %v", containerID, err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.ContainerAutostartRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return
	}

	if err := controllers.ValidateAutostartWaitSeconds(req.WaitSeconds); err != nil {
		respondJSON(w, controllers.HTTPStatusCode(err), dto.Response{
			Success:   false,
			Message:   controllers.PublicUpdateErrorMessage(err, err.Error()),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("Setting autostart=%v (wait_set=%v) for container %s", req.Enabled, req.WaitSeconds != nil, containerID)

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	if err := controller.SetAutostartWithWait(containerID, req.Enabled, req.WaitSeconds); err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to update autostart")
		logger.Error("Failed to set autostart for container %s (status=%d): %v", containerID, status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	s.TriggerDockerRefresh()

	action := "disabled"
	if req.Enabled {
		action = "enabled"
	}
	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Autostart %s for container %s", action, containerID),
		Timestamp: time.Now(),
	})
}

// handleDockerPortConflicts godoc
//
//	@Summary		List Docker port conflicts
//	@Description	Returns any host port bound by more than one running container (read-only, no confirm required).
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{array}		dto.PortConflict	"List of port conflicts (empty if none)"
//	@Failure		500	{object}	dto.Response		"Failed to detect port conflicts"
//	@Router			/docker/port-conflicts [get]
func (s *Server) handleDockerPortConflicts(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: GET /docker/port-conflicts")

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	conflicts, err := controller.PortConflicts()
	if err != nil {
		logger.Error("API: Failed to detect port conflicts: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to detect port conflicts",
			Timestamp: time.Now(),
		})
		return
	}

	if conflicts == nil {
		conflicts = []dto.PortConflict{}
	}
	respondJSON(w, http.StatusOK, conflicts)
}

// handleDockerStart godoc
//
//	@Summary		Start Docker container
//	@Description	Start the Docker container with the specified ID
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID (12 or 64 hexadecimal characters)"
//	@Success		200	{object}	dto.Response	"Container started"
//	@Failure		400	{object}	dto.Response	"Invalid container ID"
//	@Failure		500	{object}	dto.Response	"Failed to start container"
//	@Router			/docker/{id}/start [post]
func (s *Server) handleDockerStart(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewDockerController()
	s.handleDockerOperation(w, r, "started", controller.Start)
}

// handleDockerStop godoc
//
//	@Summary		Stop Docker container
//	@Description	Stop the Docker container with the specified ID
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID (12 or 64 hexadecimal characters)"
//	@Success		200	{object}	dto.Response	"Container stopped"
//	@Failure		400	{object}	dto.Response	"Invalid container ID"
//	@Failure		500	{object}	dto.Response	"Failed to stop container"
//	@Router			/docker/{id}/stop [post]
func (s *Server) handleDockerStop(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewDockerController()
	s.handleDockerOperation(w, r, "stopped", controller.Stop)
}

// handleDockerRestart godoc
//
//	@Summary		Restart Docker container
//	@Description	Restart the Docker container with the specified ID
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID (12 or 64 hexadecimal characters)"
//	@Success		200	{object}	dto.Response	"Container restarted"
//	@Failure		400	{object}	dto.Response	"Invalid container ID"
//	@Failure		500	{object}	dto.Response	"Failed to restart container"
//	@Router			/docker/{id}/restart [post]
func (s *Server) handleDockerRestart(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewDockerController()
	s.handleDockerOperation(w, r, "restarted", controller.Restart)
}

// handleDockerPause godoc
//
//	@Summary		Pause Docker container
//	@Description	Pause the Docker container with the specified ID
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID (12 or 64 hexadecimal characters)"
//	@Success		200	{object}	dto.Response	"Container paused"
//	@Failure		400	{object}	dto.Response	"Invalid container ID"
//	@Failure		500	{object}	dto.Response	"Failed to pause container"
//	@Router			/docker/{id}/pause [post]
func (s *Server) handleDockerPause(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewDockerController()
	s.handleDockerOperation(w, r, "paused", controller.Pause)
}

// handleDockerUnpause godoc
//
//	@Summary		Unpause Docker container
//	@Description	Unpause the Docker container with the specified ID
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string	true	"Container ID (12 or 64 hexadecimal characters)"
//	@Success		200	{object}	dto.Response	"Container unpaused"
//	@Failure		400	{object}	dto.Response	"Invalid container ID"
//	@Failure		500	{object}	dto.Response	"Failed to unpause container"
//	@Router			/docker/{id}/unpause [post]
func (s *Server) handleDockerUnpause(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewDockerController()
	s.handleDockerOperation(w, r, "unpaused", controller.Unpause)
}

// handleVMStart godoc
//
//	@Summary		Start VM
//	@Description	Start a specific virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM started"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to start VM"
//	@Router			/vm/{name}/start [post]
func (s *Server) handleVMStart(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "started", controller.Start)
}

// handleVMStop godoc
//
//	@Summary		Stop VM
//	@Description	Gracefully stop a specific virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM stopped"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to stop VM"
//	@Router			/vm/{name}/stop [post]
func (s *Server) handleVMStop(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "stopped", controller.Stop)
}

// handleVMRestart godoc
//
//	@Summary		Restart VM
//	@Description	Restart a specific virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM restarted"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to restart VM"
//	@Router			/vm/{name}/restart [post]
func (s *Server) handleVMRestart(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "restarted", controller.Restart)
}

// handleVMPause godoc
//
//	@Summary		Pause VM
//	@Description	Pause a specific virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM paused"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to pause VM"
//	@Router			/vm/{name}/pause [post]
func (s *Server) handleVMPause(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "paused", controller.Pause)
}

// handleVMResume godoc
//
//	@Summary		Resume VM
//	@Description	Resume a paused virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM resumed"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to resume VM"
//	@Router			/vm/{name}/resume [post]
func (s *Server) handleVMResume(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "resumed", controller.Resume)
}

// handleVMHibernate godoc
//
//	@Summary		Hibernate VM
//	@Description	Hibernate a specific virtual machine by name
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM hibernated"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to hibernate VM"
//	@Router			/vm/{name}/hibernate [post]
func (s *Server) handleVMHibernate(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "hibernated", controller.Hibernate)
}

// handleVMForceStop godoc
//
//	@Summary		Force stop VM
//	@Description	Force stop a specific virtual machine by name (equivalent to pulling the power cord)
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string	true	"VM name"
//	@Success		200		{object}	dto.Response	"VM force stopped"
//	@Failure		400		{object}	dto.Response	"Invalid VM name"
//	@Failure		500		{object}	dto.Response	"Failed to force stop VM"
//	@Router			/vm/{name}/force-stop [post]
func (s *Server) handleVMForceStop(w http.ResponseWriter, r *http.Request) {
	controller := controllers.NewVMController()
	s.handleVMOperation(w, r, "force stopped", controller.ForceStop)
}

// handleVMReset godoc
//
//	@Summary		Reset VM
//	@Description	Hard reset a specific virtual machine by name (equivalent to the physical reset button). The VM must be running. Requires confirm=true in the request body.
//	@Tags			VMs
//	@Accept			json
//	@Produce		json
//	@Param			name	path		string				true	"VM name"
//	@Param			request	body		dto.VMResetRequest	true	"Confirm flag"
//	@Success		200		{object}	dto.Response		"VM reset"
//	@Failure		400		{object}	dto.Response		"Invalid VM name or missing confirmation"
//	@Failure		500		{object}	dto.Response		"Failed to reset VM"
//	@Router			/vm/{name}/reset [post]
func (s *Server) handleVMReset(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		logger.Warning("Invalid VM name for reset operation: %s - %v", vmName, err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.VMResetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	if !req.Confirm {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "confirm must be set to true to reset the VM",
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("Resetting VM %s", vmName)

	controller := controllers.NewVMController()
	if err := controller.Reset(vmName); err != nil {
		logger.Error("Failed to reset VM %s: %v", vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to reset VM",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "VM reset",
		Timestamp: time.Now(),
	})
}

// handleArrayStart godoc
//
//	@Summary		Start array
//	@Description	Start the Unraid array
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Array started"
//	@Failure		500	{object}	dto.Response	"Failed to start array"
//	@Router			/array/start [post]
func (s *Server) handleArrayStart(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Starting array")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.StartArray()

	if err != nil {
		logger.Error("API: Failed to start array: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to start array",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Array started successfully",
		Timestamp: time.Now(),
	})
}

// handleArrayStop godoc
//
//	@Summary		Stop array
//	@Description	Stop the Unraid array
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Array stopped"
//	@Failure		500	{object}	dto.Response	"Failed to stop array"
//	@Router			/array/stop [post]
func (s *Server) handleArrayStop(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Stopping array")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.StopArray()

	if err != nil {
		logger.Error("API: Failed to stop array: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to stop array",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Array stopped successfully",
		Timestamp: time.Now(),
	})
}

// handleParityCheckStart godoc
//
//	@Summary		Start parity check
//	@Description	Start a parity check operation, optionally with correction
//	@Tags			Array
//	@Produce		json
//	@Param			correcting	query		boolean	false	"Enable correcting mode"
//	@Success		200			{object}	dto.Response	"Parity check started"
//	@Failure		500			{object}	dto.Response	"Failed to start parity check"
//	@Router			/array/parity-check/start [post]
func (s *Server) handleParityCheckStart(w http.ResponseWriter, r *http.Request) {
	// Read optional 'correcting' parameter from query
	correcting := r.URL.Query().Get("correcting") == "true"
	logger.Info("API: Starting parity check (correcting: %v)", correcting)

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.StartParityCheck(correcting)

	if err != nil {
		logger.Error("API: Failed to start parity check: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to start parity check",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Parity check started successfully",
		Timestamp: time.Now(),
	})
}

// handleParityCheckStop godoc
//
//	@Summary		Stop parity check
//	@Description	Stop an in-progress parity check operation
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Parity check stopped"
//	@Failure		500	{object}	dto.Response	"Failed to stop parity check"
//	@Router			/array/parity-check/stop [post]
func (s *Server) handleParityCheckStop(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Stopping parity check")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.StopParityCheck()

	if err != nil {
		logger.Error("API: Failed to stop parity check: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to stop parity check",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Parity check stopped successfully",
		Timestamp: time.Now(),
	})
}

// handleParityCheckPause godoc
//
//	@Summary		Pause parity check
//	@Description	Pause an in-progress parity check operation
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Parity check paused"
//	@Failure		500	{object}	dto.Response	"Failed to pause parity check"
//	@Router			/array/parity-check/pause [post]
func (s *Server) handleParityCheckPause(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Pausing parity check")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.PauseParityCheck()

	if err != nil {
		logger.Error("API: Failed to pause parity check: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to pause parity check",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Parity check paused successfully",
		Timestamp: time.Now(),
	})
}

// handleParityCheckResume godoc
//
//	@Summary		Resume parity check
//	@Description	Resume a paused parity check operation
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Parity check resumed"
//	@Failure		500	{object}	dto.Response	"Failed to resume parity check"
//	@Router			/array/parity-check/resume [post]
func (s *Server) handleParityCheckResume(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Resuming parity check")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	err := arrayCtrl.ResumeParityCheck()

	if err != nil {
		logger.Error("API: Failed to resume parity check: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to resume parity check",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Parity check resumed successfully",
		Timestamp: time.Now(),
	})
}

// handleParityCheckHistory godoc
//
//	@Summary		Get parity check history
//	@Description	Read the history of parity check operations
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.ParityCheckHistory	"Parity check history"
//	@Failure		500	{object}	dto.Response		"Failed to get parity check history"
//	@Router			/array/parity-check/history [get]
func (s *Server) handleParityCheckHistory(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting parity check history")

	parityCollector := collectors.NewParityCollector()
	history, err := parityCollector.GetParityHistory()

	if err != nil {
		logger.Error("API: Failed to get parity check history: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get parity check history",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, history)
}

// handleClearDiskStats godoc
//
//	@Summary		Clear disk statistics
//	@Description	Clear the I/O counters for all array disks. This uses emhttpd clearStatistics, as does the "Clear Stats" button in Unraid. The counters start again from zero. The operation requires the emhttpd socket.
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Disk statistics cleared"
//	@Failure		500	{object}	dto.Response	"Failed to clear disk statistics"
//	@Router			/array/clear-disk-stats [post]
func (s *Server) handleClearDiskStats(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Clearing disk statistics")

	arrayCtrl := controllers.NewArrayController(s.ctx)
	if err := arrayCtrl.ClearDiskStats(); err != nil {
		logger.Error("API: Failed to clear disk statistics: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to clear disk statistics: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Disk statistics cleared successfully",
		Timestamp: time.Now(),
	})
}

// spinDisk spins a disk up (up=true) or down via the array controller, or via
// s.diskSpinFn when a test has set one.
func (s *Server) spinDisk(diskID string, up bool) error {
	if s.diskSpinFn != nil {
		return s.diskSpinFn(diskID, up)
	}
	ctrl := controllers.NewArrayController(s.ctx)
	if up {
		return ctrl.SpinUpDisk(diskID)
	}
	return ctrl.SpinDownDisk(diskID)
}

// handleDiskSpinUp godoc
//
//	@Summary		Spin up a disk
//	@Description	Spin up an array or pool disk that is in standby. The disk is
//	@Description	identified by its id (e.g. disk1, parity, cache), device or name.
//	@Tags			Disks
//	@Produce		json
//	@Param			id	path		string			true	"Disk id, device or name"
//	@Success		200	{object}	dto.Response	"Spin up requested"
//	@Failure		404	{object}	dto.Response	"Disk not found"
//	@Failure		500	{object}	dto.Response	"Spin up failed"
//	@Router			/disks/{id}/spinup [post]
func (s *Server) handleDiskSpinUp(w http.ResponseWriter, r *http.Request) {
	s.handleDiskSpin(w, r, true)
}

// handleDiskSpinDown godoc
//
//	@Summary		Spin down a disk
//	@Description	Spin down an array or pool disk to save power; it spins up again
//	@Description	when accessed. The disk is identified by its id, device or name.
//	@Tags			Disks
//	@Produce		json
//	@Param			id	path		string			true	"Disk id, device or name"
//	@Success		200	{object}	dto.Response	"Spin down requested"
//	@Failure		404	{object}	dto.Response	"Disk not found"
//	@Failure		500	{object}	dto.Response	"Spin down failed"
//	@Router			/disks/{id}/spindown [post]
func (s *Server) handleDiskSpinDown(w http.ResponseWriter, r *http.Request) {
	s.handleDiskSpin(w, r, false)
}

// handleDiskSpin resolves the disk from the collector cache, so only disks the
// agent reports can be targeted, and passes its emhttpd id to the controller.
func (s *Server) handleDiskSpin(w http.ResponseWriter, r *http.Request, up bool) {
	requested := mux.Vars(r)["id"]
	action := "down"
	if up {
		action = "up"
	}

	var diskID string
	for _, disk := range s.GetDisksCache() {
		if disk.ID == requested || disk.Device == requested || disk.Name == requested {
			diskID = disk.ID
			break
		}
	}
	if diskID == "" {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Disk not found: %s", requested),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("API: Spin %s requested for disk %s", action, diskID)
	if err := s.spinDisk(diskID, up); err != nil {
		logger.Error("API: Failed to spin %s disk %s: %v", action, diskID, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to spin %s disk %s", action, diskID),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Disk %s spin %s requested", diskID, action),
		Timestamp: time.Now(),
	})
}

// handleShareConfig godoc
//
//	@Summary		Get share configuration
//	@Description	Read configuration for a specific user share
//	@Tags			Configuration
//	@Produce		json
//	@Param			name	path		string	true	"Share name"
//	@Success		200		{object}	dto.ShareConfig	"Share configuration"
//	@Failure		400		{object}	dto.Response	"Invalid share name"
//	@Failure		404		{object}	dto.Response	"Share not found"
//	@Router			/shares/{name}/config [get]
func (s *Server) handleShareConfig(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	shareName := vars["name"]
	logger.Debug("API: Getting share config for %s", shareName)

	// Validate share name to prevent path traversal attacks
	if err := lib.ValidateShareName(shareName); err != nil {
		logger.Error("API: Invalid share name: %v", err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid share name: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	config, err := s.getConfigCollector().GetShareConfig(shareName)

	if err != nil {
		logger.Error("API: Failed to get share config: %v", err)
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   "Failed to get share config",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, config)
}

// handleNetworkConfig godoc
//
//	@Summary		Get network interface configuration
//	@Description	Read configuration for a specific network interface
//	@Tags			Configuration
//	@Produce		json
//	@Param			interface	path		string	true	"Interface name (e.g., eth0, bond0)"
//	@Success		200			{object}	dto.NetworkConfig	"Network configuration"
//	@Failure		404			{object}	dto.Response		"Interface not found"
//	@Router			/network/{interface}/config [get]
func (s *Server) handleNetworkConfig(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	interfaceName := vars["interface"]
	logger.Debug("API: Getting network config for %s", interfaceName)

	config, err := s.getConfigCollector().GetNetworkConfig(interfaceName)

	if err != nil {
		logger.Error("API: Failed to get network config: %v", err)
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   "Failed to get network config",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, config)
}

// handleSystemSettings godoc
//
//	@Summary		Get system settings
//	@Description	Read Unraid system settings
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.SystemSettings	"System settings"
//	@Failure		500	{object}	dto.Response		"Failed to get settings"
//	@Router			/settings/system [get]
func (s *Server) handleSystemSettings(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting system settings")

	settings, err := s.getConfigCollector().GetSystemSettings()

	if err != nil {
		logger.Error("API: Failed to get system settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get system settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

// handleDockerSettings godoc
//
//	@Summary		Get Docker settings
//	@Description	Read Docker daemon settings
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.DockerSettings	"Docker settings"
//	@Failure		500	{object}	dto.Response		"Failed to get settings"
//	@Router			/settings/docker [get]
func (s *Server) handleDockerSettings(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting Docker settings")

	settings, err := s.getConfigCollector().GetDockerSettings()

	if err != nil {
		logger.Error("API: Failed to get Docker settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get Docker settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

// handleVMSettings godoc
//
//	@Summary		Get VM settings
//	@Description	Read virtual machine manager settings
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.VMSettings	"VM settings"
//	@Failure		500	{object}	dto.Response	"Failed to get settings"
//	@Router			/settings/vm [get]
func (s *Server) handleVMSettings(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting VM settings")

	settings, err := s.getConfigCollector().GetVMSettings()

	if err != nil {
		logger.Error("API: Failed to get VM settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get VM settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

// handleDiskSettings godoc
//
//	@Summary		Get disk settings
//	@Description	Read disk configuration settings
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.DiskSettings	"Disk settings"
//	@Failure		500	{object}	dto.Response		"Failed to get settings"
//	@Router			/settings/disks [get]
func (s *Server) handleDiskSettings(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting disk settings")

	settings, err := s.getConfigCollector().GetDiskSettings()

	if err != nil {
		logger.Error("API: Failed to get disk settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get disk settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

const maxBootConfigRequestBodyBytes = 1 << 20 // 1 MiB

// decodeStrictUTF8JSON reads a bounded JSON request body and rejects raw
// invalid UTF-8 bytes before encoding/json can silently replace them with
// U+FFFD.
func decodeStrictUTF8JSON(body io.Reader, dst any) error {
	if body == nil {
		return errors.New("empty request body")
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxBootConfigRequestBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return io.EOF
	}
	if len(raw) > maxBootConfigRequestBodyBytes {
		return fmt.Errorf("request body exceeds maximum size of %d bytes", maxBootConfigRequestBodyBytes)
	}
	if !utf8.Valid(raw) {
		return errors.New("request body contains invalid UTF-8")
	}
	return json.Unmarshal(raw, dst)
}

// handleUpdateShareConfig godoc
//
//	@Summary		Update share configuration
//	@Description	Update configuration for a specific user share
//	@Tags			Configuration
//	@Accept			json
//	@Produce		json
//	@Param			name	path		string			true	"Share name"
//	@Param			config	body		dto.ShareConfig	true	"Share configuration"
//	@Success		200		{object}	dto.Response	"Configuration updated"
//	@Failure		400		{object}	dto.Response	"Invalid request"
//	@Failure		500		{object}	dto.Response	"Failed to update"
//	@Router			/shares/{name}/config [post]
func (s *Server) handleUpdateShareConfig(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	shareName := vars["name"]

	// Validate share name to prevent path traversal attacks
	if err := lib.ValidateShareName(shareName); err != nil {
		logger.Error("API: Invalid share name: %v", err)
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid share name: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("API: Updating share config for %s", shareName)

	var config dto.ShareConfig
	if err := decodeStrictUTF8JSON(r.Body, &config); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	// Ensure name matches URL parameter
	config.Name = shareName

	if err := s.getConfigCollector().UpdateShareConfig(&config); err != nil {
		if errors.Is(err, collectors.ErrInvalidBootConfigValue) {
			logger.Warning("API: Invalid share config value: %v", err)
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Invalid share config: %v", err),
				Timestamp: time.Now(),
			})
			return
		}
		logger.Error("API: Failed to update share config: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to update share config",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Share config updated successfully",
		Timestamp: time.Now(),
	})
}

// handleUpdateSystemSettings godoc
//
//	@Summary		Update system settings
//	@Description	Update Unraid system settings
//	@Tags			Configuration
//	@Accept			json
//	@Produce		json
//	@Param			settings	body		dto.SystemSettings	true	"System settings"
//	@Success		200			{object}	dto.Response		"Settings updated"
//	@Failure		400			{object}	dto.Response		"Invalid request"
//	@Failure		500			{object}	dto.Response		"Failed to update"
//	@Router			/settings/system [post]
func (s *Server) handleUpdateSystemSettings(w http.ResponseWriter, r *http.Request) {
	logger.Info("API: Updating system settings")

	var settings dto.SystemSettings
	if err := decodeStrictUTF8JSON(r.Body, &settings); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	if err := s.getConfigCollector().UpdateSystemSettings(&settings); err != nil {
		if errors.Is(err, collectors.ErrInvalidBootConfigValue) {
			logger.Warning("API: Invalid system settings value: %v", err)
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Invalid system settings: %v", err),
				Timestamp: time.Now(),
			})
			return
		}
		logger.Error("API: Failed to update system settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to update system settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "System settings updated successfully",
		Timestamp: time.Now(),
	})
}

// handleUserScripts godoc
//
//	@Summary		Get user scripts
//	@Description	List all available user scripts
//	@Tags			User Scripts
//	@Produce		json
//	@Success		200	{array}		dto.UserScriptInfo	"List of user scripts"
//	@Failure		500	{object}	dto.Response	"Failed to list scripts"
//	@Router			/user-scripts [get]
func (s *Server) handleUserScripts(w http.ResponseWriter, _ *http.Request) {
	scripts, err := controllers.ListUserScripts()
	if err != nil {
		logger.Error("API: Failed to list user scripts: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to list user scripts",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, scripts)
}

// handleUserScriptExecute godoc
//
//	@Summary		Execute user script
//	@Description	Run a user script by name with optional execution mode and positional arguments passed directly via argv without shell interpolation
//	@Tags			User Scripts
//	@Accept			json
//	@Produce		json
//	@Param			name	path		string							true	"Script name"
//	@Param			options	body		dto.UserScriptExecuteRequest	false	"Execution options and optional positional args"
//	@Success		200		{object}	dto.UserScriptExecuteResponse	"Execution result"
//	@Failure		400		{object}	dto.UserScriptExecuteResponse	"Invalid script name, malformed body, unknown fields, or invalid args"
//	@Failure		500		{object}	dto.UserScriptExecuteResponse	"Failed to execute"
//	@Router			/user-scripts/{name}/execute [post]
func (s *Server) handleUserScriptExecute(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	scriptName := vars["name"]

	if err := lib.ValidateUserScriptName(scriptName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Error:      err.Error(),
		})
		return
	}

	req, err := decodeUserScriptExecuteRequest(r.Body)
	if err != nil {
		respondJSON(w, http.StatusBadRequest, dto.UserScriptExecuteResponse{
			Success:    false,
			ScriptName: scriptName,
			Error:      err.Error(),
		})
		return
	}

	response, err := controllers.ExecuteUserScriptWithArgs(r.Context(), scriptName, req.Background, req.Wait, req.Args)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, controllers.ErrInvalidUserScriptTarget) {
			status = http.StatusBadRequest
		}
		logger.Error("API: Failed to execute user script %s: %v", scriptName, err)
		respondJSON(w, status, response)
		return
	}

	respondJSON(w, http.StatusOK, response)
}

const maxUserScriptRequestBodyBytes = 1 << 20

func decodeUserScriptExecuteRequest(body io.Reader) (dto.UserScriptExecuteRequest, error) {
	rawBody, err := io.ReadAll(io.LimitReader(body, maxUserScriptRequestBodyBytes+1))
	if err != nil {
		return dto.UserScriptExecuteRequest{}, fmt.Errorf("failed to read request body: %w", err)
	}
	if len(rawBody) > maxUserScriptRequestBodyBytes {
		return dto.UserScriptExecuteRequest{}, fmt.Errorf("request body exceeds maximum allowed size")
	}
	if !utf8.Valid(rawBody) {
		return dto.UserScriptExecuteRequest{}, fmt.Errorf("request body must be valid UTF-8")
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return dto.UserScriptExecuteRequest{Background: true, Wait: false}, nil
	}

	var rawReq struct {
		Background bool              `json:"background"`
		Wait       bool              `json:"wait"`
		Args       []json.RawMessage `json:"args,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rawReq); err != nil {
		return dto.UserScriptExecuteRequest{}, fmt.Errorf("invalid request body: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return dto.UserScriptExecuteRequest{}, fmt.Errorf("invalid request body: unexpected trailing data")
	}

	var parsedArgs []string
	if rawReq.Args != nil {
		parsedArgs = make([]string, 0, len(rawReq.Args))
		for i, rawElem := range rawReq.Args {
			trimmed := bytes.TrimSpace(rawElem)
			if len(trimmed) == 0 || trimmed[0] != '"' {
				return dto.UserScriptExecuteRequest{}, fmt.Errorf("invalid script arguments: args[%d] must be a string", i)
			}
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return dto.UserScriptExecuteRequest{}, fmt.Errorf("invalid script arguments: args[%d]: %w", i, err)
			}
			parsedArgs = append(parsedArgs, s)
		}
	}

	if err := lib.ValidateUserScriptArgs(parsedArgs); err != nil {
		return dto.UserScriptExecuteRequest{}, err
	}

	return dto.UserScriptExecuteRequest{
		Background: rawReq.Background,
		Wait:       rawReq.Wait,
		Args:       parsedArgs,
	}, nil
}

// handleHardwareFull godoc
//
//	@Summary		Get full hardware information
//	@Description	Read complete hardware information including BIOS, CPU, and memory
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.HardwareInfo	"Hardware information"
//	@Router			/hardware/full [get]
func (s *Server) handleHardwareFull(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil {
		hardware = &dto.HardwareInfo{
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, hardware)
}

// handleHardwareBIOS godoc
//
//	@Summary		Get BIOS information
//	@Description	Read BIOS information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.BIOSInfo		"BIOS information"
//	@Failure		404	{object}	map[string]string	"BIOS info not available"
//	@Router			/hardware/bios [get]
func (s *Server) handleHardwareBIOS(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || hardware.BIOS == nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "BIOS information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.BIOS)
}

// handleHardwareBaseboard godoc
//
//	@Summary		Get baseboard information
//	@Description	Read motherboard/baseboard information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.BaseboardInfo	"Baseboard information"
//	@Failure		404	{object}	map[string]string	"Baseboard info not available"
//	@Router			/hardware/baseboard [get]
func (s *Server) handleHardwareBaseboard(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || hardware.Baseboard == nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "Baseboard information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.Baseboard)
}

// handleHardwareCPU godoc
//
//	@Summary		Get CPU hardware information
//	@Description	Read CPU hardware information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.CPUHardwareInfo		"CPU information"
//	@Failure		404	{object}	map[string]string	"CPU info not available"
//	@Router			/hardware/cpu [get]
func (s *Server) handleHardwareCPU(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || hardware.CPU == nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "CPU hardware information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.CPU)
}

// handleHardwareCache godoc
//
//	@Summary		Get CPU cache information
//	@Description	Read CPU cache hierarchy information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{array}		dto.CPUCacheInfo		"CPU cache information"
//	@Failure		404	{object}	map[string]string	"Cache info not available"
//	@Router			/hardware/cache [get]
func (s *Server) handleHardwareCache(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || len(hardware.Cache) == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "CPU cache information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.Cache)
}

// handleHardwareMemoryArray godoc
//
//	@Summary		Get memory array information
//	@Description	Read physical memory array information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{object}	dto.MemoryArrayInfo	"Memory array information"
//	@Failure		404	{object}	map[string]string	"Memory array info not available"
//	@Router			/hardware/memory-array [get]
func (s *Server) handleHardwareMemoryArray(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || hardware.MemoryArray == nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "Memory array information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.MemoryArray)
}

// handleHardwareMemoryDevices godoc
//
//	@Summary		Get memory device information
//	@Description	Read individual memory device (DIMM) information from DMI data
//	@Tags			Hardware
//	@Produce		json
//	@Success		200	{array}		dto.MemoryDeviceInfo	"Memory device information"
//	@Failure		404	{object}	map[string]string		"Memory device info not available"
//	@Router			/hardware/memory-devices [get]
func (s *Server) handleHardwareMemoryDevices(w http.ResponseWriter, _ *http.Request) {
	hardware := s.GetHardwareCache()

	if hardware == nil || len(hardware.MemoryDevices) == 0 {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "Memory device information not available"})
		return
	}

	respondJSON(w, http.StatusOK, hardware.MemoryDevices)
}

// handleRegistration godoc
//
//	@Summary		Get registration status
//	@Description	Read Unraid license/registration information
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.Registration	"Registration information"
//	@Router			/registration [get]
func (s *Server) handleRegistration(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting registration information")

	registration := s.GetRegistrationCache()

	if registration == nil {
		registration = &dto.Registration{
			Type:      "unknown",
			State:     "invalid",
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, registration)
}

// handleLogs godoc
//
//	@Summary		Get logs
//	@Description	List available log files or get log content with optional pagination
//	@Tags			Logs
//	@Produce		json
//	@Param			path	query		string	false	"Log file path (if empty, lists all logs)"
//	@Param			lines	query		integer	false	"Number of lines to return"
//	@Param			start	query		integer	false	"Starting line number"
//	@Success		200		{object}	dto.LogFileContent	"Log content or list"
//	@Failure		500		{object}	map[string]string	"Error reading logs"
//	@Router			/logs [get]
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting logs")

	// Get query parameters
	path := r.URL.Query().Get("path")
	linesParam := r.URL.Query().Get("lines")
	startParam := r.URL.Query().Get("start")

	// If no path specified, list all available logs
	if path == "" {
		logs := s.listLogFiles()
		respondJSON(w, http.StatusOK, map[string]any{"logs": logs})
		return
	}

	// Get log content with optional pagination
	content, err := s.getLogContent(path, linesParam, startParam)
	if err != nil {
		logger.Error("API: Failed to read log content: %v", err)
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "Failed to read log content"})
		return
	}

	respondJSON(w, http.StatusOK, content)
}

// handleLogFile godoc
//
//	@Summary		Get specific log file
//	@Description	Read a specific log file by filename with optional pagination
//	@Tags			Logs
//	@Produce		json
//	@Param			filename	path		string	true	"Log filename"
//	@Param			lines		query		integer	false	"Number of lines to return"
//	@Param			start		query		integer	false	"Starting line number"
//	@Success		200			{object}	dto.LogFileContent	"Log content"
//	@Failure		400			{object}	dto.Response	"Invalid filename"
//	@Failure		404			{object}	dto.Response	"Log file not found"
//	@Failure		500			{object}	dto.Response	"Error reading log"
//	@Router			/logs/{filename} [get]
func (s *Server) handleLogFile(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	filename := vars["filename"]
	logger.Debug("API: Getting log file: %s", filename)

	// Validate filename to prevent directory traversal (CWE-22)
	if err := lib.ValidateLogFilename(filename); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid filename: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	// Find the log file in our known log paths
	logs := s.listLogFiles()
	var foundPath string
	for _, log := range logs {
		// Match by filename (base name) or full name (for plugin logs)
		if log.Name == filename || filepath.Base(log.Path) == filename {
			foundPath = log.Path
			break
		}
	}

	if foundPath == "" {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Log file not found: %s", filename),
			Timestamp: time.Now(),
		})
		return
	}

	// Get optional query parameters for pagination
	linesParam := r.URL.Query().Get("lines")
	startParam := r.URL.Query().Get("start")

	// Get log content
	content, err := s.getLogContent(foundPath, linesParam, startParam)
	if err != nil {
		logger.Error("API: Failed to read log file %s: %v", filename, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to read log file",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, content)
}

// Helper function to respond with JSON
func respondJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logger.Error("Failed to encode JSON response: %v", err)
	}
}

// Helper function to respond with error
func respondWithError(w http.ResponseWriter, status int, message string) {
	respondJSON(w, status, dto.Response{
		Success:   false,
		Message:   message,
		Timestamp: time.Now(),
	})
}

// handleNotifications godoc
//
//	@Summary		Get all notifications
//	@Description	Read all notifications with overview counts, optionally filtered by importance
//	@Tags			Notifications
//	@Produce		json
//	@Param			importance	query		string	false	"Filter by importance level (alert, warning, normal)"
//	@Success		200			{object}	dto.NotificationList	"Notifications with overview"
//	@Router			/notifications [get]
func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		notificationList = &dto.NotificationList{
			Overview: dto.NotificationOverview{
				Unread:  dto.NotificationCounts{},
				Archive: dto.NotificationCounts{},
			},
			Notifications: []dto.Notification{},
			Timestamp:     time.Now(),
		}
	}

	// Filter by importance if specified
	importance := r.URL.Query().Get("importance")
	if importance != "" {
		filtered := []dto.Notification{}
		for _, n := range notificationList.Notifications {
			if n.Importance == importance {
				filtered = append(filtered, n)
			}
		}
		notificationList.Notifications = filtered
	}

	respondJSON(w, http.StatusOK, notificationList)
}

// handleNotificationsUnread godoc
//
//	@Summary		Get unread notifications
//	@Description	Read only unread notifications
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Unread notifications with count"
//	@Router			/notifications/unread [get]
func (s *Server) handleNotificationsUnread(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"notifications": []dto.Notification{},
			"count":         0,
		})
		return
	}

	unread := []dto.Notification{}
	for _, n := range notificationList.Notifications {
		if n.Type == "unread" {
			unread = append(unread, n)
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"notifications": unread,
		"count":         len(unread),
	})
}

// handleNotificationsArchive godoc
//
//	@Summary		Get archived notifications
//	@Description	Read only archived notifications
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Archived notifications with count"
//	@Router			/notifications/archive [get]
func (s *Server) handleNotificationsArchive(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"notifications": []dto.Notification{},
			"count":         0,
		})
		return
	}

	archived := []dto.Notification{}
	for _, n := range notificationList.Notifications {
		if n.Type == "archive" {
			archived = append(archived, n)
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"notifications": archived,
		"count":         len(archived),
	})
}

// handleNotificationsOverview godoc
//
//	@Summary		Get notification counts
//	@Description	Read only the notification overview counts
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	dto.NotificationOverview	"Notification counts by category"
//	@Router			/notifications/overview [get]
func (s *Server) handleNotificationsOverview(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, dto.NotificationOverview{
			Unread:  dto.NotificationCounts{},
			Archive: dto.NotificationCounts{},
		})
		return
	}

	respondJSON(w, http.StatusOK, notificationList.Overview)
}

// handleNotificationByID godoc
//
//	@Summary		Get notification by ID
//	@Description	Read a specific notification by its ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string	true	"Notification ID"
//	@Success		200	{object}	dto.Notification	"Notification details"
//	@Failure		404	{object}	map[string]string	"Notification not found"
//	@Router			/notifications/{id} [get]
func (s *Server) handleNotificationByID(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondWithError(w, http.StatusNotFound, "Notification not found")
		return
	}

	for _, n := range notificationList.Notifications {
		if n.ID == id {
			respondJSON(w, http.StatusOK, n)
			return
		}
	}

	respondWithError(w, http.StatusNotFound, "Notification not found")
}

// handleCreateNotification godoc
//
//	@Summary		Create notification
//	@Description	Create a new system notification
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			notification	body		object{title=string,subject=string,description=string,importance=string,link=string}	true	"Notification data"
//	@Success		201				{object}	map[string]string	"Notification created"
//	@Failure		400				{object}	map[string]string	"Invalid request"
//	@Failure		500				{object}	map[string]string	"Failed to create notification"
//	@Router			/notifications [post]
func (s *Server) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title       string `json:"title"`
		Subject     string `json:"subject"`
		Description string `json:"description"`
		Importance  string `json:"importance"`
		Link        string `json:"link"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.Title == "" {
		respondWithError(w, http.StatusBadRequest, "Title is required")
		return
	}

	if req.Importance == "" {
		req.Importance = "info"
	}

	if err := controllers.CreateNotification(req.Title, req.Subject, req.Description, req.Importance, req.Link); err != nil {
		logger.Error("API: Failed to create notification: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to create notification")
		return
	}

	respondJSON(w, http.StatusCreated, map[string]string{"message": "Notification created successfully"})
}

// handleArchiveNotification godoc
//
//	@Summary		Archive notification
//	@Description	Archive a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string	true	"Notification ID"
//	@Success		200	{object}	map[string]string	"Notification archived"
//	@Failure		500	{object}	map[string]string	"Failed to archive"
//	@Router			/notifications/{id}/archive [post]
func (s *Server) handleArchiveNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	if err := controllers.ArchiveNotification(id); err != nil {
		logger.Error("API: Failed to archive notification %s: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to archive notification")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification archived successfully"})
}

// handleUnarchiveNotification godoc
//
//	@Summary		Unarchive notification
//	@Description	Unarchive a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string	true	"Notification ID"
//	@Success		200	{object}	map[string]string	"Notification unarchived"
//	@Failure		500	{object}	map[string]string	"Failed to unarchive"
//	@Router			/notifications/{id}/unarchive [post]
func (s *Server) handleUnarchiveNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	if err := controllers.UnarchiveNotification(id); err != nil {
		logger.Error("API: Failed to unarchive notification %s: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to unarchive notification")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification unarchived successfully"})
}

// handleDeleteNotification godoc
//
//	@Summary		Delete notification
//	@Description	Delete a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id			path		string	true	"Notification ID"
//	@Param			archived	query		boolean	false	"Whether notification is archived"
//	@Success		200			{object}	map[string]string	"Notification deleted"
//	@Failure		500			{object}	map[string]string	"Failed to delete"
//	@Router			/notifications/{id} [delete]
func (s *Server) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	// Check if notification is in archive
	isArchived := r.URL.Query().Get("archived") == "true"

	if err := controllers.DeleteNotification(id, isArchived); err != nil {
		logger.Error("API: Failed to delete notification %s: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to delete notification")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification deleted successfully"})
}

// handleArchiveAllNotifications godoc
//
//	@Summary		Archive all notifications
//	@Description	Archive all unread notifications
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	map[string]string	"All notifications archived"
//	@Failure		500	{object}	map[string]string	"Failed to archive"
//	@Router			/notifications/archive/all [post]
func (s *Server) handleArchiveAllNotifications(w http.ResponseWriter, _ *http.Request) {
	if err := controllers.ArchiveAllNotifications(); err != nil {
		logger.Error("API: Failed to archive all notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to archive all notifications")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"message": "All notifications archived successfully"})
}

// handleUnassignedDevices godoc
//
//	@Summary		Get all unassigned devices
//	@Description	Read all unassigned devices and remote shares
//	@Tags			Unassigned Devices
//	@Produce		json
//	@Success		200	{object}	dto.UnassignedDeviceList	"Unassigned devices and remote shares"
//	@Router			/unassigned [get]
func (s *Server) handleUnassignedDevices(w http.ResponseWriter, _ *http.Request) {
	cache := s.GetUnassignedCache()

	if cache == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"devices":       []any{},
			"remote_shares": []any{},
			"timestamp":     time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, cache)
}

// handleUnassignedDevicesList godoc
//
//	@Summary		Get unassigned devices only
//	@Description	Read only unassigned devices (excludes remote shares)
//	@Tags			Unassigned Devices
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Unassigned devices"
//	@Router			/unassigned/devices [get]
func (s *Server) handleUnassignedDevicesList(w http.ResponseWriter, _ *http.Request) {
	cache := s.GetUnassignedCache()

	if cache == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"devices":   []any{},
			"timestamp": time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"devices":   cache.Devices,
		"timestamp": cache.Timestamp,
	})
}

// handleUnassignedRemoteShares godoc
//
//	@Summary		Get remote shares only
//	@Description	Read only remote shares (excludes local unassigned devices)
//	@Tags			Unassigned Devices
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Remote shares"
//	@Router			/unassigned/remote-shares [get]
func (s *Server) handleUnassignedRemoteShares(w http.ResponseWriter, _ *http.Request) {
	cache := s.GetUnassignedCache()

	if cache == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"remote_shares": []any{},
			"timestamp":     time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"remote_shares": cache.RemoteShares,
		"timestamp":     cache.Timestamp,
	})
}

// handleMountRemoteShare godoc
//
//	@Summary		Mount a remote share
//	@Description	Mount an SMB or NFS share from the Unassigned Devices configuration. Use a source from remote_shares. Use "//server/share" for SMB or "server:/export" for NFS.
//	@Tags			Unassigned Devices
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.RemoteShareActionRequest	true	"Remote share source"
//	@Success		200		{object}	dto.Response					"Remote share mounted"
//	@Failure		400		{object}	dto.Response					"Invalid request"
//	@Failure		500		{object}	dto.Response					"Failed to mount"
//	@Router			/unassigned/remote-shares/mount [post]
func (s *Server) handleMountRemoteShare(w http.ResponseWriter, r *http.Request) {
	s.handleRemoteShareAction(w, r, "mount")
}

// handleUnmountRemoteShare godoc
//
//	@Summary		Unmount a remote share
//	@Description	Unmount an SMB or NFS share that Unassigned Devices mounted. Use a source from remote_shares. Use "//server/share" for SMB or "server:/export" for NFS.
//	@Tags			Unassigned Devices
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.RemoteShareActionRequest	true	"Remote share source"
//	@Success		200		{object}	dto.Response					"Remote share unmounted"
//	@Failure		400		{object}	dto.Response					"Invalid request"
//	@Failure		500		{object}	dto.Response					"Failed to unmount"
//	@Router			/unassigned/remote-shares/unmount [post]
func (s *Server) handleUnmountRemoteShare(w http.ResponseWriter, r *http.Request) {
	s.handleRemoteShareAction(w, r, "unmount")
}

// handleRemoteShareAction is the shared implementation for the mount and
// unmount remote-share endpoints.
func (s *Server) handleRemoteShareAction(w http.ResponseWriter, r *http.Request, action string) {
	var req dto.RemoteShareActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	if err := lib.ValidateRemoteShareSource(req.Source); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewRemoteShareController()
	var err error
	switch action {
	case "mount":
		err = controller.Mount(req.Source)
	case "unmount":
		err = controller.Unmount(req.Source)
	default:
		// Unreachable in normal operation: action is supplied internally by the
		// mount/unmount wrapper handlers, never by the client. Reaching here
		// indicates a programming error, hence HTTP 500.
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Unknown remote share action: %s", action),
			Timestamp: time.Now(),
		})
		return
	}
	if err != nil {
		logger.Error("API: Failed to %s remote share %q: %v", action, req.Source, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to %s remote share", action),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Remote share %s initiated for %s", action, req.Source),
		Timestamp: time.Now(),
	})
}

// ============================================================================
// ZFS Handlers
// ============================================================================

// handleZFSPools godoc
//
//	@Summary		Get all ZFS pools
//	@Description	Read information about all ZFS pools
//	@Tags			ZFS
//	@Produce		json
//	@Success		200	{array}	dto.ZFSPool	"List of ZFS pools"
//	@Router			/zfs/pools [get]
func (s *Server) handleZFSPools(w http.ResponseWriter, _ *http.Request) {
	pools := s.GetZFSPoolsCache()

	if pools == nil {
		pools = []dto.ZFSPool{}
	}

	respondJSON(w, http.StatusOK, pools)
}

// handleZFSPool godoc
//
//	@Summary		Get specific ZFS pool
//	@Description	Read information about a specific ZFS pool by name
//	@Tags			ZFS
//	@Produce		json
//	@Param			name	path		string	true	"Pool name"
//	@Success		200		{object}	dto.ZFSPool		"ZFS pool information"
//	@Failure		404		{object}	dto.Response	"Pool not found"
//	@Router			/zfs/pools/{name} [get]
func (s *Server) handleZFSPool(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	poolName := vars["name"]

	pools := s.GetZFSPoolsCache()

	// Find pool by name
	for _, pool := range pools {
		if pool.Name == poolName {
			respondJSON(w, http.StatusOK, pool)
			return
		}
	}

	// Pool not found
	respondJSON(w, http.StatusNotFound, dto.Response{
		Success:   false,
		Message:   fmt.Sprintf("ZFS pool not found: %s", poolName),
		Timestamp: time.Now(),
	})
}

// handleZFSDatasets godoc
//
//	@Summary		Get all ZFS datasets
//	@Description	Read information about all ZFS datasets
//	@Tags			ZFS
//	@Produce		json
//	@Success		200	{array}	dto.ZFSDataset	"List of ZFS datasets"
//	@Router			/zfs/datasets [get]
func (s *Server) handleZFSDatasets(w http.ResponseWriter, _ *http.Request) {
	datasets := s.GetZFSDatasetsCache()

	if datasets == nil {
		datasets = []dto.ZFSDataset{}
	}

	respondJSON(w, http.StatusOK, datasets)
}

// handleZFSSnapshots godoc
//
//	@Summary		Get all ZFS snapshots
//	@Description	Read information about all ZFS snapshots
//	@Tags			ZFS
//	@Produce		json
//	@Success		200	{array}	dto.ZFSSnapshot	"List of ZFS snapshots"
//	@Router			/zfs/snapshots [get]
func (s *Server) handleZFSSnapshots(w http.ResponseWriter, _ *http.Request) {
	snapshots := s.GetZFSSnapshotsCache()

	if snapshots == nil {
		snapshots = []dto.ZFSSnapshot{}
	}

	respondJSON(w, http.StatusOK, snapshots)
}

// handleZFSARC godoc
//
//	@Summary		Get ZFS ARC statistics
//	@Description	Read ZFS Adaptive Replacement Cache (ARC) statistics
//	@Tags			ZFS
//	@Produce		json
//	@Success		200	{object}	dto.ZFSARCStats	"ZFS ARC statistics"
//	@Router			/zfs/arc [get]
func (s *Server) handleZFSARC(w http.ResponseWriter, _ *http.Request) {
	arcStats := s.GetZFSARCStatsCache()

	if arcStats == nil {
		arcStats = &dto.ZFSARCStats{
			Timestamp: time.Now(),
		}
	}

	respondJSON(w, http.StatusOK, arcStats)
}

// handleCollectorsStatus godoc
//
//	@Summary		Get all collectors status
//	@Description	Read status of all data collectors including enabled state and intervals
//	@Tags			Collectors
//	@Produce		json
//	@Success		200	{object}	dto.CollectorsStatusResponse	"Collectors status"
//	@Router			/collectors/status [get]
func (s *Server) handleCollectorsStatus(w http.ResponseWriter, _ *http.Request) {
	// If we have a collector manager, use it for real-time status
	if s.collectorManager != nil {
		status := s.collectorManager.GetAllStatus()
		respondJSON(w, http.StatusOK, status)
		return
	}

	// Fallback to static configuration (legacy mode)
	type collectorDef struct {
		name     string
		interval int
	}

	collectors := []collectorDef{
		{"system", s.ctx.Intervals.System},
		{"array", s.ctx.Intervals.Array},
		{"disk", s.ctx.Intervals.Disk},
		{"docker", s.ctx.Intervals.Docker},
		{"vm", s.ctx.Intervals.VM},
		{"ups", s.ctx.Intervals.UPS},
		{"nut", s.ctx.Intervals.NUT},
		{"gpu", s.ctx.Intervals.GPU},
		{"shares", s.ctx.Intervals.Shares},
		{"network", s.ctx.Intervals.Network},
		{"hardware", s.ctx.Intervals.Hardware},
		{"zfs", s.ctx.Intervals.ZFS},
		{"notification", s.ctx.Intervals.Notification},
		{"registration", s.ctx.Intervals.Registration},
		{"unassigned", s.ctx.Intervals.Unassigned},
	}

	var statuses []dto.CollectorStatus
	enabledCount := 0
	disabledCount := 0
	mode := domain.CollectionModeManual
	if s.ctx.DynamicCollection() {
		mode = domain.CollectionModeDynamic
	}

	for _, c := range collectors {
		enabled := c.interval > 0
		status := "running"
		if !enabled {
			status = "disabled"
			disabledCount++
		} else {
			enabledCount++
		}

		st := dto.CollectorStatus{
			Name:     c.name,
			Enabled:  enabled,
			Interval: c.interval,
			Status:   status,
			Mode:     mode,
		}
		// Without a manager only Manual mode's schedule is known: the configured interval.
		if enabled && mode == domain.CollectionModeManual {
			st.EffectiveInterval = c.interval
			st.Reason = "manual"
		}
		statuses = append(statuses, st)
	}

	respondJSON(w, http.StatusOK, dto.CollectorsStatusResponse{
		Collectors:    statuses,
		Mode:          mode,
		Total:         len(collectors),
		EnabledCount:  enabledCount,
		DisabledCount: disabledCount,
		Timestamp:     time.Now(),
	})
}

// handleCollectorStatus godoc
//
//	@Summary		Get specific collector status
//	@Description	Read status of a specific collector by name
//	@Tags			Collectors
//	@Produce		json
//	@Param			name	path		string	true	"Collector name (e.g., system, docker, vm)"
//	@Success		200		{object}	dto.CollectorResponse	"Collector status"
//	@Failure		404		{object}	dto.Response			"Collector not found"
//	@Failure		503		{object}	dto.Response			"Collector management not available"
//	@Router			/collectors/{name} [get]
func (s *Server) handleCollectorStatus(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	if s.collectorManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success:   false,
			Message:   "collector management not available",
			Timestamp: time.Now(),
		})
		return
	}

	status, err := s.collectorManager.GetStatus(name)
	if err != nil {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.CollectorResponse{
		Success:   true,
		Message:   fmt.Sprintf("collector %s status retrieved", name),
		Collector: *status,
		Timestamp: time.Now(),
	})
}

// handleCollectorEnable godoc
//
//	@Summary		Enable collector
//	@Description	Enable a specific collector at runtime
//	@Tags			Collectors
//	@Produce		json
//	@Param			name	path		string	true	"Collector name"
//	@Success		200		{object}	dto.CollectorResponse	"Collector enabled"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		404		{object}	dto.Response			"Collector not found"
//	@Failure		503		{object}	dto.Response			"Collector management not available"
//	@Router			/collectors/{name}/enable [post]
func (s *Server) handleCollectorEnable(w http.ResponseWriter, r *http.Request) {
	s.handleCollectorStateChange(w, r, true)
}

// handleCollectorDisable godoc
//
//	@Summary		Disable collector
//	@Description	Disable a specific collector at runtime
//	@Tags			Collectors
//	@Produce		json
//	@Param			name	path		string	true	"Collector name"
//	@Success		200		{object}	dto.CollectorResponse	"Collector disabled"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		404		{object}	dto.Response			"Collector not found"
//	@Failure		503		{object}	dto.Response			"Collector management not available"
//	@Router			/collectors/{name}/disable [post]
func (s *Server) handleCollectorDisable(w http.ResponseWriter, r *http.Request) {
	s.handleCollectorStateChange(w, r, false)
}

// handleCollectorStateChange is a shared helper for enable/disable operations
func (s *Server) handleCollectorStateChange(w http.ResponseWriter, r *http.Request, enable bool) {
	vars := mux.Vars(r)
	name := vars["name"]

	if s.collectorManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success:   false,
			Message:   "collector management not available",
			Timestamp: time.Now(),
		})
		return
	}

	action := "Enabling"
	actionPast := "enabled"
	var actionErr error
	if enable {
		logger.Info("Enabling collector: %s", name)
		actionErr = s.collectorManager.EnableCollector(name)
	} else {
		action = "Disabling"
		actionPast = "disabled"
		logger.Info("Disabling collector: %s", name)
		actionErr = s.collectorManager.DisableCollector(name)
	}

	if actionErr != nil {
		statusCode := http.StatusBadRequest
		if actionErr.Error() == fmt.Sprintf("unknown collector: %s", name) {
			statusCode = http.StatusNotFound
		}
		respondJSON(w, statusCode, dto.Response{
			Success:   false,
			Message:   actionErr.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	status, err := s.collectorManager.GetStatus(name)
	if err != nil {
		logger.Warning("%s collector %s succeeded but status retrieval failed: %v", action, name, err)
	}
	respondJSON(w, http.StatusOK, dto.CollectorResponse{
		Success:   true,
		Message:   fmt.Sprintf("%s collector %s", name, actionPast),
		Collector: *status,
		Timestamp: time.Now(),
	})
}

// handleCollectorInterval godoc
//
//	@Summary		Update collector interval
//	@Description	Update the collection interval for a specific collector
//	@Tags			Collectors
//	@Accept			json
//	@Produce		json
//	@Param			name		path		string							true	"Collector name"
//	@Param			interval	body		dto.CollectorIntervalRequest	true	"New interval in seconds"
//	@Success		200			{object}	dto.CollectorResponse			"Interval updated"
//	@Failure		400			{object}	dto.Response					"Invalid request"
//	@Failure		404			{object}	dto.Response					"Collector not found"
//	@Failure		409			{object}	dto.Response					"Dynamic collection mode: the agent manages intervals"
//	@Failure		503			{object}	dto.Response					"Collector management not available"
//	@Router			/collectors/{name}/interval [patch]
func (s *Server) handleCollectorInterval(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	if s.collectorManager == nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success:   false,
			Message:   "collector management not available",
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.CollectorIntervalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "invalid request body",
			Timestamp: time.Now(),
		})
		return
	}

	logger.Info("Updating collector %s interval to %d seconds", name, req.Interval)

	if err := s.collectorManager.UpdateInterval(name, req.Interval); err != nil {
		statusCode := http.StatusBadRequest
		if err.Error() == fmt.Sprintf("unknown collector: %s", name) {
			statusCode = http.StatusNotFound
		} else if errors.Is(err, domain.ErrDynamicCollectionMode) {
			statusCode = http.StatusConflict
		}
		respondJSON(w, statusCode, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	status, _ := s.collectorManager.GetStatus(name)
	respondJSON(w, http.StatusOK, dto.CollectorResponse{
		Success:   true,
		Message:   fmt.Sprintf("%s collector interval updated to %d seconds", name, req.Interval),
		Collector: *status,
		Timestamp: time.Now(),
	})
}

// =============================================================================
// Settings Endpoints - Issues #45, #46, #47, #48, #49, #50, #51, #52, #53
// =============================================================================

// handleDiskSettingsExtended godoc
//
//	@Summary		Get extended disk settings with temperature thresholds
//	@Description	Read disk configuration settings including global temperature thresholds for HDD and SSD
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.DiskSettingsExtended	"Extended disk settings with temp thresholds"
//	@Failure		500	{object}	dto.Response				"Failed to get settings"
//	@Router			/settings/disk-thresholds [get]
func (s *Server) handleDiskSettingsExtended(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting extended disk settings with temperature thresholds")

	settingsCollector := collectors.NewSettingsCollector()
	settings, err := settingsCollector.GetDiskSettingsExtended()

	if err != nil {
		logger.Error("API: Failed to get extended disk settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get extended disk settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

// handleMoverSettings godoc
//
//	@Summary		Get mover schedule and status
//	@Description	Read mover configuration, schedule, and current running status
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.MoverSettings	"Mover settings and status"
//	@Failure		500	{object}	dto.Response		"Failed to get settings"
//	@Router			/settings/mover [get]
func (s *Server) handleMoverSettings(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting mover settings")

	settingsCollector := collectors.NewSettingsCollector()
	settings, err := settingsCollector.GetMoverSettingsContext(r.Context())

	if err != nil {
		logger.Error("API: Failed to get mover settings: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get mover settings",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, settings)
}

// handleParitySchedule godoc
//
//	@Summary		Get parity check schedule
//	@Description	Read parity check schedule configuration
//	@Tags			Array
//	@Produce		json
//	@Success		200	{object}	dto.ParitySchedule	"Parity check schedule"
//	@Failure		500	{object}	dto.Response		"Failed to get schedule"
//	@Router			/array/parity-check/schedule [get]
func (s *Server) handleParitySchedule(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting parity check schedule")

	settingsCollector := collectors.NewSettingsCollector()
	schedule, err := settingsCollector.GetParitySchedule()

	if err != nil {
		logger.Error("API: Failed to get parity schedule: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get parity schedule",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, schedule)
}

// handleServiceStatus godoc
//
//	@Summary		Get Docker and VM service enabled status
//	@Description	Read whether Docker and VM Manager services are enabled in Unraid settings
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.ServiceStatus	"Service enabled status"
//	@Failure		500	{object}	dto.Response		"Failed to get status"
//	@Router			/settings/services [get]
func (s *Server) handleServiceStatus(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting service status")

	settingsCollector := collectors.NewSettingsCollector()
	status, err := settingsCollector.GetServiceStatus()

	if err != nil {
		logger.Error("API: Failed to get service status: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get service status",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, status)
}

// handlePluginList godoc
//
//	@Summary		Get installed plugins list
//	@Description	Read list of installed plugins with their versions and update status
//	@Tags			Plugins
//	@Produce		json
//	@Success		200	{object}	dto.PluginList	"List of installed plugins"
//	@Failure		500	{object}	dto.Response	"Failed to get plugins"
//	@Router			/plugins [get]
func (s *Server) handlePluginList(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting plugin list")

	settingsCollector := collectors.NewSettingsCollector()
	plugins, err := settingsCollector.GetPluginList(r.Context())

	if err != nil {
		logger.Error("API: Failed to get plugin list: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get plugin list",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, plugins)
}

// handleUpdateStatus godoc
//
//	@Summary		Get update availability status
//	@Description	Read Unraid OS and plugin update availability information
//	@Tags			Updates
//	@Produce		json
//	@Success		200	{object}	dto.UpdateStatus	"Update availability status"
//	@Failure		500	{object}	dto.Response		"Failed to get update status"
//	@Router			/updates [get]
func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	logger.Debug("API: Getting update status")

	settingsCollector := collectors.NewSettingsCollector()
	status, err := settingsCollector.GetUpdateStatus(r.Context())

	if err != nil {
		logger.Error("API: Failed to get update status: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get update status",
			Timestamp: time.Now(),
		})
		return
	}

	if cached := s.GetOSUpdateCache(); cached != nil {
		if cached.CurrentVersion != "" {
			status.CurrentVersion = cached.CurrentVersion
		}
		if cached.LatestVersion != "" {
			status.LatestVersion = cached.LatestVersion
		}
		if cached.Status != dto.OSUpdateStatusUnknown {
			status.OSUpdateAvailable = cached.UpdateAvailable
		}
	}

	respondJSON(w, http.StatusOK, status)
}

// handleFlashHealth godoc
//
//	@Summary		Get USB flash drive health
//	@Description	Read health information for the USB flash boot drive
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	dto.FlashDriveHealth	"Flash drive health information"
//	@Failure		500	{object}	dto.Response			"Failed to get flash health"
//	@Router			/system/flash [get]
func (s *Server) handleFlashHealth(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting flash drive health")

	settingsCollector := collectors.NewSettingsCollector()
	health, err := settingsCollector.GetFlashDriveHealth()

	if err != nil {
		logger.Error("API: Failed to get flash drive health: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get flash drive health",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, health)
}

// handleNetworkServices godoc
//
//	@Summary		Get network services status
//	@Description	Read status of all network services including SMB, NFS, FTP, SSH, Telnet, Avahi, WireGuard, etc.
//	@Tags			Configuration
//	@Produce		json
//	@Success		200	{object}	dto.NetworkServicesStatus	"Network services status"
//	@Failure		500	{object}	dto.Response				"Failed to get network services status"
//	@Router			/settings/network-services [get]
func (s *Server) handleNetworkServices(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting network services status")

	provider := s.networkServicesStatus
	if provider == nil {
		provider = collectors.NewSettingsCollector().GetNetworkServicesStatus
	}
	status, err := provider()

	if err != nil {
		logger.Error("API: Failed to get network services status: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get network services status",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, status)
}

// =============================================================================
// MQTT Endpoints
// =============================================================================

// handleMQTTStatus godoc
//
//	@Summary		Get MQTT status
//	@Description	Read MQTT connection status and configuration
//	@Tags			MQTT
//	@Produce		json
//	@Success		200	{object}	dto.MQTTStatus	"MQTT status"
//	@Router			/mqtt/status [get]
func (s *Server) handleMQTTStatus(w http.ResponseWriter, _ *http.Request) {
	logger.Debug("API: Getting MQTT status")

	// Check if MQTT is configured
	if s.mqttClient == nil {
		respondJSON(w, http.StatusOK, dto.MQTTStatus{
			Connected: false,
			Enabled:   s.ctx.MQTTConfig.Enabled,
			Broker:    s.ctx.MQTTConfig.Broker,
			LastError: "MQTT client not initialized",
			Timestamp: time.Now(),
		})
		return
	}

	status := s.mqttClient.GetStatus()
	respondJSON(w, http.StatusOK, status)
}

// handleMQTTTest godoc
//
//	@Summary		Test MQTT connection
//	@Description	Test the MQTT broker connection
//	@Tags			MQTT
//	@Produce		json
//	@Success		200	{object}	dto.MQTTTestResponse	"Test successful"
//	@Failure		500	{object}	dto.MQTTTestResponse	"Test failed"
//	@Router			/mqtt/test [post]
func (s *Server) handleMQTTTest(w http.ResponseWriter, _ *http.Request) {
	logger.Info("API: Testing MQTT connection")

	if s.mqttClient == nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.MQTTTestResponse{
			Success:   false,
			Message:   "MQTT client not initialized. Enable MQTT in configuration.",
			Timestamp: time.Now(),
		})
		return
	}

	err := s.mqttClient.TestConnection()
	if err != nil {
		logger.Error("API: MQTT test failed: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.MQTTTestResponse{
			Success:   false,
			Message:   "MQTT connection test failed",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.MQTTTestResponse{
		Success:   true,
		Message:   "MQTT connection test successful",
		Timestamp: time.Now(),
	})
}

// handleMQTTPublish godoc
//
//	@Summary		Publish custom MQTT message
//	@Description	Publish a custom message to a specific MQTT topic
//	@Tags			MQTT
//	@Accept			json
//	@Produce		json
//	@Param			message	body		dto.MQTTPublishRequest	true	"Message to publish"
//	@Success		200		{object}	dto.Response			"Message published"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		500		{object}	dto.Response			"Failed to publish"
//	@Router			/mqtt/publish [post]
func (s *Server) handleMQTTPublish(w http.ResponseWriter, r *http.Request) {
	logger.Info("API: Publishing custom MQTT message")

	if s.mqttClient == nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success:   false,
			Message:   "MQTT client not initialized. Enable MQTT in configuration.",
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.MQTTPublishRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	if req.Topic == "" {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Topic is required",
			Timestamp: time.Now(),
		})
		return
	}

	err := s.mqttClient.PublishCustom(req.Topic, req.Payload, req.Retained)
	if err != nil {
		logger.Error("API: Failed to publish MQTT message: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to publish message",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Message published to topic: %s", req.Topic),
		Timestamp: time.Now(),
	})
}

// ===== Container Update Handlers =====

// handleDockerCheckUpdates godoc
//
//	@Summary		Get cached container update status
//	@Description	Serves the cached container update result. Returns an empty result when no cache is available yet.
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{object}	dto.ContainerUpdatesResult	"Container update status"
//	@Router			/docker/updates [get]
func (s *Server) handleDockerCheckUpdates(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetContainerUpdatesCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, dto.ContainerUpdatesResult{})
}

// handleDockerUpdatesRefresh godoc
//
//	@Summary		Force a container update re-check
//	@Description	Runs an immediate registry digest comparison for all containers and publishes the result.
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{object}	dto.ContainerUpdatesResult	"Refreshed update status"
//	@Failure		500	{object}	dto.Response				"Check failed"
//	@Router			/docker/updates/refresh [post]
func (s *Server) handleDockerUpdatesRefresh(w http.ResponseWriter, r *http.Request) {
	dc := controllers.NewDockerController()
	defer func() { _ = dc.Close() }()
	result, err := dc.CheckAllContainerUpdates(r.Context())
	if err != nil {
		logger.Error("API: container update refresh failed: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success: false, Message: "update check failed", Timestamp: time.Now(),
		})
		return
	}
	domain.Publish(s.ctx.Hub, constants.TopicDockerUpdatesUpdate, result)
	respondJSON(w, http.StatusOK, result)
}

// handleDockerNetworks godoc
//
//	@Summary		Get Docker networks
//	@Description	Serves the cached Docker network list. Returns an empty list when no cache is available yet.
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{object}	dto.DockerNetworkList	"Docker network list"
//	@Router			/docker/networks [get]
func (s *Server) handleDockerNetworks(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetDockerNetworksCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, dto.DockerNetworkList{
		Networks:  []dto.DockerNetworkInfo{},
		Count:     0,
		Timestamp: time.Now(),
	})
}

// handleDockerCheckUpdate godoc
//
//	@Summary		Check a specific container for updates
//	@Description	Pull latest image and check if a specific container has an update available
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string						true	"Container ID or name"
//	@Success		200	{object}	dto.ContainerUpdateInfo		"Container update status"
//	@Failure		400	{object}	dto.Response				"Invalid container reference"
//	@Failure		500	{object}	dto.Response				"Failed to check update"
//	@Router			/docker/{id}/check-update [get]
func (s *Server) handleDockerCheckUpdate(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.CheckContainerUpdate(r.Context(), containerRef)
	if err != nil {
		logger.Error("API: Failed to check container update for %s: %v", containerRef, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to check for update",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// handleDockerSize godoc
//
//	@Summary		Get container size
//	@Description	Get size information for a specific Docker container
//	@Tags			Docker
//	@Produce		json
//	@Param			id	path		string					true	"Container ID or name"
//	@Success		200	{object}	dto.ContainerSizeInfo	"Container size information"
//	@Failure		400	{object}	dto.Response			"Invalid container reference"
//	@Failure		500	{object}	dto.Response			"Failed to get container size"
//	@Router			/docker/{id}/size [get]
func (s *Server) handleDockerSize(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.GetContainerSize(containerRef)
	if err != nil {
		logger.Error("API: Failed to get container size for %s: %v", containerRef, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get container size",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// handleDockerUpdate godoc
//
//	@Summary		Update a specific container
//	@Description	Pull latest image and recreate the container with the updated image. Long pulls clear HTTP write deadlines so synchronous updates complete cleanly.
//	@Tags			Docker
//	@Produce		json
//	@Param			id		path		string						true	"Container ID or name"
//	@Param			force	query		bool						false	"Recreate container even if the image is unchanged"
//	@Success		200		{object}	dto.ContainerUpdateResult	"Container update result"
//	@Failure		400		{object}	dto.Response				"Invalid container reference or configuration"
//	@Failure		404		{object}	dto.Response				"Container not found"
//	@Failure		409		{object}	dto.Response				"Container update already in progress"
//	@Failure		502		{object}	dto.Response				"Upstream registry authentication or pull error"
//	@Failure		500		{object}	dto.Response				"Failed to update container"
//	@Router			/docker/{id}/update [post]
func (s *Server) handleDockerUpdate(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	// Check for force parameter
	force := r.URL.Query().Get("force") == "true"

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.UpdateContainer(containerRef, force)
	if err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to update container")
		logger.Error("API: Failed to update container %s (status=%d): %v", containerRef, status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	if result != nil && (result.Recreated || result.Updated || result.Pulled) {
		s.TriggerDockerUpdatesRefresh()
	}

	respondJSON(w, http.StatusOK, result)
}

// handleDockerUpdateAll godoc
//
//	@Summary		Update all containers
//	@Description	Check all containers for updates and update those that have updates available. Long pulls clear HTTP write deadlines so synchronous bulk updates complete cleanly.
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{object}	dto.ContainerBulkUpdateResult	"Bulk update results"
//	@Failure		500	{object}	dto.Response					"Failed to update containers"
//	@Router			/docker/update-all [post]
func (s *Server) handleDockerUpdateAll(w http.ResponseWriter, _ *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	logger.Info("API: Updating all containers")

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.UpdateAllContainers()
	if err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to update containers")
		logger.Error("API: Failed to update all containers (status=%d): %v", status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	if result != nil && (result.Succeeded > 0 || slices.ContainsFunc(result.Results, func(r dto.ContainerUpdateResult) bool { return r.Pulled })) {
		s.TriggerDockerUpdatesRefresh()
	}

	respondJSON(w, http.StatusOK, result)
}

// ===== Plugin Update Handlers =====

// handlePluginCheckUpdates godoc
//
//	@Summary		Get cached plugin update status
//	@Description	Serves the cached plugin update result. Returns an empty result when no cache is available yet.
//	@Tags			Plugins
//	@Produce		json
//	@Success		200	{object}	dto.PluginList	"Plugin update status"
//	@Router			/plugins/check-updates [get]
func (s *Server) handlePluginCheckUpdates(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetPluginUpdatesCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, dto.PluginList{})
}

// handlePluginUpdatesRefresh godoc
//
//	@Summary		Force a plugin update re-check
//	@Description	Runs an immediate plugin update check and publishes the result.
//	@Tags			Plugins
//	@Produce		json
//	@Success		200	{object}	dto.PluginList	"Refreshed plugin update status"
//	@Failure		500	{object}	dto.Response	"Check failed"
//	@Router			/plugins/updates/refresh [post]
func (s *Server) handlePluginUpdatesRefresh(w http.ResponseWriter, r *http.Request) {
	// The check can outlive the server-wide WriteTimeout; extend this response's
	// deadline only. Writers without deadline support keep the server default.
	writeTimeout := controllers.PluginRefreshWriteTimeout
	if s.pluginRefreshWriteTimeout != 0 {
		writeTimeout = s.pluginRefreshWriteTimeout
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
	refresh := controllers.NewPluginController().CheckPluginUpdates
	if s.pluginRefreshFn != nil {
		refresh = s.pluginRefreshFn
	}
	updates, err := refresh(r.Context())
	if err != nil {
		logger.Error("API: plugin update refresh failed: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success: false, Message: "plugin update check failed", Timestamp: time.Now(),
		})
		return
	}
	result := &dto.PluginList{
		Plugins:          updates,
		TotalCount:       len(updates),
		UpdatesAvailable: len(updates),
		Timestamp:        time.Now(),
	}
	domain.Publish(s.ctx.Hub, constants.TopicPluginUpdatesUpdate, result)
	respondJSON(w, http.StatusOK, result)
}

// ===== VM Clone & Snapshot Handlers =====

// handleVMClone godoc
//
//	@Summary		Clone a virtual machine
//	@Description	Clone a VM including disk images (source VM must be shut off)
//	@Tags			VMs
//	@Produce		json
//	@Param			name		path		string			true	"Source VM name"
//	@Param			clone_name	query		string			true	"Name for the cloned VM"
//	@Success		200			{object}	dto.Response	"VM cloned successfully"
//	@Failure		400			{object}	dto.Response	"Invalid parameters"
//	@Failure		500			{object}	dto.Response	"Failed to clone VM"
//	@Router			/vm/{name}/clone [post]
func (s *Server) handleVMClone(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	cloneName := r.URL.Query().Get("clone_name")
	if cloneName == "" {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "clone_name query parameter is required",
			Timestamp: time.Now(),
		})
		return
	}

	if err := lib.ValidateVMName(cloneName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid clone name: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewVMController()
	err := controller.CloneVM(vmName, cloneName)
	if err != nil {
		logger.Error("API: Failed to clone VM %s: %v", vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to clone VM",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("VM '%s' cloned as '%s'", vmName, cloneName),
		Timestamp: time.Now(),
	})
}

// handleVMCreateSnapshot godoc
//
//	@Summary		Create a VM snapshot
//	@Description	Create a snapshot of a virtual machine
//	@Tags			VMs
//	@Produce		json
//	@Param			name			path		string			true	"VM name"
//	@Param			snapshot_name	query		string			true	"Snapshot name"
//	@Param			description		query		string			false	"Snapshot description"
//	@Success		200				{object}	dto.Response	"Snapshot created"
//	@Failure		400				{object}	dto.Response	"Invalid parameters"
//	@Failure		500				{object}	dto.Response	"Failed to create snapshot"
//	@Router			/vm/{name}/snapshot [post]
func (s *Server) handleVMCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	snapshotName := r.URL.Query().Get("snapshot_name")
	if snapshotName == "" {
		// Auto-generate snapshot name
		snapshotName = fmt.Sprintf("snapshot-%d", time.Now().Unix())
	} else {
		if err := lib.ValidateSnapshotName(snapshotName); err != nil {
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Invalid snapshot name: %v", err),
				Timestamp: time.Now(),
			})
			return
		}
	}

	description := r.URL.Query().Get("description")

	controller := controllers.NewVMController()
	err := controller.CreateSnapshot(vmName, snapshotName, description)
	if err != nil {
		logger.Error("API: Failed to create snapshot for VM %s: %v", vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to create snapshot",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Snapshot '%s' created for VM '%s'", snapshotName, vmName),
		Timestamp: time.Now(),
	})
}

// handleVMListSnapshots godoc
//
//	@Summary		List VM snapshots
//	@Description	List all snapshots for a virtual machine
//	@Tags			VMs
//	@Produce		json
//	@Param			name	path		string				true	"VM name"
//	@Success		200		{object}	dto.VMSnapshotList	"Snapshot list"
//	@Failure		400		{object}	dto.Response		"Invalid VM name"
//	@Failure		500		{object}	dto.Response		"Failed to list snapshots"
//	@Router			/vm/{name}/snapshots [get]
func (s *Server) handleVMListSnapshots(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewVMController()
	result, err := controller.ListSnapshots(vmName)
	if err != nil {
		logger.Error("API: Failed to list snapshots for VM %s: %v", vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to list snapshots",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// handleVMDeleteSnapshot godoc
//
//	@Summary		Delete a VM snapshot
//	@Description	Delete a specific snapshot of a virtual machine
//	@Tags			VMs
//	@Produce		json
//	@Param			name			path		string			true	"VM name"
//	@Param			snapshot_name	path		string			true	"Snapshot name"
//	@Success		200				{object}	dto.Response	"Snapshot deleted"
//	@Failure		400				{object}	dto.Response	"Invalid parameters"
//	@Failure		500				{object}	dto.Response	"Failed to delete snapshot"
//	@Router			/vm/{name}/snapshots/{snapshot_name} [delete]
func (s *Server) handleVMDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]
	snapshotName := vars["snapshot_name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	if err := lib.ValidateSnapshotName(snapshotName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid snapshot name: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewVMController()
	err := controller.DeleteSnapshot(vmName, snapshotName)
	if err != nil {
		logger.Error("API: Failed to delete snapshot %s for VM %s: %v", snapshotName, vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to delete snapshot",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Snapshot '%s' deleted from VM '%s'", snapshotName, vmName),
		Timestamp: time.Now(),
	})
}

// handleVMRestoreSnapshot godoc
//
//	@Summary		Restore a VM snapshot
//	@Description	Restore a virtual machine to a previously created snapshot. WARNING: This reverts the VM to the snapshot state.
//	@Tags			VMs
//	@Produce		json
//	@Param			name			path		string			true	"VM name"
//	@Param			snapshot_name	path		string			true	"Snapshot name"
//	@Success		200				{object}	dto.Response	"Snapshot restored"
//	@Failure		400				{object}	dto.Response	"Invalid parameters"
//	@Failure		500				{object}	dto.Response	"Failed to restore snapshot"
//	@Router			/vm/{name}/snapshots/{snapshot_name}/restore [post]
func (s *Server) handleVMRestoreSnapshot(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	vmName := vars["name"]
	snapshotName := vars["snapshot_name"]

	if err := lib.ValidateVMName(vmName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	if err := lib.ValidateSnapshotName(snapshotName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid snapshot name: %v", err),
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewVMController()
	err := controller.RestoreSnapshot(vmName, snapshotName)
	if err != nil {
		logger.Error("API: Failed to restore snapshot %s for VM %s: %v", snapshotName, vmName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to restore snapshot",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Snapshot '%s' restored for VM '%s'", snapshotName, vmName),
		Timestamp: time.Now(),
	})
}

// handleDockerLogs godoc
//
//	@Summary		Get Docker container logs
//	@Description	Read stdout/stderr logs from a specific Docker container. Supports legacy tail mode and forward-window pagination via until, contains, cursor, and limit.
//	@Tags			Docker
//	@Produce		json
//	@Param			id			path		string				true	"Container ID or name"
//	@Param			tail		query		int					false	"Number of recent lines in legacy tail mode (default: 100, max: 5000)"
//	@Param			since		query		string				false	"Only logs since this timestamp (RFC3339/RFC3339Nano)"
//	@Param			until		query		string				false	"Forward window end timestamp (RFC3339/RFC3339Nano); enables window mode"
//	@Param			contains	query		string				false	"Case-sensitive substring filter in forward window mode"
//	@Param			cursor		query		string				false	"Pagination cursor from previous response next_cursor; enables window mode"
//	@Param			limit		query		int					false	"Maximum matching lines in forward window mode (default: 100, max: 5000)"
//	@Param			timestamps	query		bool				false	"Include timestamps in output"
//	@Success		200			{object}	dto.ContainerLogs	"Container logs"
//	@Failure		400			{object}	dto.Response		"Invalid container reference or window parameter"
//	@Failure		500			{object}	dto.Response		"Failed to get logs"
//	@Router			/docker/{id}/logs [get]
func (s *Server) handleDockerLogs(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	q := r.URL.Query()
	since := q.Get("since")
	until := q.Get("until")
	contains := q.Get("contains")
	cursor := q.Get("cursor")
	limitStr := q.Get("limit")
	timestamps := q.Get("timestamps") == "true"

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	if until != "" || contains != "" || cursor != "" || limitStr != "" {
		limit := 0
		if limitStr != "" {
			v, err := strconv.Atoi(limitStr)
			if err != nil || v <= 0 {
				respondJSON(w, http.StatusBadRequest, dto.Response{
					Success:   false,
					Message:   "limit must be a positive integer",
					Timestamp: time.Now(),
				})
				return
			}
			limit = v
		}
		result, err := controller.ContainerLogsWindow(r.Context(), containerRef, controllers.ContainerLogsWindowOptions{
			Since:      since,
			Until:      until,
			Contains:   contains,
			Cursor:     cursor,
			Limit:      limit,
			Timestamps: timestamps,
		})
		if err != nil {
			status := http.StatusInternalServerError
			msg := err.Error()
			switch {
			case containsAnyFold(msg, "invalid", "must not be after"):
				status = http.StatusBadRequest
			case containsAnyFold(msg, "not found"):
				status = http.StatusNotFound
			default:
				msg = "Failed to get container logs"
			}
			logger.Error("API: Failed to get windowed logs for container %s: %v", containerRef, err)
			respondJSON(w, status, dto.Response{
				Success:   false,
				Message:   msg,
				Timestamp: time.Now(),
			})
			return
		}
		respondJSON(w, http.StatusOK, result)
		return
	}

	tail := 100
	if tailStr := q.Get("tail"); tailStr != "" {
		if v, err := strconv.Atoi(tailStr); err == nil && v > 0 {
			tail = v
		}
	}

	result, err := controller.ContainerLogs(containerRef, tail, since, timestamps)
	if err != nil {
		logger.Error("API: Failed to get logs for container %s: %v", containerRef, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to get container logs",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// handleDockerAttachNetwork godoc
//
//	@Summary		Attach a container to an existing Docker network
//	@Description	Connect an existing Docker container to an existing Docker network with optional gateway priority (nonzero requires Docker Engine API >= 1.48). Requires confirm=true.
//	@Tags			Docker
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string								true	"Container ID or name"
//	@Param			request	body		dto.ContainerNetworkAttachRequest	true	"Target network, optional gw_priority, and confirm=true"
//	@Success		200		{object}	dto.Response						"Network attachment verified (data contains ContainerNetworkAttachResult)"
//	@Failure		400		{object}	dto.Response						"Invalid request, missing confirmation, or unsupported Docker API version"
//	@Failure		404		{object}	dto.Response						"Container or network not found"
//	@Failure		409		{object}	dto.Response						"Network already attached or operation in progress"
//	@Failure		500		{object}	dto.Response						"Failed to attach network"
//	@Router			/docker/{id}/networks/attach [post]
func (s *Server) handleDockerAttachNetwork(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	var req dto.ContainerNetworkAttachRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return
	}

	if !req.Confirm {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "confirm must be set to true to attach a container to a Docker network",
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewDockerController()
	defer controller.Close() //nolint:errcheck

	result, err := controller.AttachNetwork(r.Context(), containerRef, req.Network, req.GwPriority)
	if err != nil {
		status := controllers.HTTPStatusCode(err)
		msg := controllers.PublicUpdateErrorMessage(err, "Failed to attach container network")
		logger.Error("API: Failed to attach network %q to container %s (status=%d): %v", req.Network, containerRef, status, err)
		respondJSON(w, status, dto.Response{
			Success:   false,
			Message:   msg,
			Timestamp: time.Now(),
		})
		return
	}

	s.TriggerDockerRefresh()
	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   result.Message,
		Data:      result,
		Timestamp: result.Timestamp,
	})
}

func containsAnyFold(s string, substrs ...string) bool {
	lower := strings.ToLower(s)
	for _, sub := range substrs {
		if strings.Contains(lower, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// ===== Service Management Handlers =====

// handleServiceAction godoc
//
//	@Summary		Control an Unraid service
//	@Description	Start, stop, or restart an Unraid system service
//	@Tags			Services
//	@Produce		json
//	@Param			name	path		string			true	"Service name (docker, libvirt, smb, nfs, ftp, sshd, nginx, syslog, ntpd, avahi, wireguard)"
//	@Param			action	path		string			true	"Action (start, stop, restart)"
//	@Success		200		{object}	dto.Response	"Service action completed"
//	@Failure		400		{object}	dto.Response	"Invalid service or action"
//	@Failure		500		{object}	dto.Response	"Failed to execute action"
//	@Router			/services/{name}/{action} [post]
func (s *Server) handleServiceAction(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	serviceName := vars["name"]
	action := vars["action"]

	if err := lib.ValidateServiceName(serviceName); err != nil {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	if action != "start" && action != "stop" && action != "restart" {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid action: must be start, stop, or restart",
			Timestamp: time.Now(),
		})
		return
	}

	controller := controllers.NewServiceController()
	var err error
	switch action {
	case "start":
		err = controller.StartService(serviceName)
	case "stop":
		err = controller.StopService(serviceName)
	case "restart":
		err = controller.RestartService(serviceName)
	}

	if errors.Is(err, controllers.ErrServiceActionUnsupported) {
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	if err != nil {
		logger.Error("API: Failed to %s service %s: %v", action, serviceName, err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Failed to %s service", action),
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Service %s %sed successfully", serviceName, action),
		Timestamp: time.Now(),
	})
}

// handleServiceList godoc
//
//	@Summary		List available services
//	@Description	List all managed Unraid system services and their status
//	@Tags			Services
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Service list with status"
//	@Router			/services [get]
func (s *Server) handleServiceList(w http.ResponseWriter, _ *http.Request) {
	services := controllers.NewServiceController().ListServiceStatuses()

	respondJSON(w, http.StatusOK, map[string]any{
		"services":  services,
		"count":     len(services),
		"timestamp": time.Now(),
	})
}

// ===== Process Handlers =====

// handleProcessList godoc
//
//	@Summary		List running processes
//	@Description	Get running processes on the Unraid server with optional server-side filtering, pagination, and compact projection
//	@Tags			System
//	@Produce		json
//	@Param			sort_by	query		string				false	"Sort by: cpu, memory, pid, or name (default: cpu)"
//	@Param			limit	query		int					false	"Max processes to return (default: 50, max: 500)"
//	@Param			offset	query		int					false	"Zero-based pagination offset (default: 0)"
//	@Param			name	query		string				false	"Case-insensitive substring filter matched against process command"
//	@Param			command	query		string				false	"Case-insensitive substring filter matched against process command"
//	@Param			pid		query		int					false	"Exact process ID filter"
//	@Param			user	query		string				false	"Exact username filter"
//	@Param			compact	query		bool				false	"Compact output (pid, user, cpu_percent, memory_percent, command); defaults to true when filtering"
//	@Success		200		{object}	dto.ProcessList		"Process list"
//	@Failure		400		{object}	dto.Response		"Invalid query parameter"
//	@Failure		500		{object}	dto.Response		"Failed to list processes"
//	@Router			/processes [get]
func (s *Server) handleProcessList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sortBy := q.Get("sort_by")
	if sortBy == "" {
		sortBy = "cpu"
	}

	limit := 50
	if l := q.Get("limit"); l != "" {
		if parsed, err := fmt.Sscanf(l, "%d", &limit); parsed != 1 || err != nil || limit <= 0 {
			limit = 50
		}
	}
	if limit > 500 {
		limit = 500
	}

	offset := 0
	if o := q.Get("offset"); o != "" {
		parsed, err := strconv.Atoi(o)
		if err != nil || parsed < 0 {
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   "offset must be a non-negative integer",
				Timestamp: time.Now(),
			})
			return
		}
		offset = parsed
	}

	var pidPtr *int
	if p := q.Get("pid"); p != "" {
		parsed, err := strconv.Atoi(p)
		if err != nil || parsed <= 0 {
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   "pid must be a positive integer",
				Timestamp: time.Now(),
			})
			return
		}
		pidPtr = &parsed
	}

	var compactPtr *bool
	if c := q.Get("compact"); c != "" {
		parsed, err := strconv.ParseBool(c)
		if err != nil {
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   "compact must be a boolean",
				Timestamp: time.Now(),
			})
			return
		}
		compactPtr = &parsed
	}

	opts := dto.ProcessListOptions{
		SortBy:  sortBy,
		Name:    q.Get("name"),
		Command: q.Get("command"),
		PID:     pidPtr,
		User:    q.Get("user"),
		Offset:  offset,
		Limit:   limit,
		Compact: compactPtr,
	}

	controller := controllers.NewProcessController()
	result, err := controller.ListProcessesWithOptions(opts)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidProcessQuery) {
			respondJSON(w, http.StatusBadRequest, dto.Response{
				Success:   false,
				Message:   err.Error(),
				Timestamp: time.Now(),
			})
			return
		}
		logger.Error("API: Failed to list processes: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to list processes",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// handleProcessIO godoc
//
//	@Summary		Top processes by disk I/O
//	@Description	Get processes ranked by current disk I/O rate (bytes/sec), sampled from /proc/<pid>/io. Native, lightweight alternative to iotop-c.
//	@Tags			System
//	@Produce		json
//	@Param			limit	query		int				false	"Max processes to return (default: 20)"
//	@Success		200		{object}	dto.ProcessList	"Processes ranked by disk I/O"
//	@Failure		500		{object}	dto.Response	"Failed to sample process I/O"
//	@Router			/processes/io [get]
func (s *Server) handleProcessIO(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if limit > 500 {
		limit = 500
	}

	controller := controllers.NewProcessController()
	result, err := controller.ListProcessIO(limit)
	if err != nil {
		logger.Error("API: Failed to sample process I/O: %v", err)
		respondJSON(w, http.StatusInternalServerError, dto.Response{
			Success:   false,
			Message:   "Failed to sample process I/O",
			Timestamp: time.Now(),
		})
		return
	}

	respondJSON(w, http.StatusOK, result)
}

// =============================================================================
// Alert Rule Management Handlers
// =============================================================================

// handleListAlertRules godoc
//
//	@Summary		List all alert rules
//	@Description	Read all configured alert rules
//	@Tags			Alerts
//	@Produce		json
//	@Success		200	{array}	dto.AlertRule	"List of alert rules"
//	@Router			/alerts/rules [get]
func (s *Server) handleListAlertRules(w http.ResponseWriter, _ *http.Request) {
	if s.alertStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}
	respondJSON(w, http.StatusOK, s.alertStore.GetRules())
}

// handleGetAlertRule godoc
//
//	@Summary		Get a specific alert rule
//	@Description	Read a single alert rule by ID
//	@Tags			Alerts
//	@Produce		json
//	@Param			id	path		string	true	"Alert rule ID"
//	@Success		200	{object}	dto.AlertRule	"Alert rule"
//	@Failure		404	{object}	map[string]string	"Rule not found"
//	@Router			/alerts/rules/{id} [get]
func (s *Server) handleGetAlertRule(w http.ResponseWriter, r *http.Request) {
	if s.alertStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	id := mux.Vars(r)["id"]
	rule, err := s.alertStore.GetRule(id)
	if err != nil {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}
	respondJSON(w, http.StatusOK, rule)
}

// handleCreateAlertRule godoc
//
//	@Summary		Create a new alert rule
//	@Description	Create a new alert rule with an expr-lang expression
//	@Tags			Alerts
//	@Accept			json
//	@Produce		json
//	@Param			rule	body		dto.AlertRule	true	"Alert rule to create"
//	@Success		201		{object}	dto.Response	"Rule created successfully"
//	@Failure		400		{object}	map[string]string	"Invalid request"
//	@Failure		500		{object}	map[string]string	"Internal error"
//	@Router			/alerts/rules [post]
func (s *Server) handleCreateAlertRule(w http.ResponseWriter, r *http.Request) {
	if s.alertStore == nil || s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	var rule dto.AlertRule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Validate required fields
	if rule.ID == "" {
		respondWithError(w, http.StatusBadRequest, "Rule ID is required")
		return
	}
	if rule.Name == "" {
		respondWithError(w, http.StatusBadRequest, "Rule name is required")
		return
	}
	if rule.Expression == "" {
		respondWithError(w, http.StatusBadRequest, "Rule expression is required")
		return
	}
	if rule.Severity == "" {
		rule.Severity = "warning"
	}
	if rule.Severity != "info" && rule.Severity != "warning" && rule.Severity != "critical" {
		respondWithError(w, http.StatusBadRequest, "Severity must be 'info', 'warning', or 'critical'")
		return
	}

	if err := s.alertStore.CreateRule(rule); err != nil {
		logger.Error("API: Failed to create alert rule: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to create alert rule")
		return
	}

	// Recompile rules so the engine picks up the new rule
	s.alertEngine.RecompileRules()

	respondJSON(w, http.StatusCreated, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Alert rule '%s' created successfully", rule.Name),
		Timestamp: time.Now(),
	})
}

// handleUpdateAlertRule godoc
//
//	@Summary		Update an existing alert rule
//	@Description	Update an alert rule by ID
//	@Tags			Alerts
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string		true	"Alert rule ID"
//	@Param			rule	body		dto.AlertRule	true	"Updated alert rule"
//	@Success		200		{object}	dto.Response	"Rule updated successfully"
//	@Failure		400		{object}	map[string]string	"Invalid request"
//	@Failure		404		{object}	map[string]string	"Rule not found"
//	@Router			/alerts/rules/{id} [put]
func (s *Server) handleUpdateAlertRule(w http.ResponseWriter, r *http.Request) {
	if s.alertStore == nil || s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	id := mux.Vars(r)["id"]

	var rule dto.AlertRule
	if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	// Ensure the ID from the URL is used
	rule.ID = id

	if rule.Name == "" {
		respondWithError(w, http.StatusBadRequest, "Rule name is required")
		return
	}
	if rule.Expression == "" {
		respondWithError(w, http.StatusBadRequest, "Rule expression is required")
		return
	}
	if rule.Severity != "" && rule.Severity != "info" && rule.Severity != "warning" && rule.Severity != "critical" {
		respondWithError(w, http.StatusBadRequest, "Severity must be 'info', 'warning', or 'critical'")
		return
	}

	if err := s.alertStore.UpdateRule(rule); err != nil {
		respondWithError(w, http.StatusNotFound, err.Error())
		return
	}

	s.alertEngine.RecompileRules()

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Alert rule '%s' updated successfully", rule.Name),
		Timestamp: time.Now(),
	})
}

// handleDeleteAlertRule godoc
//
//	@Summary		Delete an alert rule
//	@Description	Delete an alert rule by ID
//	@Tags			Alerts
//	@Produce		json
//	@Param			id	path		string	true	"Alert rule ID"
//	@Success		200	{object}	dto.Response	"Rule deleted successfully"
//	@Failure		404	{object}	map[string]string	"Rule not found"
//	@Router			/alerts/rules/{id} [delete]
func (s *Server) handleDeleteAlertRule(w http.ResponseWriter, r *http.Request) {
	if s.alertStore == nil || s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	id := mux.Vars(r)["id"]

	if err := s.alertStore.DeleteRule(id); err != nil {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   err.Error(),
			Timestamp: time.Now(),
		})
		return
	}

	s.alertEngine.RecompileRules()

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Alert rule '%s' deleted successfully", id),
		Timestamp: time.Now(),
	})
}

// handleAlertStatus godoc
//
//	@Summary		Get alert status
//	@Description	Get the current evaluation status of all enabled alert rules
//	@Tags			Alerts
//	@Produce		json
//	@Success		200	{object}	dto.AlertsStatusResponse	"Alert statuses"
//	@Router			/alerts/status [get]
func (s *Server) handleAlertStatus(w http.ResponseWriter, _ *http.Request) {
	if s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	respondJSON(w, http.StatusOK, dto.AlertsStatusResponse{
		Statuses: s.alertEngine.GetStatuses(),
	})
}

// handleAlertHistory godoc
//
//	@Summary		Get alert history
//	@Description	Get recent alert events (last 100)
//	@Tags			Alerts
//	@Produce		json
//	@Success		200	{object}	dto.AlertHistoryResponse	"Alert event history"
//	@Router			/alerts/history [get]
func (s *Server) handleAlertHistory(w http.ResponseWriter, _ *http.Request) {
	if s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	events := s.alertEngine.GetHistory()
	respondJSON(w, http.StatusOK, dto.AlertHistoryResponse{
		Events: events,
		Total:  len(events),
	})
}

// handleFiringAlerts godoc
//
//	@Summary		Get firing alerts
//	@Description	Get only alert rules currently in the firing state
//	@Tags			Alerts
//	@Produce		json
//	@Success		200	{array}	dto.AlertStatus	"Firing alerts"
//	@Router			/alerts/firing [get]
func (s *Server) handleFiringAlerts(w http.ResponseWriter, _ *http.Request) {
	if s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	respondJSON(w, http.StatusOK, s.alertEngine.GetFiringAlerts())
}

// handleAlertTemplates godoc
//
//	@Summary		List alert rule templates
//	@Description	Read curated, disabled-by-default alert rule templates using trend/predictive metrics
//	@Tags			Alerts
//	@Produce		json
//	@Success		200	{array}	dto.AlertRule	"List of alert rule templates"
//	@Router			/alerts/templates [get]
func (s *Server) handleAlertTemplates(w http.ResponseWriter, _ *http.Request) {
	respondJSON(w, http.StatusOK, alerting.AlertRuleTemplates())
}

// handleEnableAlertTemplate godoc
//
//	@Summary		Enable an alert rule template
//	@Description	Enable the alert template with the specified ID. The agent creates its rule or updates the same rule on subsequent calls. Set channels in the JSON body if necessary. The default is ["unraid"].
//	@Tags			Alerts
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string				true	"Template ID (e.g. tmpl-array-fill)"
//	@Param			body	body		object				false	"Optional channels"
//	@Success		200		{object}	dto.AlertRule		"Enabled alert rule"
//	@Failure		400		{object}	dto.Response		"Invalid request body"
//	@Failure		404		{object}	dto.Response		"Unknown template"
//	@Failure		503		{object}	dto.Response		"Alerting engine not initialized"
//	@Router			/alerts/templates/{id}/enable [post]
func (s *Server) handleEnableAlertTemplate(w http.ResponseWriter, r *http.Request) {
	if s.alertStore == nil || s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}

	id := mux.Vars(r)["id"]

	var body struct {
		Channels []string `json:"channels"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			respondWithError(w, http.StatusBadRequest, "Invalid request body")
			return
		}
	}

	rule, ok := alerting.RuleFromTemplate(id, body.Channels)
	if !ok {
		respondJSON(w, http.StatusNotFound, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("unknown template: %s", id),
			Timestamp: time.Now(),
		})
		return
	}

	// Idempotent upsert: update if rule already exists, otherwise create.
	if _, err := s.alertStore.GetRule(rule.ID); err == nil {
		if err := s.alertStore.UpdateRule(rule); err != nil {
			logger.Error("API: Failed to update alert rule from template %s: %v", id, err)
			respondWithError(w, http.StatusInternalServerError, "Failed to update alert rule")
			return
		}
	} else {
		if err := s.alertStore.CreateRule(rule); err != nil {
			logger.Error("API: Failed to create alert rule from template %s: %v", id, err)
			respondWithError(w, http.StatusInternalServerError, "Failed to create alert rule")
			return
		}
	}

	s.alertEngine.RecompileRules()
	respondJSON(w, http.StatusOK, rule)
}

// handleMetricHistory godoc
//
//	@Summary		Query metric history
//	@Description	Return in-memory ring-buffer samples and summary statistics (slope, min, max, avg, last) for a named metric series. Pass entity for per-disk or per-container metrics.
//	@Tags			Alerts
//	@Produce		json
//	@Param			metric	query		string					true	"Metric name (e.g. cpu_temp, array_used_pct, disk_temp)"
//	@Param			entity	query		string					false	"Entity ID for per-entity metrics (e.g. disk ID, container ID)"
//	@Success		200		{object}	dto.MetricHistoryResult	"Metric history"
//	@Failure		400		{object}	dto.Response			"metric query parameter is required"
//	@Failure		503		{object}	dto.Response			"Alerting engine not initialized"
//	@Router			/metrics/history [get]
func (s *Server) handleMetricHistory(w http.ResponseWriter, r *http.Request) {
	if s.alertEngine == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Alerting engine not initialized")
		return
	}
	metric := r.URL.Query().Get("metric")
	if metric == "" {
		respondWithError(w, http.StatusBadRequest, "metric query parameter is required")
		return
	}
	entity := r.URL.Query().Get("entity")
	respondJSON(w, http.StatusOK, s.alertEngine.QueryHistory(metric, entity))
}

// ============================================================================
// Health Check / Watchdog Handlers
// ============================================================================

// handleListHealthChecks godoc
//
//	@Summary		List health checks
//	@Description	Get all configured health checks
//	@Tags			HealthChecks
//	@Produce		json
//	@Success		200	{array}	dto.HealthCheck	"List of health checks"
//	@Router			/healthchecks [get]
func (s *Server) handleListHealthChecks(w http.ResponseWriter, _ *http.Request) {
	if s.watchdogStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	respondJSON(w, http.StatusOK, s.watchdogStore.GetChecks())
}

// handleGetHealthCheck godoc
//
//	@Summary		Get health check
//	@Description	Get a specific health check by ID
//	@Tags			HealthChecks
//	@Produce		json
//	@Param			id	path		string			true	"Health check ID"
//	@Success		200	{object}	dto.HealthCheck	"Health check details"
//	@Failure		404	{object}	dto.Response	"Health check not found"
//	@Router			/healthchecks/{id} [get]
func (s *Server) handleGetHealthCheck(w http.ResponseWriter, r *http.Request) {
	if s.watchdogStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	id := mux.Vars(r)["id"]
	check, err := s.watchdogStore.GetCheck(id)
	if err != nil {
		respondWithError(w, http.StatusNotFound, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, check)
}

// handleCreateHealthCheck godoc
//
//	@Summary		Create health check
//	@Description	Create a new health check probe
//	@Tags			HealthChecks
//	@Accept			json
//	@Produce		json
//	@Param			check	body		dto.HealthCheck	true	"Health check configuration"
//	@Success		201		{object}	dto.Response	"Created"
//	@Failure		400		{object}	dto.Response	"Invalid request"
//	@Router			/healthchecks [post]
func (s *Server) handleCreateHealthCheck(w http.ResponseWriter, r *http.Request) {
	if s.watchdogStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	var check dto.HealthCheck
	if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid JSON: "+err.Error())
		return
	}

	if check.ID == "" {
		respondWithError(w, http.StatusBadRequest, "id is required")
		return
	}
	if check.Name == "" {
		respondWithError(w, http.StatusBadRequest, "name is required")
		return
	}
	if check.Type == "" {
		respondWithError(w, http.StatusBadRequest, "type is required (http, tcp, or container)")
		return
	}
	if check.Target == "" {
		respondWithError(w, http.StatusBadRequest, "target is required")
		return
	}

	if err := s.watchdogStore.CreateCheck(check); err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusCreated, dto.Response{Success: true, Message: "Health check created", Timestamp: time.Now()})
}

// handleUpdateHealthCheck godoc
//
//	@Summary		Update health check
//	@Description	Update an existing health check configuration
//	@Tags			HealthChecks
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string			true	"Health check ID"
//	@Param			check	body		dto.HealthCheck	true	"Updated health check configuration"
//	@Success		200		{object}	dto.Response	"Updated"
//	@Failure		400		{object}	dto.Response	"Invalid request"
//	@Failure		404		{object}	dto.Response	"Not found"
//	@Router			/healthchecks/{id} [put]
func (s *Server) handleUpdateHealthCheck(w http.ResponseWriter, r *http.Request) {
	if s.watchdogStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	id := mux.Vars(r)["id"]
	var check dto.HealthCheck
	if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
		respondWithError(w, http.StatusBadRequest, "Invalid JSON: "+err.Error())
		return
	}

	check.ID = id // URL ID takes precedence

	if err := s.watchdogStore.UpdateCheck(check); err != nil {
		respondWithError(w, http.StatusNotFound, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{Success: true, Message: "Health check updated", Timestamp: time.Now()})
}

// handleDeleteHealthCheck godoc
//
//	@Summary		Delete health check
//	@Description	Delete a health check by ID
//	@Tags			HealthChecks
//	@Produce		json
//	@Param			id	path		string		true	"Health check ID"
//	@Success		200	{object}	dto.Response	"Deleted"
//	@Failure		404	{object}	dto.Response	"Not found"
//	@Router			/healthchecks/{id} [delete]
func (s *Server) handleDeleteHealthCheck(w http.ResponseWriter, r *http.Request) {
	if s.watchdogStore == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	id := mux.Vars(r)["id"]

	if err := s.watchdogStore.DeleteCheck(id); err != nil {
		respondWithError(w, http.StatusNotFound, err.Error())
		return
	}

	// Clean up runner state for deleted check
	if s.watchdogRunner != nil {
		s.watchdogRunner.CleanupCheck(id)
	}

	respondJSON(w, http.StatusOK, dto.Response{Success: true, Message: "Health check deleted", Timestamp: time.Now()})
}

// handleHealthCheckStatus godoc
//
//	@Summary		Get health check statuses
//	@Description	Get the current status of all health checks
//	@Tags			HealthChecks
//	@Produce		json
//	@Success		200	{object}	dto.HealthChecksStatusResponse	"Health check statuses"
//	@Router			/healthchecks/status [get]
func (s *Server) handleHealthCheckStatus(w http.ResponseWriter, _ *http.Request) {
	if s.watchdogRunner == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	respondJSON(w, http.StatusOK, dto.HealthChecksStatusResponse{
		Checks: s.watchdogRunner.GetStatuses(),
	})
}

// handleHealthCheckHistory godoc
//
//	@Summary		Get health check history
//	@Description	Get recent health check state change events
//	@Tags			HealthChecks
//	@Produce		json
//	@Success		200	{object}	dto.HealthCheckHistoryResponse	"Health check events"
//	@Router			/healthchecks/history [get]
func (s *Server) handleHealthCheckHistory(w http.ResponseWriter, _ *http.Request) {
	if s.watchdogRunner == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	events := s.watchdogRunner.GetHistory()
	respondJSON(w, http.StatusOK, dto.HealthCheckHistoryResponse{
		Events: events,
	})
}

// handleRunHealthCheck godoc
//
//	@Summary		Run health check
//	@Description	Manually trigger a specific health check and return the result
//	@Tags			HealthChecks
//	@Produce		json
//	@Param			id	path		string					true	"Health check ID"
//	@Success		200	{object}	dto.HealthCheckStatus	"Check result"
//	@Failure		404	{object}	dto.Response			"Not found"
//	@Router			/healthchecks/{id}/run [post]
func (s *Server) handleRunHealthCheck(w http.ResponseWriter, r *http.Request) {
	if s.watchdogRunner == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Watchdog not initialized")
		return
	}

	id := mux.Vars(r)["id"]

	status, err := s.watchdogRunner.RunSingleCheck(r.Context(), id)
	if err != nil {
		respondWithError(w, http.StatusNotFound, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, status)
}

// ────────────────────────────────────────────────────────────────────────────
// Fan Control Handlers
// ────────────────────────────────────────────────────────────────────────────

// handleFanControl godoc
//
//	@Summary		Get fan control status
//	@Description	Read current fan speeds, modes, profiles, and configuration
//	@Tags			Fans
//	@Produce		json
//	@Success		200	{object}	dto.FanControlStatus	"Fan control status"
//	@Router			/fans [get]
func (s *Server) handleFanControl(w http.ResponseWriter, _ *http.Request) {
	// If a controller is available, use it for the most accurate status
	if s.fanController != nil {
		status := s.fanController.GetStatus()
		if status != nil {
			respondJSON(w, http.StatusOK, status)
			return
		}
	}

	// Fall back to cached collector data
	cache := s.GetFanControlCache()
	if cache == nil {
		respondJSON(w, http.StatusOK, &dto.FanControlStatus{
			Fans:      []dto.FanDevice{},
			Profiles:  []dto.FanProfile{},
			Timestamp: time.Now(),
		})
		return
	}
	respondJSON(w, http.StatusOK, cache)
}

// handleSetFanSpeed godoc
//
//	@Summary		Set fan speed
//	@Description	Set the PWM speed for a specific fan (requires fan control to be enabled)
//	@Tags			Fans
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.FanSpeedRequest	true	"Fan speed request"
//	@Success		200		{object}	dto.Response		"Speed set"
//	@Failure		400		{object}	dto.Response		"Invalid request"
//	@Failure		500		{object}	dto.Response		"Failed to set speed"
//	@Router			/fans/speed [post]
func (s *Server) handleSetFanSpeed(w http.ResponseWriter, r *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	var req dto.FanSpeedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.fanController.SetSpeed(req.FanID, req.PWMPercent); err != nil {
		logger.Error("API: Failed to set fan speed: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to set fan speed")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Fan %s speed set to %d%%", req.FanID, req.PWMPercent),
		Timestamp: time.Now(),
	})
}

// handleSetFanMode godoc
//
//	@Summary		Set fan control mode
//	@Description	Set the control mode (automatic/manual) for a specific fan
//	@Tags			Fans
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.FanModeRequest	true	"Fan mode request"
//	@Success		200		{object}	dto.Response		"Mode set"
//	@Failure		400		{object}	dto.Response		"Invalid request"
//	@Failure		500		{object}	dto.Response		"Failed to set mode"
//	@Router			/fans/mode [post]
func (s *Server) handleSetFanMode(w http.ResponseWriter, r *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	var req dto.FanModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.fanController.SetMode(req.FanID, req.Mode); err != nil {
		logger.Error("API: Failed to set fan mode: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to set fan mode")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Fan %s mode set to %s", req.FanID, req.Mode),
		Timestamp: time.Now(),
	})
}

// handleSetFanProfile godoc
//
//	@Summary		Assign fan profile
//	@Description	Assign a temperature curve profile to a specific fan
//	@Tags			Fans
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.FanProfileRequest	true	"Fan profile request"
//	@Success		200		{object}	dto.Response			"Profile assigned"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		503		{object}	dto.Response			"Fan controller not initialized"
//	@Failure		500		{object}	dto.Response			"Failed to assign profile"
//	@Router			/fans/profile [post]
func (s *Server) handleSetFanProfile(w http.ResponseWriter, r *http.Request) {
	var req dto.FanProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Resolve temperature source: explicit Source wins; else legacy path.
	var source dto.FanTempSource
	switch {
	case req.Source != nil:
		source = *req.Source
	case req.TempSensorPath != "":
		source = dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: req.TempSensorPath}
	default:
		source = dto.FanTempSource{Type: dto.FanTempSourceHwmon}
	}
	if err := lib.ValidateFanTempSource(source); err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	if err := s.fanController.SetProfile(req.FanID, req.ProfileName, source); err != nil {
		logger.Error("API: Failed to assign fan profile: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to assign fan profile")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Profile %s assigned to fan %s", req.ProfileName, req.FanID),
		Timestamp: time.Now(),
	})
}

// handleFanSensors godoc
//
//	@Summary		List fan temperature sources
//	@Description	List available hwmon temperature sensors and drives for fan-curve assignment
//	@Tags			Fans
//	@Produce		json
//	@Success		200	{object}	dto.FanSensorCatalog	"Available sensors and drives"
//	@Failure		503	{object}	dto.Response			"Fan controller not initialized"
//	@Router			/fans/sensors [get]
func (s *Server) handleFanSensors(w http.ResponseWriter, _ *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}
	respondJSON(w, http.StatusOK, s.fanController.GetSensorCatalog())
}

// handleCreateFanProfile godoc
//
//	@Summary		Create fan profile
//	@Description	Create a new temperature curve profile for fan control
//	@Tags			Fans
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.FanProfileCreateRequest	true	"Fan profile create request"
//	@Success		200		{object}	dto.Response				"Profile created"
//	@Failure		400		{object}	dto.Response				"Invalid request"
//	@Failure		500		{object}	dto.Response				"Failed to create profile"
//	@Router			/fans/profile/create [post]
func (s *Server) handleCreateFanProfile(w http.ResponseWriter, r *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	var req dto.FanProfileCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	profile := dto.FanProfile{
		Name:        req.Name,
		Description: req.Description,
		CurvePoints: req.CurvePoints,
	}

	if err := s.fanController.CreateProfile(profile); err != nil {
		logger.Error("API: Failed to create fan profile: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to create fan profile")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Profile %s created", req.Name),
		Timestamp: time.Now(),
	})
}

// handleRestoreFanDefaults godoc
//
//	@Summary		Restore fan defaults
//	@Description	Restore all fans to automatic (BIOS-controlled) mode
//	@Tags			Fans
//	@Produce		json
//	@Success		200	{object}	dto.Response	"Defaults restored"
//	@Failure		500	{object}	dto.Response	"Failed to restore defaults"
//	@Router			/fans/defaults [post]
func (s *Server) handleRestoreFanDefaults(w http.ResponseWriter, _ *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	if err := s.fanController.RestoreDefaults(); err != nil {
		logger.Error("API: Failed to restore fan defaults: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to restore fan defaults")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Fan defaults restored — all fans set to automatic mode",
		Timestamp: time.Now(),
	})
}

// handleUpdateFanConfig godoc
//
//	@Summary		Update fan control configuration
//	@Description	Update fan control settings (enable/disable control, safety thresholds, etc.)
//	@Tags			Fans
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.FanControlConfig	true	"Fan control configuration"
//	@Success		200		{object}	dto.Response			"Configuration updated"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		500		{object}	dto.Response			"Failed to update configuration"
//	@Router			/fans/config [put]
func (s *Server) handleUpdateFanConfig(w http.ResponseWriter, r *http.Request) {
	if s.fanController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Fan controller not initialized")
		return
	}

	var config dto.FanControlConfig
	if err := json.NewDecoder(r.Body).Decode(&config); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.fanController.UpdateConfig(config); err != nil {
		logger.Error("API: Failed to update fan config: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to update fan control configuration")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Fan control configuration updated",
		Timestamp: time.Now(),
	})
}

// handleSetCPUGovernor godoc
//
//	@Summary		Set CPU scaling governor
//	@Description	Set the CPU scaling governor for all cores (e.g. performance, powersave)
//	@Tags			CPU
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.CPUGovernorRequest	true	"CPU governor request"
//	@Success		200		{object}	dto.Response			"Governor set"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		500		{object}	dto.Response			"Failed to set governor"
//	@Router			/cpu/governor [post]
func (s *Server) handleSetCPUGovernor(w http.ResponseWriter, r *http.Request) {
	if s.cpuController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "CPU controller not initialized — cpufreq may not be available")
		return
	}

	var req dto.CPUGovernorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.cpuController.SetGovernor(req.Governor); err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("CPU governor set to %s on all cores", req.Governor),
		Timestamp: time.Now(),
	})
}

// handleDockerStats godoc
//
//	@Summary		Get Docker aggregate statistics
//	@Description	Returns aggregate CPU and memory statistics across all running containers
//	@Tags			Docker
//	@Produce		json
//	@Success		200	{object}	dto.DockerAggregateStats	"Aggregate stats"
//	@Failure		500	{object}	dto.Response				"Internal error"
//	@Router			/docker/stats [get]
func (s *Server) handleDockerStats(w http.ResponseWriter, _ *http.Request) {
	containers := s.GetDockerCache()
	if containers == nil {
		respondJSON(w, http.StatusOK, dto.DockerAggregateStats{Timestamp: time.Now()})
		return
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

	respondJSON(w, http.StatusOK, stats)
}

// handleTemperatures godoc
//
//	@Summary		Get all temperature sensors
//	@Description	Returns all detected temperature sensor readings from hwmon
//	@Tags			System
//	@Produce		json
//	@Success		200	{array}		dto.TemperatureReading	"Temperature readings"
//	@Failure		500	{object}	dto.Response			"Internal error"
//	@Router			/temperatures [get]
func (s *Server) handleTemperatures(w http.ResponseWriter, _ *http.Request) {
	sys := s.GetSystemCache()
	if sys == nil {
		respondJSON(w, http.StatusOK, []dto.TemperatureReading{})
		return
	}
	respondJSON(w, http.StatusOK, sys.Temperatures)
}

// handleTuning godoc
//
//	@Summary		Get system tuning parameters
//	@Description	Read current kernel tuning parameters (turbo boost, disk cache, inotify, NIC offloads, ring buffers)
//	@Tags			Tuning
//	@Produce		json
//	@Success		200	{object}	dto.TuningInfo	"Tuning parameters"
//	@Failure		500	{object}	dto.Response	"Internal error"
//	@Router			/tuning [get]
func (s *Server) handleTuning(w http.ResponseWriter, _ *http.Request) {
	cache := s.GetTuningCache()
	if cache == nil {
		respondJSON(w, http.StatusOK, &dto.TuningInfo{Timestamp: time.Now()})
		return
	}
	respondJSON(w, http.StatusOK, cache)
}

// handleSetTurboBoost godoc
//
//	@Summary		Set turbo boost state
//	@Description	Enable or disable Intel Turbo Boost / AMD Performance Boost
//	@Tags			Tuning
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.TurboBoostRequest	true	"Turbo boost request"
//	@Success		200		{object}	dto.Response			"Turbo boost set"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		500		{object}	dto.Response			"Internal server error applying tuning"
//	@Failure		503		{object}	dto.Response			"Tuning controller not available"
//	@Router			/tuning/turbo [post]
func (s *Server) handleSetTurboBoost(w http.ResponseWriter, r *http.Request) {
	if s.tuningController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Tuning controller not initialized")
		return
	}

	var req dto.TurboBoostRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.tuningController.SetTurboBoost(req.Enabled); err != nil {
		logger.Error("API: Failed to set turbo boost: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to set turbo boost")
		return
	}

	state := "enabled"
	if !req.Enabled {
		state = "disabled"
	}
	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   fmt.Sprintf("Turbo boost %s", state),
		Timestamp: time.Now(),
	})
}

// handleSetDiskCache godoc
//
//	@Summary		Set disk cache parameters
//	@Description	Set Linux vm.dirty_* kernel parameters for disk cache tuning
//	@Tags			Tuning
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.DiskCacheRequest	true	"Disk cache request"
//	@Success		200		{object}	dto.Response			"Disk cache updated"
//	@Failure		400		{object}	dto.Response			"Invalid request"
//	@Failure		500		{object}	dto.Response			"Internal server error applying tuning"
//	@Failure		503		{object}	dto.Response			"Tuning controller not available"
//	@Router			/tuning/disk-cache [post]
func (s *Server) handleSetDiskCache(w http.ResponseWriter, r *http.Request) {
	if s.tuningController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Tuning controller not initialized")
		return
	}

	var req dto.DiskCacheRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.DirtyBackgroundRatio == nil && req.DirtyRatio == nil &&
		req.DirtyWritebackCenti == nil && req.DirtyExpireCenti == nil {
		respondWithError(w, http.StatusBadRequest, "at least one field must be provided")
		return
	}

	// Read current values for any omitted fields
	current, err := lib.ReadDiskCacheSettings()
	if err != nil {
		respondWithError(w, http.StatusInternalServerError, "failed to read current disk cache settings")
		return
	}

	bgRatio := current.DirtyBackgroundRatio
	if req.DirtyBackgroundRatio != nil {
		bgRatio = *req.DirtyBackgroundRatio
	}
	ratio := current.DirtyRatio
	if req.DirtyRatio != nil {
		ratio = *req.DirtyRatio
	}
	wbCenti := current.DirtyWritebackCenti
	if req.DirtyWritebackCenti != nil {
		wbCenti = *req.DirtyWritebackCenti
	}
	expCenti := current.DirtyExpireCenti
	if req.DirtyExpireCenti != nil {
		expCenti = *req.DirtyExpireCenti
	}

	if err := s.tuningController.SetDiskCache(bgRatio, ratio, wbCenti, expCenti); err != nil {
		logger.Error("API: Failed to set disk cache: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to update disk cache parameters")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Disk cache parameters updated",
		Timestamp: time.Now(),
	})
}

// handleSetInotifyLimits godoc
//
//	@Summary		Set inotify limits
//	@Description	Set Linux inotify kernel parameters (max watches, instances, events)
//	@Tags			Tuning
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.InotifyLimitsRequest	true	"Inotify limits request"
//	@Success		200		{object}	dto.Response				"Inotify limits updated"
//	@Failure		400		{object}	dto.Response				"Invalid request"
//	@Failure		500		{object}	dto.Response				"Internal server error applying tuning"
//	@Failure		503		{object}	dto.Response				"Tuning controller not available"
//	@Router			/tuning/inotify [post]
func (s *Server) handleSetInotifyLimits(w http.ResponseWriter, r *http.Request) {
	if s.tuningController == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Tuning controller not initialized")
		return
	}

	var req dto.InotifyLimitsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondWithError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.tuningController.SetInotifyLimits(
		req.MaxUserWatches, req.MaxUserInstances, req.MaxQueuedEvents,
	); err != nil {
		logger.Error("API: Failed to set inotify limits: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to update inotify limits")
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success:   true,
		Message:   "Inotify limits updated",
		Timestamp: time.Now(),
	})
}

// handleOSUpdate godoc
//
//	@Summary		Get OS update availability
//	@Description	Read the cached OS update status. The agent uses only local files. If local data has no latest version, the status is "unknown".
//	@Tags			OS
//	@Produce		json
//	@Success		200	{object}	dto.OSUpdateStatus	"OS update status"
//	@Router			/os/update [get]
func (s *Server) handleOSUpdate(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetOSUpdateCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	collector := collectors.NewOSUpdateCollector(s.ctx)
	if status, err := collector.CheckFn(); err == nil && status != nil {
		respondJSON(w, http.StatusOK, status)
		return
	}
	respondJSON(w, http.StatusOK, &dto.OSUpdateStatus{
		Status:    dto.OSUpdateStatusUnknown,
		Timestamp: time.Now(),
	})
}

// handleMover godoc
//
//	@Summary		Get mover status
//	@Description	Returns the cached mover status including active state, schedule, and last-run statistics. Returns a zero-value sentinel when no data is available yet.
//	@Tags			Mover
//	@Produce		json
//	@Success		200	{object}	dto.MoverStatus	"Mover status"
//	@Router			/mover [get]
func (s *Server) handleMover(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetMoverCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, &dto.MoverStatus{
		Timestamp: time.Now(),
	})
}

// handleStorageTopology godoc
//
//	@Summary		Get SAS storage topology
//	@Description	Read the cached SAS storage topology. The collector uses storcli for Broadcom and LSI controllers and sg_ses for SCSI Enclosure Services. Controller data includes PCIe links and HBA ports. Enclosure data includes power supplies, fans, temperature, voltage, current, I/O modules, firmware, and cabling. Drive data includes paths, link speeds, and error counters. The state is "pending" before the first collection. It is "unsupported" if the collector has neither storcli nor SES devices with sg_ses.
//	@Tags			Storage
//	@Produce		json
//	@Success		200	{object}	dto.StorageTopology	"Storage topology"
//	@Router			/storage/topology [get]
func (s *Server) handleStorageTopology(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetStorageTopologyCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, dto.NewPendingStorageTopology(time.Now()))
}

// handleNetworkCards godoc
//
//	@Summary		Get network cards
//	@Description	Read the cached PCI network card data from the nic collector. Each PCI slot has vendor, model, driver, firmware, and hwmon temperatures for the ASIC, PHY, MAC, and module cages. Each port has a link state and optic data, when available. SFF-8472 and SFF-8636 diagnostics include module temperature and voltage, per-lane laser bias and TX/RX power, alarm and warning flags, and thresholds. The response omits vendor serial numbers. The state is "pending" before the first collection.
//	@Tags			Network
//	@Produce		json
//	@Success		200	{object}	dto.NICList	"Network cards"
//	@Router			/network/cards [get]
func (s *Server) handleNetworkCards(w http.ResponseWriter, _ *http.Request) {
	if cached := s.GetNICCache(); cached != nil {
		respondJSON(w, http.StatusOK, cached)
		return
	}
	respondJSON(w, http.StatusOK, dto.NewPendingNICList(time.Now()))
}

// handleGetMCPToolPolicy godoc
//
//	@Summary		Get MCP tool access policy
//	@Description	Get the catalog of MCP tools and their configured/effective access policies
//	@Tags			MCP
//	@Produce		json
//	@Success		200	{object}	dto.MCPToolPolicyResponse	"MCP tool policy catalog and settings"
//	@Router			/mcp/tool-policy [get]
func (s *Server) handleGetMCPToolPolicy(w http.ResponseWriter, _ *http.Request) {
	if s.toolPolicyStore == nil {
		respondJSON(w, http.StatusOK, dto.MCPToolPolicyResponse{
			GlobalReadOnly: s.ctx.ReadOnly,
			Tools:          []dto.MCPToolCatalogItem{},
			Policies:       map[string]string{},
		})
		return
	}

	catalog := s.toolPolicyStore.GetCatalog(s.ctx.ReadOnly)
	validTools := make(map[string]struct{}, len(catalog))
	for _, item := range catalog {
		validTools[item.Name] = struct{}{}
	}

	rawPolicies := s.toolPolicyStore.GetAll()
	policies := make(map[string]string)
	for k, v := range rawPolicies {
		if _, ok := validTools[k]; ok {
			policies[k] = string(v)
		}
	}

	respondJSON(w, http.StatusOK, dto.MCPToolPolicyResponse{
		GlobalReadOnly: s.ctx.ReadOnly,
		Tools:          catalog,
		Policies:       policies,
	})
}

// handleUpdateMCPToolPolicy godoc
//
//	@Summary		Update MCP tool access policy
//	@Description	Update per-tool MCP access policies (hidden, read_only, allow, ask, default)
//	@Tags			MCP
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.MCPToolPolicyUpdateRequest	true	"Tool policy configuration"
//	@Success		200		{object}	dto.Response					"Policy updated successfully"
//	@Failure		400		{object}	dto.Response					"Invalid tool name or policy value"
//	@Failure		500		{object}	dto.Response					"Store not initialized or persistence failure"
//	@Router			/mcp/tool-policy [put]
func (s *Server) handleUpdateMCPToolPolicy(w http.ResponseWriter, r *http.Request) {
	if s.toolPolicyStore == nil {
		respondWithError(w, http.StatusInternalServerError, "Tool policy store not initialized")
		return
	}

	// Limit request body to 1 MiB to prevent unbounded memory allocation
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Failed to read request body: %v", err))
		return
	}

	var updateReq dto.MCPToolPolicyUpdateRequest
	var rawMap map[string]string
	if err := json.Unmarshal(body, &updateReq); err == nil && updateReq.Policies != nil {
		rawMap = updateReq.Policies
	} else if err := json.Unmarshal(body, &rawMap); err == nil && rawMap != nil {
		if _, ok := rawMap["policies"]; !ok && len(rawMap) == 0 {
			respondWithError(w, http.StatusBadRequest, "Invalid JSON body: policies field is required")
			return
		}
	} else {
		respondWithError(w, http.StatusBadRequest, "Invalid JSON body: policies field is required")
		return
	}

	newPolicies := make(map[string]domain.ToolPolicyValue)
	for toolName, policyStr := range rawMap {
		if !s.toolPolicyStore.IsValidTool(toolName) {
			respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Unknown tool %q", toolName))
			return
		}
		if err := domain.ValidateToolPolicyValue(policyStr); err != nil {
			respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Invalid policy for tool %q: %v", toolName, err))
			return
		}
		val := domain.ToolPolicyValue(policyStr)
		if val != "" && val != domain.PolicyDefault {
			newPolicies[toolName] = val
		}
	}

	s.toolPolicyStore.Replace(newPolicies)
	if err := s.toolPolicyStore.Save(); err != nil {
		logger.Error("Failed to persist tool policy: %v", err)
		respondWithError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to persist tool policy: %v", err))
		return
	}

	respondJSON(w, http.StatusOK, dto.Response{
		Success: true,
		Message: "MCP tool policy updated successfully",
	})
}
