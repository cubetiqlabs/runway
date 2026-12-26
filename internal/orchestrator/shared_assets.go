package orchestrator

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxGoBuildCacheBytes int64 = 1536 << 20 // 1.5 GiB per slot; trims down to 1 GiB
	defaultMaxGoBuildCacheAge         = 48 * time.Hour
)

var sharedAssetSwapMu sync.Mutex

// SeedToolCacheFromShared zero-copy hardlinks completed @actions/tool-cache entries
// (<tool>/<version>/<arch> with sibling <arch>.complete) from sharedToolDir into slotToolDir.
// Returns the number of newly seeded version/arch entries.
func SeedToolCacheFromShared(sharedToolDir, slotToolDir string) int {
	return syncToolCache(sharedToolDir, slotToolDir, true)
}

// PromoteToolCacheToShared atomically promotes newly installed, completed @actions/tool-cache
// entries (<tool>/<version>/<arch> with sibling <arch>.complete) from slotToolDir into sharedToolDir.
// Returns the number of newly promoted version/arch entries.
func PromoteToolCacheToShared(slotToolDir, sharedToolDir string) int {
	return syncToolCache(slotToolDir, sharedToolDir, false)
}

func syncToolCache(srcRoot, dstRoot string, touchSrc bool) int {
	srcRoot = strings.TrimSpace(srcRoot)
	dstRoot = strings.TrimSpace(dstRoot)
	if srcRoot == "" || dstRoot == "" {
		return 0
	}
	tools, err := os.ReadDir(srcRoot)
	if err != nil {
		return 0
	}
	synced := 0
	for _, toolEnt := range tools {
		if !toolEnt.IsDir() || strings.HasPrefix(toolEnt.Name(), ".") {
			continue
		}
		toolName := toolEnt.Name()
		versions, vErr := os.ReadDir(filepath.Join(srcRoot, toolName))
		if vErr != nil {
			continue
		}
		for _, verEnt := range versions {
			if !verEnt.IsDir() || strings.HasPrefix(verEnt.Name(), ".") {
				continue
			}
			verName := verEnt.Name()
			srcVerDir := filepath.Join(srcRoot, toolName, verName)
			archs, aErr := os.ReadDir(srcVerDir)
			if aErr != nil {
				continue
			}
			for _, archEnt := range archs {
				if !archEnt.IsDir() || strings.HasPrefix(archEnt.Name(), ".") || strings.Contains(archEnt.Name(), ".runway-tmp-") {
					continue
				}
				archName := archEnt.Name()
				srcArch := filepath.Join(srcVerDir, archName)
				srcComplete := srcArch + ".complete"
				completeBytes, cErr := os.ReadFile(srcComplete)
				if cErr != nil {
					continue
				}
				dstVerDir := filepath.Join(dstRoot, toolName, verName)
				dstArch := filepath.Join(dstVerDir, archName)
				dstComplete := dstArch + ".complete"
				if _, statErr := os.Stat(dstComplete); statErr == nil {
					if _, dErr := os.Stat(dstArch); dErr == nil {
						if touchSrc {
							TouchHostMarker(srcArch)
							TouchHostMarker(srcVerDir)
						}
						continue
					}
				}
				if err := stageHardlinkReplace(srcArch, dstVerDir, dstArch, dstComplete, completeBytes); err != nil {
					continue
				}
				if touchSrc {
					TouchHostMarker(srcArch)
					TouchHostMarker(srcVerDir)
				} else {
					TouchHostMarker(dstArch)
					TouchHostMarker(dstVerDir)
				}
				synced++
			}
		}
	}
	return synced
}

