package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cubetiqlabs/runway/internal/cache"
	"github.com/cubetiqlabs/runway/internal/config"
	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/cubetiqlabs/runway/internal/eventstore"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type ProvisionRequest struct {
	RunnerID         uuid.UUID
	JobID            uuid.UUID
	RunnerName       string
	Pool             domain.RunnerPool
	EncodedJITConfig string
	GitHubJobID      int64
	RepoFullName     string
	IsForkPR         bool
	MaxDownloadMbps  int
	MaxUploadMbps    int
}

type ProvisionResult struct {
	ProviderRef   string
	InitialStatus domain.RunnerStatus
	HostInfo      json.RawMessage
}

type Provisioner interface {
	Name() string
	Ping(ctx context.Context) error
	Provision(ctx context.Context, req ProvisionRequest) (*ProvisionResult, error)
	Terminate(ctx context.Context, providerRef string) error
	Healthy(ctx context.Context, providerRef string) (bool, error)
}

type dispatchTask struct {
	job              *domain.WorkflowJob
	pool             domain.RunnerPool
	runner           *domain.Runner
	runnerName       string
	encodedJITConfig string
	githubRunnerID   *int64
}

// Orchestrator manages a bounded worker pool for runner provisioning and periodic reconciliation.
type Orchestrator struct {
	cfg          config.OrchestratorConfig
	log          *zap.Logger
	runnerRepo   domain.RunnerRepository
	jobRepo      domain.JobRepository
	auditRepo    domain.AuditRepository
	agentRepo    domain.AgentRepository
	eventStore   eventstore.Store
	cache        cache.Store
	provisioners map[string]Provisioner

	queue              chan dispatchTask
	wg                 sync.WaitGroup
	baseMu             sync.RWMutex
	baseCtx            context.Context
	hookMu             sync.RWMutex
	onSlotFreed        func()
	onRunnerCleanup    func(context.Context, *domain.Runner)
	activeLogStreams   sync.Map // runnerID -> struct{}
	streamedLogRunners sync.Map // runnerID -> struct{}
}

func NewOrchestrator(
	cfg config.OrchestratorConfig,
	log *zap.Logger,
	runnerRepo domain.RunnerRepository,
	jobRepo domain.JobRepository,
	auditRepo domain.AuditRepository,
	agentRepo domain.AgentRepository,
	encKey []byte,
) *Orchestrator {
	provs := map[string]Provisioner{
		"simulated": NewSimulatedProvisioner(),
		"docker": NewDockerProvisionerWithOptions(cfg.DockerSocket, DockerOptions{
			RunnerDockerHost:  cfg.RunnerDockerHost,
			RunnerNetwork:     cfg.RunnerNetwork,
			MountDockerSocket: cfg.RunnerMountDockerSocket,
			RunnerDockerGID:   cfg.RunnerDockerGID,
			RunnerDNS:         cfg.RunnerDNS,
			SandboxRuntime:    cfg.SandboxRuntime,
			IsolatedDinD:      cfg.RunnerIsolatedDinD,
			DinDImage:         cfg.DinDImage,
			CacheEnabled:       cfg.CacheEnabled,
			CacheMaxGB:         cfg.CacheMaxGB,
			CacheDir:           cfg.CacheDir,
			CacheDiskHighWater: cfg.CacheDiskHighWater,
		}),
	}
	if agentRepo != nil {
		provs["agent"] = NewAgentProvisioner(agentRepo, encKey)
	}
	return &Orchestrator{
		cfg:          cfg,
		log:          log,
		runnerRepo:   runnerRepo,
		jobRepo:      jobRepo,
		auditRepo:    auditRepo,
		agentRepo:    agentRepo,
		provisioners: provs,
		queue:        make(chan dispatchTask, cfg.QueueSize),
		baseCtx:      context.Background(),
	}
}

