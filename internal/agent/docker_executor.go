package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/cubetiqlabs/runway/internal/orchestrator"
)

type DockerExecutor struct {
	prov         *orchestrator.DockerProvisioner
	cacheEnabled bool

	usageMu       sync.Mutex
	cachedUsage   CacheUsageReport
	cachedUsageAt time.Time
	refreshing    bool
	refreshDone   chan struct{}
}

func NewDockerExecutor(dockerHost string, opts orchestrator.DockerOptions) *DockerExecutor {
	return &DockerExecutor{
		prov:         orchestrator.NewDockerProvisionerWithOptions(dockerHost, opts),
		cacheEnabled: opts.CacheEnabled,
	}
}

func (e *DockerExecutor) Ping(ctx context.Context) error {
	return e.prov.Ping(ctx)
}

func (e *DockerExecutor) CacheStats() (hits, misses int64) {
	return e.prov.CacheStats()
}

// TriggerCacheRefresh starts an asynchronous cache usage inspection with a 90s detached timeout
// so slow Docker /system/df calls finish reliably without stalling agent heartbeats or caching zeros.
func (e *DockerExecutor) TriggerCacheRefresh() chan struct{} {
	e.usageMu.Lock()
	if e.refreshing && e.refreshDone != nil {
		done := e.refreshDone
		e.usageMu.Unlock()
		return done
	}
	done := make(chan struct{})
	e.refreshing = true
	e.refreshDone = done
	e.usageMu.Unlock()

	go func() {
		defer func() {
			e.usageMu.Lock()
			e.refreshing = false
			close(done)
			e.usageMu.Unlock()
		}()
		bgCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		usage, err := e.prov.InspectCacheUsage(bgCtx)
		cancel()
		if err != nil {
			return
		}
		rep := CacheUsageReport{
			BuildCacheMB:       usage.BuildCacheMB,
			RepoCacheMB:        usage.RepoCacheMB,
			DinDCacheMB:        usage.DinDCacheMB,
			DockerImagesMB:     usage.DockerImagesMB,
			DockerBuildCacheMB: usage.DockerBuildCacheMB,
			CacheVolumeCount:   usage.CacheVolumeCount,
			ImagesCount:        usage.ImagesCount,
			ContainersRunning:  usage.ContainersRunning,
		}
		e.usageMu.Lock()
		e.cachedUsage = rep
		e.cachedUsageAt = time.Now()
		e.usageMu.Unlock()
	}()
	return done
}

func (e *DockerExecutor) InspectCache(ctx context.Context) CacheUsageReport {
	e.usageMu.Lock()
	hasPrior := !e.cachedUsageAt.IsZero()
	if hasPrior && time.Since(e.cachedUsageAt) < 60*time.Second {
		cached := e.cachedUsage
		e.usageMu.Unlock()
		return cached
	}
	cached := e.cachedUsage
	e.usageMu.Unlock()

	done := e.TriggerCacheRefresh()
	if hasPrior {
		return cached
	}

	waitTimer := time.NewTimer(3 * time.Second)
	defer waitTimer.Stop()
	select {
	case <-done:
	case <-waitTimer.C:
	case <-ctx.Done():
	}

	e.usageMu.Lock()
	rep := e.cachedUsage
	e.usageMu.Unlock()
	return rep
}

func (e *DockerExecutor) PruneCache(ctx context.Context, scope string) (CachePruneReport, error) {
	res, err := e.prov.PruneCache(ctx, scope)
	e.usageMu.Lock()
	e.cachedUsageAt = time.Time{}
	e.usageMu.Unlock()
	e.TriggerCacheRefresh()
	if err != nil {
		return CachePruneReport{Scope: scope}, err
	}
	return CachePruneReport{
		Scope:          res.Scope,
		FreedMB:        res.FreedMB,
		VolumesRemoved: res.VolumesRemoved,
		ImagesRemoved:  res.ImagesRemoved,
	}, nil
}

func (e *DockerExecutor) EnforceCacheBudget(ctx context.Context, maxGB int, diskHighWaterPct int) (CachePruneReport, error) {
	opts := orchestrator.CacheBudgetOptions{
		DiskHighWaterPct: float64(diskHighWaterPct),
	}
	if maxGB > 0 {
		opts.MaxBytes = int64(maxGB) << 30
	}
	res, err := e.prov.EnforceCacheBudget(ctx, opts)
	if res.FreedMB > 0 || res.VolumesRemoved > 0 || res.ImagesRemoved > 0 {
		e.usageMu.Lock()
		e.cachedUsageAt = time.Time{}
		e.usageMu.Unlock()
		e.TriggerCacheRefresh()
	}
	if err != nil {
		return CachePruneReport{Scope: "auto_lru"}, err
	}
	return CachePruneReport{
		Scope:          res.Scope,
		FreedMB:        res.FreedMB,
		VolumesRemoved: res.VolumesRemoved,
		ImagesRemoved:  res.ImagesRemoved,
	}, nil
}

