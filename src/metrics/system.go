package metrics

import (
	"runtime"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
)

// SystemCollector periodically updates host CPU, memory, and data-volume gauges.
type SystemCollector struct {
	metrics   *Metrics
	dataDir   string
	interval  time.Duration
	stop      chan struct{}
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewSystemCollector constructs a collector for one configured data directory.
func NewSystemCollector(metrics *Metrics, dataDir string, interval time.Duration) *SystemCollector {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &SystemCollector{metrics: metrics, dataDir: dataDir, interval: interval, stop: make(chan struct{}), done: make(chan struct{})}
}

// Start begins collection and performs an immediate first sample.
func (c *SystemCollector) Start() {
	c.startOnce.Do(func() {
		go func() {
			defer close(c.done)
			c.collect()
			ticker := time.NewTicker(c.interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					c.collect()
				case <-c.stop:
					return
				}
			}
		}()
	})
}

// Stop stops collection and waits for the current sample to finish.
func (c *SystemCollector) Stop() {
	c.Start()
	c.stopOnce.Do(func() { close(c.stop) })
	<-c.done
}

func (c *SystemCollector) collect() {
	if values, err := cpu.Percent(0, false); err == nil && len(values) > 0 {
		c.metrics.SystemCPUUsage.Set(values[0])
	}
	if memory, err := mem.VirtualMemory(); err == nil {
		c.metrics.SystemMemoryUsage.Set(memory.UsedPercent)
		c.metrics.SystemMemoryUsed.Set(float64(memory.Used))
		c.metrics.SystemMemoryTotal.Set(float64(memory.Total))
	}
	if c.dataDir != "" {
		if usage, err := disk.Usage(c.dataDir); err == nil {
			c.metrics.SystemDiskUsage.WithLabelValues(c.dataDir).Set(usage.UsedPercent)
			c.metrics.SystemDiskUsed.WithLabelValues(c.dataDir).Set(float64(usage.Used))
			c.metrics.SystemDiskTotal.WithLabelValues(c.dataDir).Set(float64(usage.Total))
		}
	}
}

// UpdateRuntime records Go runtime gauges and cumulative GC deltas.
func (m *Metrics) UpdateRuntime() {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	m.GoGoroutines.Set(float64(runtime.NumGoroutine()))
	m.GoMemAlloc.Set(float64(stats.Alloc))
	m.GoMemSys.Set(float64(stats.Sys))
	m.gcMu.Lock()
	if stats.NumGC > m.lastNumGC {
		m.GoGCRuns.Add(float64(stats.NumGC - m.lastNumGC))
		m.lastNumGC = stats.NumGC
	}
	if stats.PauseTotalNs > m.lastPauseTotal {
		m.GoGCPause.Add(float64(stats.PauseTotalNs-m.lastPauseTotal) / float64(time.Second))
		m.lastPauseTotal = stats.PauseTotalNs
	}
	m.gcMu.Unlock()
}