// SeedRustupToolchainsFromShared zero-copy hardlinks completed rustup toolchains
// (<name> with sibling <name>.complete) from sharedToolchainsDir into slotToolchainsDir.
// Returns the number of newly seeded toolchains.
func SeedRustupToolchainsFromShared(sharedToolchainsDir, slotToolchainsDir string) int {
	sharedToolchainsDir = strings.TrimSpace(sharedToolchainsDir)
	slotToolchainsDir = strings.TrimSpace(slotToolchainsDir)
	if sharedToolchainsDir == "" || slotToolchainsDir == "" {
		return 0
	}
	entries, err := os.ReadDir(sharedToolchainsDir)
	if err != nil {
		return 0
	}
	seeded := 0
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() || strings.HasPrefix(name, ".") || strings.Contains(name, ".runway-tmp-") {
			continue
		}
		srcDir := filepath.Join(sharedToolchainsDir, name)
		completeBytes, cErr := os.ReadFile(srcDir + ".complete")
		if cErr != nil {
			continue
		}
		dstDir := filepath.Join(slotToolchainsDir, name)
		if info, lErr := os.Lstat(dstDir); lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(dstDir)
			} else if hasRustcBinary(dstDir) {
				TouchHostMarker(srcDir)
				continue
			}
		}
		if err := stageHardlinkReplace(srcDir, slotToolchainsDir, dstDir, "", completeBytes); err != nil {
			continue
		}
		TouchHostMarker(srcDir)
		seeded++
	}
	return seeded
}

// PromoteRustupToolchainsToShared atomically promotes newly installed, non-symlink rustup
// toolchains containing bin/rustc from slotToolchainsDir into sharedToolchainsDir.
// Returns the number of newly promoted toolchains.
func PromoteRustupToolchainsToShared(slotToolchainsDir, sharedToolchainsDir string) int {
	slotToolchainsDir = strings.TrimSpace(slotToolchainsDir)
	sharedToolchainsDir = strings.TrimSpace(sharedToolchainsDir)
	if slotToolchainsDir == "" || sharedToolchainsDir == "" {
		return 0
	}
	entries, err := os.ReadDir(slotToolchainsDir)
	if err != nil {
		return 0
	}
	promoted := 0
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, ".") || strings.Contains(name, ".runway-tmp-") {
			continue
		}
		srcDir := filepath.Join(slotToolchainsDir, name)
		info, lErr := os.Lstat(srcDir)
		if lErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !hasRustcBinary(srcDir) {
			continue
		}
		dstDir := filepath.Join(sharedToolchainsDir, name)
		dstComplete := dstDir + ".complete"
		if _, cErr := os.Stat(dstComplete); cErr == nil {
			if _, dErr := os.Stat(dstDir); dErr == nil {
				continue
			}
		}
		if err := stageHardlinkReplace(srcDir, sharedToolchainsDir, dstDir, dstComplete, nil); err != nil {
			continue
		}
		TouchHostMarker(dstDir)
		promoted++
	}
	return promoted
}

func hasRustcBinary(toolchainDir string) bool {
	if _, err := os.Stat(filepath.Join(toolchainDir, "bin", "rustc")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(toolchainDir, "bin", "rustc.exe")); err == nil {
		return true
	}
	return false
}

