package api

import (
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Prometheus metric definitions
var (
	// System metrics
	systemInfo = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_system_info",
			Help: "Unraid system information (always 1)",
		},
		[]string{"hostname", "version", "agent_version"},
	)
	systemUptime = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_system_uptime_seconds",
		Help: "System uptime in seconds",
	})
	cpuUsage = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_cpu_usage_percent",
		Help: "CPU usage percentage",
	})
	cpuTemperature = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_cpu_temperature_celsius",
		Help: "CPU temperature in Celsius",
	})
	cpuPowerWatts = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_cpu_power_watts",
		Help: "CPU package power consumption in watts (from Intel RAPL)",
	})
	dramPowerWatts = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_dram_power_watts",
		Help: "DRAM power consumption in watts (from Intel RAPL)",
	})
	memoryTotal = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_memory_total_bytes",
		Help: "Total memory in bytes",
	})
	memoryUsed = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_memory_used_bytes",
		Help: "Used memory in bytes",
	})
	memoryUsagePercent = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_memory_usage_percent",
		Help: "Memory usage percentage",
	})

	// Array metrics
	arrayState = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_state",
		Help: "Array state (1=started, 0=stopped)",
	})
	arrayTotalBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_total_bytes",
		Help: "Total array capacity in bytes",
	})
	arrayUsedBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_used_bytes",
		Help: "Used array space in bytes",
	})
	arrayFreeBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_free_bytes",
		Help: "Free array space in bytes",
	})
	arrayUsagePercent = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_usage_percent",
		Help: "Array usage percentage",
	})
	arrayCapacitySampledAt = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_capacity_sample_timestamp_seconds",
		Help: "Unix timestamp of the last array capacity measurement (0 when unavailable)",
	})
	parityValid = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_parity_valid",
		Help: "Parity validity (1=valid, 0=invalid)",
	})
	parityCheckRunning = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_parity_check_running",
		Help: "Parity check in progress (1=yes, 0=no)",
	})
	parityCheckProgress = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_parity_check_progress",
		Help: "Parity check progress percentage",
	})
	arrayDisabledDisks = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_disabled_disks",
		Help: "Number of disabled disks in the array",
	})
	arrayInvalidDisks = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_invalid_disks",
		Help: "Number of invalid disks in the array",
	})
	arrayMissingDisks = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_missing_disks",
		Help: "Number of missing disks in the array",
	})
	arrayUnmountableDisks = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_array_unmountable_disks",
		Help: "Number of unmountable disks in the array",
	})

	// Disk metrics
	diskTemperature = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_temperature_celsius",
			Help: "Disk temperature in Celsius",
		},
		[]string{"disk", "device", "type"},
	)
	diskSizeBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_size_bytes",
			Help: "Disk size in bytes",
		},
		[]string{"disk", "device"},
	)
	diskUsedBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_used_bytes",
			Help: "Disk used space in bytes",
		},
		[]string{"disk", "device"},
	)
	diskFreeBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_free_bytes",
			Help: "Disk free space in bytes",
		},
		[]string{"disk", "device"},
	)
	diskStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_status",
			Help: "Disk status (1=healthy, 0=problem)",
		},
		[]string{"disk", "device", "status"},
	)
	diskStandby = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_standby",
			Help: "Disk standby state (1=standby, 0=active)",
		},
		[]string{"disk", "device"},
	)
	diskSmartStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_disk_smart_status",
			Help: "SMART status (1=passed, 0=failed)",
		},
		[]string{"disk", "device"},
	)

	// Docker metrics
	containerState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_docker_container_state",
			Help: "Container state (1=running, 0=stopped)",
		},
		[]string{"name", "id", "image"},
	)
	containersTotal = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_docker_containers_total",
		Help: "Total number of containers",
	})
	containersRunning = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_docker_containers_running",
		Help: "Number of running containers",
	})

	// VM metrics
	vmState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_vm_state",
			Help: "VM state (1=running, 0=stopped)",
		},
		[]string{"name", "uuid"},
	)
	vmsTotal = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_vms_total",
		Help: "Total number of VMs",
	})
	vmsRunning = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_vms_running",
		Help: "Number of running VMs",
	})

	// UPS metrics
	upsStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_ups_status",
			Help: "UPS status (1=online, 0=on battery)",
		},
		[]string{"name", "model"},
	)
	upsBatteryCharge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_ups_battery_charge_percent",
			Help: "UPS battery charge percentage",
		},
		[]string{"name"},
	)
	upsLoad = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_ups_load_percent",
			Help: "UPS load percentage",
		},
		[]string{"name"},
	)
	upsRuntime = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_ups_runtime_seconds",
			Help: "UPS runtime remaining in seconds",
		},
		[]string{"name"},
	)

	// Share metrics
	shareUsedBytes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_share_used_bytes",
			Help: "Share used space in bytes",
		},
		[]string{"name"},
	)
	shareStorageUsedBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "unraid_share_storage_used_bytes", Help: "Share backing-storage used space in bytes",
	}, []string{"name"})
	shareStorageFreeBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "unraid_share_storage_free_bytes", Help: "Share backing-storage free space in bytes",
	}, []string{"name"})
	shareStorageTotalBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "unraid_share_storage_total_bytes", Help: "Share backing-storage capacity in bytes",
	}, []string{"name"})
	sharesTotal = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_shares_total",
		Help: "Total number of shares",
	})

	// Network service metrics
	serviceEnabled = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_service_enabled",
			Help: "Service enabled state (1=enabled, 0=disabled)",
		},
		[]string{"service"},
	)
	serviceRunning = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_service_running",
			Help: "Service running state (1=running, 0=stopped)",
		},
		[]string{"service"},
	)

	// GPU metrics
	gpuTemperature = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_temperature_celsius",
			Help: "GPU temperature in Celsius",
		},
		[]string{"gpu", "name"},
	)
	gpuMemoryTemperature = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_memory_temperature_celsius",
			Help: "GPU memory (VRAM) temperature in Celsius",
		},
		[]string{"gpu", "name"},
	)
	gpuUtilization = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_utilization_percent",
			Help: "GPU utilization percentage",
		},
		[]string{"gpu", "name"},
	)
	gpuMemoryUsed = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_memory_used_bytes",
			Help: "GPU memory used in bytes",
		},
		[]string{"gpu", "name"},
	)
	gpuMemoryTotal = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_memory_total_bytes",
			Help: "GPU total memory in bytes",
		},
		[]string{"gpu", "name"},
	)
	gpuPowerWatts = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_gpu_power_watts",
			Help: "GPU power consumption in watts",
		},
		[]string{"gpu", "name"},
	)

	// Fan metrics
	fanRPM = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_fan_rpm",
			Help: "Fan speed in revolutions per minute",
		},
		[]string{"fan_id", "name"},
	)
	fanPWMPercent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "unraid_fan_pwm_percent",
			Help: "Fan PWM duty cycle percentage (0-100)",
		},
		[]string{"fan_id", "name"},
	)
)

