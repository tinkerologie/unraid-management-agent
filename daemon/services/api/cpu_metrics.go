package api

import "github.com/prometheus/client_golang/prometheus"

var (
	cpuUserPercentDesc = prometheus.NewDesc(
		"unraid_cpu_user_percent",
		"CPU time spent in user mode percentage",
		nil,
		nil,
	)
	cpuSystemPercentDesc = prometheus.NewDesc(
		"unraid_cpu_system_percent",
		"CPU time spent in kernel/system mode percentage",
		nil,
		nil,
	)
	cpuIOWaitPercentDesc = prometheus.NewDesc(
		"unraid_cpu_iowait_percent",
		"CPU time spent waiting for I/O percentage",
		nil,
		nil,
	)
	cpuStealPercentDesc = prometheus.NewDesc(
		"unraid_cpu_steal_percent",
		"CPU time stolen by hypervisor percentage",
		nil,
		nil,
	)
)

// cpuBreakdownMetricsCollector exports per-state CPU utilization gauges
// directly from the current cache snapshot so they are withheld when cpu_breakdown is nil.
type cpuBreakdownMetricsCollector struct{ cache *CacheStore }

func (c cpuBreakdownMetricsCollector) Describe(out chan<- *prometheus.Desc) {
	out <- cpuUserPercentDesc
	out <- cpuSystemPercentDesc
	out <- cpuIOWaitPercentDesc
	out <- cpuStealPercentDesc
}

func (c cpuBreakdownMetricsCollector) Collect(out chan<- prometheus.Metric) {
	sysCache := c.cache.GetSystemCache()
	if sysCache == nil || sysCache.CPUBreakdown == nil {
		return
	}
	b := sysCache.CPUBreakdown
	out <- prometheus.MustNewConstMetric(cpuUserPercentDesc, prometheus.GaugeValue, b.User)
	out <- prometheus.MustNewConstMetric(cpuSystemPercentDesc, prometheus.GaugeValue, b.System)
	out <- prometheus.MustNewConstMetric(cpuIOWaitPercentDesc, prometheus.GaugeValue, b.IOWait)
	out <- prometheus.MustNewConstMetric(cpuStealPercentDesc, prometheus.GaugeValue, b.Steal)
}
