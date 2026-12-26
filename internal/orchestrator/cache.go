package orchestrator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CacheManager manages scoped persistent build caches, exclusive per-job toolcache slots,
// exclusive per-repo workspace cache slots, and concurrency-safe DinD layer cache slot leases.
type CacheManager struct {
	mu           sync.Mutex
	dindSlots    map[string]map[int]bool
	dindVolIndex map[string]struct {
		scopeKey string
		slot     int
	}
	repoSlots     map[string]map[int]bool
	repoVolIndex  map[string]struct {
		repoKey string
		slot    int
	}
	toolSlots     map[string]map[int]bool
	toolSlotIndex map[string]struct {
		scopeKey string
		slot     int
	}
	knownVolumes  map[string]bool
	healedVolumes map[string]bool
	activeLeases  map[string]int
	lastUsed      map[string]time.Time

	hits   atomic.Int64
	misses atomic.Int64
}

func NewCacheManager() *CacheManager {
	return &CacheManager{
		dindSlots: make(map[string]map[int]bool),
		dindVolIndex: make(map[string]struct {
			scopeKey string
			slot     int
		}),
		repoSlots: make(map[string]map[int]bool),
		repoVolIndex: make(map[string]struct {
			repoKey string
			slot    int
		}),
		toolSlots: make(map[string]map[int]bool),
		toolSlotIndex: make(map[string]struct {
			scopeKey string
			slot     int
		}),
		knownVolumes:  make(map[string]bool),
		healedVolumes: make(map[string]bool),
		activeLeases:  make(map[string]int),
		lastUsed:      make(map[string]time.Time),
	}
}

// ScopeKey derives a deterministic 12-char key for either repo-isolated or pool-wide caching.
func (c *CacheManager) ScopeKey(poolSlug, repoFullName, cacheScope string) string {
	scope := strings.ToLower(strings.TrimSpace(cacheScope))
	if scope == "" {
		scope = "repo"
	}
	var seed string
	switch scope {
	case "none":
		return ""
	case "pool":
		seed = "pool:" + strings.ToLower(strings.TrimSpace(poolSlug))
	default:
		repo := strings.ToLower(strings.TrimSpace(repoFullName))
		if repo == "" {
			seed = "pool:" + strings.ToLower(strings.TrimSpace(poolSlug))
		} else {
			seed = "repo:" + repo
		}
	}
	sum := sha256.Sum256([]byte(seed))
	return string(scope[0]) + "-" + hex.EncodeToString(sum[:6])
}

func (c *CacheManager) BuildCacheVolumeName(scopeKey string) string {
	return "runway-cache-" + scopeKey
}

func (c *CacheManager) GitObjectsVolumeName(repoKey string) string {
	return "runway-gitobj-" + repoKey
}

// TouchVolume records the current UTC time as the last-used timestamp for a cache entry.
func (c *CacheManager) TouchVolume(volName string) {
	if volName == "" {
		return
	}
	c.mu.Lock()
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
	c.mu.Unlock()
}