func (e *DockerExecutor) ReapOrphans(ctx context.Context) int {
	return e.prov.ReapOrphanedContainers(ctx)
}

func (e *DockerExecutor) PrewarmImages(ctx context.Context, images []string) {
	e.prov.PrewarmImages(ctx, images)
}

func (e *DockerExecutor) Execute(ctx context.Context, task *TaskPayload) error {
	return e.ExecuteWithLogs(ctx, task, nil)
}

func (e *DockerExecutor) ExecuteWithLogs(ctx context.Context, task *TaskPayload, logSink func([]domain.RunnerLogEntry)) error {
	provCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	cacheEnabled := e.cacheEnabled && task.CacheEnabled
	res, err := e.prov.Provision(provCtx, orchestrator.ProvisionRequest{
		RunnerID:         task.RunnerID,
		RunnerName:       task.RunnerName,
		EncodedJITConfig: task.EncodedJITConfig,
		GitHubJobID:      task.GitHubJobID,
		RepoFullName:     task.RepoFullName,
		IsForkPR:         task.IsForkPR,
		MaxDownloadMbps:  task.MaxDownloadMbps,
		MaxUploadMbps:    task.MaxUploadMbps,
		Pool: domain.RunnerPool{
			Slug:              task.PoolSlug,
			ContainerImage:    task.ContainerImage,
			VCPU:              task.VCPU,
			MemoryMB:          task.MemoryMB,
			BuildProfile:      task.BuildProfile,
			CacheEnabled:      cacheEnabled,
			CacheScope:        task.CacheScope,
			RepoCacheEnabled:  task.RepoCacheEnabled,
			ImageCacheEnabled: task.ImageCacheEnabled,
			SandboxMode:       task.SandboxMode,
		},
	})
	cancel()
	if err != nil {
		return err
	}

	var streamedCount atomic.Int64
	streamCtx, cancelStream := context.WithCancel(context.Background())
	var streamWG sync.WaitGroup
	var logCh chan domain.RunnerLogEntry
	var shipDone chan struct{}

	if logSink != nil {
		logCh = make(chan domain.RunnerLogEntry, 256)
		shipDone = make(chan struct{})
		go func() {
			defer close(shipDone)
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			batch := make([]domain.RunnerLogEntry, 0, 50)
			flush := func() {
				if len(batch) == 0 {
					return
				}
				logSink(append([]domain.RunnerLogEntry(nil), batch...))
				batch = batch[:0]
			}
			for {
				select {
				case entry, ok := <-logCh:
					if !ok {
						flush()
						return
					}
					batch = append(batch, entry)
					if len(batch) >= 50 {
						flush()
					}
				case <-ticker.C:
					flush()
				}
			}
		}()

		streamWG.Add(1)
		go func() {
			defer streamWG.Done()
			_ = e.prov.StreamLogs(streamCtx, res.ProviderRef, func(entry domain.RunnerLogEntry) {
				if task.EncodedJITConfig != "" {
					entry.Line = strings.ReplaceAll(entry.Line, task.EncodedJITConfig, "[REDACTED]")
				}
				streamedCount.Add(1)
				select {
				case logCh <- entry:
				default:
				}
			})
		}()
	}

	defer func() {
		if logSink != nil {
			streamDone := make(chan struct{})
			go func() {
				streamWG.Wait()
				close(streamDone)
			}()
			select {
			case <-streamDone:
			case <-time.After(4 * time.Second):
				cancelStream()
				<-streamDone
			}
			cancelStream()
			close(logCh)
			<-shipDone

			if streamedCount.Load() == 0 {
				logCtx, logCancel := context.WithTimeout(context.Background(), 5*time.Second)
				if entries, logErr := e.prov.FetchLogs(logCtx, res.ProviderRef, 500); logErr == nil && len(entries) > 0 {
					for i := range entries {
						if task.EncodedJITConfig != "" {
							entries[i].Line = strings.ReplaceAll(entries[i].Line, task.EncodedJITConfig, "[REDACTED]")
						}
					}
					logSink(entries)
				}
				logCancel()
			}
		} else {
			cancelStream()
		}
		termCtx, termCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = e.prov.Terminate(termCtx, res.ProviderRef)
		termCancel()
	}()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("runner cancelled: %w", ctx.Err())
		case <-ticker.C:
			healthy, healthErr := e.prov.Healthy(ctx, res.ProviderRef)
			if healthErr != nil {
				continue
			}
			if !healthy {
				return nil
			}
		}
	}
}
