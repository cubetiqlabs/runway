package orchestrator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cubetiqlabs/runway/internal/domain"
)

const (
	defaultRunnerImage    = "ghcr.io/cubetiqlabs/runway-runner:latest"
	defaultDinDImage      = "docker:dind"
	latestRefreshInterval = 30 * time.Minute
)

const defaultRunnerCmd = `set -e; umask 0022; JIT="$ENCODED_JIT_CONFIG"; unset ENCODED_JIT_CONFIG;
is_rw_dir() { d="$1"; [ -n "$d" ] || return 1; mkdir -p "$d" 2>/dev/null || return 1; t="$d/.rw-probe-$$"; touch "$t" 2>/dev/null || return 1; rm -f "$t" 2>/dev/null || true; return 0; };
is_rw_exec_dir() { d="$1"; is_rw_dir "$d" || return 1; t="$d/.rw-exec-$$"; printf '#!/bin/sh\nexit 0\n' > "$t" 2>/dev/null || return 1; chmod 0755 "$t" 2>/dev/null || { rm -f "$t"; return 1; }; "$t" >/dev/null 2>&1 || { rm -f "$t"; return 1; }; rm -f "$t" 2>/dev/null || true; return 0; };
FALLBACK_TOOL_CACHE="${RUNWAY_HOST_WORK_DIR:-/home/runner/_work}/_tool"; [ -d "${RUNWAY_HOST_WORK_DIR:-/home/runner}" ] || FALLBACK_TOOL_CACHE="$(pwd)/_work/_tool";
FALLBACK_CACHE_BASE=/tmp/runway-cache;
if [ -n "${RUNWAY_CACHE_DIR:-}" ] && ! is_rw_dir "${RUNWAY_CACHE_DIR}"; then RUNWAY_CACHE_DIR="$FALLBACK_CACHE_BASE"; export RUNWAY_CACHE_DIR; fi;
ensure_cache_var() { k="$1"; sub="$2"; eval "cur=\${$k:-}"; [ -n "$cur" ] || return 0; if ! is_rw_dir "$cur"; then nv="$FALLBACK_CACHE_BASE/$sub"; mkdir -p "$nv" 2>/dev/null || true; eval "export $k=\"\$nv\""; fi; };
ensure_cache_var GOMODCACHE gomod;
ensure_cache_var GOCACHE gocache;
ensure_cache_var NPM_CONFIG_CACHE npm;
ensure_cache_var BUN_INSTALL_CACHE_DIR bun;
ensure_cache_var PIP_CACHE_DIR pip;
ensure_cache_var CARGO_HOME cargo;
if [ -n "${CARGO_HOME:-}" ] && is_rw_exec_dir "${CARGO_HOME}/bin"; then case ":$PATH:" in *":${CARGO_HOME}/bin:"*) ;; *) PATH="${CARGO_HOME}/bin:$PATH" ;; esac; export PATH; fi;
if [ -d /home/runner/.cargo/bin ]; then case ":$PATH:" in *":/home/runner/.cargo/bin:"*) ;; *) PATH="$PATH:/home/runner/.cargo/bin" ;; esac; export PATH; fi;
if [ -z "${RUSTUP_HOME:-}" ] && [ -d /home/runner/.rustup ]; then RUSTUP_HOME=/home/runner/.rustup; export RUSTUP_HOME; fi;
if [ -n "${RUNWAY_SHARED_RUSTUP_DIR:-}" ] && is_rw_exec_dir "${RUNWAY_SHARED_RUSTUP_DIR}"; then mkdir -p "${RUNWAY_SHARED_RUSTUP_DIR}/toolchains" "${RUNWAY_SHARED_RUSTUP_DIR}/tmp" "${RUNWAY_SHARED_RUSTUP_DIR}/downloads" "${RUNWAY_SHARED_RUSTUP_DIR}/update-hashes" 2>/dev/null || true; if [ ! -f "${RUNWAY_SHARED_RUSTUP_DIR}/settings.toml" ] && [ -f /home/runner/.rustup/settings.toml ]; then cp /home/runner/.rustup/settings.toml "${RUNWAY_SHARED_RUSTUP_DIR}/settings.toml" 2>/dev/null || true; fi; if [ -d /home/runner/.rustup/toolchains ]; then for tc in /home/runner/.rustup/toolchains/*; do [ -d "$tc" ] || continue; tname="${tc##*/}"; [ -e "${RUNWAY_SHARED_RUSTUP_DIR}/toolchains/${tname}" ] || ln -s "$tc" "${RUNWAY_SHARED_RUSTUP_DIR}/toolchains/${tname}" 2>/dev/null || true; done; fi; RUSTUP_HOME="${RUNWAY_SHARED_RUSTUP_DIR}"; export RUSTUP_HOME; fi;
ensure_cache_var CCACHE_DIR ccache;
ensure_cache_var SCCACHE_DIR sccache;
if [ -n "${RUNNER_TOOL_CACHE:-}" ]; then
  if ! is_rw_exec_dir "${RUNNER_TOOL_CACHE}"; then
    export RUNNER_TOOL_CACHE="$FALLBACK_TOOL_CACHE" AGENT_TOOLSDIRECTORY="$FALLBACK_TOOL_CACHE";
    mkdir -p "$RUNNER_TOOL_CACHE" 2>/dev/null || true;
  fi;
elif [ -n "${AGENT_TOOLSDIRECTORY:-}" ] && ! is_rw_exec_dir "${AGENT_TOOLSDIRECTORY}"; then
  export RUNNER_TOOL_CACHE="$FALLBACK_TOOL_CACHE" AGENT_TOOLSDIRECTORY="$FALLBACK_TOOL_CACHE";
  mkdir -p "$RUNNER_TOOL_CACHE" 2>/dev/null || true;
fi;
TC_ACTIVE="${RUNNER_TOOL_CACHE:-${AGENT_TOOLSDIRECTORY:-}}";
if [ -n "$TC_ACTIVE" ] && [ -d "$TC_ACTIVE" ]; then
  chmod -R u+rwX "$TC_ACTIVE" 2>/dev/null || true;
  for vdir in "$TC_ACTIVE"/*/*/*; do
    [ -d "$vdir" ] || continue;
    if [ ! -f "${vdir}.complete" ]; then
      chmod -R u+rwX "$vdir" 2>/dev/null || true;
      rm -rf "$vdir" 2>/dev/null || true;
    fi;
  done;
fi;
if [ -n "${DOCKER_HOST:-}" ] && command -v docker >/dev/null 2>&1; then i=0; while [ "$i" -lt 240 ]; do if docker info >/dev/null 2>&1; then break; fi; i=$((i+1)); sleep 0.1 2>/dev/null || sleep 1; done; fi;
WORK_ROOT="${RUNWAY_HOST_WORK_DIR:-/home/runner/_work}";
if ! mkdir -p "${WORK_ROOT}/_temp" "${WORK_ROOT}/_tool" 2>/dev/null; then ls -ld /home/runner "${WORK_ROOT}" "${WORK_ROOT}/_temp" 2>&1 || true; fi;
if [ -n "${RUNWAY_GIT_OBJECTS_DIR:-}" ] && command -v git >/dev/null 2>&1; then mkdir -p "$RUNWAY_GIT_OBJECTS_DIR/objects/pack" "$RUNWAY_GIT_OBJECTS_DIR/objects/info" 2>/dev/null || true; case ":${GIT_ALTERNATE_OBJECT_DIRECTORIES:-}:" in *":$RUNWAY_GIT_OBJECTS_DIR/objects:"*) ;; *) if [ -n "${GIT_ALTERNATE_OBJECT_DIRECTORIES:-}" ]; then GIT_ALTERNATE_OBJECT_DIRECTORIES="$RUNWAY_GIT_OBJECTS_DIR/objects:$GIT_ALTERNATE_OBJECT_DIRECTORIES"; else GIT_ALTERNATE_OBJECT_DIRECTORIES="$RUNWAY_GIT_OBJECTS_DIR/objects"; fi ;; esac; export GIT_ALTERNATE_OBJECT_DIRECTORIES; fi;
if [ -n "${RUNWAY_REPO_CACHE_DIR:-}" ] && command -v git >/dev/null 2>&1; then mkdir -p "$RUNWAY_REPO_CACHE_DIR" 2>/dev/null || true; git config --global --add safe.directory "$RUNWAY_REPO_CACHE_DIR" 2>/dev/null || true; git config --global fetch.parallel 0 2>/dev/null || true; git config --global fetch.writeCommitGraph true 2>/dev/null || true; git config --global core.commitGraph true 2>/dev/null || true; git config --global core.untrackedCache true 2>/dev/null || true; git config --global core.fsmonitor false 2>/dev/null || true; git config --global gc.auto 0 2>/dev/null || true; git config --global feature.manyFiles true 2>/dev/null || true; git config --global protocol.version 2 2>/dev/null || true; if [ -d "$RUNWAY_REPO_CACHE_DIR/.git" ]; then find "$RUNWAY_REPO_CACHE_DIR/.git" -maxdepth 2 -name '*.lock' -delete 2>/dev/null || true; git -C "$RUNWAY_REPO_CACHE_DIR" config --unset-all http.https://github.com/.extraheader 2>/dev/null || true; git -C "$RUNWAY_REPO_CACHE_DIR" config --unset-all credential.helper 2>/dev/null || true; git -C "$RUNWAY_REPO_CACHE_DIR" config --unset-all core.hooksPath 2>/dev/null || true; if [ -d "$RUNWAY_REPO_CACHE_DIR/.git/hooks" ]; then find "$RUNWAY_REPO_CACHE_DIR/.git/hooks" -type f ! -name '*.sample' -delete 2>/dev/null || true; fi; if ! git -C "$RUNWAY_REPO_CACHE_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1; then rm -rf "$RUNWAY_REPO_CACHE_DIR"/* "$RUNWAY_REPO_CACHE_DIR"/.[!.]* "$RUNWAY_REPO_CACHE_DIR"/..?* 2>/dev/null || true; elif [ -n "${RUNWAY_GIT_OBJECTS_DIR:-}" ] && [ -d "$RUNWAY_REPO_CACHE_DIR/.git/objects/info" ]; then ALT_FILE="$RUNWAY_REPO_CACHE_DIR/.git/objects/info/alternates"; ALT_DIR="$RUNWAY_GIT_OBJECTS_DIR/objects"; if ! grep -Fxq "$ALT_DIR" "$ALT_FILE" 2>/dev/null; then printf '%s\n' "$ALT_DIR" >> "$ALT_FILE" 2>/dev/null || true; fi; fi; fi; elif [ -n "${RUNWAY_GIT_OBJECTS_DIR:-}" ] && command -v git >/dev/null 2>&1; then git config --global fetch.parallel 0 2>/dev/null || true; git config --global fetch.writeCommitGraph true 2>/dev/null || true; git config --global core.commitGraph true 2>/dev/null || true; git config --global core.untrackedCache true 2>/dev/null || true; git config --global core.fsmonitor false 2>/dev/null || true; git config --global gc.auto 0 2>/dev/null || true; git config --global feature.manyFiles true 2>/dev/null || true; git config --global protocol.version 2 2>/dev/null || true; fi;
if [ -d /home/runner ]; then touch /home/runner/.env 2>/dev/null || true; for k in DOCKER_HOST RUNWAY_HOST_WORK_DIR RUNWAY_CACHE_DIR RUNWAY_REPO_CACHE_DIR RUNWAY_GIT_OBJECTS_DIR GIT_ALTERNATE_OBJECT_DIRECTORIES RUNNER_TOOL_CACHE AGENT_TOOLSDIRECTORY RUNWAY_SHARED_RUSTUP_DIR PLAYWRIGHT_BROWSERS_PATH GOMODCACHE GOCACHE GOPROXY ZSTD_NBTHREADS NPM_CONFIG_CACHE BUN_INSTALL_CACHE_DIR PIP_CACHE_DIR CARGO_HOME RUSTUP_HOME CCACHE_DIR SCCACHE_DIR DOCKER_BUILDKIT COMPOSE_DOCKER_CLI_BUILD BUILDX_NO_DEFAULT_ATTESTATIONS MAKEFLAGS GOMAXPROCS CARGO_BUILD_JOBS; do eval "val=\${$k:-}"; if [ -n "$val" ]; then if [ -f /home/runner/.env ] && grep -q "^${k}=" /home/runner/.env 2>/dev/null; then grep -v "^${k}=" /home/runner/.env > /home/runner/.env.tmp 2>/dev/null && mv /home/runner/.env.tmp /home/runner/.env 2>/dev/null || true; fi; printf '%s=%s\n' "$k" "$val" >> /home/runner/.env 2>/dev/null || true; fi; done; fi;
if [ "${RUNWAY_DIND_PORT_PROXY:-}" = "1" ] && [ -x /usr/local/bin/runway-portfwd ]; then /usr/local/bin/runway-portfwd >/tmp/runway-portfwd.log 2>&1 & fi;
if [ -x /home/runner/run.sh ]; then exec /home/runner/run.sh --jitconfig "$JIT"; elif [ -x ./run.sh ]; then exec ./run.sh --jitconfig "$JIT"; else exec run.sh --jitconfig "$JIT"; fi`

// DockerOptions configures runner sandboxing and how spawned runner containers access Docker.
type DockerOptions struct {
	RunnerDockerHost  string
	RunnerNetwork     string
	MountDockerSocket bool
	RunnerDockerGID   string
	RunnerDNS         []string
	SandboxRuntime    string // auto | gvisor | runsc | kata | runc | none | <custom>
	IsolatedDinD      bool   // spin up an isolated per-job docker:dind sidecar to eliminate port collisions
	DinDImage         string
	CacheEnabled       bool
	CacheMaxGB         int
	CacheDir           string // Optional host filesystem directory (e.g. /mnt/data/runway-cache) for direct bind-mounted caches
	WorkDir            string // Optional host working directory fallback (e.g. /var/lib/runway-agent) for host Docker mode path passthrough
	CacheDiskHighWater int    // Disk usage percentage (0-98, default 80) triggering automatic LRU cache eviction
	MaxDownloadMbps    int    // Optional host-level download rate cap (Mbps) combined with policy limits
	MaxUploadMbps      int    // Optional host-level upload rate cap (Mbps) combined with policy limits
}

type dockerHostInfo struct {
	ncpu     int
	memTotal int64
	runtimes map[string]string // lower-case name -> exact registered runtime name
}

type dockerPodRef struct {
	containerID   string
	sidecarID     string
	networkID     string
	volumeName    string
	dindSlotVol   string
	repoSlotVol   string
	toolSlotLease string
	buildCacheVol string
	gitObjVol     string
}

// DockerProvisioner speaks directly to the Docker Engine socket or TCP/HTTP API with zero heavy SDK deps.
type DockerProvisioner struct {
	dockerHost   string
	baseURL      string
	opts         DockerOptions
	client       *http.Client
	pullClient   *http.Client
	streamClient *http.Client
	cache        *CacheManager

	pullMu     sync.Mutex
	lastPulled map[string]time.Time
	pulling    map[string]bool
}

// NewDockerProvisioner creates a Docker Engine provisioner supporting Unix sockets or HTTP/TCP endpoints.
func NewDockerProvisioner(dockerHost string) *DockerProvisioner {
	return NewDockerProvisionerWithOptions(dockerHost, DockerOptions{})
}