// OS-resilience metrics: per-subsystem data-source health.
var (
	subsystemStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "unraid_subsystem_status",
		Help: "Data-source health per subsystem (0=healthy, 1=degraded, 2=unavailable)",
	}, []string{"subsystem"})
	degradedSubsystemCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "unraid_degraded_subsystem_count",
		Help: "Number of subsystems whose data source is not healthy",
	})
	mcpConnectionEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mcp_connection_events_total",
		Help: "Total MCP connection and handshake events by bounded category (initialize_ok, initialize_error, auth_rejected, origin_rejected, not_found, tools_list_ok)",
	}, []string{"event"})
)

var allowedMCPConnectionEvents = map[string]bool{
	"initialize_ok":    true,
	"initialize_error": true,
	"auth_rejected":    true,
	"origin_rejected":  true,
	"not_found":        true,
	"tools_list_ok":    true,
}

// RecordMCPConnectionEvent increments the bounded MCP connection event counter.
// Unknown event labels are ignored so cardinality stays strictly bounded.
func RecordMCPConnectionEvent(event string) {
	if !allowedMCPConnectionEvents[event] {
		return
	}
	mcpConnectionEvents.WithLabelValues(event).Inc()
}

// metricsRegistry is a custom registry for Unraid metrics
var metricsRegistry = prometheus.NewRegistry()