func stageHardlinkReplace(srcDir, dstParent, dstDir, dstComplete string, completeBytes []byte) error {
	isRoot := os.Geteuid() == 0
	if err := os.MkdirAll(dstParent, 0o777); err != nil {
		return err
	}
	if isRoot {
		_ = os.Chown(dstParent, 1001, 1001)
	}
	_ = os.Chmod(dstParent, 0o777)

	stageDir, err := os.MkdirTemp(dstParent, ".runway-tmp-*")
	if err != nil {
		return err
	}
	if err := hardlinkTree(srcDir, stageDir); err != nil {
		_ = os.RemoveAll(stageDir)
		return err
	}

	sharedAssetSwapMu.Lock()
	defer sharedAssetSwapMu.Unlock()

	// If another worker concurrently completed dstDir + dstComplete, discard our stage cleanly.
	if dstComplete != "" {
		if _, cErr := os.Stat(dstComplete); cErr == nil {
			if _, dErr := os.Stat(dstDir); dErr == nil {
				_ = os.RemoveAll(stageDir)
				return os.ErrExist
			}
		}
	}

	// Rename-first so an existing populated destination from another process isn't deleted blindly.
	if err := os.Rename(stageDir, dstDir); err != nil {
		if dstComplete != "" {
			if _, cErr := os.Stat(dstComplete); cErr == nil {
				if _, dErr := os.Stat(dstDir); dErr == nil {
					_ = os.RemoveAll(stageDir)
					return os.ErrExist
				}
			}
		}
		_ = os.RemoveAll(dstDir)
		if rErr := os.Rename(stageDir, dstDir); rErr != nil {
			_ = os.RemoveAll(stageDir)
			return rErr
		}
	}
	if dstComplete != "" {
		if err := writeFileAtomic(dstComplete, completeBytes, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func hardlinkTree(src, dst string) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("source %s is not a directory", src)
	}
	isRoot := os.Geteuid() == 0
	dirMode := srcInfo.Mode().Perm() | 0o755
	if err := os.MkdirAll(dst, dirMode); err != nil {
		return err
	}
	if isRoot {
		_ = os.Chown(dst, 1001, 1001)
	}
	_ = os.Chmod(dst, dirMode)

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		name := ent.Name()
		if name == hostLastUsedMarker {
			continue
		}
		srcPath := filepath.Join(src, name)
		dstPath := filepath.Join(dst, name)
		info, lErr := os.Lstat(srcPath)
		if lErr != nil {
			return lErr
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, rErr := os.Readlink(srcPath)
			if rErr != nil {
				return rErr
			}
			if sErr := os.Symlink(target, dstPath); sErr != nil {
				return sErr
			}
			if isRoot {
				_ = os.Lchown(dstPath, 1001, 1001)
			}
		case info.IsDir():
			if err := hardlinkTree(srcPath, dstPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if lErr := os.Link(srcPath, dstPath); lErr != nil {
				if cErr := copyFileWithMode(srcPath, dstPath, info.Mode().Perm()); cErr != nil {
					return cErr
				}
				if isRoot {
					_ = os.Chown(dstPath, 1001, 1001)
				}
			}
		}
	}
	return nil
}

func copyFileWithMode(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Chmod(dst, perm)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".runway-atomic-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if os.Geteuid() == 0 {
		_ = os.Chown(tmpName, 1001, 1001)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// PromoteGoModMirrorFromSlot zero-copy hardlinks immutable GOPROXY files
// (.info, .mod, .zip, .ziphash) from slotGoModDir/cache/download into sharedMirrorDir.
// Mutable list files (@v/list) and temporary/lock files are intentionally skipped.
func PromoteGoModMirrorFromSlot(slotGoModDir, sharedMirrorDir string) int {
	slotGoModDir = strings.TrimSpace(slotGoModDir)
	sharedMirrorDir = strings.TrimSpace(sharedMirrorDir)
	if slotGoModDir == "" || sharedMirrorDir == "" {
		return 0
	}
	srcRoot := filepath.Join(slotGoModDir, "cache", "download")
	if info, err := os.Stat(srcRoot); err != nil || !info.IsDir() {
		return 0
	}
	isRoot := os.Geteuid() == 0
	promoted := 0
	touchedHosts := make(map[string]struct{})

	_ = filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".runway-") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if name == "list" && filepath.Base(filepath.Dir(path)) == "@v" {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".info", ".mod", ".zip", ".ziphash":
		default:
			return nil
		}

		rel, relErr := filepath.Rel(srcRoot, path)
		if relErr != nil || rel == "." {
			return nil
		}
		dstPath := filepath.Join(sharedMirrorDir, rel)
		if _, statErr := os.Stat(dstPath); statErr == nil {
			return nil
		}
		dstParent := filepath.Dir(dstPath)
		if mkErr := os.MkdirAll(dstParent, 0o755); mkErr != nil {
			return nil
		}
		if isRoot {
			_ = os.Chown(dstParent, 1001, 1001)
		}
		_ = os.Chmod(dstParent, 0o755)

		tmpFile, tmpErr := os.CreateTemp(dstParent, ".runway-tmp-*")
		if tmpErr != nil {
			return nil
		}
		tmpName := tmpFile.Name()
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)

		if lErr := os.Link(path, tmpName); lErr != nil {
			info, infoErr := d.Info()
			mode := os.FileMode(0o644)
			if infoErr == nil {
				mode = info.Mode().Perm()
			}
			if cErr := copyFileWithMode(path, tmpName, mode); cErr != nil {
				_ = os.Remove(tmpName)
				return nil
			}
			if isRoot {
				_ = os.Chown(tmpName, 1001, 1001)
			}
		}

		sharedAssetSwapMu.Lock()
		if _, statErr := os.Stat(dstPath); statErr == nil {
			sharedAssetSwapMu.Unlock()
			_ = os.Remove(tmpName)
			return nil
		}
		renameErr := os.Rename(tmpName, dstPath)
		sharedAssetSwapMu.Unlock()
		if renameErr != nil {
			_ = os.Remove(tmpName)
			return nil
		}
		promoted++
		if idx := strings.IndexByte(filepath.ToSlash(rel), '/'); idx > 0 {
			touchedHosts[rel[:idx]] = struct{}{}
		}
		return nil
	})

	for top := range touchedHosts {
		TouchHostMarker(filepath.Join(sharedMirrorDir, top))
	}
	return promoted
}