// LastUsed returns the recorded last-used timestamp for a cache entry, or zero if unknown.
func (c *CacheManager) LastUsed(volName string) time.Time {
	if volName == "" {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastUsed[volName]
}

// TrackVolumeHitMiss records whether a cache volume was already provisioned on this host.
func (c *CacheManager) TrackVolumeHitMiss(volName string, existed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existed || c.knownVolumes[volName] {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
	c.knownVolumes[volName] = true
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
}

func (c *CacheManager) IsVolumeHealed(volName string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.healedVolumes[volName]
}

func (c *CacheManager) MarkVolumeHealed(volName string) {
	if volName == "" {
		return
	}
	c.mu.Lock()
	c.healedVolumes[volName] = true
	c.mu.Unlock()
}

func (c *CacheManager) RecordHit()  { c.hits.Add(1) }
func (c *CacheManager) RecordMiss() { c.misses.Add(1) }

func (c *CacheManager) Stats() (hits, misses int64) {
	return c.hits.Load(), c.misses.Load()
}

// AcquireToolCacheSlot leases an exclusive toolcache subdirectory slot per cache scope
// so concurrent runner jobs never corrupt or race on @actions/tool-cache extractions.
func (c *CacheManager) AcquireToolCacheSlot(scopeKey string) (leaseKey, relDir string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	used := c.toolSlots[scopeKey]
	if used == nil {
		used = make(map[int]bool)
		c.toolSlots[scopeKey] = used
	}
	slot := 0
	for used[slot] {
		slot++
	}
	used[slot] = true
	leaseKey = fmt.Sprintf("%s:%d", scopeKey, slot)
	relDir = fmt.Sprintf("slot-%d", slot)
	c.toolSlotIndex[leaseKey] = struct {
		scopeKey string
		slot     int
	}{scopeKey: scopeKey, slot: slot}
	return leaseKey, relDir
}

// ReleaseToolCacheSlot releases the concurrency lease on a toolcache slot.
func (c *CacheManager) ReleaseToolCacheSlot(leaseKey string) {
	if leaseKey == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	info, ok := c.toolSlotIndex[leaseKey]
	if !ok {
		return
	}
	if used := c.toolSlots[info.scopeKey]; used != nil {
		delete(used, info.slot)
	}
	delete(c.toolSlotIndex, leaseKey)
}

// AcquireDinDCacheSlot leases the lowest available slot index for a DinD /var/lib/docker volume
// so concurrent builds never share the same overlay2/containerd store simultaneously.
func (c *CacheManager) AcquireDinDCacheSlot(scopeKey string) (volName string, slot int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	used := c.dindSlots[scopeKey]
	if used == nil {
		used = make(map[int]bool)
		c.dindSlots[scopeKey] = used
	}
	slot = 0
	for used[slot] {
		slot++
	}
	used[slot] = true
	volName = fmt.Sprintf("runway-dind-cache-%s-%d", scopeKey, slot)
	c.dindVolIndex[volName] = struct {
		scopeKey string
		slot     int
	}{scopeKey: scopeKey, slot: slot}
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
	return volName, slot
}

// ReleaseDinDCacheSlot releases the concurrency lease on a DinD layer cache volume without deleting it.
func (c *CacheManager) ReleaseDinDCacheSlot(volName string) {
	if volName == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
	info, ok := c.dindVolIndex[volName]
	if !ok {
		return
	}
	if used := c.dindSlots[info.scopeKey]; used != nil {
		delete(used, info.slot)
	}
	delete(c.dindVolIndex, volName)
}

// RepoScopeKey returns a deterministic 12-hex key scoped strictly per repository owner/name.
func (c *CacheManager) RepoScopeKey(repoFullName string) string {
	repo := strings.ToLower(strings.TrimSpace(repoFullName))
	if repo == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("repows:" + repo))
	return "r-" + hex.EncodeToString(sum[:6])
}

// AcquireRepoCacheSlot leases the lowest available exclusive repo workspace slot volume so
// concurrent jobs for the same repository never share .git/index or working tree state.
func (c *CacheManager) AcquireRepoCacheSlot(repoKey string) (volName string, slot int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	used := c.repoSlots[repoKey]
	if used == nil {
		used = make(map[int]bool)
		c.repoSlots[repoKey] = used
	}
	slot = 0
	for used[slot] {
		slot++
	}
	used[slot] = true
	volName = fmt.Sprintf("runway-repo-%s-%d", repoKey, slot)
	c.repoVolIndex[volName] = struct {
		repoKey string
		slot    int
	}{repoKey: repoKey, slot: slot}
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
	return volName, slot
}

// ReleaseRepoCacheSlot releases the concurrency lease on a repo cache volume without deleting it.
func (c *CacheManager) ReleaseRepoCacheSlot(volName string) {
	if volName == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastUsed == nil {
		c.lastUsed = make(map[string]time.Time)
	}
	c.lastUsed[volName] = time.Now().UTC()
	info, ok := c.repoVolIndex[volName]
	if !ok {
		return
	}
	if used := c.repoSlots[info.repoKey]; used != nil {
		delete(used, info.slot)
	}
	delete(c.repoVolIndex, volName)
}

// AcquireActiveLease increments the in-memory ref-count lease for a work dir or shared cache key.
func (c *CacheManager) AcquireActiveLease(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	if c.activeLeases == nil {
		c.activeLeases = make(map[string]int)
	}
	c.activeLeases[key]++
	c.mu.Unlock()
}

// ReleaseActiveLease decrements the in-memory ref-count lease for a work dir or shared cache key.
func (c *CacheManager) ReleaseActiveLease(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	if c.activeLeases != nil {
		if n := c.activeLeases[key] - 1; n <= 0 {
			delete(c.activeLeases, key)
		} else {
			c.activeLeases[key] = n
		}
	}
	c.mu.Unlock()
}

// IsActiveLeased returns true when a work dir or cache key holds an active ref-count lease.
func (c *CacheManager) IsActiveLeased(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeLeases[key] > 0
}

// HasActiveToolSlots returns true when any job currently holds a toolcache slot lease.
func (c *CacheManager) HasActiveToolSlots() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.toolSlotIndex) > 0
}