// NewDockerProvisionerWithOptions creates a Docker Engine provisioner configured with sandbox and Docker options.
func NewDockerProvisionerWithOptions(dockerHost string, opts DockerOptions) *DockerProvisioner {
	host := strings.TrimSpace(dockerHost)
	if host == "" {
		host = "/var/run/docker.sock"
	}

	var transport *http.Transport
	var baseURL string

	switch {
	case strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://"):
		baseURL = strings.TrimRight(host, "/")
		transport = &http.Transport{
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		}
	case strings.HasPrefix(host, "tcp://"):
		baseURL = "http://" + strings.TrimRight(strings.TrimPrefix(host, "tcp://"), "/")
		transport = &http.Transport{
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		}
	default:
		socketPath := strings.TrimPrefix(host, "unix://")
		baseURL = "http://docker"
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socketPath)
			},
		}
	}

	return &DockerProvisioner{
		dockerHost:   host,
		baseURL:      baseURL,
		opts:         opts,
		client:       &http.Client{Transport: transport, Timeout: 30 * time.Second},
		pullClient:   &http.Client{Transport: transport, Timeout: 5 * time.Minute},
		streamClient: &http.Client{Transport: transport},
		cache:        NewCacheManager(),
		lastPulled:   make(map[string]time.Time),
		pulling:      make(map[string]bool),
	}
}

func (d *DockerProvisioner) Name() string { return "docker" }

func (d *DockerProvisioner) CacheStats() (hits, misses int64) {
	if d.cache == nil {
		return 0, 0
	}
	return d.cache.Stats()
}