// MakeGoModCacheWritable adds user write/exec bits to Go module cache directories and files
// so actions/setup-go cache restore and pruning never fail on Go's default 0444 read-only mode.
func MakeGoModCacheWritable(slotGoModDir string) {
	slotGoModDir = strings.TrimSpace(slotGoModDir)
	if slotGoModDir == "" {
		return
	}
	_ = filepath.WalkDir(slotGoModDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		mode := info.Mode().Perm()
		if d.IsDir() {
			if mode&0o700 != 0o700 {
				_ = os.Chmod(path, mode|0o700)
			}
			return nil
		}
		if info.Mode().IsRegular() && mode&0o600 != 0o600 {
			_ = os.Chmod(path, mode|0o600)
		}
		return nil
	})
}

// TrimGoBuildCache evicts stale and oldest files from a slot's GOCACHE directory so
// persistent Go build caches stay bounded and fast to archive/prune.
func TrimGoBuildCache(slotGoCacheDir string, maxBytes int64, maxAge time.Duration) (removed int, freedBytes int64) {
	slotGoCacheDir = strings.TrimSpace(slotGoCacheDir)
	if slotGoCacheDir == "" {
		return 0, 0
	}
	type cacheFile struct {
		path    string
		size    int64
		modTime time.Time
	}
	cutoff := time.Time{}
	if maxAge > 0 {
		cutoff = time.Now().Add(-maxAge)
	}
	var remaining []cacheFile
	var totalBytes int64

	_ = filepath.WalkDir(slotGoCacheDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == "trim.txt" || name == "README" || strings.HasPrefix(name, ".runway-") {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			if os.Remove(path) == nil {
				removed++
				freedBytes += info.Size()
				return nil
			}
		}
		remaining = append(remaining, cacheFile{
			path:    path,
			size:    info.Size(),
			modTime: info.ModTime(),
		})
		totalBytes += info.Size()
		return nil
	})

	if maxBytes > 0 && totalBytes > maxBytes {
		targetBytes := maxBytes * 2 / 3
		sort.Slice(remaining, func(i, j int) bool {
			return remaining[i].modTime.Before(remaining[j].modTime)
		})
		for _, f := range remaining {
			if totalBytes <= targetBytes {
				break
			}
			if os.Remove(f.path) == nil {
				removed++
				freedBytes += f.size
				totalBytes -= f.size
			}
		}
	}
	return removed, freedBytes
}