func init() {
	// Register all metrics with our custom registry
	metricsRegistry.MustRegister(
		// OS-resilience
		subsystemStatus,
		degradedSubsystemCount,
		mcpConnectionEvents,
		// System
		systemInfo,
		systemUptime,
		cpuUsage,
		cpuTemperature,
		memoryTotal,
		memoryUsed,
		memoryUsagePercent,
		// Array
		arrayState,
		arrayTotalBytes,
		arrayUsedBytes,
		arrayFreeBytes,
		arrayUsagePercent,
		arrayCapacitySampledAt,
		parityValid,
		parityCheckRunning,
		parityCheckProgress,
		arrayDisabledDisks,
		arrayInvalidDisks,
		arrayMissingDisks,
		arrayUnmountableDisks,
		// Disks
		diskTemperature,
		diskSizeBytes,
		diskUsedBytes,
		diskFreeBytes,
		diskStatus,
		diskStandby,
		diskSmartStatus,
		// Docker
		containerState,
		containersTotal,
		containersRunning,
		// VMs
		vmState,
		vmsTotal,
		vmsRunning,
		// UPS
		upsStatus,
		upsBatteryCharge,
		upsLoad,
		upsRuntime,
		// Shares
		shareUsedBytes,
		shareStorageUsedBytes,
		shareStorageFreeBytes,
		shareStorageTotalBytes,
		sharesTotal,
		// Services
		serviceEnabled,
		serviceRunning,
		// GPU
		gpuTemperature,
		gpuMemoryTemperature,
		gpuUtilization,
		gpuMemoryUsed,
		gpuMemoryTotal,
		gpuPowerWatts,
		// CPU Power
		cpuPowerWatts,
		dramPowerWatts,
		// Fans
		fanRPM,
		fanPWMPercent,
	)

	// Go runtime + process collectors so heap, goroutines, and resident memory
	// are scrapable (e.g. go_goroutines, go_memstats_heap_inuse_bytes,
	// process_resident_memory_bytes) — enabling long-term leak/health monitoring.
	metricsRegistry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	for ev := range allowedMCPConnectionEvents {
		mcpConnectionEvents.WithLabelValues(ev).Add(0)
	}
}