// Ping checks connectivity to the configured Docker Engine endpoint.
func (d *DockerProvisioner) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping (%s): %w", d.dockerHost, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("docker ping failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (d *DockerProvisioner) hostInfo(ctx context.Context) (dockerHostInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/info", nil)
	if err != nil {
		return dockerHostInfo{}, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return dockerHostInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return dockerHostInfo{}, fmt.Errorf("docker info failed (%d)", resp.StatusCode)
	}
	var raw struct {
		NCPU     int            `json:"NCPU"`
		MemTotal int64          `json:"MemTotal"`
		Runtimes map[string]any `json:"Runtimes"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return dockerHostInfo{}, err
	}
	runtimes := make(map[string]string, len(raw.Runtimes))
	for k := range raw.Runtimes {
		runtimes[strings.ToLower(strings.TrimSpace(k))] = k
	}
	return dockerHostInfo{
		ncpu:     raw.NCPU,
		memTotal: raw.MemTotal,
		runtimes: runtimes,
	}, nil
}

func (d *DockerProvisioner) resolveSandboxRuntime(info dockerHostInfo, poolMode string) (string, error) {
	mode := strings.TrimSpace(poolMode)
	if mode == "" || strings.EqualFold(mode, "auto") {
		mode = strings.TrimSpace(d.opts.SandboxRuntime)
	}
	lower := strings.ToLower(mode)
	hostDockerMode := d.opts.MountDockerSocket && strings.TrimSpace(d.opts.RunnerDockerHost) == ""

	switch lower {
	case "", "auto":
		if hostDockerMode {
			return "", nil
		}
		if exact, ok := info.runtimes["runsc"]; ok {
			return exact, nil
		}
		return "", nil
	case "runc", "none", "default":
		return "", nil
	case "gvisor", "runsc":
		// gVisor blocks host Unix domain sockets (/var/run/docker.sock) and host networking by default.
		if hostDockerMode {
			return "", nil
		}
		if len(info.runtimes) > 0 {
			if exact, ok := info.runtimes["runsc"]; ok {
				return exact, nil
			}
			return "", fmt.Errorf("gvisor runtime (runsc) requested but not configured in Docker daemon (available: %s)", formatRuntimes(info.runtimes))
		}
		return "runsc", nil
	case "kata", "kata-runtime":
		if len(info.runtimes) > 0 {
			for _, candidate := range []string{"kata", "kata-runtime"} {
				if exact, ok := info.runtimes[candidate]; ok {
					return exact, nil
				}
			}
			return "", fmt.Errorf("kata runtime requested but not configured in Docker daemon (available: %s)", formatRuntimes(info.runtimes))
		}
		return "kata", nil
	default:
		if len(info.runtimes) > 0 {
			if exact, ok := info.runtimes[lower]; ok {
				return exact, nil
			}
			return "", fmt.Errorf("sandbox runtime %q requested but not configured in Docker daemon (available: %s)", mode, formatRuntimes(info.runtimes))
		}
		return mode, nil
	}
}

func formatRuntimes(runtimes map[string]string) string {
	if len(runtimes) == 0 {
		return "none"
	}
	names := make([]string, 0, len(runtimes))
	for _, v := range runtimes {
		names = append(names, v)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (d *DockerProvisioner) Provision(ctx context.Context, req ProvisionRequest) (*ProvisionResult, error) {
	if strings.TrimSpace(req.EncodedJITConfig) == "" {
		return nil, fmt.Errorf("docker provisioner requires encoded_jit_config (ensure GitHub App credentials and installation permissions are configured)")
	}

	image := strings.TrimSpace(req.Pool.ContainerImage)
	if image == "" {
		image = defaultRunnerImage
	}

	vcpu := req.Pool.VCPU
	if vcpu <= 0 {
		vcpu = 1
	}
	memBytes := int64(req.Pool.MemoryMB) * 1024 * 1024
	if memBytes <= 0 {
		memBytes = 512 * 1024 * 1024
	}

	info, infoErr := d.hostInfo(ctx)
	if infoErr == nil {
		if info.ncpu > 0 && vcpu > info.ncpu {
			vcpu = info.ncpu
		}
		if info.memTotal > 0 {
			maxMem := int64(float64(info.memTotal) * 0.85)
			if maxMem < 256*1024*1024 && info.memTotal >= 256*1024*1024 {
				maxMem = 256 * 1024 * 1024
			} else if maxMem <= 0 {
				maxMem = info.memTotal
			}
			if memBytes > maxMem {
				memBytes = maxMem
			}
		}
	} else if lower := strings.ToLower(strings.TrimSpace(d.opts.SandboxRuntime)); lower == "gvisor" || lower == "runsc" {
		return nil, fmt.Errorf("verify gvisor runtime via docker info: %w", infoErr)
	}

	sandboxRuntime, rtErr := d.resolveSandboxRuntime(info, req.Pool.SandboxMode)
	if rtErr != nil {
		return nil, rtErr
	}

	buildProfile := strings.ToLower(strings.TrimSpace(req.Pool.BuildProfile))
	if buildProfile == "" {
		buildProfile = "standard"
	}

	shmSize := memBytes / 2
	const minShm = int64(64) * 1024 * 1024
	maxShm := int64(2) * 1024 * 1024 * 1024
	if buildProfile == "ultra" {
		maxShm = int64(4) * 1024 * 1024 * 1024
	}
	if shmSize < minShm {
		shmSize = minShm
	} else if shmSize > maxShm {
		shmSize = maxShm
	}

	pidsLimit := int64(4096)
	if buildProfile == "ultra" {
		pidsLimit = 8192
	}
	managedLabels := map[string]string{
		"runway.managed":   "true",
		"runway.role":      "runner",
		"runway.runner_id": req.RunnerID.String(),
		"runway.pool_slug": req.Pool.Slug,
	}

	env := []string{
		"CI=true",
		"RUNNER_NAME=" + req.RunnerName,
		"ENCODED_JIT_CONFIG=" + req.EncodedJITConfig,
	}
	hostConfig := map[string]any{
		"AutoRemove":  false,
		"Init":        true,
		"CapDrop":     []string{"ALL"},
		"SecurityOpt": []string{"no-new-privileges:true"},
		"PidsLimit":   pidsLimit,
		"NanoCpus":    int64(vcpu) * 1_000_000_000,
		"Memory":      memBytes,
		"MemorySwap":  memBytes,
		"ShmSize":     shmSize,
	}
	if buildProfile == "fast" || buildProfile == "ultra" {
		hostConfig["Ulimits"] = []map[string]any{
			{"Name": "nofile", "Soft": 65536, "Hard": 65536},
		}
		if buildProfile == "ultra" {
			hostConfig["CpuShares"] = 2048
			tmpSize := memBytes / 5
			if tmpSize > 4*1024*1024*1024 {
				tmpSize = 4 * 1024 * 1024 * 1024
			}
			if tmpSize >= 128*1024*1024 {
				hostConfig["Tmpfs"] = map[string]string{
					"/tmp": fmt.Sprintf("rw,exec,nosuid,nodev,mode=1777,size=%d", tmpSize),
				}
			}
		} else {
			hostConfig["CpuShares"] = 1536
			tmpSize := memBytes / 6
			if tmpSize > 2*1024*1024*1024 {
				tmpSize = 2 * 1024 * 1024 * 1024
			}
			if tmpSize >= 128*1024*1024 {
				hostConfig["Tmpfs"] = map[string]string{
					"/tmp": fmt.Sprintf("rw,exec,nosuid,nodev,mode=1777,size=%d", tmpSize),
				}
			}
		}
	}
	if sandboxRuntime != "" {
		hostConfig["Runtime"] = sandboxRuntime
	}

	isGVisor := strings.EqualFold(sandboxRuntime, "runsc")
	dnsServers := d.resolveDNS(sandboxRuntime)
	effectiveDL, effectiveUL := ResolveEffectiveBandwidth(req.MaxDownloadMbps, req.MaxUploadMbps, d.opts.MaxDownloadMbps, d.opts.MaxUploadMbps)
	gVisorQdiscRequested := false
	if isGVisor && effectiveUL > 0 {
		if qdiscAnn := GVisorTBFAnnotations(effectiveUL); len(qdiscAnn) > 0 {
			hostConfig["Annotations"] = qdiscAnn
			gVisorQdiscRequested = true
		}
	}

	var pod dockerPodRef
	var binds []string
	hostCacheRoot := strings.TrimSpace(d.opts.CacheDir)
	hostDockerMode := d.opts.MountDockerSocket && strings.TrimSpace(d.opts.RunnerDockerHost) == ""
	hostWorkBase := hostCacheRoot
	if hostWorkBase == "" {
		hostWorkBase = strings.TrimSpace(d.opts.WorkDir)
	}

	cacheScope := strings.ToLower(strings.TrimSpace(req.Pool.CacheScope))
	if cacheScope == "" {
		cacheScope = "repo"
	}
	var cacheScopeKey string
	var cacheVolume string
	shortID := strings.ReplaceAll(req.RunnerID.String(), "-", "")
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	if shortID == "" {
		shortID = "job"
	}

	if req.Pool.CacheEnabled && cacheScope != "none" && d.cache != nil {
		forkToolFallback := "/home/runner/_work/_tool"
		if hostDockerMode && hostWorkBase != "" {
			forkToolFallback = filepath.Join(hostWorkBase, "work", shortID, "_tool")
		}
		cacheScopeKey = d.cache.ScopeKey(req.Pool.Slug, req.RepoFullName, cacheScope)
		if cacheScopeKey != "" {
			volCandidate := d.cache.BuildCacheVolumeName(cacheScopeKey)
			if hostCacheRoot != "" {
				buildHostDir := filepath.Join(hostCacheRoot, "build", cacheScopeKey)
				_, statErr := os.Stat(buildHostDir)
				existed := statErr == nil
				if prepErr := prepareHostDirForRunner(buildHostDir, []string{"gomod", "gocache", "npm", "bun", "pip", "cargo", "ccache", "sccache", "toolcache", "rustup"}); prepErr == nil {
					cacheVolume = volCandidate
					pod.buildCacheVol = cacheVolume
					d.cache.AcquireActiveLease(cacheVolume)
					d.cache.TrackVolumeHitMiss(cacheVolume, existed)
					if req.IsForkPR {
						binds = append(binds, buildHostDir+":/runway-cache:ro")
						env = append(env, CacheEnvVarsWithToolCache("/runway-cache", forkToolFallback, buildProfile, vcpu)...)
					} else {
						leaseKey, slotDir := d.cache.AcquireToolCacheSlot(cacheScopeKey)
						pod.toolSlotLease = leaseKey
						slotToolDir := filepath.Join(buildHostDir, "toolcache", slotDir)
						sharedToolDir := filepath.Join(hostCacheRoot, "shared", "toolcache")
						_ = prepareHostDirForRunner(slotToolDir, nil)
						_ = prepareHostDirForRunner(sharedToolDir, nil)
						SeedToolCacheFromShared(sharedToolDir, slotToolDir)

						for _, slotSub := range []string{"gomod", "gocache", "npm", "pip"} {
							_ = prepareHostDirForRunner(filepath.Join(buildHostDir, slotSub, slotDir), nil)
						}

						slotRustupDir := filepath.Join(buildHostDir, "rustup", slotDir)
						sharedRustupToolchainsDir := filepath.Join(hostCacheRoot, "shared", "rustup", "toolchains")
						_ = prepareHostDirForRunner(slotRustupDir, []string{"toolchains", "tmp", "downloads", "update-hashes"})
						_ = prepareHostDirForRunner(sharedRustupToolchainsDir, nil)
						SeedRustupToolchainsFromShared(sharedRustupToolchainsDir, filepath.Join(slotRustupDir, "toolchains"))

						sharedPlaywrightDir := filepath.Join(hostCacheRoot, "shared", "playwright")
						sharedGoModMirrorDir := filepath.Join(hostCacheRoot, "shared", "gomod-mirror")
						binds = append(binds, buildHostDir+":/runway-cache")
						env = append(env, CacheEnvVarsForSlot("/runway-cache", slotDir, buildProfile, vcpu)...)
						env = append(env, "RUNWAY_SHARED_RUSTUP_DIR=/runway-cache/rustup/"+slotDir)
						if pwErr := prepareHostDirForRunner(sharedPlaywrightDir, nil); pwErr == nil {
							binds = append(binds, sharedPlaywrightDir+":/runway-playwright")
							env = append(env, "PLAYWRIGHT_BROWSERS_PATH=/runway-playwright")
						}
						if gmErr := prepareHostDirForRunner(sharedGoModMirrorDir, nil); gmErr == nil {
							binds = append(binds, sharedGoModMirrorDir+":/runway-gomod-mirror:ro")
							env = append(env, "GOPROXY=file:///runway-gomod-mirror|https://proxy.golang.org,direct")
						}
					}
				}
			} else {
				existed := d.volumeExists(ctx, volCandidate)
				if createdCacheVol, volErr := d.createVolume(ctx, volCandidate, map[string]string{
					"runway.managed":   "true",
					"runway.cache":     "true",
					"runway.pool_slug": req.Pool.Slug,
					"runway.cache_key": cacheScopeKey,
				}); volErr == nil && createdCacheVol != "" {
					cacheVolume = createdCacheVol
					pod.buildCacheVol = cacheVolume
					d.cache.AcquireActiveLease(cacheVolume)
					d.cache.TrackVolumeHitMiss(cacheVolume, existed)
					if req.IsForkPR {
						binds = append(binds, cacheVolume+":/runway-cache:ro")
						env = append(env, CacheEnvVarsWithToolCache("/runway-cache", forkToolFallback, buildProfile, vcpu)...)
					} else {
						d.ensureCacheVolumePermissions(ctx, image, cacheVolume)
						leaseKey, slotDir := d.cache.AcquireToolCacheSlot(cacheScopeKey)
						pod.toolSlotLease = leaseKey
						binds = append(binds, cacheVolume+":/runway-cache")
						env = append(env, CacheEnvVarsForSlot("/runway-cache", slotDir, buildProfile, vcpu)...)
					}
				}
			}
		}
	} else if buildProfile == "fast" || buildProfile == "ultra" {
		env = append(env,
			"DOCKER_BUILDKIT=1",
			"COMPOSE_DOCKER_CLI_BUILD=1",
			"BUILDX_NO_DEFAULT_ATTESTATIONS=1",
			fmt.Sprintf("MAKEFLAGS=-j%d", vcpu),
			fmt.Sprintf("GOMAXPROCS=%d", vcpu),
			fmt.Sprintf("CARGO_BUILD_JOBS=%d", vcpu),
		)
	}

	var repoName string
	var repoCacheVolume string
	var repoCacheBindSrc string
	var repoWorkPath string
	var gitObjBindSrc string
	var gitObjMountDir string
	var gitObjVolKey string
	if req.Pool.RepoCacheEnabled && req.Pool.CacheEnabled && !req.IsForkPR && strings.TrimSpace(req.RepoFullName) != "" && d.cache != nil {
		if sub := repoWorkSubdir(req.RepoFullName); sub != "" {
			repoName = sub
			if repoKey := d.cache.RepoScopeKey(req.RepoFullName); repoKey != "" {
				gitObjVolKey = d.cache.GitObjectsVolumeName(repoKey)
				if hostDockerMode && hostWorkBase != "" {
					// Keep /home/runner/_work as a single host-matching path so `docker run -v $PWD:/src`
					// and `docker compose up` resolve accurately on the host daemon, while still sharing
					// immutable Git objects across jobs.
					if hostCacheRoot != "" {
						gitObjHostDir := filepath.Join(hostCacheRoot, "git-objects", repoKey+".git")
						if prepErr := prepareHostDirForRunner(gitObjHostDir, []string{"objects/pack", "objects/info"}); prepErr == nil {
							gitObjBindSrc = gitObjHostDir
							gitObjMountDir = "/runway-git-objects/" + repoKey
							pod.repoSlotVol = "gitobj:" + repoKey
							env = append(env,
								"RUNWAY_GIT_OBJECTS_DIR="+gitObjMountDir,
								"GIT_ALTERNATE_OBJECT_DIRECTORIES="+gitObjMountDir+"/objects",
							)
						}
					} else {
						gitObjVolName := d.cache.GitObjectsVolumeName(repoKey)
						if createdGitObjVol, gErr := d.createVolume(ctx, gitObjVolName, map[string]string{
							"runway.managed":   "true",
							"runway.cache":     "gitobj",
							"runway.repo":      req.RepoFullName,
							"runway.cache_key": repoKey,
						}); gErr == nil && createdGitObjVol != "" {
							d.cache.TouchVolume(createdGitObjVol)
							d.ensureGitObjVolumePermissions(ctx, image, createdGitObjVol)
							gitObjBindSrc = createdGitObjVol
							gitObjMountDir = "/runway-git-objects/" + repoKey
							env = append(env,
								"RUNWAY_GIT_OBJECTS_DIR="+gitObjMountDir,
								"GIT_ALTERNATE_OBJECT_DIRECTORIES="+gitObjMountDir+"/objects",
							)
						}
					}
				} else {
					repoVolCandidate, slotIdx := d.cache.AcquireRepoCacheSlot(repoKey)
					if hostCacheRoot != "" {
						gitObjHostDir := filepath.Join(hostCacheRoot, "git-objects", repoKey+".git")
						if prepErr := prepareHostDirForRunner(gitObjHostDir, []string{"objects/pack", "objects/info"}); prepErr == nil {
							gitObjBindSrc = gitObjHostDir
							gitObjMountDir = "/runway-git-objects/" + repoKey
							env = append(env,
								"RUNWAY_GIT_OBJECTS_DIR="+gitObjMountDir,
								"GIT_ALTERNATE_OBJECT_DIRECTORIES="+gitObjMountDir+"/objects",
							)
						}
						repoHostDir := filepath.Join(hostCacheRoot, "repos", repoKey, fmt.Sprintf("slot-%d", slotIdx))
						_, statErr := os.Stat(repoHostDir)
						existed := statErr == nil
						if prepErr := prepareHostDirForRunner(repoHostDir, nil); prepErr == nil {
							PrepareCachedGitDir(repoHostDir)
							repoCacheVolume = repoVolCandidate
							repoCacheBindSrc = repoHostDir
							pod.repoSlotVol = repoVolCandidate
							d.cache.TrackVolumeHitMiss(repoCacheVolume, existed)
							repoWorkPath = "/home/runner/_work/" + repoName + "/" + repoName
							env = append(env, "RUNWAY_REPO_CACHE_DIR="+repoWorkPath)
						} else {
							d.cache.ReleaseRepoCacheSlot(repoVolCandidate)
						}
					} else {
						existed := d.volumeExists(ctx, repoVolCandidate)
						if createdRepoVol, repoVolErr := d.createVolume(ctx, repoVolCandidate, map[string]string{
							"runway.managed":   "true",
							"runway.cache":     "repo",
							"runway.repo":      req.RepoFullName,
							"runway.cache_key": repoKey,
						}); repoVolErr == nil && createdRepoVol != "" {
							repoCacheVolume = createdRepoVol
							repoCacheBindSrc = createdRepoVol
							pod.repoSlotVol = repoVolCandidate
							d.cache.TrackVolumeHitMiss(repoCacheVolume, existed)
							d.ensureRepoVolumePermissions(ctx, image, repoCacheVolume)
							repoWorkPath = "/home/runner/_work/" + repoName + "/" + repoName
							env = append(env, "RUNWAY_REPO_CACHE_DIR="+repoWorkPath)

							gitObjVolName := d.cache.GitObjectsVolumeName(repoKey)
							if createdGitObjVol, gErr := d.createVolume(ctx, gitObjVolName, map[string]string{
								"runway.managed":   "true",
								"runway.cache":     "gitobj",
								"runway.repo":      req.RepoFullName,
								"runway.cache_key": repoKey,
							}); gErr == nil && createdGitObjVol != "" {
								d.cache.TouchVolume(createdGitObjVol)
								d.ensureGitObjVolumePermissions(ctx, image, createdGitObjVol)
								gitObjBindSrc = createdGitObjVol
								gitObjMountDir = "/runway-git-objects/" + repoKey
								env = append(env,
									"RUNWAY_GIT_OBJECTS_DIR="+gitObjMountDir,
									"GIT_ALTERNATE_OBJECT_DIRECTORIES="+gitObjMountDir+"/objects",
								)
							}
						} else {
							d.cache.ReleaseRepoCacheSlot(repoVolCandidate)
						}
					}
				}
			}
		}
	}

	needIsolatedDinD := d.opts.IsolatedDinD && strings.TrimSpace(d.opts.RunnerDockerHost) == ""
	var initRepoName string
	if repoCacheBindSrc != "" {
		initRepoName = repoName
	}
	var workBindSrc string
	if hostDockerMode && hostWorkBase != "" {
		workHostDir := filepath.Join(hostWorkBase, "work", shortID)
		if mkErr := os.MkdirAll(workHostDir, 0o777); mkErr == nil {
			if prepErr := prepareLocalWorkMountpoint(workHostDir, initRepoName); prepErr == nil {
				pod.volumeName = "host-work-" + shortID
				workBindSrc = workHostDir
				binds = append(binds, workHostDir+":"+workHostDir)
				env = append(env, "RUNWAY_HOST_WORK_DIR="+workHostDir)
				// Rewrite .runner workFolder directly instead of symlinking /home/runner/_work so
				// Git's includeIf.gitdir: auth rules in actions/checkout match realpath(git_dir).
				rewrittenJIT := rewriteJITConfigWorkFolder(req.EncodedJITConfig, workHostDir)
				for i, entry := range env {
					if strings.HasPrefix(entry, "ENCODED_JIT_CONFIG=") {
						env[i] = "ENCODED_JIT_CONFIG=" + rewrittenJIT
						break
					}
				}
			}
		}
	} else if needIsolatedDinD || repoCacheBindSrc != "" {
		if hostCacheRoot != "" {
			workHostDir := filepath.Join(hostCacheRoot, "work", shortID)
			if mkErr := os.MkdirAll(workHostDir, 0o777); mkErr == nil {
				if prepErr := prepareLocalWorkMountpoint(workHostDir, initRepoName); prepErr == nil {
					pod.volumeName = "host-work-" + shortID
					workBindSrc = workHostDir
					binds = append(binds, workHostDir+":/home/runner/_work")
				}
			}
		} else {
			volName := "runway-work-" + shortID
			if createdVol, volErr := d.createVolume(ctx, volName, managedLabels); volErr == nil && createdVol != "" {
				pod.volumeName = createdVol
				workBindSrc = createdVol
				d.ensureWorkVolumePermissions(ctx, image, createdVol, initRepoName)
				binds = append(binds, createdVol+":/home/runner/_work")
			}
		}
	}
	if pod.volumeName != "" && d.cache != nil {
		d.cache.AcquireActiveLease(pod.volumeName)
	}
	if repoCacheBindSrc != "" && repoWorkPath != "" {
		binds = append(binds, repoCacheBindSrc+":"+repoWorkPath)
	}
	if gitObjBindSrc != "" && gitObjMountDir != "" {
		if gitObjVolKey != "" && d.cache != nil {
			pod.gitObjVol = gitObjVolKey
			d.cache.AcquireActiveLease(gitObjVolKey)
		}
		binds = append(binds, gitObjBindSrc+":"+gitObjMountDir)
	}

	if needIsolatedDinD {

		dindImage := strings.TrimSpace(d.opts.DinDImage)
		if dindImage == "" {
			dindImage = defaultDinDImage
		}
		sidecarName := "runway-dind-" + shortID
		sidecarBinds := []string{}
		if workBindSrc != "" {
			sidecarBinds = append(sidecarBinds, workBindSrc+":/home/runner/_work")
		}
		if repoCacheBindSrc != "" && repoWorkPath != "" {
			sidecarBinds = append(sidecarBinds, repoCacheBindSrc+":"+repoWorkPath)
		}
		if (buildProfile == "ultra" || req.Pool.ImageCacheEnabled) && req.Pool.CacheEnabled && !req.IsForkPR && cacheScopeKey != "" && d.cache != nil {
			dindVolCandidate, dindSlot := d.cache.AcquireDinDCacheSlot(cacheScopeKey)
			if hostCacheRoot != "" {
				dindHostDir := filepath.Join(hostCacheRoot, "dind", cacheScopeKey, fmt.Sprintf("slot-%d", dindSlot))
				if mkErr := os.MkdirAll(dindHostDir, 0o755); mkErr == nil {
					TouchHostMarker(dindHostDir)
					pod.dindSlotVol = dindVolCandidate
					sidecarBinds = append(sidecarBinds, dindHostDir+":/var/lib/docker")
				} else {
					d.cache.ReleaseDinDCacheSlot(dindVolCandidate)
				}
			} else {
				if createdDinDVol, dindVolErr := d.createVolume(ctx, dindVolCandidate, map[string]string{
					"runway.managed":   "true",
					"runway.cache":     "dind",
					"runway.cache_key": cacheScopeKey,
				}); dindVolErr == nil && createdDinDVol != "" {
					pod.dindSlotVol = dindVolCandidate
					sidecarBinds = append(sidecarBinds, createdDinDVol+":/var/lib/docker")
				} else {
					d.cache.ReleaseDinDCacheSlot(dindVolCandidate)
				}
			}
		}

		sidecarLabels := make(map[string]string, len(managedLabels))
		for k, v := range managedLabels {
			sidecarLabels[k] = v
		}
		sidecarLabels["runway.role"] = "sidecar"

		sidecarHostConfig := map[string]any{
			"AutoRemove": true,
			"Init":       true,
			"Privileged": !strings.EqualFold(sandboxRuntime, "sysbox-runc"),
			"PidsLimit":  pidsLimit,
			"NanoCpus":   int64(vcpu) * 1_000_000_000,
			"Memory":     memBytes,
			"MemorySwap": memBytes,
		}
		if len(dnsServers) > 0 {
			sidecarHostConfig["Dns"] = dnsServers
		}
		if len(sidecarBinds) > 0 {
			sidecarHostConfig["Binds"] = sidecarBinds
		}

		// Listen on both the Unix socket (for sibling containers mounted with /var/run/docker.sock)
		// and 0.0.0.0:2375 (so inner containers inheriting DOCKER_HOST=tcp://<dindIP>:2375 can connect).
		sidecarCmd := []string{"--host=unix:///var/run/docker.sock", "--host=tcp://0.0.0.0:2375", "--tls=false"}
		if isGVisor {
			// Default bridge avoids Docker's embedded 127.0.0.11 DNS iptables DNAT, which gVisor cannot route.
			sidecarHostConfig["NetworkMode"] = "bridge"
		}
		sidecarPayload := map[string]any{
			"Image":      dindImage,
			"Cmd":        sidecarCmd,
			"Env":        []string{"DOCKER_TLS_CERTDIR="},
			"Labels":     sidecarLabels,
			"HostConfig": sidecarHostConfig,
		}
		if pod.volumeName != "" {
			var initRepoName string
			if repoCacheBindSrc != "" {
				initRepoName = repoName
			}
			sidecarPayload["Entrypoint"] = []string{"/bin/sh", "-c", buildDinDWorkInitScript(initRepoName), "--"}
		}

		sidecarID, sidecarErr := d.createAndStartContainerWithCacheOpt(ctx, sidecarName, dindImage, sidecarPayload, req.Pool.ImageCacheEnabled)
		if sidecarErr != nil {
			_ = d.Terminate(context.Background(), formatProviderRef(pod))
			return nil, fmt.Errorf("start isolated dind sidecar: %w", sidecarErr)
		}
		pod.sidecarID = sidecarID

		if isGVisor {
			dindIP, ipErr := d.inspectContainerIP(ctx, sidecarID, "bridge")
			if ipErr != nil {
				_ = d.Terminate(context.Background(), formatProviderRef(pod))
				return nil, fmt.Errorf("resolve isolated dind bridge IP: %w", ipErr)
			}
			hostConfig["NetworkMode"] = "bridge"
			if len(dnsServers) > 0 {
				hostConfig["Dns"] = dnsServers
			}
			hostConfig["ExtraHosts"] = []string{"dind:" + dindIP}
			env = append(env,
				"DOCKER_HOST=tcp://"+dindIP+":2375",
				"RUNWAY_DIND_PORT_PROXY=1",
			)
		} else {
			hostConfig["NetworkMode"] = "container:" + sidecarID
			if dindIP, ipErr := d.inspectContainerIP(ctx, sidecarID, "bridge"); ipErr == nil && strings.TrimSpace(dindIP) != "" {
				env = append(env, "DOCKER_HOST=tcp://"+strings.TrimSpace(dindIP)+":2375")
			} else {
				env = append(env, "DOCKER_HOST=tcp://127.0.0.1:2375")
			}
		}
	} else {
		if runnerDockerHost := strings.TrimSpace(d.opts.RunnerDockerHost); runnerDockerHost != "" {
			env = append(env, "DOCKER_HOST="+runnerDockerHost)
		} else if d.opts.MountDockerSocket {
			sockPath := strings.TrimPrefix(strings.TrimSpace(d.dockerHost), "unix://")
			if sockPath == "" || strings.HasPrefix(sockPath, "http://") || strings.HasPrefix(sockPath, "https://") || strings.HasPrefix(sockPath, "tcp://") {
				sockPath = "/var/run/docker.sock"
			}
			env = append(env, "DOCKER_HOST=unix:///var/run/docker.sock")
			binds = append(binds, sockPath+":/var/run/docker.sock")
			gid := strings.TrimSpace(d.opts.RunnerDockerGID)
			if gid == "" {
				gid = detectUnixSocketGID(sockPath)
			}
			if gid != "" {
				hostConfig["GroupAdd"] = []string{gid}
			}
		}
		if netName := strings.TrimSpace(d.opts.RunnerNetwork); netName != "" {
			hostConfig["NetworkMode"] = netName
		} else if hostDockerMode {
			hostConfig["NetworkMode"] = "host"
		} else if isGVisor {
			hostConfig["NetworkMode"] = "bridge"
		}
		if len(dnsServers) > 0 && hostConfig["NetworkMode"] != "host" {
			hostConfig["Dns"] = dnsServers
		}
	}

	if len(binds) > 0 {
		hostConfig["Binds"] = binds
	}

	payload := map[string]any{
		"Image":      image,
		"Entrypoint": []string{"/bin/sh", "-c"},
		"Cmd":        []string{defaultRunnerCmd},
		"Env":        env,
		"Labels":     managedLabels,
		"HostConfig": hostConfig,
	}

	containerID, err := d.createAndStartContainerWithCacheOpt(ctx, req.RunnerName, image, payload, req.Pool.ImageCacheEnabled)
	if err != nil {
		if pod.sidecarID != "" || pod.networkID != "" || pod.volumeName != "" || pod.toolSlotLease != "" || pod.repoSlotVol != "" || pod.dindSlotVol != "" || pod.buildCacheVol != "" || pod.gitObjVol != "" {
			_ = d.Terminate(context.Background(), formatProviderRef(pod))
		}
		return nil, err
	}
	pod.containerID = containerID

	var bwResult *BandwidthApplyResult
	if effectiveDL > 0 || effectiveUL > 0 {
		appliedRes := BandwidthApplyResult{
			DownloadMbps: effectiveDL,
			UploadMbps:   effectiveUL,
			Method:       "none",
		}
		targets := []string{}
		if pod.sidecarID != "" && !isGVisor {
			// Standard runc DinD shares sidecarID netns via NetworkMode: container:<sidecarID>.
			targets = append(targets, pod.sidecarID)
		} else {
			if pod.sidecarID != "" {
				targets = append(targets, pod.sidecarID)
			}
			targets = append(targets, pod.containerID)
		}
		anyApplied := false
		var lastErr string
		for _, cid := range targets {
			sbKey, sbErr := d.inspectContainerSandboxKey(ctx, cid)
			if sbErr != nil {
				lastErr = sbErr.Error()
				continue
			}
			r := ApplyContainerBandwidthLimit(ctx, sbKey, effectiveDL, effectiveUL)
			if r.Applied {
				anyApplied = true
				appliedRes.Method = r.Method
			} else if r.Error != "" {
				lastErr = r.Error
				if appliedRes.Method == "none" && r.Method != "" {
					appliedRes.Method = r.Method
				}
			}
		}
		appliedRes.Applied = anyApplied
		if !anyApplied && lastErr != "" {
			appliedRes.Error = lastErr
		}
		bwResult = &appliedRes
	}

	effectiveRuntime := sandboxRuntime
	if effectiveRuntime == "" {
		effectiveRuntime = "runc"
	}
	hostInfoMap := map[string]any{
		"provider":            "docker",
		"container_id":        containerID,
		"image":               image,
		"vcpu":                vcpu,
		"memory_mb":           memBytes / (1024 * 1024),
		"sandbox_runtime":     effectiveRuntime,
		"isolated_dind":       pod.sidecarID != "",
		"build_profile":       buildProfile,
		"cache_volume":        cacheVolume,
		"cache_readonly":      req.IsForkPR && cacheVolume != "",
		"repo_cache_volume":   repoCacheVolume,
		"image_cache_enabled": req.Pool.ImageCacheEnabled,
	}
	if bwResult != nil {
		hostInfoMap["bandwidth_limit"] = map[string]any{
			"download_mbps": bwResult.DownloadMbps,
			"upload_mbps":   bwResult.UploadMbps,
			"applied":       bwResult.Applied,
			"method":        bwResult.Method,
			"gvisor_qdisc":  gVisorQdiscRequested,
			"error":         bwResult.Error,
		}
	}
	if len(dnsServers) > 0 {
		hostInfoMap["runner_dns"] = dnsServers
	}
	if pod.sidecarID != "" {
		hostInfoMap["sidecar_id"] = pod.sidecarID
	}
	if pod.networkID != "" {
		hostInfoMap["isolated_network_id"] = pod.networkID
	}
	if s := strings.TrimSpace(d.opts.RunnerDockerHost); s != "" {
		hostInfoMap["runner_docker_host"] = s
	} else if d.opts.MountDockerSocket && pod.sidecarID == "" {
		hostInfoMap["runner_docker_host"] = "unix:///var/run/docker.sock"
	}
	if s := strings.TrimSpace(d.opts.RunnerNetwork); s != "" && pod.networkID == "" {
		hostInfoMap["runner_network"] = s
	}
	hostInfoBytes, _ := json.Marshal(hostInfoMap)
	return &ProvisionResult{
		ProviderRef: formatProviderRef(pod),
		HostInfo:    hostInfoBytes,
	}, nil
}

func (d *DockerProvisioner) resolveDNS(sandboxRuntime string) []string {
	out := make([]string, 0, len(d.opts.RunnerDNS)+2)
	for _, raw := range d.opts.RunnerDNS {
		if s := strings.TrimSpace(raw); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 && strings.EqualFold(sandboxRuntime, "runsc") {
		out = append(out, "1.1.1.1", "8.8.8.8")
	}
	return out
}

func (d *DockerProvisioner) inspectContainerIP(ctx context.Context, containerID, networkName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/containers/%s/json", d.baseURL, url.PathEscape(containerID)), nil)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker inspect container IP: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("docker inspect container IP failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var inspect struct {
		NetworkSettings struct {
			IPAddress string `json:"IPAddress"`
			Networks  map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&inspect); err != nil {
		return "", err
	}
	if networkName != "" {
		if nw, ok := inspect.NetworkSettings.Networks[networkName]; ok && strings.TrimSpace(nw.IPAddress) != "" {
			return strings.TrimSpace(nw.IPAddress), nil
		}
	}
	if ip := strings.TrimSpace(inspect.NetworkSettings.IPAddress); ip != "" {
		return ip, nil
	}
	for _, nw := range inspect.NetworkSettings.Networks {
		if ip := strings.TrimSpace(nw.IPAddress); ip != "" {
			return ip, nil
		}
	}
	return "", fmt.Errorf("docker container %s returned empty IP address", containerID)
}

func (d *DockerProvisioner) inspectContainerSandboxKey(ctx context.Context, containerID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/containers/%s/json", d.baseURL, url.PathEscape(containerID)), nil)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker inspect container sandbox key: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("docker inspect container sandbox key failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var inspect struct {
		NetworkSettings struct {
			SandboxKey string `json:"SandboxKey"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&inspect); err != nil {
		return "", err
	}
	return strings.TrimSpace(inspect.NetworkSettings.SandboxKey), nil
}

