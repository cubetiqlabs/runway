package agent

import (
	"io/fs"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
)

// CacheUsageReport summarizes build cache, DinD cache, and container/image footprint on an agent host.
type CacheUsageReport struct {
	BuildCacheMB       int64
	RepoCacheMB        int64
	DinDCacheMB        int64
	DockerImagesMB     int64
	DockerBuildCacheMB int64
	CacheVolumeCount   int
	ImagesCount        int
	ContainersRunning  int
}

// CachePruneReport reports what was reclaimed during an agent cache prune operation.
type CachePruneReport struct {
	Scope          string
	FreedMB        int64
	VolumesRemoved int
	ImagesRemoved  int
}

// MetricsCollector samples host CPU, memory, disk, load, uptime, and cache telemetry.
type MetricsCollector struct {
	workDir   string
	cacheRoot string
	startedAt time.Time

	mu       sync.Mutex
	prevCPU  cpuSample
	hasPrev  bool
	cacheDir string
}

type cpuSample struct {
	total uint64
	idle  uint64
}

func NewMetricsCollector(workDir string) *MetricsCollector {
	return NewMetricsCollectorWithCacheDir(workDir, "")
}

func NewMetricsCollectorWithCacheDir(workDir, cacheDir string) *MetricsCollector {
	base := cacheDir
	if base == "" {
		base = workDir
	}
	m := &MetricsCollector{
		workDir:   workDir,
		cacheRoot: cacheDir,
		cacheDir:  filepath.Join(base, "build-cache"),
		startedAt: time.Now(),
	}
	m.initPlatformMetrics()
	return m
}

func (m *MetricsCollector) diskPath() string {
	if m.cacheRoot != "" {
		return m.cacheRoot
	}
	return m.workDir
}

func (m *MetricsCollector) Collect(
	sandboxRuntime string,
	isolatedDinD bool,
	cacheHits, cacheMisses int64,
	cacheUsage CacheUsageReport,
	lastPruneAt *time.Time,
	lastPruneFreedMB int64,
	completed, failed, cancelled, avgDurMS int64,
) domain.AgentMetricsSnapshot {
	var hitRate float64
	if total := cacheHits + cacheMisses; total > 0 {
		hitRate = round1(float64(cacheHits) * 100.0 / float64(total))
	}

	var localBuildMB, localRepoMB int64
	if cacheUsage.CacheVolumeCount == 0 && cacheUsage.BuildCacheMB == 0 && cacheUsage.RepoCacheMB == 0 {
		repoBase := m.workDir
		if m.cacheRoot != "" {
			repoBase = m.cacheRoot
		}
		localBuildMB = quickDirSizeMB(m.cacheDir, 2000)
		localRepoMB = quickDirSizeMB(filepath.Join(repoBase, "repo-cache"), 2000)
	}
	buildCacheMB := cacheUsage.BuildCacheMB + localBuildMB
	repoCacheMB := cacheUsage.RepoCacheMB + localRepoMB
	totalCacheMB := buildCacheMB + repoCacheMB + cacheUsage.DinDCacheMB + cacheUsage.DockerBuildCacheMB

	snap := domain.AgentMetricsSnapshot{
		UptimeSec:               int64(time.Since(m.startedAt).Seconds()),
		SandboxRuntime:          sandboxRuntime,
		IsolatedDinD:            isolatedDinD,
		CacheHitCount:           cacheHits,
		CacheMissCount:          cacheMisses,
		CacheSizeMB:             totalCacheMB,
		BuildCacheSizeMB:        buildCacheMB,
		RepoCacheSizeMB:         repoCacheMB,
		DinDCacheSizeMB:         cacheUsage.DinDCacheMB,
		DockerImagesMB:          cacheUsage.DockerImagesMB,
		DockerBuildCacheMB:      cacheUsage.DockerBuildCacheMB,
		CacheVolumeCount:        cacheUsage.CacheVolumeCount,
		DockerImagesCount:       cacheUsage.ImagesCount,
		DockerContainersRunning: cacheUsage.ContainersRunning,
		CacheHitRate:            hitRate,
		LastCachePruneAt:        lastPruneAt,
		LastCachePruneFreedMB:   lastPruneFreedMB,
		TasksCompleted:          completed,
		TasksFailed:             failed,
		TasksCancelled:          cancelled,
		AvgTaskDurationMS:       avgDurMS,
		CollectedAt:             time.Now().UTC(),
	}

	m.fillPlatformMetrics(&snap)

	if snap.MemoryTotalMB > 0 && snap.MemoryUsagePercent <= 0 {
		snap.MemoryUsagePercent = round1(float64(snap.MemoryUsedMB) * 100.0 / float64(snap.MemoryTotalMB))
	}
	if snap.DiskTotalGB > 0 && snap.DiskUsagePercent <= 0 {
		snap.DiskUsagePercent = round1(snap.DiskUsedGB * 100.0 / snap.DiskTotalGB)
	}
	return snap
}

func round1(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return float64(int(v*10+0.5)) / 10
}

func round2(v float64) float64 {
	if v < 0 {
		return 0
	}
	return float64(int(v*100+0.5)) / 100
}

func quickDirSizeMB(root string, maxEntries int) int64 {
	var total int64
	count := 0
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		count++
		if maxEntries > 0 && count > maxEntries {
			return filepath.SkipAll
		}
		if !d.IsDir() {
			if info, infoErr := d.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total / (1024 * 1024)
}

func normalizeCPUFallback(load1 float64) float64 {
	cpus := runtime.NumCPU()
	if cpus <= 0 {
		cpus = 1
	}
	return round1((load1 / float64(cpus)) * 100.0)
}