// updateMetrics updates all Prometheus metrics from the server's cache
func (s *Server) updateMetrics() {
	// OS-resilience: per-subsystem data-source health.
	if s.ctx.Platform != nil {
		subsystemStatus.Reset()
		for _, st := range s.ctx.Platform.Snapshot() {
			subsystemStatus.WithLabelValues(st.Subsystem).Set(float64(st.State.Severity()))
		}
		degradedSubsystemCount.Set(float64(s.ctx.Platform.DegradedCount()))
	}

	// Load all cache values atomically (lock-free reads)
	sysCache := s.GetSystemCache()
	arrCache := s.GetArrayCache()
	disksSlice := s.GetDisksCache()
	dockerSlice := s.GetDockerCache()
	vmsSlice := s.GetVMsCache()
	upsVal := s.GetUPSCache()
	sharesSlice := s.GetSharesCache()
	gpuSlice := s.GetGPUCache()

	// Update system metrics
	if sysCache != nil {
		systemInfo.Reset()
		systemInfo.WithLabelValues(
			sysCache.Hostname,
			sysCache.Version,
			sysCache.AgentVersion,
		).Set(1)

		systemUptime.Set(float64(sysCache.Uptime))
		cpuUsage.Set(sysCache.CPUUsage)
		cpuTemperature.Set(sysCache.CPUTemp)
		memoryTotal.Set(float64(sysCache.RAMTotal))
		memoryUsed.Set(float64(sysCache.RAMUsed))
		memoryUsagePercent.Set(sysCache.RAMUsage)

		// CPU power from Intel RAPL
		if sysCache.CPUPowerWatts != nil {
			cpuPowerWatts.Set(*sysCache.CPUPowerWatts)
		} else {
			cpuPowerWatts.Set(0)
		}
		if sysCache.DRAMPowerWatts != nil {
			dramPowerWatts.Set(*sysCache.DRAMPowerWatts)
		} else {
			dramPowerWatts.Set(0)
		}
	}

	// Update array metrics
	if arrCache != nil {
		if arrCache.IsStarted() {
			arrayState.Set(1)
		} else {
			arrayState.Set(0)
		}
		arrayTotalBytes.Set(float64(arrCache.TotalBytes))
		// Calculate used bytes from total - free
		usedBytes := arrCache.TotalBytes - arrCache.FreeBytes
		arrayUsedBytes.Set(float64(usedBytes))
		arrayFreeBytes.Set(float64(arrCache.FreeBytes))
		arrayUsagePercent.Set(arrCache.UsedPercent)
		sampledAt := 0.0
		if arrCache.CapacitySampledAt != nil {
			sampledAt = float64(arrCache.CapacitySampledAt.Unix())
		}
		arrayCapacitySampledAt.Set(sampledAt)

		if arrCache.ParityValid {
			parityValid.Set(1)
		} else {
			parityValid.Set(0)
		}

		if arrCache.ParityCheckStatus != "" && arrCache.ParityCheckStatus != "IDLE" && arrCache.ParityCheckStatus != "idle" {
			parityCheckRunning.Set(1)
		} else {
			parityCheckRunning.Set(0)
		}
		parityCheckProgress.Set(arrCache.ParityCheckProgress)
		arrayDisabledDisks.Set(float64(arrCache.NumDisabledDisks))
		arrayInvalidDisks.Set(float64(arrCache.NumInvalidDisks))
		arrayMissingDisks.Set(float64(arrCache.NumMissingDisks))
		arrayUnmountableDisks.Set(float64(arrCache.NumUnmountableDisks))
	}

	// Update disk metrics
	diskTemperature.Reset()
	if disksSlice != nil {
		// Reset disk metrics to clear stale entries
		diskSizeBytes.Reset()
		diskUsedBytes.Reset()
		diskFreeBytes.Reset()
		diskStatus.Reset()
		diskStandby.Reset()
		diskSmartStatus.Reset()

		for _, disk := range disksSlice {
			// Give boot flash its own type; cache/pool disks are often SSDs.
			diskType := "HDD"
			switch disk.Role {
			case "flash":
				diskType = "Flash"
			case "cache", "pool":
				diskType = "SSD"
			}

			if disk.Temperature != nil {
				diskTemperature.WithLabelValues(disk.Name, disk.Device, diskType).Set(*disk.Temperature)
			}

			diskSizeBytes.WithLabelValues(disk.Name, disk.Device).Set(float64(disk.Size))
			diskUsedBytes.WithLabelValues(disk.Name, disk.Device).Set(float64(disk.Used))
			diskFreeBytes.WithLabelValues(disk.Name, disk.Device).Set(float64(disk.Free))

			// Status: 1 = healthy, 0 = problem
			statusValue := 1.0
			if disk.Status != "DISK_OK" && disk.Status != "OK" && disk.Status != "" {
				statusValue = 0.0
			}
			diskStatus.WithLabelValues(disk.Name, disk.Device, disk.Status).Set(statusValue)

			// Standby: 1 = standby, 0 = active
			standbyValue := 0.0
			if disk.SpinState == "standby" {
				standbyValue = 1.0
			}
			diskStandby.WithLabelValues(disk.Name, disk.Device).Set(standbyValue)

			// SMART status: 1 = passed, 0 = failed
			smartValue := 1.0
			if disk.SMARTStatus == "FAILED" {
				smartValue = 0.0
			}
			diskSmartStatus.WithLabelValues(disk.Name, disk.Device).Set(smartValue)
		}
	}

	// Update Docker metrics
	if dockerSlice != nil {
		containerState.Reset()
		running := 0
		for _, container := range dockerSlice {
			stateValue := 0.0
			if container.State == "running" {
				stateValue = 1.0
				running++
			}
			containerState.WithLabelValues(container.Name, container.ID, container.Image).Set(stateValue)
		}
		containersTotal.Set(float64(len(dockerSlice)))
		containersRunning.Set(float64(running))
	}

	// Update VM metrics
	if vmsSlice != nil {
		vmState.Reset()
		running := 0
		for _, vm := range vmsSlice {
			stateValue := 0.0
			if vm.State == "running" {
				stateValue = 1.0
				running++
			}
			vmState.WithLabelValues(vm.Name, vm.ID).Set(stateValue)
		}
		vmsTotal.Set(float64(len(vmsSlice)))
		vmsRunning.Set(float64(running))
	}

	// Update UPS metrics
	if upsVal != nil {
		upsStatus.Reset()
		upsBatteryCharge.Reset()
		upsLoad.Reset()
		upsRuntime.Reset()

		statusValue := 1.0 // Online by default
		if upsVal.Status != "ONLINE" && upsVal.Status != "OL" {
			statusValue = 0.0
		}
		upsName := "ups"
		upsStatus.WithLabelValues(upsName, upsVal.Model).Set(statusValue)
		// Readings the UPS does not report are left out rather than exported as 0.
		if upsVal.BatteryCharge != nil {
			upsBatteryCharge.WithLabelValues(upsName).Set(*upsVal.BatteryCharge)
		}
		if upsVal.LoadPercent != nil {
			upsLoad.WithLabelValues(upsName).Set(*upsVal.LoadPercent)
		}
		if upsVal.RuntimeLeft != nil {
			upsRuntime.WithLabelValues(upsName).Set(float64(*upsVal.RuntimeLeft))
		}
	}

	// Update share metrics
	if sharesSlice != nil {
		shareUsedBytes.Reset()
		shareStorageUsedBytes.Reset()
		shareStorageFreeBytes.Reset()
		shareStorageTotalBytes.Reset()
		for _, share := range sharesSlice {
			if share.Used != nil {
				shareUsedBytes.WithLabelValues(share.Name).Set(float64(*share.Used))
			}
			shareStorageUsedBytes.WithLabelValues(share.Name).Set(float64(share.StorageUsed))
			shareStorageFreeBytes.WithLabelValues(share.Name).Set(float64(share.StorageFree))
			shareStorageTotalBytes.WithLabelValues(share.Name).Set(float64(share.StorageTotal))
		}
		sharesTotal.Set(float64(len(sharesSlice)))
	}

	// Update GPU metrics
	gpuTemperature.Reset()
	gpuMemoryTemperature.Reset()
	gpuMemoryUsed.Reset()
	gpuMemoryTotal.Reset()
	gpuPowerWatts.Reset()
	if gpuSlice != nil {
		gpuUtilization.Reset()

		for i, gpu := range gpuSlice {
			if gpu == nil {
				continue
			}
			idx := fmt.Sprintf("%d", i)
			if gpu.Temperature != nil {
				gpuTemperature.WithLabelValues(idx, gpu.Name).Set(*gpu.Temperature)
			}
			if gpu.MemoryTemperature != nil {
				gpuMemoryTemperature.WithLabelValues(idx, gpu.Name).Set(*gpu.MemoryTemperature)
			}
			gpuUtilization.WithLabelValues(idx, gpu.Name).Set(gpu.UtilizationGPU)
			if gpu.MemoryUsed != nil {
				gpuMemoryUsed.WithLabelValues(idx, gpu.Name).Set(float64(*gpu.MemoryUsed))
			}
			if gpu.MemoryTotal != nil {
				gpuMemoryTotal.WithLabelValues(idx, gpu.Name).Set(float64(*gpu.MemoryTotal))
			}
			if gpu.PowerDraw != nil {
				gpuPowerWatts.WithLabelValues(idx, gpu.Name).Set(*gpu.PowerDraw)
			}
		}
	}

	// Update fan metrics
	if fanCache := s.GetFanControlCache(); fanCache != nil {
		fanRPM.Reset()
		fanPWMPercent.Reset()

		for _, fan := range fanCache.Fans {
			fanRPM.WithLabelValues(fan.ID, fan.Name).Set(float64(fan.RPM))
			fanPWMPercent.WithLabelValues(fan.ID, fan.Name).Set(float64(fan.PWMPercent))
		}
	}
}