// rewriteJITConfigWorkFolder updates only the workFolder field inside the .runner entry of
// GitHub's base64-encoded JIT runner config while leaving credentials untouched.
// On any parse error, the original encodedJIT is returned unchanged without logging secrets.
func rewriteJITConfigWorkFolder(encodedJIT, workDir string) string {
	if encodedJIT == "" || strings.TrimSpace(workDir) == "" {
		return encodedJIT
	}
	rawOuter, err := base64.StdEncoding.DecodeString(encodedJIT)
	if err != nil {
		rawOuter, err = base64.RawStdEncoding.DecodeString(encodedJIT)
		if err != nil {
			return encodedJIT
		}
	}
	var files map[string]string
	if err := json.Unmarshal(rawOuter, &files); err != nil {
		return encodedJIT
	}
	runnerB64, ok := files[".runner"]
	if !ok || runnerB64 == "" {
		return encodedJIT
	}
	rawRunner, err := base64.StdEncoding.DecodeString(runnerB64)
	if err != nil {
		rawRunner, err = base64.RawStdEncoding.DecodeString(runnerB64)
		if err != nil {
			return encodedJIT
		}
	}
	rawRunner = bytes.TrimPrefix(rawRunner, []byte{0xEF, 0xBB, 0xBF})
	var runnerCfg map[string]any
	if err := json.Unmarshal(rawRunner, &runnerCfg); err != nil {
		return encodedJIT
	}
	runnerCfg["workFolder"] = workDir
	newRunner, err := json.Marshal(runnerCfg)
	if err != nil {
		return encodedJIT
	}
	files[".runner"] = base64.StdEncoding.EncodeToString(newRunner)
	newOuter, err := json.Marshal(files)
	if err != nil {
		return encodedJIT
	}
	return base64.StdEncoding.EncodeToString(newOuter)
}

func repoWorkSubdir(repoFullName string) string {
	trimmed := strings.TrimSpace(repoFullName)
	if trimmed == "" {
		return ""
	}
	name := trimmed
	if _, after, ok := strings.Cut(trimmed, "/"); ok && after != "" {
		name = after
	}
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), ".")
	if cleaned == "" {
		return "repo"
	}
	return cleaned
}

func (d *DockerProvisioner) createAndStartContainer(ctx context.Context, name, image string, payload map[string]any) (string, error) {
	return d.createAndStartContainerWithCacheOpt(ctx, name, image, payload, false)
}

func (d *DockerProvisioner) createAndStartContainerWithCacheOpt(ctx context.Context, name, image string, payload map[string]any, imageCacheEnabled bool) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	tryCreate := func(curBody []byte) (string, error) {
		id, cErr := d.createContainer(ctx, name, curBody)
		if cErr != nil && !isImageNotFoundError(cErr) && stripGVisorQdiscAnnotations(payload) {
			if retryBody, mErr := json.Marshal(payload); mErr == nil {
				id, cErr = d.createContainer(ctx, name, retryBody)
			}
		}
		return id, cErr
	}

	containerID, err := tryCreate(body)
	pulledNow := false
	if err != nil && isImageNotFoundError(err) {
		if pullErr := d.pullImage(ctx, image); pullErr != nil {
			return "", pullErr
		}
		pulledNow = true
		body, _ = json.Marshal(payload)
		containerID, err = tryCreate(body)
	}
	if err != nil {
		return "", err
	}
	d.recordAndMaybeRefreshLatest(image, pulledNow, imageCacheEnabled)

	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/containers/%s/start", d.baseURL, url.PathEscape(containerID)), nil)
	if err != nil {
		_ = d.removeContainer(ctx, containerID)
		return "", err
	}
	startResp, err := d.client.Do(startReq)
	if err != nil {
		_ = d.removeContainer(ctx, containerID)
		return "", fmt.Errorf("docker start container: %w", err)
	}
	startRaw, _ := io.ReadAll(io.LimitReader(startResp.Body, 1<<20))
	startResp.Body.Close()
	if startResp.StatusCode < 200 || startResp.StatusCode >= 300 {
		_ = d.removeContainer(ctx, containerID)
		return "", fmt.Errorf("docker start container failed (%d): %s", startResp.StatusCode, strings.TrimSpace(string(startRaw)))
	}
	return containerID, nil
}

type dockerStatusError struct {
	op         string
	statusCode int
	message    string
}

func (e *dockerStatusError) Error() string {
	return fmt.Sprintf("docker %s failed (%d): %s", e.op, e.statusCode, e.message)
}

func isImageNotFoundError(err error) bool {
	var de *dockerStatusError
	return errors.As(err, &de) && de.statusCode == http.StatusNotFound
}

func isDockerForbiddenOrUnsupported(err error) bool {
	var de *dockerStatusError
	return errors.As(err, &de) && (de.statusCode == http.StatusForbidden || de.statusCode == http.StatusNotFound || de.statusCode == http.StatusMethodNotAllowed)
}

func (d *DockerProvisioner) createContainer(ctx context.Context, runnerName string, body []byte) (string, error) {
	createURL := d.baseURL + "/containers/create?name=" + url.QueryEscape(runnerName)
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, createURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	createReq.Header.Set("Content-Type", "application/json")

	createResp, err := d.client.Do(createReq)
	if err != nil {
		return "", fmt.Errorf("docker create container: %w", err)
	}
	defer createResp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(createResp.Body, 1<<20))
	if createResp.StatusCode < 200 || createResp.StatusCode >= 300 {
		return "", &dockerStatusError{
			op:         "create container",
			statusCode: createResp.StatusCode,
			message:    strings.TrimSpace(string(raw)),
		}
	}

	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return "", fmt.Errorf("decode docker create response: %w", err)
	}
	if created.ID == "" {
		return "", fmt.Errorf("docker create container returned empty container Id")
	}
	return created.ID, nil
}

func (d *DockerProvisioner) createNetwork(ctx context.Context, name string, labels map[string]string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"Name":   name,
		"Driver": "bridge",
		"Labels": labels,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/networks/create", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker create network: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &dockerStatusError{
			op:         "create network",
			statusCode: resp.StatusCode,
			message:    strings.TrimSpace(string(raw)),
		}
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode docker network response: %w", err)
	}
	return out.ID, nil
}

