package constants

import (
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// Typed event bus topics. Each Topic[T] enforces at compile time that publishers
// send the correct Go type, eliminating a class of runtime type-assertion bugs.

var (
	// TopicPSUStatusUpdate carries shared PSU monitoring snapshots.
	TopicPSUStatusUpdate = domain.NewTopic[*dto.PSUStatus]("psu_status_update")
	// TopicSystemUpdate is published by the system collector with *dto.SystemInfo.
	TopicSystemUpdate = domain.NewTopic[*dto.SystemInfo]("system_update")
	// TopicArrayStatusUpdate is published by the array collector with *dto.ArrayStatus.
	TopicArrayStatusUpdate = domain.NewTopic[*dto.ArrayStatus]("array_status_update")
	// TopicDiskListUpdate is published by the disk collector with []dto.DiskInfo.
	TopicDiskListUpdate = domain.NewTopic[[]dto.DiskInfo]("disk_list_update")
	// TopicShareListUpdate is published by the share collector with []dto.ShareInfo.
	TopicShareListUpdate = domain.NewTopic[[]dto.ShareInfo]("share_list_update")
	// TopicContainerListUpdate is published by the docker collector with []*dto.ContainerInfo.
	TopicContainerListUpdate = domain.NewTopic[[]*dto.ContainerInfo]("container_list_update")
	// TopicVMListUpdate is published by the VM collector with []*dto.VMInfo.
	TopicVMListUpdate = domain.NewTopic[[]*dto.VMInfo]("vm_list_update")
	// TopicVMGuestUpdate is published by the VM collector with []*dto.VMGuestInfo
	// for the VMs read through the QEMU guest agent.
	TopicVMGuestUpdate = domain.NewTopic[[]*dto.VMGuestInfo]("vm_guest_update")
	// TopicUPSStatusUpdate is published by the UPS collector with *dto.UPSStatus.
	TopicUPSStatusUpdate = domain.NewTopic[*dto.UPSStatus]("ups_status_update")
	// TopicNUTStatusUpdate is published by the NUT collector with *dto.NUTResponse.
	TopicNUTStatusUpdate = domain.NewTopic[*dto.NUTResponse]("nut_status_update")
	// TopicGPUMetricsUpdate is published by the GPU collector with []*dto.GPUMetrics.
	TopicGPUMetricsUpdate = domain.NewTopic[[]*dto.GPUMetrics]("gpu_metrics_update")
	// TopicNetworkListUpdate is published by the network collector with []dto.NetworkInfo.
	TopicNetworkListUpdate = domain.NewTopic[[]dto.NetworkInfo]("network_list_update")
	// TopicHardwareUpdate is published by the hardware collector with *dto.HardwareInfo.
	TopicHardwareUpdate = domain.NewTopic[*dto.HardwareInfo]("hardware_update")
	// TopicRegistrationUpdate is published by the registration collector with *dto.Registration.
	TopicRegistrationUpdate = domain.NewTopic[*dto.Registration]("registration_update")
	// TopicNotificationsUpdate is published by the notification collector with *dto.NotificationList.
	TopicNotificationsUpdate = domain.NewTopic[*dto.NotificationList]("notifications_update")
	// TopicUnassignedDevicesUpdate is published by the unassigned collector with *dto.UnassignedDeviceList.
	TopicUnassignedDevicesUpdate = domain.NewTopic[*dto.UnassignedDeviceList]("unassigned_devices_update")
	// TopicZFSPoolsUpdate is published by the ZFS collector with []dto.ZFSPool.
	TopicZFSPoolsUpdate = domain.NewTopic[[]dto.ZFSPool]("zfs_pools_update")
	// TopicZFSDatasetsUpdate is published by the ZFS collector with []dto.ZFSDataset.
	TopicZFSDatasetsUpdate = domain.NewTopic[[]dto.ZFSDataset]("zfs_datasets_update")
	// TopicZFSSnapshotsUpdate is published by the ZFS collector with []dto.ZFSSnapshot.
	TopicZFSSnapshotsUpdate = domain.NewTopic[[]dto.ZFSSnapshot]("zfs_snapshots_update")
	// TopicZFSARCStatsUpdate is published by the ZFS collector with dto.ZFSARCStats.
	TopicZFSARCStatsUpdate = domain.NewTopic[dto.ZFSARCStats]("zfs_arc_stats_update")
	// TopicCollectorStateChange is published by the collector manager with dto.CollectorStateEvent.
	TopicCollectorStateChange = domain.NewTopic[dto.CollectorStateEvent]("collector_state_change")
	// TopicFanControlUpdate is published by the fan control collector with *dto.FanControlStatus.
	TopicFanControlUpdate = domain.NewTopic[*dto.FanControlStatus]("fan_control_update")
	// TopicTuningUpdate is published by the tuning collector with *dto.TuningInfo.
	TopicTuningUpdate = domain.NewTopic[*dto.TuningInfo]("tuning_update")
	// TopicDockerUpdatesUpdate is published by the docker_update collector with *dto.ContainerUpdatesResult.
	TopicDockerUpdatesUpdate = domain.NewTopic[*dto.ContainerUpdatesResult]("docker_updates_update")
	// TopicDockerNetworksUpdate is published by the docker_networks collector with *dto.DockerNetworkList.
	TopicDockerNetworksUpdate = domain.NewTopic[*dto.DockerNetworkList]("docker_networks_update")
	// TopicPluginUpdatesUpdate is published by the plugin_update collector with *dto.PluginList.
	TopicPluginUpdatesUpdate = domain.NewTopic[*dto.PluginList]("plugin_updates_update")
	// TopicPluginOperationUpdate is published by PluginLifecycleService with *dto.PluginOperation
	// on operation start, throttled output progress, batch step updates, and terminal completion.
	TopicPluginOperationUpdate = domain.NewTopic[*dto.PluginOperation]("plugin_operation_update")
	// TopicOSUpdateUpdate is published by the os_update collector with *dto.OSUpdateStatus.
	TopicOSUpdateUpdate = domain.NewTopic[*dto.OSUpdateStatus]("os_update_update")
	// TopicMoverUpdate is published by the mover collector with *dto.MoverStatus.
	TopicMoverUpdate = domain.NewTopic[*dto.MoverStatus]("mover_update")
	// TopicStorageTopologyUpdate is published by the storage_topology collector with *dto.StorageTopology.
	TopicStorageTopologyUpdate = domain.NewTopic[*dto.StorageTopology]("storage_topology_update")
	// TopicNICUpdate is published by the nic collector with *dto.NICList.
	TopicNICUpdate = domain.NewTopic[*dto.NICList]("nic_update")
	// TopicAgentWake is published by alerting/watchdog to wake the autonomous agent
	// with a dto.AgentWakeEvent describing the triggering incident.
	TopicAgentWake = domain.NewTopic[dto.AgentWakeEvent]("agent_wake")
	// TopicSourceStatusChanged fires when a subsystem's data-source health transitions.
	TopicSourceStatusChanged = domain.NewTopic[dto.SourceStatus]("source_status_changed")
)