func (o *Orchestrator) Start(ctx context.Context) {
	o.baseMu.Lock()
	o.baseCtx = ctx
	o.baseMu.Unlock()

	for i := 0; i < o.cfg.WorkerCount; i++ {
		o.wg.Add(1)
		go o.worker(ctx, i)
	}
	o.wg.Add(1)
	go o.reconcileLoop(ctx)

	if o.cfg.PrewarmImages && strings.EqualFold(strings.TrimSpace(o.cfg.Provider), "docker") {
		if dp, ok := o.provisioners["docker"].(*DockerProvisioner); ok {
			imgs := []string{}
			defaultImg := strings.TrimSpace(o.cfg.DefaultImage)
			if defaultImg == "" {
				defaultImg = defaultRunnerImage
			}
			imgs = append(imgs, defaultImg)
			if o.cfg.RunnerIsolatedDinD && strings.TrimSpace(o.cfg.DinDImage) != "" {
				imgs = append(imgs, strings.TrimSpace(o.cfg.DinDImage))
			}
			go func() {
				preCtx, preCancel := context.WithTimeout(ctx, 4*time.Minute)
				defer preCancel()
				dp.PrewarmImages(preCtx, imgs)
			}()
		}
	}
}

func (o *Orchestrator) lifecycleCtx() context.Context {
	o.baseMu.RLock()
	ctx := o.baseCtx
	o.baseMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (o *Orchestrator) Wait() {
	o.wg.Wait()
}

func (o *Orchestrator) HealthCheck(ctx context.Context) error {
	return o.selectProvisioner(o.cfg.Provider).Ping(ctx)
}

func (o *Orchestrator) SetEventStore(es eventstore.Store) {
	o.hookMu.Lock()
	o.eventStore = es
	o.hookMu.Unlock()
}

func (o *Orchestrator) SetCache(c cache.Store) {
	o.hookMu.Lock()
	o.cache = c
	o.hookMu.Unlock()
}

func (o *Orchestrator) getCache() cache.Store {
	o.hookMu.RLock()
	c := o.cache
	o.hookMu.RUnlock()
	return c
}

func (o *Orchestrator) invalidateOverview(ctx context.Context) {
	if c := o.getCache(); c != nil {
		_ = c.Delete(ctx, "dashboard:overview")
	}
}

func (o *Orchestrator) emitEvent(ev domain.Event) {
	o.hookMu.RLock()
	es := o.eventStore
	o.hookMu.RUnlock()
	if es != nil {
		es.Publish(ev)
	}
}

func (o *Orchestrator) FetchRunnerLogs(ctx context.Context, runner *domain.Runner, tail int) ([]domain.RunnerLogEntry, error) {
	if runner == nil || runner.Provider != "docker" || runner.ProviderRef == "" {
		return nil, nil
	}
	if dp, ok := o.selectProvisioner("docker").(*DockerProvisioner); ok {
		return dp.FetchLogs(ctx, runner.ProviderRef, tail)
	}
	return nil, nil
}

func (o *Orchestrator) SetSlotFreedHook(fn func()) {
	o.hookMu.Lock()
	o.onSlotFreed = fn
	o.hookMu.Unlock()
}

func (o *Orchestrator) SetRunnerCleanupHook(fn func(context.Context, *domain.Runner)) {
	o.hookMu.Lock()
	o.onRunnerCleanup = fn
	o.hookMu.Unlock()
}

func (o *Orchestrator) notifySlotFreed() {
	o.hookMu.RLock()
	fn := o.onSlotFreed
	o.hookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (o *Orchestrator) cleanupGitHubRunner(ctx context.Context, rn *domain.Runner) {
	if rn == nil || rn.GitHubRunnerID == nil {
		return
	}
	o.hookMu.RLock()
	fn := o.onRunnerCleanup
	o.hookMu.RUnlock()
	if fn != nil {
		fn(ctx, rn)
	}
}

func (o *Orchestrator) EnqueueProvision(job *domain.WorkflowJob, pool domain.RunnerPool, runnerName, encodedJITConfig string, githubRunnerID *int64) bool {
	return o.enqueueTask(dispatchTask{
		job:              job,
		pool:             pool,
		runnerName:       runnerName,
		encodedJITConfig: encodedJITConfig,
		githubRunnerID:   githubRunnerID,
	})
}

func (o *Orchestrator) EnqueueProvisionWithRunner(runner *domain.Runner, job *domain.WorkflowJob, pool domain.RunnerPool, encodedJITConfig string) bool {
	var runnerName string
	var ghRunnerID *int64
	if runner != nil {
		runnerName = runner.Name
		ghRunnerID = runner.GitHubRunnerID
	}
	return o.enqueueTask(dispatchTask{
		job:              job,
		pool:             pool,
		runner:           runner,
		runnerName:       runnerName,
		encodedJITConfig: encodedJITConfig,
		githubRunnerID:   ghRunnerID,
	})
}

func (o *Orchestrator) enqueueTask(task dispatchTask) bool {
	select {
	case o.queue <- task:
		return true
	default:
		o.log.Warn("orchestrator queue full; dropping provision task", zap.Int64("github_job_id", task.job.GitHubJobID))
		return false
	}
}

func (o *Orchestrator) TerminateRunner(ctx context.Context, runner *domain.Runner) error {
	if runner == nil {
		return nil
	}
	o.captureDockerLogs(ctx, runner)
	prov := o.selectProvisioner(runner.Provider)
	if runner.ProviderRef != "" {
		if err := prov.Terminate(ctx, runner.ProviderRef); err != nil {
			o.log.Warn("provisioner terminate error", zap.String("runner", runner.Name), zap.Error(err))
		}
	}
	if err := o.runnerRepo.UpdateStatus(ctx, runner.ID, domain.RunnerTerminated, nil, "", nil); err != nil {
		return err
	}
	o.emitEvent(domain.Event{
		Category:     domain.EventCategoryRunnerLifecycle,
		EventType:    "runner.terminated",
		Severity:     "info",
		Source:       "orchestrator",
		ResourceType: "runner",
		ResourceID:   runner.ID.String(),
		Status:       string(domain.RunnerTerminated),
		Message:      fmt.Sprintf("Runner %s terminated", runner.Name),
	})
	o.invalidateOverview(ctx)
	o.notifySlotFreed()
	return nil
}

// ReleaseCompletedRunner marks an ephemeral runner terminated immediately for webhooks.
// For Docker runners, exited containers are cleaned up asynchronously without blocking the webhook response.
// For Agent runners, an in-flight task is only signalled to cancel when cancelled == true; normal completion lets the runner process finish cleanly.
func (o *Orchestrator) ReleaseCompletedRunner(ctx context.Context, runner *domain.Runner, cancelled bool) error {
	if err := o.runnerRepo.UpdateStatus(ctx, runner.ID, domain.RunnerTerminated, nil, "", nil); err != nil {
		return err
	}
	o.invalidateOverview(ctx)
	o.emitEvent(domain.Event{
		Category:     domain.EventCategoryRunnerLifecycle,
		EventType:    "runner.released",
		Severity:     "info",
		Source:       "orchestrator",
		ResourceType: "runner",
		ResourceID:   runner.ID.String(),
		Status:       string(domain.RunnerTerminated),
		Message:      fmt.Sprintf("Runner %s released (cancelled=%v)", runner.Name, cancelled),
	})
	defer o.notifySlotFreed()
	if runner.ProviderRef == "" {
		return nil
	}
	prov := o.selectProvisioner(runner.Provider)
	if runner.Provider == "agent" {
		if cancelled {
			if err := prov.Terminate(ctx, runner.ProviderRef); err != nil {
				o.log.Warn("agent cancel task error", zap.String("runner", runner.Name), zap.Error(err))
			}
		}
		return nil
	}
	if runner.Provider != "docker" {
		if err := prov.Terminate(ctx, runner.ProviderRef); err != nil {
			o.log.Warn("provisioner terminate error", zap.String("runner", runner.Name), zap.Error(err))
		}
		return nil
	}

	ref := runner.ProviderRef
	name := runner.Name
	runnerCopy := *runner
	baseCtx := o.lifecycleCtx()
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		select {
		case <-baseCtx.Done():
			return
		case <-time.After(4 * time.Second):
		}

		capCtx, capCancel := context.WithTimeout(baseCtx, 5*time.Second)
		o.captureDockerLogs(capCtx, &runnerCopy)
		capCancel()

		termCtx, cancelTerm := context.WithTimeout(baseCtx, 15*time.Second)
		defer cancelTerm()
		if err := prov.Terminate(termCtx, ref); err != nil {
			o.log.Warn("delayed docker runner cleanup failed", zap.String("runner", name), zap.Error(err))
		}
	}()
	return nil
}

func (o *Orchestrator) streamDockerLogs(baseCtx context.Context, runner *domain.Runner, providerRef string) {
	if runner == nil || runner.Provider != "docker" || providerRef == "" {
		return
	}
	if _, loaded := o.activeLogStreams.LoadOrStore(runner.ID, struct{}{}); loaded {
		return
	}
	dp, ok := o.selectProvisioner("docker").(*DockerProvisioner)
	if !ok {
		o.activeLogStreams.Delete(runner.ID)
		return
	}

	runnerCopy := *runner
	o.wg.Add(1)
	go func() {
		defer func() {
			o.activeLogStreams.Delete(runnerCopy.ID)
			o.wg.Done()
		}()
		streamCtx, cancel := context.WithTimeout(baseCtx, o.cfg.ProvisionTimeout+2*time.Hour)
		defer cancel()
		_ = dp.StreamLogs(streamCtx, providerRef, func(entry domain.RunnerLogEntry) {
			o.streamedLogRunners.Store(runnerCopy.ID, struct{}{})
			o.emitEvent(domain.Event{
				OccurredAt:   entry.Timestamp,
				Category:     domain.EventCategoryRunnerLog,
				EventType:    "runner.log." + entry.Stream,
				Severity:     entry.Level,
				Source:       "docker-provisioner",
				ResourceType: "runner",
				ResourceID:   runnerCopy.ID.String(),
				RepoFullName: runnerCopy.PoolName,
				Status:       string(runnerCopy.Status),
				Message:      entry.Line,
			})
		})
	}()
}

func (o *Orchestrator) captureDockerLogs(ctx context.Context, runner *domain.Runner) {
	if runner == nil || runner.Provider != "docker" || runner.ProviderRef == "" {
		return
	}
	if _, alreadyStreamed := o.streamedLogRunners.Load(runner.ID); alreadyStreamed {
		o.streamedLogRunners.Delete(runner.ID)
		return
	}
	dp, ok := o.selectProvisioner("docker").(*DockerProvisioner)
	if !ok {
		return
	}
	entries, err := dp.FetchLogs(ctx, runner.ProviderRef, 500)
	if err != nil || len(entries) == 0 {
		return
	}
	for _, entry := range entries {
		o.emitEvent(domain.Event{
			OccurredAt:   entry.Timestamp,
			Category:     domain.EventCategoryRunnerLog,
			EventType:    "runner.log." + entry.Stream,
			Severity:     entry.Level,
			Source:       "docker-provisioner",
			ResourceType: "runner",
			ResourceID:   runner.ID.String(),
			Status:       string(runner.Status),
			Message:      entry.Line,
		})
	}
}

func (o *Orchestrator) worker(ctx context.Context, workerID int) {
	defer o.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-o.queue:
			o.handleTask(ctx, workerID, task)
		}
	}
}