func (d *DockerProvisioner) createVolume(ctx context.Context, name string, labels map[string]string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"Name":   name,
		"Labels": labels,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/volumes/create", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker create volume: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &dockerStatusError{
			op:         "create volume",
			statusCode: resp.StatusCode,
			message:    strings.TrimSpace(string(raw)),
		}
	}
	var out struct {
		Name string `json:"Name"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.Name == "" {
		out.Name = name
	}
	return out.Name, nil
}

func (d *DockerProvisioner) pullImage(ctx context.Context, image string) error {
	repo, tag := splitImageRepoTag(image)
	q := url.Values{}
	q.Set("fromImage", repo)
	if tag != "" {
		q.Set("tag", tag)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker pull image %q: %w", image, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("docker pull image %q failed (%d): %s", image, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 16<<20))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var evt struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if json.Unmarshal([]byte(line), &evt) == nil {
			errMsg := evt.Error
			if errMsg == "" {
				errMsg = evt.ErrorDetail.Message
			}
			if errMsg != "" {
				return fmt.Errorf("docker pull image %q: %s", image, errMsg)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("docker pull image %q stream error: %w", image, err)
	}
	return nil
}

func splitImageRepoTag(image string) (repo, tag string) {
	image = strings.TrimSpace(image)
	if strings.Contains(image, "@") {
		return image, ""
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon > lastSlash {
		return image[:lastColon], image[lastColon+1:]
	}
	return image, "latest"
}

func formatProviderRef(pod dockerPodRef) string {
	if pod.sidecarID == "" && pod.networkID == "" && pod.volumeName == "" && pod.dindSlotVol == "" && pod.repoSlotVol == "" && pod.toolSlotLease == "" && pod.buildCacheVol == "" && pod.gitObjVol == "" {
		return pod.containerID
	}
	parts := make([]string, 0, 9)
	if pod.containerID != "" {
		parts = append(parts, "c="+pod.containerID)
	}
	if pod.sidecarID != "" {
		parts = append(parts, "s="+pod.sidecarID)
	}
	if pod.networkID != "" {
		parts = append(parts, "n="+pod.networkID)
	}
	if pod.volumeName != "" {
		parts = append(parts, "v="+pod.volumeName)
	}
	if pod.dindSlotVol != "" {
		parts = append(parts, "d="+pod.dindSlotVol)
	}
	if pod.repoSlotVol != "" {
		parts = append(parts, "r="+pod.repoSlotVol)
	}
	if pod.toolSlotLease != "" {
		parts = append(parts, "t="+pod.toolSlotLease)
	}
	if pod.buildCacheVol != "" {
		parts = append(parts, "b="+pod.buildCacheVol)
	}
	if pod.gitObjVol != "" {
		parts = append(parts, "g="+pod.gitObjVol)
	}
	return "pod:" + strings.Join(parts, ",")
}

func parseProviderRef(raw string) dockerPodRef {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "pod:") {
		return dockerPodRef{containerID: raw}
	}
	var pod dockerPodRef
	for _, item := range strings.Split(strings.TrimPrefix(raw, "pod:"), ",") {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		switch k {
		case "c":
			pod.containerID = v
		case "s":
			pod.sidecarID = v
		case "n":
			pod.networkID = v
		case "v":
			pod.volumeName = v
		case "d":
			pod.dindSlotVol = v
		case "r":
			pod.repoSlotVol = v
		case "t":
			pod.toolSlotLease = v
		case "b":
			pod.buildCacheVol = v
		case "g":
			pod.gitObjVol = v
		}
	}
	return pod
}

func (d *DockerProvisioner) removeContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/containers/%s?force=true&v=1", d.baseURL, url.PathEscape(containerID)), nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusConflict:
		return nil
	default:
		return fmt.Errorf("docker terminate container failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

func (d *DockerProvisioner) removeNetwork(ctx context.Context, networkID string) error {
	if strings.TrimSpace(networkID) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/networks/%s", d.baseURL, url.PathEscape(networkID)), nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusConflict:
		return nil
	default:
		return fmt.Errorf("docker remove network failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

func (d *DockerProvisioner) removeVolume(ctx context.Context, volumeName string) error {
	if strings.TrimSpace(volumeName) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/volumes/%s?force=true", d.baseURL, url.PathEscape(volumeName)), nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusConflict:
		return nil
	default:
		return fmt.Errorf("docker remove volume failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

func (d *DockerProvisioner) volumeExists(ctx context.Context, volumeName string) bool {
	if strings.TrimSpace(volumeName) == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/volumes/%s", d.baseURL, url.PathEscape(volumeName)), nil)
	if err != nil {
		return false
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (d *DockerProvisioner) ensureCacheVolumePermissions(ctx context.Context, image, cacheVolume string) {
	if d.cache == nil || cacheVolume == "" || d.cache.IsVolumeHealed(cacheVolume) {
		return
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	initName := "runway-cache-init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	payload := map[string]any{
		"Image":      image,
		"User":       "0:0",
		"Entrypoint": []string{"/bin/sh", "-c"},
		"Cmd": []string{
			"mkdir -p /runway-cache/gomod /runway-cache/gocache /runway-cache/npm /runway-cache/bun /runway-cache/pip /runway-cache/cargo /runway-cache/ccache /runway-cache/sccache /runway-cache/toolcache && chown -R 1001:1001 /runway-cache && chmod -R u+rwX /runway-cache",
		},
		"HostConfig": map[string]any{
			"AutoRemove":  true,
			"NetworkMode": "none",
			"Binds":       []string{cacheVolume + ":/runway-cache"},
		},
	}
	cid, err := d.createAndStartContainer(initCtx, initName, image, payload)
	if err != nil {
		return
	}
	waitReq, reqErr := http.NewRequestWithContext(initCtx, http.MethodPost, fmt.Sprintf("%s/containers/%s/wait", d.baseURL, url.PathEscape(cid)), nil)
	if reqErr == nil {
		if resp, doErr := d.client.Do(waitReq); doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
	d.cache.MarkVolumeHealed(cacheVolume)
}

func (d *DockerProvisioner) ensureRepoVolumePermissions(ctx context.Context, image, repoVolume string) {
	if d.cache == nil || repoVolume == "" || d.cache.IsVolumeHealed(repoVolume) {
		return
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	initName := "runway-repocache-init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	payload := map[string]any{
		"Image":      image,
		"User":       "0:0",
		"Entrypoint": []string{"/bin/sh", "-c"},
		"Cmd": []string{
			"chown -R 1001:1001 /runway-repo && chmod -R u+rwX /runway-repo",
		},
		"HostConfig": map[string]any{
			"AutoRemove":  true,
			"NetworkMode": "none",
			"Binds":       []string{repoVolume + ":/runway-repo"},
		},
	}
	cid, err := d.createAndStartContainerWithCacheOpt(initCtx, initName, image, payload, true)
	if err != nil {
		return
	}
	waitReq, reqErr := http.NewRequestWithContext(initCtx, http.MethodPost, fmt.Sprintf("%s/containers/%s/wait", d.baseURL, url.PathEscape(cid)), nil)
	if reqErr == nil {
		if resp, doErr := d.client.Do(waitReq); doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
	d.cache.MarkVolumeHealed(repoVolume)
}

// prepareLocalWorkMountpoint ensures required /home/runner/_work subdirectories exist on a local
// Docker volume mountpoint with mode 0777 (and UID/GID 1001:1001 when running as root) without
// recursing into repository contents.
func prepareLocalWorkMountpoint(mountpoint, repoName string) error {
	info, err := os.Stat(mountpoint)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("work volume mountpoint %q is not a directory", mountpoint)
	}
	subDirs := []string{"", "_temp", "_tool", "_actions"}
	if safe := strings.TrimSpace(repoName); safe != "" && !strings.Contains(safe, "/") && !strings.Contains(safe, "\\") && safe != "." && safe != ".." {
		subDirs = append(subDirs, safe)
	}
	isRoot := os.Geteuid() == 0
	for _, sub := range subDirs {
		dirPath := mountpoint
		if sub != "" {
			dirPath = filepath.Join(mountpoint, sub)
			if err := os.MkdirAll(dirPath, 0o777); err != nil {
				return err
			}
		}
		if isRoot {
			if err := os.Chown(dirPath, 1001, 1001); err != nil {
				return err
			}
		}
		if err := os.Chmod(dirPath, 0o777); err != nil {
			return err
		}
	}
	return nil
}

func (d *DockerProvisioner) inspectVolumeMountpoint(ctx context.Context, volumeName string) string {
	if strings.TrimSpace(volumeName) == "" {
		return ""
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(inspectCtx, http.MethodGet, fmt.Sprintf("%s/volumes/%s", d.baseURL, url.PathEscape(volumeName)), nil)
	if err != nil {
		return ""
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return ""
	}
	var vol dockerVolumeDetail
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&vol); err != nil {
		return ""
	}
	return strings.TrimSpace(vol.Mountpoint)
}

// ensureWorkVolumePermissions synchronously prepares the per-job /home/runner/_work volume
// before either the DinD sidecar or runner container starts. It prefers a direct local host
// mountpoint update and falls back to a short-lived init container when remote or non-root.
func (d *DockerProvisioner) ensureWorkVolumePermissions(ctx context.Context, image, workVolume, repoName string) {
	if strings.TrimSpace(workVolume) == "" {
		return
	}
	if mountpoint := d.inspectVolumeMountpoint(ctx, workVolume); mountpoint != "" {
		if err := prepareLocalWorkMountpoint(mountpoint, repoName); err == nil {
			return
		}
	}

	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	dirs := "/work /work/_temp /work/_tool /work/_actions"
	if safe := strings.TrimSpace(repoName); safe != "" && !strings.Contains(safe, "/") && !strings.Contains(safe, "\\") && safe != "." && safe != ".." {
		dirs += " /work/" + safe
	}
	initName := "runway-work-init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	payload := map[string]any{
		"Image":      image,
		"User":       "0:0",
		"Entrypoint": []string{"/bin/sh", "-c"},
		"Cmd": []string{
			fmt.Sprintf("mkdir -p %s && chown 1001:1001 %s && chmod 0777 %s", dirs, dirs, dirs),
		},
		"HostConfig": map[string]any{
			"AutoRemove":  true,
			"NetworkMode": "none",
			"Binds":       []string{workVolume + ":/work"},
		},
	}
	cid, err := d.createAndStartContainerWithCacheOpt(initCtx, initName, image, payload, true)
	if err != nil {
		return
	}
	waitReq, reqErr := http.NewRequestWithContext(initCtx, http.MethodPost, fmt.Sprintf("%s/containers/%s/wait", d.baseURL, url.PathEscape(cid)), nil)
	if reqErr == nil {
		if resp, doErr := d.client.Do(waitReq); doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
}

// buildDinDWorkInitScript prepares the shared /home/runner/_work volume non-recursively on the
// DinD sidecar (running as root) so the non-root runner container (UID 1001) can write to _temp
// and _work even though docker:dind initializes the empty volume root as 0:0 before runner starts.
func buildDinDWorkInitScript(repoName string) string {
	dirs := "/home/runner/_work /home/runner/_work/_temp /home/runner/_work/_tool /home/runner/_work/_actions"
	if safe := strings.TrimSpace(repoName); safe != "" {
		dirs += " /home/runner/_work/" + safe
	}
	return fmt.Sprintf(
		"mkdir -p %s && chown 1001:1001 %s && chmod 0777 %s; if command -v dockerd-entrypoint.sh >/dev/null 2>&1; then exec dockerd-entrypoint.sh \"$@\"; else exec dockerd \"$@\"; fi",
		dirs, dirs, dirs,
	)
}

// prepareHostDirForRunner ensures a host-backed cache directory and its top-level subdirs
// exist with mode 0777 (and UID/GID 1001:1001 when running as root) without recursing into
// existing cached contents.
func prepareHostDirForRunner(dir string, subdirs []string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("empty host cache directory")
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	isRoot := os.Geteuid() == 0
	if isRoot {
		_ = os.Chown(dir, 1001, 1001)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		return err
	}
	for _, sub := range subdirs {
		p := filepath.Join(dir, sub)
		if err := os.MkdirAll(p, 0o777); err != nil {
			return err
		}
		if isRoot {
			_ = os.Chown(p, 1001, 1001)
		}
		_ = os.Chmod(p, 0o777)
	}
	TouchHostMarker(dir)
	return nil
}

func parseSlotVolName(volName, prefix string) (key string, slot int, ok bool) {
	if !strings.HasPrefix(volName, prefix) {
		return "", 0, false
	}
	rest := strings.TrimPrefix(volName, prefix)
	idx := strings.LastIndexByte(rest, '-')
	if idx <= 0 || idx+1 >= len(rest) {
		return "", 0, false
	}
	n, err := strconv.Atoi(rest[idx+1:])
	if err != nil || n < 0 {
		return "", 0, false
	}
	return rest[:idx], n, true
}

func (d *DockerProvisioner) ensureGitObjVolumePermissions(ctx context.Context, image, gitObjVolume string) {
	if d.cache == nil || gitObjVolume == "" || d.cache.IsVolumeHealed(gitObjVolume) {
		return
	}
	if mountpoint := d.inspectVolumeMountpoint(ctx, gitObjVolume); mountpoint != "" {
		if err := prepareHostDirForRunner(mountpoint, []string{"objects/pack", "objects/info"}); err == nil {
			d.cache.MarkVolumeHealed(gitObjVolume)
			return
		}
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	initName := "runway-gitobj-init-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	payload := map[string]any{
		"Image":      image,
		"User":       "0:0",
		"Entrypoint": []string{"/bin/sh", "-c"},
		"Cmd": []string{
			"mkdir -p /gitobj/objects/pack /gitobj/objects/info && chown 1001:1001 /gitobj /gitobj/objects /gitobj/objects/pack /gitobj/objects/info && chmod 0777 /gitobj /gitobj/objects /gitobj/objects/pack /gitobj/objects/info",
		},
		"HostConfig": map[string]any{
			"AutoRemove":  true,
			"NetworkMode": "none",
			"Binds":       []string{gitObjVolume + ":/gitobj"},
		},
	}
	cid, err := d.createAndStartContainerWithCacheOpt(initCtx, initName, image, payload, true)
	if err != nil {
		return
	}
	waitReq, reqErr := http.NewRequestWithContext(initCtx, http.MethodPost, fmt.Sprintf("%s/containers/%s/wait", d.baseURL, url.PathEscape(cid)), nil)
	if reqErr == nil {
		if resp, doErr := d.client.Do(waitReq); doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
	d.cache.MarkVolumeHealed(gitObjVolume)
}

func (d *DockerProvisioner) Terminate(ctx context.Context, providerRef string) error {
	pod := parseProviderRef(providerRef)
	hostCacheRoot := strings.TrimSpace(d.opts.CacheDir)
	hostWorkBase := hostCacheRoot
	if hostWorkBase == "" {
		hostWorkBase = strings.TrimSpace(d.opts.WorkDir)
	}
	isGitObjOnly := strings.HasPrefix(pod.repoSlotVol, "gitobj:")

	// 1. Stop/remove runner and sidecar containers before promoting caches or deleting work dirs.
	var errs []error
	if pod.containerID != "" {
		if err := d.removeContainer(ctx, pod.containerID); err != nil {
			errs = append(errs, err)
		}
	}
	if pod.sidecarID != "" {
		if err := d.removeContainer(ctx, pod.sidecarID); err != nil {
			errs = append(errs, err)
		}
	}

	// 2. Sync packs and promote shared caches while leases are still held and workHostDir still exists.
	if hostCacheRoot != "" {
		if isGitObjOnly && hostWorkBase != "" && strings.HasPrefix(pod.volumeName, "host-work-") {
			repoKey := strings.TrimPrefix(pod.repoSlotVol, "gitobj:")
			workID := strings.TrimPrefix(pod.volumeName, "host-work-")
			if repoKey != "" && workID != "" && !strings.Contains(workID, "/") && !strings.Contains(workID, "..") {
				workHostDir := filepath.Join(hostWorkBase, "work", workID)
				gitObjHostDir := filepath.Join(hostCacheRoot, "git-objects", repoKey+".git")
				if matches, err := filepath.Glob(filepath.Join(workHostDir, "*", "*")); err == nil {
					for _, dir := range matches {
						SyncRepoPacksToSharedStore(dir, gitObjHostDir)
					}
				}
				TouchHostMarker(gitObjHostDir)
			}
		} else if pod.repoSlotVol != "" {
			if repoKey, slotIdx, ok := parseSlotVolName(pod.repoSlotVol, "runway-repo-"); ok {
				repoHostDir := filepath.Join(hostCacheRoot, "repos", repoKey, fmt.Sprintf("slot-%d", slotIdx))
				gitObjHostDir := filepath.Join(hostCacheRoot, "git-objects", repoKey+".git")
				SyncRepoPacksToSharedStore(repoHostDir, gitObjHostDir)
				TouchHostMarker(repoHostDir)
				TouchHostMarker(gitObjHostDir)
			}
		}
		if pod.dindSlotVol != "" {
			if scopeKey, slotIdx, ok := parseSlotVolName(pod.dindSlotVol, "runway-dind-cache-"); ok {
				TouchHostMarker(filepath.Join(hostCacheRoot, "dind", scopeKey, fmt.Sprintf("slot-%d", slotIdx)))
			}
		}
		if pod.toolSlotLease != "" {
			if scopeKey, slotStr, ok := strings.Cut(pod.toolSlotLease, ":"); ok && scopeKey != "" && slotStr != "" &&
				!strings.Contains(scopeKey, "/") && !strings.Contains(scopeKey, "..") &&
				!strings.Contains(slotStr, "/") && !strings.Contains(slotStr, "..") {
				buildHostDir := filepath.Join(hostCacheRoot, "build", scopeKey)
				slotDir := "slot-" + slotStr
				PromoteToolCacheToShared(
					filepath.Join(buildHostDir, "toolcache", slotDir),
					filepath.Join(hostCacheRoot, "shared", "toolcache"),
				)
				PromoteRustupToolchainsToShared(
					filepath.Join(buildHostDir, "rustup", slotDir, "toolchains"),
					filepath.Join(hostCacheRoot, "shared", "rustup", "toolchains"),
				)
				slotGoModDir := filepath.Join(buildHostDir, "gomod", slotDir)
				slotGoCacheDir := filepath.Join(buildHostDir, "gocache", slotDir)
				PromoteGoModMirrorFromSlot(slotGoModDir, filepath.Join(hostCacheRoot, "shared", "gomod-mirror"))
				MakeGoModCacheWritable(slotGoModDir)
				TrimGoBuildCache(slotGoCacheDir, defaultMaxGoBuildCacheBytes, defaultMaxGoBuildCacheAge)
			}
		}
	}

	// 3. Remove network and ephemeral work volume/directory.
	if pod.networkID != "" {
		if err := d.removeNetwork(ctx, pod.networkID); err != nil {
			errs = append(errs, err)
		}
	}
	if pod.volumeName != "" {
		if hostWorkBase != "" && strings.HasPrefix(pod.volumeName, "host-work-") {
			workID := strings.TrimPrefix(pod.volumeName, "host-work-")
			if workID != "" && !strings.Contains(workID, "/") && !strings.Contains(workID, "..") {
				if err := os.RemoveAll(filepath.Join(hostWorkBase, "work", workID)); err != nil {
					errs = append(errs, err)
				}
			}
		} else {
			if err := d.removeVolume(ctx, pod.volumeName); err != nil {
				errs = append(errs, err)
			}
		}
	}

	// 4. Release all slot and ref-counted active leases last.
	if d.cache != nil {
		if pod.dindSlotVol != "" {
			d.cache.ReleaseDinDCacheSlot(pod.dindSlotVol)
		}
		if pod.repoSlotVol != "" && !isGitObjOnly {
			d.cache.ReleaseRepoCacheSlot(pod.repoSlotVol)
		}
		if pod.toolSlotLease != "" {
			d.cache.ReleaseToolCacheSlot(pod.toolSlotLease)
		}
		if pod.volumeName != "" {
			d.cache.ReleaseActiveLease(pod.volumeName)
		}
		if pod.buildCacheVol != "" {
			d.cache.ReleaseActiveLease(pod.buildCacheVol)
		}
		if pod.gitObjVol != "" {
			d.cache.ReleaseActiveLease(pod.gitObjVol)
		}
	}
	return errors.Join(errs...)
}

// FetchLogs retrieves trailing stdout/stderr logs from a runner container and demuxes Docker frames.
func (d *DockerProvisioner) FetchLogs(ctx context.Context, providerRef string, tail int) ([]domain.RunnerLogEntry, error) {
	pod := parseProviderRef(providerRef)
	if pod.containerID == "" {
		return nil, nil
	}
	if tail <= 0 || tail > 2000 {
		tail = 500
	}
	u := fmt.Sprintf("%s/containers/%s/logs?stdout=1&stderr=1&timestamps=1&tail=%s",
		d.baseURL, url.PathEscape(pod.containerID), strconv.Itoa(tail))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("docker logs failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return decodeDockerLogStream(raw), nil
}

// PrewarmImages pulls missing container images in the background to eliminate cold-start pull latency.
func (d *DockerProvisioner) PrewarmImages(ctx context.Context, images []string) {
	seen := make(map[string]struct{}, len(images))
	for _, img := range images {
		img = strings.TrimSpace(img)
		if img == "" {
			continue
		}
		if _, ok := seen[img]; ok {
			continue
		}
		seen[img] = struct{}{}

		_, tag := splitImageRepoTag(img)
		if tag != "latest" {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/images/%s/json", d.baseURL, url.PathEscape(img)), nil)
			if err != nil {
				continue
			}
			resp, err := d.client.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					continue
				}
			}
		}
		if err := d.pullImage(ctx, img); err == nil && tag == "latest" {
			d.pullMu.Lock()
			if d.lastPulled == nil {
				d.lastPulled = make(map[string]time.Time)
			}
			d.lastPulled[img] = time.Now()
			d.pullMu.Unlock()
		}
	}
}

// StreamLogs follows stdout/stderr logs from a running container in real time until the container exits or ctx cancels.
func (d *DockerProvisioner) StreamLogs(ctx context.Context, providerRef string, onEntry func(domain.RunnerLogEntry)) error {
	pod := parseProviderRef(providerRef)
	if pod.containerID == "" || onEntry == nil {
		return nil
	}
	u := fmt.Sprintf("%s/containers/%s/logs?stdout=1&stderr=1&timestamps=1&follow=1&tail=all",
		d.baseURL, url.PathEscape(pod.containerID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	client := d.streamClient
	if client == nil {
		client = d.client
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("docker stream logs failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	br := bufio.NewReaderSize(resp.Body, 64*1024)
	var useRawFallback bool
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if useRawFallback {
			line, readErr := br.ReadString('\n')
			if strings.TrimSpace(line) != "" {
				if entry, ok := parseDockerLogLine("stdout", line); ok {
					onEntry(entry)
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				return readErr
			}
			continue
		}

		hdr, peekErr := br.Peek(8)
		if peekErr != nil {
			if len(hdr) > 0 {
				if entry, ok := parseDockerLogLine("stdout", string(hdr)); ok {
					onEntry(entry)
				}
			}
			if errors.Is(peekErr, io.EOF) {
				return nil
			}
			return peekErr
		}
		streamType := hdr[0]
		if (streamType == 1 || streamType == 2) && hdr[1] == 0 && hdr[2] == 0 && hdr[3] == 0 {
			size := int(hdr[4])<<24 | int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
			if size >= 0 && size <= 4*1024*1024 {
				if _, discErr := br.Discard(8); discErr != nil {
					return discErr
				}
				payload := make([]byte, size)
				if _, fullErr := io.ReadFull(br, payload); fullErr != nil {
					if len(payload) > 0 {
						stream := "stdout"
						if streamType == 2 {
							stream = "stderr"
						}
						for _, e := range splitDockerLogLines(stream, payload) {
							onEntry(e)
						}
					}
					if errors.Is(fullErr, io.EOF) || errors.Is(fullErr, io.ErrUnexpectedEOF) {
						return nil
					}
					return fullErr
				}
				stream := "stdout"
				if streamType == 2 {
					stream = "stderr"
				}
				for _, e := range splitDockerLogLines(stream, payload) {
					onEntry(e)
				}
				continue
			}
		}

		useRawFallback = true
	}
}

func parseDockerLogLine(stream, rawLine string) (domain.RunnerLogEntry, bool) {
	line := strings.TrimRight(rawLine, "\r\n")
	if strings.TrimSpace(line) == "" {
		return domain.RunnerLogEntry{}, false
	}
	ts := time.Now().UTC()
	text := line
	if idx := strings.IndexByte(line, ' '); idx > 0 {
		if parsed, err := time.Parse(time.RFC3339Nano, line[:idx]); err == nil {
			ts = parsed.UTC()
			text = line[idx+1:]
		}
	}
	lvl := "info"
	if stream == "stderr" {
		lvl = "error"
	}
	return domain.RunnerLogEntry{
		Timestamp: ts,
		Stream:    stream,
		Level:     lvl,
		Line:      text,
	}, true
}

func splitDockerLogLines(stream string, chunk []byte) []domain.RunnerLogEntry {
	var out []domain.RunnerLogEntry
	for _, rawLine := range strings.Split(string(chunk), "\n") {
		if entry, ok := parseDockerLogLine(stream, rawLine); ok {
			out = append(out, entry)
		}
	}
	return out
}

func decodeDockerLogStream(raw []byte) []domain.RunnerLogEntry {
	var out []domain.RunnerLogEntry
	appendLines := func(stream string, chunk []byte) {
		out = append(out, splitDockerLogLines(stream, chunk)...)
	}

	// Attempt Docker 8-byte multiplexed frame decoding ([stream,0,0,0,size_be_u32]).
	i := 0
	framed := false
	for i+8 <= len(raw) {
		streamType := raw[i]
		if (streamType == 1 || streamType == 2) && raw[i+1] == 0 && raw[i+2] == 0 && raw[i+3] == 0 {
			size := int(raw[i+4])<<24 | int(raw[i+5])<<16 | int(raw[i+6])<<8 | int(raw[i+7])
			if size >= 0 && i+8+size <= len(raw) {
				framed = true
				stream := "stdout"
				if streamType == 2 {
					stream = "stderr"
				}
				appendLines(stream, raw[i+8:i+8+size])
				i += 8 + size
				continue
			}
		}
		break
	}
	if !framed {
		appendLines("stdout", raw)
	}
	return out
}

func (d *DockerProvisioner) Healthy(ctx context.Context, providerRef string) (bool, error) {
	pod := parseProviderRef(providerRef)
	if pod.containerID == "" {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/containers/%s/json", d.baseURL, url.PathEscape(pod.containerID)), nil)
	if err != nil {
		return false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("docker inspect container failed (%d)", resp.StatusCode)
	}
	var inspect struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inspect); err != nil {
		return false, err
	}
	return inspect.State.Running, nil
}

// recordAndMaybeRefreshLatest tracks when an image was last pulled and triggers
// a non-blocking background pull for :latest images older than latestRefreshInterval.
// When pool-level ImageCacheEnabled is true, third-party :latest images stay cached
// until prune/drain, while defaultRunnerImage still refreshes periodically so tool
// updates propagate automatically.
func (d *DockerProvisioner) recordAndMaybeRefreshLatest(image string, pulledNow, imageCacheEnabled bool) {
	_, tag := splitImageRepoTag(image)
	if tag != "latest" {
		return
	}

	now := time.Now()
	d.pullMu.Lock()
	if d.lastPulled == nil {
		d.lastPulled = make(map[string]time.Time)
	}
	if d.pulling == nil {
		d.pulling = make(map[string]bool)
	}
	if pulledNow {
		d.lastPulled[image] = now
		d.pullMu.Unlock()
		return
	}
	if imageCacheEnabled && !strings.EqualFold(strings.TrimSpace(image), defaultRunnerImage) {
		if _, ok := d.lastPulled[image]; !ok {
			d.lastPulled[image] = now
		}
		d.pullMu.Unlock()
		return
	}
	last, ok := d.lastPulled[image]
	if !ok {
		d.lastPulled[image] = now
		d.pullMu.Unlock()
		return
	}
	if now.Sub(last) < latestRefreshInterval || d.pulling[image] {
		d.pullMu.Unlock()
		return
	}
	d.pulling[image] = true
	d.pullMu.Unlock()

	go func() {
		refreshCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		err := d.pullImage(refreshCtx, image)
		d.pullMu.Lock()
		delete(d.pulling, image)
		if err == nil {
			d.lastPulled[image] = time.Now()
		}
		d.pullMu.Unlock()
	}()
}

// DockerCacheUsage summarizes disk usage across Runway cache volumes, Docker images, and BuildKit cache.
type DockerCacheUsage struct {
	BuildCacheMB       int64 `json:"build_cache_size_mb"`
	RepoCacheMB        int64 `json:"repo_cache_size_mb"`
	DinDCacheMB        int64 `json:"dind_cache_size_mb"`
	DockerImagesMB     int64 `json:"docker_images_mb"`
	DockerBuildCacheMB int64 `json:"docker_build_cache_mb"`
	CacheVolumeCount   int   `json:"cache_volume_count"`
	ImagesCount        int   `json:"docker_images_count"`
	ContainersRunning  int   `json:"docker_containers_running"`
}

// PruneCacheReport summarizes resources reclaimed by a cache prune run.
type PruneCacheReport struct {
	Scope          string `json:"scope"`
	FreedMB        int64  `json:"freed_mb"`
	VolumesRemoved int    `json:"volumes_removed"`
	ImagesRemoved  int    `json:"images_removed"`
}

type dockerSystemDFResponse struct {
	Images []struct {
		Size int64 `json:"Size"`
	} `json:"Images"`
	Containers []struct {
		State string `json:"State"`
	} `json:"Containers"`
	Volumes []struct {
		Name      string `json:"Name"`
		UsageData struct {
			Size     int64 `json:"Size"`
			RefCount int64 `json:"RefCount"`
		} `json:"UsageData"`
	} `json:"Volumes"`
	BuildCache []struct {
		Size  int64 `json:"Size"`
		InUse bool  `json:"InUse"`
	} `json:"BuildCache"`
}

type dockerVolumeDetail struct {
	Name       string `json:"Name"`
	Mountpoint string `json:"Mountpoint"`
	UsageData  struct {
		Size     int64 `json:"Size"`
		RefCount int64 `json:"RefCount"`
	} `json:"UsageData"`
}

func isRunwayManagedVolume(name string) bool {
	return strings.HasPrefix(name, "runway-cache-") ||
		strings.HasPrefix(name, "runway-repo-") ||
		strings.HasPrefix(name, "runway-gitobj-") ||
		strings.HasPrefix(name, "runway-dind-cache-") ||
		strings.HasPrefix(name, "runway-work-")
}

// InspectCacheUsage queries the Docker Engine for Runway volume, image, and build cache usage.
func (d *DockerProvisioner) InspectCacheUsage(ctx context.Context) (DockerCacheUsage, error) {
	var usage DockerCacheUsage
	df, dfErr := d.fetchSystemDF(ctx)

	var detailedVols []dockerVolumeDetail
	needDetails := dfErr != nil
	if dfErr == nil {
		for _, v := range df.Volumes {
			if isRunwayManagedVolume(v.Name) && v.UsageData.Size <= 0 {
				needDetails = true
				break
			}
		}
	}
	var volErr error
	if needDetails {
		detailedVols, volErr = d.listDockerVolumesDetailed(ctx)
		if dfErr != nil && volErr != nil {
			return usage, dfErr
		}
	}

	mountpoints := make(map[string]string, len(detailedVols))
	volSizes := make(map[string]int64, len(detailedVols))
	var volNames []string
	seenVol := make(map[string]struct{}, len(detailedVols))

	if dfErr == nil {
		for _, v := range df.Volumes {
			if v.Name == "" {
				continue
			}
			if _, ok := seenVol[v.Name]; !ok {
				seenVol[v.Name] = struct{}{}
				volNames = append(volNames, v.Name)
			}
			if v.UsageData.Size > 0 {
				volSizes[v.Name] = v.UsageData.Size
			}
		}
	}
	for _, dv := range detailedVols {
		if dv.Name == "" {
			continue
		}
		if _, ok := seenVol[dv.Name]; !ok {
			seenVol[dv.Name] = struct{}{}
			volNames = append(volNames, dv.Name)
		}
		if dv.Mountpoint != "" {
			mountpoints[dv.Name] = dv.Mountpoint
		}
		if volSizes[dv.Name] <= 0 && dv.UsageData.Size > 0 {
			volSizes[dv.Name] = dv.UsageData.Size
		}
	}

	var buildBytes, repoBytes, dindBytes, imgBytes, buildKitBytes int64
	for _, name := range volNames {
		if !isRunwayManagedVolume(name) {
			continue
		}
		sz := volSizes[name]
		if sz <= 0 {
			if mp := mountpoints[name]; mp != "" {
				sz = measureMountpointBytes(ctx, mp)
			}
		}
		if sz < 0 {
			sz = 0
		}
		switch {
		case strings.HasPrefix(name, "runway-cache-"), strings.HasPrefix(name, "runway-work-"):
			buildBytes += sz
			usage.CacheVolumeCount++
		case strings.HasPrefix(name, "runway-repo-"), strings.HasPrefix(name, "runway-gitobj-"):
			repoBytes += sz
			usage.CacheVolumeCount++
		case strings.HasPrefix(name, "runway-dind-cache-"):
			dindBytes += sz
			usage.CacheVolumeCount++
		}
	}

	if hostCacheRoot := strings.TrimSpace(d.opts.CacheDir); hostCacheRoot != "" {
		for _, item := range d.listHostCacheItems(ctx, hostCacheRoot) {
			switch item.kind {
			case "build", "work", "shared_asset":
				buildBytes += item.sizeBytes
				usage.CacheVolumeCount++
			case "repo", "gitobj":
				repoBytes += item.sizeBytes
				usage.CacheVolumeCount++
			case "dind":
				dindBytes += item.sizeBytes
				usage.CacheVolumeCount++
			}
		}
	}

	if dfErr == nil {
		for _, img := range df.Images {
			if img.Size > 0 {
				imgBytes += img.Size
			}
		}
		for _, bc := range df.BuildCache {
			if bc.Size > 0 {
				buildKitBytes += bc.Size
			}
		}
		for _, c := range df.Containers {
			if strings.EqualFold(strings.TrimSpace(c.State), "running") {
				usage.ContainersRunning++
			}
		}
		usage.ImagesCount = len(df.Images)
	}

	usage.BuildCacheMB = buildBytes / (1024 * 1024)
	usage.RepoCacheMB = repoBytes / (1024 * 1024)
	usage.DinDCacheMB = dindBytes / (1024 * 1024)
	usage.DockerImagesMB = imgBytes / (1024 * 1024)
	usage.DockerBuildCacheMB = buildKitBytes / (1024 * 1024)
	return usage, nil
}

// NormalizeCachePruneScope validates and normalizes a requested cache prune scope.
func NormalizeCachePruneScope(scope string) string {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "all":
		return "all"
	case "build_cache", "build-cache":
		return "build_cache"
	case "repo_cache", "repo-cache":
		return "repo_cache"
	case "dind_cache", "dind-cache":
		return "dind_cache"
	case "docker_unused", "docker-unused", "images":
		return "docker_unused"
	default:
		return ""
	}
}

// CacheBudgetOptions controls automatic LRU eviction thresholds across Runway caches.
type CacheBudgetOptions struct {
	MaxBytes         int64
	DiskHighWaterPct float64
	DiskLowWaterPct  float64
}

type cacheItemEntry struct {
	kind      string // build | repo | gitobj | dind | work
	name      string
	hostPath  string
	sizeBytes int64
	lastUsed  time.Time
	leased    bool
}

func (d *DockerProvisioner) isCacheItemLeased(kind, name string) bool {
	if d.cache == nil || name == "" {
		return false
	}
	if d.cache.IsVolumeLeased(name) {
		return true
	}
	if kind == "shared_asset" && d.cache.HasActiveToolSlots() {
		return true
	}
	if kind == "build" {
		if scopeKey := strings.TrimPrefix(name, "runway-cache-"); scopeKey != name && d.cache.HasActiveToolSlotsForScope(scopeKey) {
			return true
		}
	}
	return false
}

type activeDockerState struct {
	verified       bool
	hostMountPaths []string
	volumeNames    map[string]bool
	runnerShortIDs map[string]bool
}

func (d *DockerProvisioner) inspectActiveDockerState(ctx context.Context) activeDockerState {
	state := activeDockerState{
		volumeNames:    make(map[string]bool),
		runnerShortIDs: make(map[string]bool),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/containers/json", nil)
	if err != nil {
		return state
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return state
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return state
	}
	var list []struct {
		State  string            `json:"State"`
		Labels map[string]string `json:"Labels"`
		Mounts []struct {
			Name   string `json:"Name"`
			Source string `json:"Source"`
		} `json:"Mounts"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return state
	}
	state.verified = true
	for _, c := range list {
		st := strings.ToLower(strings.TrimSpace(c.State))
		if st == "exited" || st == "dead" || st == "removing" {
			continue
		}
		for _, m := range c.Mounts {
			if src := strings.TrimSpace(m.Source); src != "" {
				state.hostMountPaths = append(state.hostMountPaths, filepath.Clean(src))
			}
			if name := strings.TrimSpace(m.Name); name != "" {
				state.volumeNames[name] = true
			}
		}
		if rid := strings.TrimSpace(c.Labels["runway.runner_id"]); rid != "" {
			state.runnerShortIDs[rid] = true
			shortID := strings.ReplaceAll(rid, "-", "")
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			if shortID != "" {
				state.runnerShortIDs[shortID] = true
			}
		}
	}
	return state
}

