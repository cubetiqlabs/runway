package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
	"github.com/cubetiqlabs/runway/internal/logger"
	"github.com/cubetiqlabs/runway/internal/orchestrator"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type stubExecutor struct {
	ran atomic.Int32
}

func (s *stubExecutor) Execute(ctx context.Context, task *TaskPayload) error {
	s.ran.Add(1)
	return nil
}

func TestAgentHeartbeatClaimAndCompleteLoop(t *testing.T) {
	taskID := uuid.New()
	runnerID := uuid.New()
	var heartbeats atomic.Int32
	var claimed atomic.Bool
	var completedStatus atomic.Value

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rwa_testtoken" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			heartbeats.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{Status: "online", CancelTaskIDs: []uuid.UUID{}})
		case "/api/v1/agent/claim":
			if claimed.Swap(true) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(TaskPayload{
				TaskID:           taskID,
				RunnerID:         runnerID,
				GitHubJobID:      9001,
				RepoFullName:     "cubetiqlabs/cambill",
				RunnerName:       "runway-macos-9001-abcdef",
				PoolSlug:         "runway-macos",
				EncodedJITConfig: "fake-jit",
			})
		case "/api/v1/agent/tasks/" + taskID.String() + "/complete":
			var body struct {
				Status string `json:"status"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			completedStatus.Store(body.Status)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cfg := DefaultConfig("1.0.0")
	cfg.ServerURL = ts.URL
	cfg.Token = "rwa_testtoken"
	cfg.PollInterval = 50 * time.Millisecond
	cfg.HeartbeatInterval = 100 * time.Millisecond
	cfg.AutoUpdate = false

	exec := &stubExecutor{}
	ag := &Agent{
		cfg:             cfg,
		log:             zap.NewNop(),
		client:          NewClient(cfg.ServerURL, cfg.Token, cfg.Version),
		executor:        exec,
		updater:         NewUpdater(cfg.UpdateRepo),
		metrics:         NewMetricsCollector(t.TempDir()),
		runtime:         "native",
		hostname:        "test-host",
		sem:             make(chan struct{}, 2),
		cancels:         make(map[uuid.UUID]context.CancelFunc),
		pollNowCh:       make(chan struct{}, 1),
		updateRestartCh: make(chan string, 1),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- ag.Run(ctx)
	}()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if v, ok := completedStatus.Load().(string); ok && v == "completed" {
			cancel()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := <-done; err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}
	if heartbeats.Load() < 1 {
		t.Fatal("expected at least 1 heartbeat")
	}
	if exec.ran.Load() != 1 {
		t.Fatalf("expected executor to run 1 task, got %d", exec.ran.Load())
	}
	if got, _ := completedStatus.Load().(string); got != "completed" {
		t.Fatalf("expected task completion status 'completed', got %q", got)
	}
}

func TestResolveDockerOptionsAndLogFile(t *testing.T) {
	cfg := DefaultConfig("1.0.0")
	cfg.DockerSocket = "/var/run/docker.sock"
	opts := ResolveDockerOptions(cfg)
	if !opts.IsolatedDinD || opts.MountDockerSocket || opts.SandboxRuntime != "auto" {
		t.Fatalf("expected secure defaults (IsolatedDinD=true, MountDockerSocket=false, SandboxRuntime=auto), got %+v", opts)
	}

	// Explicit --no-isolated-dind disables per-job sidecar.
	cfg.IsolatedDinD = false
	cfg.IsolatedDinDSet = true
	opts = ResolveDockerOptions(cfg)
	if opts.IsolatedDinD || opts.MountDockerSocket {
		t.Fatalf("expected IsolatedDinD=false and MountDockerSocket=false, got %+v", opts)
	}

	// Explicit host socket mount opt-in disables isolated DinD.
	cfg.IsolatedDinDSet = false
	cfg.MountDockerSocket = true
	cfg.MountDockerSocketSet = true
	opts = ResolveDockerOptions(cfg)
	if !opts.MountDockerSocket || opts.IsolatedDinD {
		t.Fatalf("expected MountDockerSocket=true and IsolatedDinD=false, got %+v", opts)
	}

	// External DinD RunnerDockerHost disables isolated DinD and socket mounting.
	cfg.MountDockerSocket = false
	cfg.MountDockerSocketSet = false
	cfg.RunnerDockerHost = "tcp://runner-dind:2375"
	opts = ResolveDockerOptions(cfg)
	if opts.MountDockerSocket || opts.IsolatedDinD || opts.RunnerDockerHost != "tcp://runner-dind:2375" {
		t.Fatalf("unexpected external DinD docker options: %+v", opts)
	}

	if !IsLocalUnixSocket("unix:///var/run/docker.sock") || IsLocalUnixSocket("tcp://127.0.0.1:2375") {
		t.Fatal("unexpected IsLocalUnixSocket classification")
	}

	logPath := filepath.Join(t.TempDir(), "logs", "agent.log")
	log, closer, fileErr := logger.NewWithFile("production", "info", "json", logPath)
	if fileErr != nil {
		t.Fatalf("expected log file open without error, got: %v", fileErr)
	}
	log.Info("agent-file-log-check")
	_ = log.Sync()
	if closer != nil {
		_ = closer.Close()
	}
	raw, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(raw), "agent-file-log-check") {
		t.Fatalf("expected agent.log to contain test message, got %q err=%v", string(raw), err)
	}
}

func TestAgentDrainAndResumeViaHeartbeat(t *testing.T) {
	var serverStatus atomic.Value
	serverStatus.Store("draining")
	var gotMetrics atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/heartbeat" {
			var req HeartbeatRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Metrics != nil && !req.Metrics.CollectedAt.IsZero() {
				gotMetrics.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				Status:        serverStatus.Load().(string),
				CancelTaskIDs: []uuid.UUID{},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cfg := DefaultConfig("1.0.0")
	cfg.ServerURL = ts.URL
	cfg.Token = "rwa_test"

	ag := &Agent{
		cfg:             cfg,
		log:             zap.NewNop(),
		client:          NewClient(cfg.ServerURL, cfg.Token, cfg.Version),
		executor:        &stubExecutor{},
		metrics:         NewMetricsCollector(t.TempDir()),
		runtime:         "native",
		hostname:        "test-host",
		sem:             make(chan struct{}, 1),
		cancels:         make(map[uuid.UUID]context.CancelFunc),
		pollNowCh:       make(chan struct{}, 1),
		updateRestartCh: make(chan string, 1),
	}

	ag.sendHeartbeat(context.Background())
	if !ag.draining.Load() {
		t.Fatal("expected agent draining=true when server returns draining")
	}
	if !gotMetrics.Load() {
		t.Fatal("expected heartbeat to include collected metrics snapshot")
	}

	serverStatus.Store("online")
	ag.sendHeartbeat(context.Background())
	if ag.draining.Load() {
		t.Fatal("expected agent draining=false when server returns online")
	}

	snap := ag.metrics.Collect("auto", true, 3, 1, CacheUsageReport{BuildCacheMB: 128, DinDCacheMB: 256, CacheVolumeCount: 2}, nil, 0, 2, 0, 0, 1200)
	if snap.CollectedAt.IsZero() || snap.MemoryTotalMB <= 0 || snap.DiskTotalGB <= 0 {
		t.Fatalf("expected real host metrics collected, got %+v", snap)
	}
	if snap.CacheHitRate != 75 || snap.BuildCacheSizeMB < 128 || snap.DinDCacheSizeMB != 256 {
		t.Fatalf("expected cache usage & hit rate populated, got %+v", snap)
	}
}

func TestDockerExecutorStreamsLogsBeforeTerminate(t *testing.T) {
	var deleted atomic.Bool
	var healthyCalls atomic.Int32
	line := "2026-11-28T00:00:01Z runner live output secret-jit\n"
	frame := append([]byte{1, 0, 0, 0, 0, 0, 0, byte(len(line))}, []byte(line)...)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 2, "MemTotal": int64(4) * 1024 * 1024 * 1024})
		case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"cid-stream-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/containers/cid-stream-1/start":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/cid-stream-1/logs":
			if deleted.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(frame)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/cid-stream-1/json":
			running := healthyCalls.Add(1) == 1
			_ = json.NewEncoder(w).Encode(map[string]any{"State": map[string]any{"Running": running}})
		case r.Method == http.MethodDelete && r.URL.Path == "/containers/cid-stream-1":
			deleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected docker request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer ts.Close()

	exec := NewDockerExecutor(ts.URL, orchestrator.DockerOptions{IsolatedDinD: false})
	var collected []domain.RunnerLogEntry
	err := exec.ExecuteWithLogs(context.Background(), &TaskPayload{
		TaskID:           uuid.New(),
		RunnerID:         uuid.New(),
		RunnerName:       "runway-stream-test",
		EncodedJITConfig: "secret-jit",
		VCPU:             2,
		MemoryMB:         1024,
	}, func(entries []domain.RunnerLogEntry) {
		collected = append(collected, entries...)
	})
	if err != nil {
		t.Fatalf("ExecuteWithLogs failed: %v", err)
	}
	if !deleted.Load() {
		t.Fatal("expected container Terminate after execution")
	}
	if len(collected) == 0 || !strings.Contains(collected[0].Line, "runner live output") || strings.Contains(collected[0].Line, "secret-jit") {
		t.Fatalf("expected redacted live log entry, got %+v", collected)
	}
}

func TestConfigBandwidthAndDrainPrune(t *testing.T) {
	t.Setenv("RUNWAY_AGENT_MAX_DOWNLOAD_MBPS", "300")
	t.Setenv("RUNWAY_AGENT_MAX_UPLOAD_MBPS", "120")
	t.Setenv("RUNWAY_AGENT_PRUNE_ON_DRAIN", "false")

	cfg := DefaultConfig("1.0.0")
	if !cfg.PruneOnDrain {
		t.Fatal("expected PruneOnDrain=true by default")
	}
	if err := cfg.ApplyEnvAndFile(""); err != nil {
		t.Fatalf("ApplyEnvAndFile failed: %v", err)
	}
	if cfg.MaxDownloadMbps != 300 || cfg.MaxUploadMbps != 120 || cfg.PruneOnDrain {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	dOpts := ResolveDockerOptions(cfg)
	if dOpts.MaxDownloadMbps != 300 || dOpts.MaxUploadMbps != 120 {
		t.Fatalf("expected ResolveDockerOptions bandwidth propagation, got %+v", dOpts)
	}

	// Verify MetricsCollector tracks repo cache footprint cleanly.
	tmp := t.TempDir()
	mc := NewMetricsCollector(tmp)
	snap := mc.Collect("runsc", true, 2, 1, CacheUsageReport{BuildCacheMB: 100, RepoCacheMB: 250, DinDCacheMB: 50}, nil, 0, 1, 0, 0, 500)
	if snap.RepoCacheSizeMB != 250 || snap.CacheSizeMB != 400 {
		t.Fatalf("expected RepoCacheSizeMB=250 and CacheSizeMB=400, got %+v", snap)
	}
}

type stubPrunerExecutor struct {
	stubExecutor
	prunedScopes chan string
}

func (s *stubPrunerExecutor) PruneCache(_ context.Context, scope string) (CachePruneReport, error) {
	s.prunedScopes <- scope
	return CachePruneReport{Scope: scope, FreedMB: 64, VolumesRemoved: 1, ImagesRemoved: 2}, nil
}

func TestAgentPrunesImagesAndDinDCacheOnDrain(t *testing.T) {
	var serverStatus atomic.Value
	serverStatus.Store("drained")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/heartbeat" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				Status:        serverStatus.Load().(string),
				CancelTaskIDs: []uuid.UUID{},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cfg := DefaultConfig("1.0.0")
	cfg.ServerURL = ts.URL
	cfg.Token = "rwa_test"
	cfg.PruneOnDrain = true

	pruner := &stubPrunerExecutor{prunedScopes: make(chan string, 8)}
	ag := &Agent{
		cfg:             cfg,
		log:             zap.NewNop(),
		client:          NewClient(cfg.ServerURL, cfg.Token, cfg.Version),
		executor:        pruner,
		metrics:         NewMetricsCollector(t.TempDir()),
		runtime:         "docker",
		hostname:        "drain-host",
		sem:             make(chan struct{}, 1),
		cancels:         make(map[uuid.UUID]context.CancelFunc),
		pollNowCh:       make(chan struct{}, 1),
		updateRestartCh: make(chan string, 1),
	}

	ag.sendHeartbeat(context.Background())

	var seen []string
	deadline := time.After(2 * time.Second)
	for len(seen) < 2 {
		select {
		case sc := <-pruner.prunedScopes:
			seen = append(seen, sc)
		case <-deadline:
			t.Fatalf("timed out waiting for drain prune scopes, got %v", seen)
		}
	}
	joined := strings.Join(seen, ",")
	if !strings.Contains(joined, "dind_cache") || !strings.Contains(joined, "docker_unused") {
		t.Fatalf("expected drain to prune dind_cache and docker_unused, got %v", seen)
	}

	// Repeated drained heartbeat must not re-trigger drain prune until agent resumes online.
	ag.sendHeartbeat(context.Background())
	select {
	case extra := <-pruner.prunedScopes:
		t.Fatalf("unexpected duplicate drain prune for scope %s", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDockerExecutorInspectCacheBackgroundRefresh(t *testing.T) {
	var dfCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/system/df" {
			dfCalls.Add(1)
			// Delay slightly so quick 3s wait succeeds or second call warms cache without caching zeros on error.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Images": []map[string]any{{"Size": int64(120 * 1024 * 1024)}},
				"Volumes": []map[string]any{
					{"Name": "runway-cache-r-1", "UsageData": map[string]any{"Size": int64(64 * 1024 * 1024)}},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	exec := NewDockerExecutor(ts.URL, orchestrator.DockerOptions{CacheEnabled: true})
	rep := exec.InspectCache(context.Background())
	if rep.BuildCacheMB != 64 || rep.DockerImagesMB != 120 {
		t.Fatalf("expected background refresh to populate cache report (64MB/120MB), got %+v", rep)
	}
	if dfCalls.Load() != 1 {
		t.Fatalf("expected 1 /system/df call, got %d", dfCalls.Load())
	}
}

type stubBudgetExecutor struct {
	stubPrunerExecutor
	report CachePruneReport
	calls  atomic.Int32
}

func (s *stubBudgetExecutor) EnforceCacheBudget(_ context.Context, _ int, _ int) (CachePruneReport, error) {
	s.calls.Add(1)
	return s.report, nil
}

func TestResolveDockerOptionsModesAndCacheEnv(t *testing.T) {
	t.Setenv("RUNWAY_AGENT_DOCKER_MODE", "host")
	t.Setenv("RUNWAY_AGENT_CACHE_DIR", "/mnt/data/runway-cache")
	t.Setenv("RUNWAY_AGENT_CACHE_MAX_GB", "64")
	t.Setenv("RUNWAY_AGENT_CACHE_GC_INTERVAL", "2m")
	t.Setenv("RUNWAY_AGENT_CACHE_DISK_HIGH_WATER", "85")

	cfg := DefaultConfig("1.0.0")
	if err := cfg.ApplyEnvAndFile(""); err != nil {
		t.Fatalf("ApplyEnvAndFile failed: %v", err)
	}
	if err := cfg.NormalizeAndValidate(false); err != nil {
		t.Fatalf("NormalizeAndValidate failed: %v", err)
	}
	if cfg.DockerMode != "host" || cfg.CacheDir != "/mnt/data/runway-cache" || cfg.CacheMaxGB != 64 || cfg.CacheGCInterval != 2*time.Minute || cfg.CacheDiskHighWater != 85 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	optsHost := ResolveDockerOptions(cfg)
	if !optsHost.MountDockerSocket || optsHost.IsolatedDinD || optsHost.SandboxRuntime != "runc" || optsHost.WorkDir != cfg.WorkDir || optsHost.CacheDir != "/mnt/data/runway-cache" || optsHost.CacheDiskHighWater != 85 {
		t.Fatalf("unexpected host mode options: %+v", optsHost)
	}
	cfg.SandboxRuntime = "gvisor"
	optsHostGVisor := ResolveDockerOptions(cfg)
	if optsHostGVisor.SandboxRuntime != "runc" {
		t.Fatalf("expected host mode to normalize gvisor SandboxRuntime to runc, got %q", optsHostGVisor.SandboxRuntime)
	}

	cfg.DockerMode = "dind"
	cfg.SandboxRuntime = "auto"
	optsDinD := ResolveDockerOptions(cfg)
	if optsDinD.MountDockerSocket || !optsDinD.IsolatedDinD {
		t.Fatalf("unexpected dind mode options: %+v", optsDinD)
	}

	cfg.DockerMode = "none"
	optsNone := ResolveDockerOptions(cfg)
	if optsNone.MountDockerSocket || optsNone.IsolatedDinD {
		t.Fatalf("unexpected none mode options: %+v", optsNone)
	}
}

func TestAgentScheduledCacheGCLoopReportsAutoLRU(t *testing.T) {
	reported := make(chan domain.AgentCachePruneResult, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/cache-pruned" {
			var res domain.AgentCachePruneResult
			_ = json.NewDecoder(r.Body).Decode(&res)
			reported <- res
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cfg := DefaultConfig("1.0.0")
	cfg.ServerURL = ts.URL
	cfg.Token = "rwa_test"
	cfg.CacheEnabled = true
	cfg.CacheMaxGB = 10
	cfg.CacheDiskHighWater = 80

	exec := &stubBudgetExecutor{
		report: CachePruneReport{Scope: "auto_lru", FreedMB: 512, VolumesRemoved: 3},
	}
	ag := &Agent{
		cfg:      cfg,
		log:      zap.NewNop(),
		client:   NewClient(cfg.ServerURL, cfg.Token, cfg.Version),
		executor: exec,
	}

	ag.runCacheGCStep(context.Background())

	select {
	case res := <-reported:
		if res.Scope != "auto_lru" || res.FreedMB != 512 || res.VolumesRemoved != 3 {
			t.Fatalf("unexpected auto_lru prune report: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto_lru cache-pruned report")
	}
	if ag.lastPruneAt == nil || ag.lastPruneFreedMB != 512 {
		t.Fatalf("expected lastPruneAt and lastPruneFreedMB updated, got at=%v freed=%d", ag.lastPruneAt, ag.lastPruneFreedMB)
	}
}