func (o *Orchestrator) handleTask(ctx context.Context, workerID int, task dispatchTask) {
	provCtx, cancel := context.WithTimeout(ctx, o.cfg.ProvisionTimeout)
	defer cancel()

	runnerName := task.runnerName
	providerName := task.pool.Provider
	if providerName == "" {
		providerName = o.cfg.Provider
	}
	prov := o.selectProvisioner(providerName)

	rn := task.runner
	if rn != nil {
		if runnerName == "" {
			runnerName = rn.Name
		}
		if task.githubRunnerID == nil {
			task.githubRunnerID = rn.GitHubRunnerID
		}
	} else {
		if runnerName == "" {
			runnerName = fmt.Sprintf("runway-%s-%s", task.pool.Slug, uuid.NewString()[:8])
		}
		now := time.Now().UTC()
		rn = &domain.Runner{
			PoolID:          &task.pool.ID,
			InstallationID:  task.job.InstallationID,
			GitHubRunnerID:  task.githubRunnerID,
			Name:            runnerName,
			Provider:        prov.Name(),
			Labels:          task.pool.Labels,
			Status:          domain.RunnerProvisioning,
			Ephemeral:       true,
			CurrentJobID:    &task.job.GitHubJobID,
			LastHeartbeatAt: &now,
		}
		if err := o.runnerRepo.Create(provCtx, rn); err != nil {
			o.log.Error("create runner record failed", zap.Int("worker", workerID), zap.Error(err))
			return
		}
		if o.jobRepo != nil {
			_ = o.jobRepo.UpdateModerationAndRunner(provCtx, task.job.ID, domain.JobProvisioning, task.job.ModerationDecision, task.job.ModerationReason, task.job.ModeratedBy, &task.pool.ID, &rn.ID)
		}
	}

	var maxDownloadMbps, maxUploadMbps int
	if task.job.MaxDownloadMbps != nil && *task.job.MaxDownloadMbps > 0 {
		maxDownloadMbps = *task.job.MaxDownloadMbps
	}
	if task.job.MaxUploadMbps != nil && *task.job.MaxUploadMbps > 0 {
		maxUploadMbps = *task.job.MaxUploadMbps
	}

	res, err := prov.Provision(provCtx, ProvisionRequest{
		RunnerID:         rn.ID,
		JobID:            task.job.ID,
		RunnerName:       runnerName,
		Pool:             task.pool,
		EncodedJITConfig: task.encodedJITConfig,
		GitHubJobID:      task.job.GitHubJobID,
		RepoFullName:     task.job.RepoFullName,
		IsForkPR:         task.job.IsForkPR,
		MaxDownloadMbps:  maxDownloadMbps,
		MaxUploadMbps:    maxUploadMbps,
	})
	if err != nil {
		o.log.Error("runner provisioning failed", zap.String("runner", runnerName), zap.Error(err))
		_ = o.runnerRepo.UpdateStatus(provCtx, rn.ID, domain.RunnerOffline, nil, "", nil)
		if o.jobRepo != nil {
			_, _ = o.jobRepo.RequeueIfProvisioning(provCtx, task.job.ID, "Provisioning failed: "+err.Error())
		}
		o.cleanupGitHubRunner(provCtx, rn)
		o.notifySlotFreed()
		o.emitEvent(domain.Event{
			Category:      domain.EventCategoryRunnerLifecycle,
			EventType:     "runner.provision_failed",
			Severity:      "error",
			Source:        "orchestrator",
			ResourceType:  "runner",
			ResourceID:    rn.ID.String(),
			CorrelationID: task.job.ID.String(),
			RepoFullName:  task.job.RepoFullName,
			Status:        string(domain.RunnerOffline),
			Message:       err.Error(),
		})
		if o.auditRepo != nil {
			meta, _ := json.Marshal(map[string]any{
				"runner":        runnerName,
				"provider":      prov.Name(),
				"github_job_id": task.job.GitHubJobID,
				"error":         err.Error(),
			})
			_ = o.auditRepo.AppendAuditLog(provCtx, &domain.AuditLog{
				ActorLabel:   "orchestrator",
				Action:       "runner.provision_failed",
				ResourceType: "runner",
				ResourceID:   rn.ID.String(),
				Metadata:     meta,
			})
		}
		return
	}

	initialStatus := res.InitialStatus
	if initialStatus == "" {
		initialStatus = domain.RunnerOnline
	}
	_ = o.runnerRepo.SetProvisioned(provCtx, rn.ID, initialStatus, task.githubRunnerID, res.ProviderRef, &task.job.GitHubJobID)
	o.invalidateOverview(provCtx)
	if prov.Name() == "docker" && res.ProviderRef != "" {
		rn.Provider = "docker"
		rn.ProviderRef = res.ProviderRef
		rn.Status = initialStatus
		o.streamDockerLogs(o.lifecycleCtx(), rn, res.ProviderRef)
	}
	o.emitEvent(domain.Event{
		Category:      domain.EventCategoryRunnerLifecycle,
		EventType:     "runner.provisioned",
		Severity:      "info",
		Source:        "orchestrator",
		ResourceType:  "runner",
		ResourceID:    rn.ID.String(),
		CorrelationID: task.job.ID.String(),
		RepoFullName:  task.job.RepoFullName,
		Status:        string(initialStatus),
		Message:       fmt.Sprintf("Provisioned runner %s via %s", runnerName, prov.Name()),
		Payload:       res.HostInfo,
	})
	if o.auditRepo != nil {
		_ = o.auditRepo.AppendAuditLog(provCtx, &domain.AuditLog{
			ActorLabel:   "orchestrator",
			Action:       "runner.provisioned",
			ResourceType: "runner",
			ResourceID:   rn.ID.String(),
			Metadata:     res.HostInfo,
		})
	}
}