func (s activeDockerState) isItemActive(item cacheItemEntry) bool {
	if !s.verified {
		// Fail-safe: never delete host-backed directories when Docker cannot be queried.
		return item.hostPath != ""
	}
	if item.name != "" && s.volumeNames[item.name] {
		return true
	}
	if item.kind == "work" {
		sid := strings.TrimPrefix(item.name, "host-work-")
		if sid == item.name {
			sid = strings.TrimPrefix(item.name, "runway-work-")
		}
		if sid != "" && sid != item.name && s.runnerShortIDs[sid] {
			return true
		}
	}
	if item.hostPath != "" {
		cleanItem := filepath.Clean(item.hostPath)
		sep := string(filepath.Separator)
		for _, src := range s.hostMountPaths {
			if src == cleanItem || strings.HasPrefix(src, cleanItem+sep) || strings.HasPrefix(cleanItem, src+sep) {
				return true
			}
		}
	}
	return false
}

func (d *DockerProvisioner) listHostCacheItems(ctx context.Context, root string) []cacheItemEntry {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil
	}
	var items []cacheItemEntry
	addFlat := func(sub, kind string, nameFn func(string) string) {
		entries, err := os.ReadDir(filepath.Join(root, sub))
		if err != nil {
			return
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			p := filepath.Join(root, sub, ent.Name())
			name := nameFn(ent.Name())
			items = append(items, cacheItemEntry{
				kind:      kind,
				name:      name,
				hostPath:  p,
				sizeBytes: measureMountpointBytes(ctx, p),
				lastUsed:  HostEntryLastUsed(p),
				leased:    d.isCacheItemLeased(kind, name),
			})
		}
	}
	addSlotted := func(sub, kind string, nameFn func(key string, slot int) string) {
		keys, err := os.ReadDir(filepath.Join(root, sub))
		if err != nil {
			return
		}
		for _, keyEnt := range keys {
			if !keyEnt.IsDir() {
				continue
			}
			keyDir := filepath.Join(root, sub, keyEnt.Name())
			slots, sErr := os.ReadDir(keyDir)
			if sErr != nil {
				continue
			}
			for _, slotEnt := range slots {
				if !slotEnt.IsDir() || !strings.HasPrefix(slotEnt.Name(), "slot-") {
					continue
				}
				slotIdx, convErr := strconv.Atoi(strings.TrimPrefix(slotEnt.Name(), "slot-"))
				if convErr != nil || slotIdx < 0 {
					continue
				}
				p := filepath.Join(keyDir, slotEnt.Name())
				name := nameFn(keyEnt.Name(), slotIdx)
				items = append(items, cacheItemEntry{
					kind:      kind,
					name:      name,
					hostPath:  p,
					sizeBytes: measureMountpointBytes(ctx, p),
					lastUsed:  HostEntryLastUsed(p),
					leased:    d.isCacheItemLeased(kind, name),
				})
			}
		}
	}

	addFlat("build", "build", func(k string) string { return "runway-cache-" + k })
	addFlat("work", "work", func(k string) string { return "host-work-" + k })
	addFlat("git-objects", "gitobj", func(k string) string { return "runway-gitobj-" + strings.TrimSuffix(k, ".git") })
	addSlotted("repos", "repo", func(k string, slot int) string { return fmt.Sprintf("runway-repo-%s-%d", k, slot) })
	addSlotted("dind", "dind", func(k string, slot int) string { return fmt.Sprintf("runway-dind-cache-%s-%d", k, slot) })

	if tools, err := os.ReadDir(filepath.Join(root, "shared", "toolcache")); err == nil {
		for _, toolEnt := range tools {
			if !toolEnt.IsDir() || strings.HasPrefix(toolEnt.Name(), ".") {
				continue
			}
			toolDir := filepath.Join(root, "shared", "toolcache", toolEnt.Name())
			versions, vErr := os.ReadDir(toolDir)
			if vErr != nil {
				continue
			}
			for _, verEnt := range versions {
				if !verEnt.IsDir() || strings.HasPrefix(verEnt.Name(), ".") {
					continue
				}
				p := filepath.Join(toolDir, verEnt.Name())
				name := "shared-toolcache-" + toolEnt.Name() + "-" + verEnt.Name()
				items = append(items, cacheItemEntry{
					kind:      "shared_asset",
					name:      name,
					hostPath:  p,
					sizeBytes: measureMountpointBytes(ctx, p),
					lastUsed:  HostEntryLastUsed(p),
					leased:    d.isCacheItemLeased("shared_asset", name),
				})
			}
		}
	}
	if toolchains, err := os.ReadDir(filepath.Join(root, "shared", "rustup", "toolchains")); err == nil {
		for _, tcEnt := range toolchains {
			if !tcEnt.IsDir() || strings.HasPrefix(tcEnt.Name(), ".") || strings.Contains(tcEnt.Name(), ".runway-tmp-") {
				continue
			}
			p := filepath.Join(root, "shared", "rustup", "toolchains", tcEnt.Name())
			name := "shared-rustup-" + tcEnt.Name()
			items = append(items, cacheItemEntry{
				kind:      "shared_asset",
				name:      name,
				hostPath:  p,
				sizeBytes: measureMountpointBytes(ctx, p),
				lastUsed:  HostEntryLastUsed(p),
				leased:    d.isCacheItemLeased("shared_asset", name),
			})
		}
	}
	if pwEntries, err := os.ReadDir(filepath.Join(root, "shared", "playwright")); err == nil {
		for _, pwEnt := range pwEntries {
			if !pwEnt.IsDir() || strings.HasPrefix(pwEnt.Name(), ".") {
				continue
			}
			p := filepath.Join(root, "shared", "playwright", pwEnt.Name())
			name := "shared-playwright-" + pwEnt.Name()
			items = append(items, cacheItemEntry{
				kind:      "shared_asset",
				name:      name,
				hostPath:  p,
				sizeBytes: measureMountpointBytes(ctx, p),
				lastUsed:  HostEntryLastUsed(p),
				leased:    d.isCacheItemLeased("shared_asset", name),
			})
		}
	}
	if gmEntries, err := os.ReadDir(filepath.Join(root, "shared", "gomod-mirror")); err == nil {
		for _, gmEnt := range gmEntries {
			if !gmEnt.IsDir() || strings.HasPrefix(gmEnt.Name(), ".") {
				continue
			}
			p := filepath.Join(root, "shared", "gomod-mirror", gmEnt.Name())
			name := "shared-gomod-" + gmEnt.Name()
			items = append(items, cacheItemEntry{
				kind:      "shared_asset",
				name:      name,
				hostPath:  p,
				sizeBytes: measureMountpointBytes(ctx, p),
				lastUsed:  HostEntryLastUsed(p),
				leased:    d.isCacheItemLeased("shared_asset", name),
			})
		}
	}
	return items
}