// HasActiveToolSlotsForScope returns true when any job holds a toolcache slot lease for scopeKey.
func (c *CacheManager) HasActiveToolSlotsForScope(scopeKey string) bool {
	if scopeKey == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.toolSlots[scopeKey]) > 0
}

// HasActiveRepoSlotsForKey returns true when any job holds a repo cache slot lease for repoKey.
func (c *CacheManager) HasActiveRepoSlotsForKey(repoKey string) bool {
	if repoKey == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.repoSlots[repoKey]) > 0
}

// IsVolumeLeased returns true when a DinD, repo, work, build, or gitobj cache entry is currently leased by an active job.
func (c *CacheManager) IsVolumeLeased(volName string) bool {
	if volName == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeLeases[volName] > 0 {
		return true
	}
	if _, ok := c.dindVolIndex[volName]; ok {
		return true
	}
	_, ok := c.repoVolIndex[volName]
	return ok
}

// PrepareCachedGitDir cleans stale Git locks/credentials/hooks and validates repo health in dir.
// If the existing .git directory is corrupted, only contents of dir are removed cleanly.
func PrepareCachedGitDir(dir string) {
	gitDir := filepath.Join(dir, ".git")
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		return
	}
	_ = filepath.WalkDir(gitDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			_ = os.Remove(path)
		}
		return nil
	})
	for _, cfgKey := range []string{"http.https://github.com/.extraheader", "credential.helper", "core.hooksPath"} {
		_ = exec.Command("git", "-C", dir, "config", "--unset-all", cfgKey).Run()
	}
	hooksDir := filepath.Join(gitDir, "hooks")
	if entries, hErr := os.ReadDir(hooksDir); hErr == nil {
		for _, ent := range entries {
			if !ent.IsDir() && !strings.HasSuffix(ent.Name(), ".sample") {
				_ = os.Remove(filepath.Join(hooksDir, ent.Name()))
			}
		}
	}
	if err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run(); err != nil {
		if entries, rErr := os.ReadDir(dir); rErr == nil {
			for _, ent := range entries {
				_ = os.RemoveAll(filepath.Join(dir, ent.Name()))
			}
		}
	}
}

// SyncRepoPacksToSharedStore zero-copy hardlinks Git pack/idx files from a repo slot workspace
// into the shared per-repository object store so concurrent slots share immutable objects without
// duplicating disk usage or copying credentials/config.
func SyncRepoPacksToSharedStore(repoWorkDir, sharedObjDir string) {
	if strings.TrimSpace(repoWorkDir) == "" || strings.TrimSpace(sharedObjDir) == "" {
		return
	}
	srcPackDir := filepath.Join(repoWorkDir, ".git", "objects", "pack")
	entries, err := os.ReadDir(srcPackDir)
	if err != nil {
		return
	}
	dstPackDir := filepath.Join(sharedObjDir, "objects", "pack")
	dstInfoDir := filepath.Join(sharedObjDir, "objects", "info")
	_ = os.MkdirAll(dstPackDir, 0o777)
	_ = os.MkdirAll(dstInfoDir, 0o777)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".pack") && !strings.HasSuffix(name, ".idx") {
			continue
		}
		src := filepath.Join(srcPackDir, name)
		dst := filepath.Join(dstPackDir, name)
		if err := os.Link(src, dst); err != nil && !os.IsExist(err) {
			continue
		}
	}
}

const hostLastUsedMarker = ".runway-last-used"

// TouchHostMarker updates the LRU timestamp marker inside a host cache directory.
func TouchHostMarker(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	now := time.Now().UTC()
	marker := filepath.Join(dir, hostLastUsedMarker)
	if _, err := os.Stat(marker); err != nil {
		if f, cErr := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o666); cErr == nil {
			_ = f.Close()
		}
	}
	_ = os.Chtimes(marker, now, now)
	_ = os.Chtimes(dir, now, now)
}

// HostEntryLastUsed returns the best available LRU timestamp for a host cache directory.
func HostEntryLastUsed(dir string) time.Time {
	if strings.TrimSpace(dir) == "" {
		return time.Time{}
	}
	if info, err := os.Stat(filepath.Join(dir, hostLastUsedMarker)); err == nil {
		return info.ModTime().UTC()
	}
	if info, err := os.Stat(dir); err == nil {
		return info.ModTime().UTC()
	}
	return time.Time{}
}