func (o *Orchestrator) reconcileLoop(ctx context.Context) {
	defer o.wg.Done()
	ticker := time.NewTicker(o.cfg.ReconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.reconcileOnce(ctx)
		}
	}
}

func (o *Orchestrator) requeueLostRunnerJob(ctx context.Context, rn *domain.Runner, reason string) {
	if o.jobRepo == nil || rn == nil || rn.CurrentJobID == nil {
		return
	}
	job, err := o.jobRepo.GetByGitHubJobID(ctx, *rn.CurrentJobID)
	if err != nil || job == nil || job.Status != domain.JobProvisioning {
		return
	}
	_, _ = o.jobRepo.RequeueIfProvisioning(ctx, job.ID, reason)
}

func (o *Orchestrator) isRunnerJobFinished(ctx context.Context, rn *domain.Runner, minAgeAfterComplete time.Duration) bool {
	if o.jobRepo == nil || rn == nil || rn.CurrentJobID == nil {
		return false
	}
	job, err := o.jobRepo.GetByGitHubJobID(ctx, *rn.CurrentJobID)
	if err != nil || job == nil {
		return false
	}
	switch job.Status {
	case domain.JobCompleted, domain.JobCancelled, domain.JobRejected:
		if minAgeAfterComplete <= 0 || job.CompletedAt == nil {
			return true
		}
		return time.Since(*job.CompletedAt) >= minAgeAfterComplete
	default:
		return false
	}
}