// handleMetrics handles Prometheus metrics endpoint
// @Summary Prometheus metrics endpoint
// @Description Returns metrics in Prometheus exposition format for Grafana integration
// @Tags Monitoring
// @Produce text/plain
// @Success 200 {string} string "Prometheus metrics"
// @Router /metrics [get]
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	// Update metrics from cache before serving
	s.updateMetrics()

	// Update network service metrics (these aren't in cache, need to fetch)
	s.updateNetworkServiceMetrics()

	// Serve metrics using Prometheus HTTP handler
	scrapeRegistry := prometheus.NewRegistry()
	scrapeRegistry.MustRegister(
		psuMetricsCollector{cache: s.CacheStore},
		systemHealthMetricsCollector{cache: s.CacheStore},
		cpuBreakdownMetricsCollector{cache: s.CacheStore},
	)
	promhttp.HandlerFor(prometheus.Gatherers{metricsRegistry, scrapeRegistry}, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	}).ServeHTTP(w, r)
}

var (
	systemSafeModeDesc = prometheus.NewDesc(
		"unraid_system_safe_mode",
		"System booted in safe mode (1=safe mode, 0=normal)",
		nil,
		nil,
	)
	systemConfigValidDesc = prometheus.NewDesc(
		"unraid_system_config_valid",
		"Unraid boot configuration validity (1=valid, 0=invalid)",
		nil,
		nil,
	)
)