// ForgetVolume removes cached host presence and permission healing state when a volume is deleted.
func (c *CacheManager) ForgetVolume(volName string) {
	if volName == "" {
		return
	}
	c.mu.Lock()
	delete(c.knownVolumes, volName)
	delete(c.healedVolumes, volName)
	delete(c.lastUsed, volName)
	c.mu.Unlock()
}

// CacheEnvVars returns build-tool cache and parallelism environment variables.
func CacheEnvVars(cacheRoot, buildProfile string, vcpu int) []string {
	root := strings.TrimRight(strings.TrimSpace(cacheRoot), "/")
	if root == "" {
		return nil
	}
	return CacheEnvVarsWithToolCache(root, root+"/toolcache", buildProfile, vcpu)
}

// CacheEnvVarsWithToolCache returns build-tool cache variables with an explicit toolcache path.
func CacheEnvVarsWithToolCache(cacheRoot, toolCacheDir, buildProfile string, vcpu int) []string {
	root := strings.TrimRight(strings.TrimSpace(cacheRoot), "/")
	if root == "" {
		return nil
	}
	toolDir := strings.TrimRight(strings.TrimSpace(toolCacheDir), "/")
	if toolDir == "" {
		toolDir = root + "/toolcache"
	}
	if vcpu <= 0 {
		vcpu = 2
	}
	envs := []string{
		"RUNWAY_CACHE_DIR=" + root,
		"GOMODCACHE=" + root + "/gomod",
		"GOCACHE=" + root + "/gocache",
		"NPM_CONFIG_CACHE=" + root + "/npm",
		"BUN_INSTALL_CACHE_DIR=" + root + "/bun",
		"PIP_CACHE_DIR=" + root + "/pip",
		"CARGO_HOME=" + root + "/cargo",
		"CCACHE_DIR=" + root + "/ccache",
		"SCCACHE_DIR=" + root + "/sccache",
		"RUNNER_TOOL_CACHE=" + toolDir,
		"AGENT_TOOLSDIRECTORY=" + toolDir,
		fmt.Sprintf("ZSTD_NBTHREADS=%d", vcpu),
	}
	return appendBuildProfileEnv(envs, buildProfile, vcpu)
}

// CacheEnvVarsForSlot returns build-tool cache variables where mutation-sensitive caches
// (gomod, gocache, npm, pip, toolcache) are isolated into exclusive per-job slot directories,
// while lock/atomic-safe caches (bun, cargo, ccache, sccache) remain shared across the scope.
func CacheEnvVarsForSlot(cacheRoot, slotDir, buildProfile string, vcpu int) []string {
	root := strings.TrimRight(strings.TrimSpace(cacheRoot), "/")
	if root == "" {
		return nil
	}
	slot := strings.Trim(strings.TrimSpace(slotDir), "/")
	if slot == "" {
		return CacheEnvVarsWithToolCache(root, root+"/toolcache", buildProfile, vcpu)
	}
	if vcpu <= 0 {
		vcpu = 2
	}
	toolDir := root + "/toolcache/" + slot
	envs := []string{
		"RUNWAY_CACHE_DIR=" + root,
		"GOMODCACHE=" + root + "/gomod/" + slot,
		"GOCACHE=" + root + "/gocache/" + slot,
		"NPM_CONFIG_CACHE=" + root + "/npm/" + slot,
		"BUN_INSTALL_CACHE_DIR=" + root + "/bun",
		"PIP_CACHE_DIR=" + root + "/pip/" + slot,
		"CARGO_HOME=" + root + "/cargo",
		"CCACHE_DIR=" + root + "/ccache",
		"SCCACHE_DIR=" + root + "/sccache",
		"RUNNER_TOOL_CACHE=" + toolDir,
		"AGENT_TOOLSDIRECTORY=" + toolDir,
		fmt.Sprintf("ZSTD_NBTHREADS=%d", vcpu),
	}
	return appendBuildProfileEnv(envs, buildProfile, vcpu)
}

func appendBuildProfileEnv(envs []string, buildProfile string, vcpu int) []string {
	profile := strings.ToLower(strings.TrimSpace(buildProfile))
	if profile == "fast" || profile == "ultra" {
		envs = append(envs,
			"DOCKER_BUILDKIT=1",
			"COMPOSE_DOCKER_CLI_BUILD=1",
			"BUILDX_NO_DEFAULT_ATTESTATIONS=1",
			fmt.Sprintf("MAKEFLAGS=-j%d", vcpu),
			fmt.Sprintf("GOMAXPROCS=%d", vcpu),
			fmt.Sprintf("CARGO_BUILD_JOBS=%d", vcpu),
		)
	}
	return envs
}