func (d *DockerProvisioner) removeCacheItem(ctx context.Context, item cacheItemEntry) bool {
	if item.leased {
		return false
	}
	if item.hostPath != "" {
		if err := os.RemoveAll(item.hostPath); err != nil {
			return false
		}
		if item.kind == "shared_asset" {
			_ = os.Remove(item.hostPath + ".complete")
		}
		if d.cache != nil {
			d.cache.ForgetVolume(item.name)
		}
		return true
	}
	removed, err := d.tryRemoveVolumeUnforced(ctx, item.name)
	if err != nil || !removed {
		return false
	}
	if d.cache != nil {
		d.cache.ForgetVolume(item.name)
	}
	return true
}

func (d *DockerProvisioner) listManagedDockerCacheItems(ctx context.Context) (items []cacheItemEntry, df *dockerSystemDFResponse) {
	df, dfErr := d.fetchSystemDF(ctx)
	volumeSizes := make(map[string]int64)
	mountpoints := make(map[string]string)
	var volumeNames []string
	seenVol := make(map[string]struct{})
	if dfErr == nil {
		for _, v := range df.Volumes {
			if v.Name == "" {
				continue
			}
			if _, ok := seenVol[v.Name]; !ok {
				seenVol[v.Name] = struct{}{}
				volumeNames = append(volumeNames, v.Name)
			}
			if v.UsageData.Size > 0 {
				volumeSizes[v.Name] = v.UsageData.Size
			}
		}
	}
	if detailed, volErr := d.listDockerVolumesDetailed(ctx); volErr == nil {
		for _, v := range detailed {
			if v.Name == "" {
				continue
			}
			if _, ok := seenVol[v.Name]; !ok {
				seenVol[v.Name] = struct{}{}
				volumeNames = append(volumeNames, v.Name)
			}
			if v.Mountpoint != "" {
				mountpoints[v.Name] = v.Mountpoint
			}
			if volumeSizes[v.Name] <= 0 && v.UsageData.Size > 0 {
				volumeSizes[v.Name] = v.UsageData.Size
			}
		}
	}
	for _, name := range volumeNames {
		var kind string
		switch {
		case strings.HasPrefix(name, "runway-cache-"):
			kind = "build"
		case strings.HasPrefix(name, "runway-work-"):
			kind = "work"
		case strings.HasPrefix(name, "runway-repo-"):
			kind = "repo"
		case strings.HasPrefix(name, "runway-gitobj-"):
			kind = "gitobj"
		case strings.HasPrefix(name, "runway-dind-cache-"):
			kind = "dind"
		default:
			continue
		}
		sz := volumeSizes[name]
		mp := mountpoints[name]
		if sz <= 0 && mp != "" {
			sz = measureMountpointBytes(ctx, mp)
		}
		var lu time.Time
		if d.cache != nil {
			lu = d.cache.LastUsed(name)
		}
		if lu.IsZero() && mp != "" {
			lu = HostEntryLastUsed(mp)
		}
		items = append(items, cacheItemEntry{
			kind:      kind,
			name:      name,
			sizeBytes: sz,
			lastUsed:  lu,
			leased:    d.isCacheItemLeased(kind, name),
		})
	}
	return items, df
}