// systemHealthMetricsCollector exports nullable system boot/config health flags
// directly from the current cache snapshot so nil values are withheld from /metrics.
type systemHealthMetricsCollector struct{ cache *CacheStore }

func (c systemHealthMetricsCollector) Describe(out chan<- *prometheus.Desc) {
	out <- systemSafeModeDesc
	out <- systemConfigValidDesc
}

func (c systemHealthMetricsCollector) Collect(out chan<- prometheus.Metric) {
	sysCache := c.cache.GetSystemCache()
	if sysCache == nil {
		return
	}
	if sysCache.SafeMode != nil {
		val := 0.0
		if *sysCache.SafeMode {
			val = 1.0
		}
		out <- prometheus.MustNewConstMetric(systemSafeModeDesc, prometheus.GaugeValue, val)
	}
	if sysCache.ConfigValid != nil {
		val := 0.0
		if *sysCache.ConfigValid {
			val = 1.0
		}
		out <- prometheus.MustNewConstMetric(systemConfigValidDesc, prometheus.GaugeValue, val)
	}
}

// updateNetworkServiceMetrics reads network service status from the cache
func (s *Server) updateNetworkServiceMetrics() {
	status := s.GetNetworkServicesCache()
	if status == nil {
		return
	}

	serviceEnabled.Reset()
	serviceRunning.Reset()

	// Helper to set service metrics
	setServiceMetrics := func(name string, enabled, running bool) {
		enabledVal := 0.0
		if enabled {
			enabledVal = 1.0
		}
		runningVal := 0.0
		if running {
			runningVal = 1.0
		}
		serviceEnabled.WithLabelValues(name).Set(enabledVal)
		serviceRunning.WithLabelValues(name).Set(runningVal)
	}

	setServiceMetrics("smb", status.SMB.Enabled, status.SMB.Running)
	setServiceMetrics("nfs", status.NFS.Enabled, status.NFS.Running)
	setServiceMetrics("afp", status.AFP.Enabled, status.AFP.Running)
	setServiceMetrics("ftp", status.FTP.Enabled, status.FTP.Running)
	setServiceMetrics("ssh", status.SSH.Enabled, status.SSH.Running)
	setServiceMetrics("telnet", status.Telnet.Enabled, status.Telnet.Running)
	setServiceMetrics("avahi", status.Avahi.Enabled, status.Avahi.Running)
	setServiceMetrics("netbios", status.NetBIOS.Enabled, status.NetBIOS.Running)
	setServiceMetrics("wsd", status.WSD.Enabled, status.WSD.Running)
	setServiceMetrics("wireguard", status.WireGuard.Enabled, status.WireGuard.Running)
	setServiceMetrics("upnp", status.UPNP.Enabled, status.UPNP.Running)
	setServiceMetrics("ntp", status.NTP.Enabled, status.NTP.Running)
	setServiceMetrics("syslog", status.SyslogServer.Enabled, status.SyslogServer.Running)
}