func (o *Orchestrator) reconcileOnce(ctx context.Context) {
	if c := o.getCache(); c != nil && c.ClusterEnabled() {
		lockTTL := o.cfg.ReconcileInterval
		if lockTTL < 20*time.Second {
			lockTTL = 20 * time.Second
		}
		lock, acquired, err := c.AcquireLock(ctx, "orchestrator:reconcile", lockTTL)
		if err != nil || !acquired {
			return
		}
		defer func() { _ = lock.Release(context.Background()) }()
	}

	now := time.Now().UTC()
	seen := make(map[uuid.UUID]struct{})

	if o.runnerRepo != nil {
		// Reconcile draining runners: terminate immediately once no active job is running on them.
		if draining, err := o.runnerRepo.ListByStatus(ctx, domain.RunnerDraining); err == nil {
			for i := range draining {
				rn := draining[i]
				seen[rn.ID] = struct{}{}
				hasActiveJob := false
				if rn.CurrentJobID != nil && o.jobRepo != nil {
					if job, jobErr := o.jobRepo.GetByGitHubJobID(ctx, *rn.CurrentJobID); jobErr == nil && job != nil {
						if job.Status == domain.JobInProgress {
							hasActiveJob = true
						}
					}
				}
				prov := o.selectProvisioner(rn.Provider)
				healthy := false
				if rn.ProviderRef != "" {
					if h, hErr := prov.Healthy(ctx, rn.ProviderRef); hErr == nil {
						healthy = h
					}
				}
				if !hasActiveJob || !healthy {
					o.requeueLostRunnerJob(ctx, &rn, fmt.Sprintf("Runner %s drained before job started; requeued", rn.Name))
					_ = o.TerminateRunner(ctx, &rn)
					o.cleanupGitHubRunner(ctx, &rn)
					o.log.Info("completed draining runner termination", zap.String("runner", rn.Name))
				}
			}
		}

		stale, err := o.runnerRepo.FindStaleRunners(
			ctx,
			now.Add(-o.cfg.ProvisionTimeout),
			now.Add(-o.cfg.StaleHeartbeatTTL),
		)
		if err != nil {
			o.log.Warn("reconcile query stale runners failed", zap.Error(err))
		} else {
			for i := range stale {
				rn := stale[i]
				seen[rn.ID] = struct{}{}
				if o.isRunnerJobFinished(ctx, &rn, 30*time.Second) {
					if rn.Provider == "agent" && o.agentRepo != nil {
						_ = o.agentRepo.CancelTasksByRunner(ctx, rn.ID)
					}
					_ = o.TerminateRunner(ctx, &rn)
					o.log.Info("terminated stale runner for finished job", zap.String("runner", rn.Name))
					continue
				}
				prov := o.selectProvisioner(rn.Provider)
				healthy, healthErr := prov.Healthy(ctx, rn.ProviderRef)
				if healthy {
					_ = o.runnerRepo.Heartbeat(ctx, rn.ID)
					continue
				}
				if healthErr != nil {
					o.log.Warn("reconcile health check error", zap.String("runner", rn.Name), zap.Error(healthErr))
					continue
				}
				_ = o.runnerRepo.UpdateStatus(ctx, rn.ID, domain.RunnerOffline, nil, "", nil)
				o.requeueLostRunnerJob(ctx, &rn, fmt.Sprintf("Runner %s became unresponsive; requeued", rn.Name))
				o.cleanupGitHubRunner(ctx, &rn)
				o.notifySlotFreed()
				o.log.Info("marked stale runner offline", zap.String("runner", rn.Name))
			}
		}

		// Promptly detect exited ephemeral Docker containers or finished jobs so concurrency slots recover quickly.
		dockerActive, err := o.runnerRepo.ListActiveByProvider(ctx, "docker")
		if err != nil {
			o.log.Warn("reconcile query active docker runners failed", zap.Error(err))
		} else {
			dockerProv := o.selectProvisioner("docker")
			for i := range dockerActive {
				rn := dockerActive[i]
				if _, already := seen[rn.ID]; already {
					continue
				}
				jobFinished := o.isRunnerJobFinished(ctx, &rn, time.Minute)
				healthy, healthErr := dockerProv.Healthy(ctx, rn.ProviderRef)
				if !jobFinished && (healthErr != nil || healthy) {
					continue
				}
				capCtx, capCancel := context.WithTimeout(ctx, 5*time.Second)
				o.captureDockerLogs(capCtx, &rn)
				capCancel()
				_ = dockerProv.Terminate(ctx, rn.ProviderRef)
				_ = o.runnerRepo.UpdateStatus(ctx, rn.ID, domain.RunnerTerminated, nil, "", nil)
				if !jobFinished {
					o.requeueLostRunnerJob(ctx, &rn, fmt.Sprintf("Runner %s exited before starting job; requeued", rn.Name))
				}
				o.notifySlotFreed()
				o.log.Info("reconciled docker runner", zap.String("runner", rn.Name), zap.Bool("job_finished", jobFinished))
			}
		}

		// Promptly reconcile active agent runners whose underlying task ended or whose GitHub job already completed.
		if agentActive, aErr := o.runnerRepo.ListActiveByProvider(ctx, "agent"); aErr == nil {
			agentProv := o.selectProvisioner("agent")
			for i := range agentActive {
				rn := agentActive[i]
				if _, already := seen[rn.ID]; already {
					continue
				}
				jobFinished := o.isRunnerJobFinished(ctx, &rn, 15*time.Second)
				healthy, _ := agentProv.Healthy(ctx, rn.ProviderRef)
				if !jobFinished && healthy {
					continue
				}
				nextStatus := domain.RunnerOffline
				if jobFinished {
					nextStatus = domain.RunnerTerminated
				} else if taskID, ok := parseAgentTaskRef(rn.ProviderRef); ok && o.agentRepo != nil {
					if task, tErr := o.agentRepo.GetTaskByID(ctx, taskID); tErr == nil && task != nil &&
						(task.Status == domain.AgentTaskCompleted || task.Status == domain.AgentTaskCancelled) {
						nextStatus = domain.RunnerTerminated
					}
				}
				if jobFinished && o.agentRepo != nil {
					_ = o.agentRepo.CancelTasksByRunner(ctx, rn.ID)
				}
				_ = o.runnerRepo.UpdateStatus(ctx, rn.ID, nextStatus, nil, "", nil)
				if nextStatus == domain.RunnerOffline {
					o.requeueLostRunnerJob(ctx, &rn, fmt.Sprintf("Agent runner %s ended before completing job; requeued", rn.Name))
					o.cleanupGitHubRunner(ctx, &rn)
				}
				o.notifySlotFreed()
				o.log.Info("reconciled agent runner", zap.String("runner", rn.Name), zap.String("status", string(nextStatus)))
			}
		}
	}

	if o.agentRepo != nil {
		if drainingAgents, err := o.agentRepo.ListByStatus(ctx, domain.AgentDraining); err == nil {
			for _, ag := range drainingAgents {
				if transitioned, trErr := o.agentRepo.MarkDrainingCompleteIfIdle(ctx, ag.ID); trErr == nil && transitioned {
					o.emitEvent(domain.Event{
						Category:     domain.EventCategoryAgentLifecycle,
						EventType:    "agent.drained",
						Severity:     "info",
						Source:       "orchestrator",
						ResourceType: "agent",
						ResourceID:   ag.ID.String(),
						Status:       string(domain.AgentDrained),
						Message:      fmt.Sprintf("Agent %s finished active jobs and is now drained", ag.Name),
					})
					o.log.Info("agent finished draining and transitioned to drained", zap.String("agent", ag.Name))
				}
			}
		}

		if marked, err := o.agentRepo.MarkStaleOffline(ctx, now.Add(-2*time.Minute)); err != nil {
			o.log.Warn("reconcile mark stale agents failed", zap.Error(err))
		} else if marked > 0 {
			o.log.Info("marked stale agents offline", zap.Int64("count", marked))
		}

		if failedTasks, err := o.agentRepo.FailTasksForOfflineAgents(ctx); err != nil {
			o.log.Warn("reconcile fail tasks for offline agents failed", zap.Error(err))
		} else {
			for _, task := range failedTasks {
				if o.runnerRepo != nil {
					_ = o.runnerRepo.UpdateStatus(ctx, task.RunnerID, domain.RunnerOffline, nil, "", nil)
				}
				if o.jobRepo != nil {
					_, _ = o.jobRepo.RequeueIfProvisioning(ctx, task.JobID, "Assigned runway-agent went offline; requeued")
				}
				if o.runnerRepo != nil {
					if rn, getErr := o.runnerRepo.GetByID(ctx, task.RunnerID); getErr == nil {
						o.cleanupGitHubRunner(ctx, rn)
					}
				}
				o.notifySlotFreed()
				o.log.Warn("recovered task from offline agent", zap.String("runner", task.RunnerName), zap.Int64("github_job_id", task.GitHubJobID))
			}
		}

		expired, err := o.agentRepo.ExpirePendingTasks(ctx, now.Add(-o.cfg.ProvisionTimeout))
		if err != nil {
			o.log.Warn("reconcile expire pending agent tasks failed", zap.Error(err))
		} else {
			for _, task := range expired {
				if o.runnerRepo != nil {
					_ = o.runnerRepo.UpdateStatus(ctx, task.RunnerID, domain.RunnerOffline, nil, "", nil)
				}
				if o.jobRepo != nil {
					_, _ = o.jobRepo.RequeueIfProvisioning(ctx, task.JobID, "Provisioning timed out waiting for an online runway-agent; requeued")
				}
				if o.runnerRepo != nil {
					if rn, getErr := o.runnerRepo.GetByID(ctx, task.RunnerID); getErr == nil {
						o.cleanupGitHubRunner(ctx, rn)
					}
				}
				o.notifySlotFreed()
				o.log.Warn("expired unclaimed agent task", zap.String("runner", task.RunnerName), zap.Int64("github_job_id", task.GitHubJobID))
			}
		}
	}

	if o.jobRepo != nil {
		orphans, err := o.jobRepo.FindOrphanedProvisioningJobs(ctx, now.Add(-15*time.Second), 50)
		if err != nil {
			o.log.Warn("reconcile find orphaned provisioning jobs failed", zap.Error(err))
		} else {
			for _, job := range orphans {
				if requeued, reqErr := o.jobRepo.RequeueIfProvisioning(ctx, job.ID, "Previous runner went offline; requeued"); reqErr == nil && requeued {
					o.notifySlotFreed()
					o.log.Info("requeued orphaned provisioning job", zap.Int64("github_job_id", job.GitHubJobID))
				}
			}
		}
	}
}

func (o *Orchestrator) selectProvisioner(name string) Provisioner {
	if p, ok := o.provisioners[name]; ok {
		return p
	}
	if p, ok := o.provisioners[o.cfg.Provider]; ok {
		return p
	}
	return o.provisioners["simulated"]
}