// ReapOrphanedContainers removes stopped Runway-managed containers and orphaned DinD sidecars
// (>60s old with no running runner sharing their runway.runner_id) so pinned cache volumes can be reclaimed.
func (d *DockerProvisioner) ReapOrphanedContainers(ctx context.Context) int {
	endpoint := d.baseURL + "/containers/json?all=1&filters=" + url.QueryEscape(`{"label":["runway.managed=true"]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0
	}
	var list []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		State   string            `json:"State"`
		Created int64             `json:"Created"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return 0
	}

	isSidecar := func(labels map[string]string, names []string) bool {
		if strings.EqualFold(labels["runway.role"], "sidecar") {
			return true
		}
		for _, n := range names {
			if strings.HasPrefix(n, "/runway-dind-") || strings.HasPrefix(n, "runway-dind-") {
				return true
			}
		}
		return false
	}

	activeRunners := make(map[string]bool)
	for _, c := range list {
		if strings.EqualFold(c.State, "running") && !isSidecar(c.Labels, c.Names) {
			if rid := strings.TrimSpace(c.Labels["runway.runner_id"]); rid != "" {
				activeRunners[rid] = true
			}
		}
	}

	nowSec := time.Now().Unix()
	removed := 0
	for _, c := range list {
		if c.ID == "" {
			continue
		}
		rid := strings.TrimSpace(c.Labels["runway.runner_id"])
		shortID := strings.ReplaceAll(rid, "-", "")
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		if d.cache != nil && shortID != "" && (d.cache.IsActiveLeased("host-work-"+shortID) || d.cache.IsActiveLeased("runway-work-"+shortID)) {
			continue
		}
		if strings.EqualFold(c.State, "created") && (c.Created > 0 && nowSec-c.Created <= 60) {
			continue
		}
		shouldRemove := false
		if !strings.EqualFold(c.State, "running") {
			shouldRemove = true
		} else if isSidecar(c.Labels, c.Names) {
			if !activeRunners[rid] && (c.Created > 0 && nowSec-c.Created > 60) {
				shouldRemove = true
			}
		}
		if shouldRemove {
			if err := d.removeContainer(ctx, c.ID); err == nil {
				removed++
			}
		}
	}
	return removed
}

// PruneCache removes orphaned/stopped Runway containers, dormant build/repo/gitobj/DinD/work caches,
// and unused Docker artifacts for the given scope.
func (d *DockerProvisioner) PruneCache(ctx context.Context, scope string) (PruneCacheReport, error) {
	normScope := NormalizeCachePruneScope(scope)
	if normScope == "" {
		return PruneCacheReport{}, fmt.Errorf("%w: invalid prune cache scope %q", domain.ErrValidation, scope)
	}
	report := PruneCacheReport{Scope: normScope}

	// Reap orphaned DinD sidecars and exited runway containers first so volume refs are released.
	_ = d.ReapOrphanedContainers(ctx)
	activeState := d.inspectActiveDockerState(ctx)
	var freedBytes int64
	_, containerReclaimed := d.pruneStoppedRunwayContainers(ctx)
	freedBytes += containerReclaimed

	dockerItems, _ := d.listManagedDockerCacheItems(ctx)
	allItems := dockerItems
	if hostCacheRoot := strings.TrimSpace(d.opts.CacheDir); hostCacheRoot != "" {
		allItems = append(allItems, d.listHostCacheItems(ctx, hostCacheRoot)...)
	}
	for i := range allItems {
		if activeState.isItemActive(allItems[i]) {
			allItems[i].leased = true
		}
	}

	pruneNamed := normScope == "all" || normScope == "build_cache" || normScope == "repo_cache" || normScope == "dind_cache" || normScope == "docker_unused"
	if pruneNamed {
		for _, item := range allItems {
			switch normScope {
			case "build_cache":
				if item.kind != "build" && item.kind != "work" && item.kind != "shared_asset" {
					continue
				}
			case "repo_cache":
				if item.kind != "repo" && item.kind != "gitobj" {
					continue
				}
			case "dind_cache":
				if item.kind != "dind" {
					continue
				}
			case "docker_unused":
				if item.kind != "work" {
					continue
				}
			}
			if item.leased {
				continue
			}
			if d.removeCacheItem(ctx, item) {
				report.VolumesRemoved++
				freedBytes += item.sizeBytes
			}
		}
	}

	if normScope == "all" || normScope == "docker_unused" {
		imgCount, imgReclaimed := d.pruneDockerImages(ctx)
		report.ImagesRemoved += imgCount
		freedBytes += imgReclaimed

		anonCount, anonReclaimed := d.pruneAnonymousDockerVolumes(ctx)
		report.VolumesRemoved += anonCount
		freedBytes += anonReclaimed

		bcReclaimed := d.pruneDockerBuildCache(ctx)
		freedBytes += bcReclaimed
	}

	report.FreedMB = freedBytes / (1024 * 1024)
	return report, nil
}

// EnforceCacheBudget reaps orphaned containers/work dirs and evicts unleased caches in LRU order
// whenever total cache size exceeds MaxBytes or cache disk usage exceeds DiskHighWaterPct.
func (d *DockerProvisioner) EnforceCacheBudget(ctx context.Context, opts CacheBudgetOptions) (PruneCacheReport, error) {
	report := PruneCacheReport{Scope: "auto_lru"}
	if opts.MaxBytes <= 0 && d.opts.CacheMaxGB > 0 {
		opts.MaxBytes = int64(d.opts.CacheMaxGB) << 30
	}
	if opts.DiskHighWaterPct <= 0 {
		if d.opts.CacheDiskHighWater > 0 {
			opts.DiskHighWaterPct = float64(d.opts.CacheDiskHighWater)
		} else {
			opts.DiskHighWaterPct = 80
		}
	}
	if opts.DiskLowWaterPct <= 0 {
		opts.DiskLowWaterPct = opts.DiskHighWaterPct - 10
		if opts.DiskLowWaterPct < 50 {
			opts.DiskLowWaterPct = 50
		}
	}

	_ = d.ReapOrphanedContainers(ctx)
	activeState := d.inspectActiveDockerState(ctx)
	var freedBytes int64
	_, containerReclaimed := d.pruneStoppedRunwayContainers(ctx)
	freedBytes += containerReclaimed

	dockerItems, _ := d.listManagedDockerCacheItems(ctx)
	allItems := dockerItems
	hostCacheRoot := strings.TrimSpace(d.opts.CacheDir)
	if hostCacheRoot != "" {
		allItems = append(allItems, d.listHostCacheItems(ctx, hostCacheRoot)...)
	}
	for i := range allItems {
		if activeState.isItemActive(allItems[i]) {
			allItems[i].leased = true
		}
	}

	// Always evict orphaned unleased work directories/volumes older than 5 minutes.
	staleWorkCutoff := time.Now().UTC().Add(-5 * time.Minute)
	var totalBytes int64
	var remaining []cacheItemEntry
	for _, item := range allItems {
		if item.kind == "work" && !item.leased && (item.lastUsed.IsZero() || item.lastUsed.Before(staleWorkCutoff)) {
			if d.removeCacheItem(ctx, item) {
				report.VolumesRemoved++
				freedBytes += item.sizeBytes
				continue
			}
		}
		totalBytes += item.sizeBytes
		remaining = append(remaining, item)
	}

	diskTarget := hostCacheRoot
	if diskTarget == "" {
		diskTarget = "/var/lib/docker"
	}
	diskUsed, diskTotal, diskPct, diskOK := statDiskUsage(diskTarget)

	overSize := opts.MaxBytes > 0 && totalBytes > opts.MaxBytes
	overDisk := opts.DiskHighWaterPct > 0 && diskOK && diskPct >= opts.DiskHighWaterPct
	if !overSize && !overDisk {
		report.FreedMB = freedBytes / (1024 * 1024)
		return report, nil
	}

	var bytesToFree int64
	if overSize {
		targetBytes := opts.MaxBytes * 80 / 100
		if need := totalBytes - targetBytes; need > bytesToFree {
			bytesToFree = need
		}
	}
	if overDisk && diskTotal > 0 {
		lowBytes := uint64(float64(diskTotal) * (opts.DiskLowWaterPct / 100.0))
		if diskUsed > lowBytes {
			if need := int64(diskUsed - lowBytes); need > bytesToFree {
				bytesToFree = need
			}
		}
	}

	var reclaimedForBudget int64
	// 1. Reclaim BuildKit cache & anonymous Docker volumes first.
	bcReclaimed := d.pruneDockerBuildCache(ctx)
	reclaimedForBudget += bcReclaimed
	freedBytes += bcReclaimed
	anonCount, anonReclaimed := d.pruneAnonymousDockerVolumes(ctx)
	report.VolumesRemoved += anonCount
	reclaimedForBudget += anonReclaimed
	freedBytes += anonReclaimed

	// 2-5. Evict unleased caches by priority tier, oldest lastUsed first (LRU).
	for _, kind := range []string{"dind", "repo", "build", "shared_asset", "gitobj"} {
		if reclaimedForBudget >= bytesToFree {
			break
		}
		var tier []cacheItemEntry
		for _, item := range remaining {
			if item.kind == kind && !item.leased {
				tier = append(tier, item)
			}
		}
		sort.Slice(tier, func(i, j int) bool {
			return tier[i].lastUsed.Before(tier[j].lastUsed)
		})
		for _, item := range tier {
			if reclaimedForBudget >= bytesToFree {
				break
			}
			if d.removeCacheItem(ctx, item) {
				report.VolumesRemoved++
				reclaimedForBudget += item.sizeBytes
				freedBytes += item.sizeBytes
			}
		}
	}

	// 6. Evict unused Docker images only if disk pressure remains above high-water mark.
	if overDisk && reclaimedForBudget < bytesToFree {
		imgCount, imgReclaimed := d.pruneDockerImages(ctx)
		report.ImagesRemoved += imgCount
		freedBytes += imgReclaimed
	}

	report.FreedMB = freedBytes / (1024 * 1024)
	return report, nil
}

func (d *DockerProvisioner) fetchSystemDF(ctx context.Context) (*dockerSystemDFResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/system/df", nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("docker system df failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out dockerSystemDFResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (d *DockerProvisioner) listDockerVolumes(ctx context.Context) ([]string, error) {
	details, err := d.listDockerVolumesDetailed(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(details))
	for _, v := range details {
		if v.Name != "" {
			names = append(names, v.Name)
		}
	}
	return names, nil
}

func (d *DockerProvisioner) listDockerVolumesDetailed(ctx context.Context) ([]dockerVolumeDetail, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/volumes", nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker list volumes failed (%d)", resp.StatusCode)
	}
	var out struct {
		Volumes []dockerVolumeDetail `json:"Volumes"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Volumes, nil
}

func measureMountpointBytes(ctx context.Context, mountpoint string) int64 {
	mp := strings.TrimSpace(mountpoint)
	if mp == "" {
		return 0
	}
	info, err := os.Stat(mp)
	if err != nil || !info.IsDir() {
		return 0
	}
	if duPath, lookErr := exec.LookPath("du"); lookErr == nil {
		duCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, duErr := exec.CommandContext(duCtx, duPath, "-sk", mp).Output()
		cancel()
		if duErr == nil {
			fields := strings.Fields(string(out))
			if len(fields) > 0 {
				if kb, parseErr := strconv.ParseInt(fields[0], 10, 64); parseErr == nil && kb > 0 {
					return kb * 1024
				}
			}
		}
	}
	var total int64
	_ = filepath.WalkDir(mp, func(_ string, entry os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if fi, fErr := entry.Info(); fErr == nil && fi.Size() > 0 {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (d *DockerProvisioner) tryRemoveVolumeUnforced(ctx context.Context, volumeName string) (bool, error) {
	if strings.TrimSpace(volumeName) == "" {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/volumes/%s", d.baseURL, url.PathEscape(volumeName)), nil)
	if err != nil {
		return false, err
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return true, nil
	case http.StatusNotFound, http.StatusConflict:
		// Volume in use by a running job (409) or already removed (404): skip safely.
		return false, nil
	default:
		return false, fmt.Errorf("docker remove volume failed (%d)", resp.StatusCode)
	}
}

func (d *DockerProvisioner) pruneStoppedRunwayContainers(ctx context.Context) (deletedCount int, reclaimed int64) {
	endpoint := d.baseURL + "/containers/prune?filters=" + url.QueryEscape(`{"label":{"runway.managed=true":true}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return 0, 0
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, 0
	}
	var out struct {
		ContainersDeleted []string `json:"ContainersDeleted"`
		SpaceReclaimed    int64    `json:"SpaceReclaimed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return 0, 0
	}
	return len(out.ContainersDeleted), out.SpaceReclaimed
}

func (d *DockerProvisioner) pruneAnonymousDockerVolumes(ctx context.Context) (deletedCount int, reclaimed int64) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/volumes/prune", nil)
	if err != nil {
		return 0, 0
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, 0
	}
	var out struct {
		VolumesDeleted []string `json:"VolumesDeleted"`
		SpaceReclaimed int64    `json:"SpaceReclaimed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return 0, 0
	}
	return len(out.VolumesDeleted), out.SpaceReclaimed
}

func (d *DockerProvisioner) pruneDockerImages(ctx context.Context) (deletedCount int, reclaimed int64) {
	endpoint := d.baseURL + "/images/prune?filters=" + url.QueryEscape(`{"dangling":{"false":true}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return 0, 0
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, 0
	}
	var out struct {
		ImagesDeleted  []json.RawMessage `json:"ImagesDeleted"`
		SpaceReclaimed int64             `json:"SpaceReclaimed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return 0, 0
	}
	return len(out.ImagesDeleted), out.SpaceReclaimed
}

func (d *DockerProvisioner) pruneDockerBuildCache(ctx context.Context) int64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/build/prune?all=true", nil)
	if err != nil {
		return 0
	}
	resp, err := d.pullClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0
	}
	var out struct {
		SpaceReclaimed int64 `json:"SpaceReclaimed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return 0
	}
	return out.SpaceReclaimed
}
