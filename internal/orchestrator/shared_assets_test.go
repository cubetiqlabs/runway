package orchestrator

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestToolCachePromoteAndSeedHardlinksAndSymlinks(t *testing.T) {
	root := t.TempDir()
	slotA := filepath.Join(root, "slot-a")
	shared := filepath.Join(root, "shared")
	slotB := filepath.Join(root, "slot-b")

	// Completed entry with a symlink inside.
	goDir := filepath.Join(slotA, "go", "1.27.5", "x64")
	if err := os.MkdirAll(filepath.Join(goDir, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir go bin: %v", err)
	}
	goBin := filepath.Join(goDir, "bin", "go")
	if err := os.WriteFile(goBin, []byte("go-binary-bytes"), 0o755); err != nil {
		t.Fatalf("write go bin: %v", err)
	}
	goLink := filepath.Join(goDir, "bin", "go-latest")
	if err := os.Symlink("go", goLink); err != nil {
		t.Fatalf("symlink go-latest: %v", err)
	}
	if err := os.WriteFile(goDir+".complete", []byte("ok"), 0o644); err != nil {
		t.Fatalf("write complete marker: %v", err)
	}
	// Incomplete entry (no .complete marker) must be skipped.
	nodeIncomplete := filepath.Join(slotA, "node", "22.14.0", "x64")
	if err := os.MkdirAll(nodeIncomplete, 0o755); err != nil {
		t.Fatalf("mkdir incomplete node: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nodeIncomplete, "partial"), []byte("partial"), 0o644); err != nil {
		t.Fatalf("write partial node: %v", err)
	}

	if got := PromoteToolCacheToShared(slotA, shared); got != 1 {
		t.Fatalf("expected 1 promoted toolcache entry, got %d", got)
	}
	if _, err := os.Stat(filepath.Join(shared, "node", "22.14.0", "x64")); !os.IsNotExist(err) {
		t.Fatalf("expected incomplete node entry skipped, got err=%v", err)
	}

	sharedGoBin := filepath.Join(shared, "go", "1.27.5", "x64", "bin", "go")
	srcInfo, err := os.Stat(goBin)
	if err != nil {
		t.Fatalf("stat src go bin: %v", err)
	}
	sharedInfo, err := os.Stat(sharedGoBin)
	if err != nil {
		t.Fatalf("stat shared go bin: %v", err)
	}
	if !os.SameFile(srcInfo, sharedInfo) {
		t.Fatalf("expected zero-copy hardlink between slotA and shared")
	}
	target, err := os.Readlink(filepath.Join(shared, "go", "1.27.5", "x64", "bin", "go-latest"))
	if err != nil || target != "go" {
		t.Fatalf("expected symlink preserved to 'go', got target=%q err=%v", target, err)
	}

	if got := SeedToolCacheFromShared(shared, slotB); got != 1 {
		t.Fatalf("expected 1 seeded toolcache entry, got %d", got)
	}
	slotBBin := filepath.Join(slotB, "go", "1.27.5", "x64", "bin", "go")
	slotBInfo, err := os.Stat(slotBBin)
	if err != nil {
		t.Fatalf("stat slotB go bin: %v", err)
	}
	if !os.SameFile(sharedInfo, slotBInfo) {
		t.Fatalf("expected zero-copy hardlink between shared and slotB")
	}
	if _, err := os.Stat(filepath.Join(slotB, "go", "1.27.5", "x64.complete")); err != nil {
		t.Fatalf("expected .complete marker in slotB: %v", err)
	}
	// Second seed must be a no-op.
	if got := SeedToolCacheFromShared(shared, slotB); got != 0 {
		t.Fatalf("expected 0 seeded on repeat call, got %d", got)
	}
}

func TestPromoteToolCacheConcurrentRaceFree(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	const workers = 8
	slots := make([]string, workers)
	for i := 0; i < workers; i++ {
		slot := filepath.Join(root, "slot-"+string(rune('a'+i)))
		slots[i] = slot
		d := filepath.Join(slot, "bun", "1.2.0", "x64")
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir bun dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(d, "bun"), []byte("bun-binary"), 0o755); err != nil {
			t.Fatalf("write bun: %v", err)
		}
		if err := os.WriteFile(d+".complete", []byte("ok"), 0o644); err != nil {
			t.Fatalf("write complete: %v", err)
		}
	}

	var wg sync.WaitGroup
	for _, slot := range slots {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			_ = PromoteToolCacheToShared(s, shared)
		}(slot)
	}
	wg.Wait()

	if _, err := os.Stat(filepath.Join(shared, "bun", "1.2.0", "x64", "bun")); err != nil {
		t.Fatalf("expected promoted bun binary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shared, "bun", "1.2.0", "x64.complete")); err != nil {
		t.Fatalf("expected promoted bun .complete marker: %v", err)
	}
}

func TestRustupToolchainsPromoteAndSeed(t *testing.T) {
	root := t.TempDir()
	slotA := filepath.Join(root, "slot-a", "toolchains")
	shared := filepath.Join(root, "shared", "toolchains")
	slotB := filepath.Join(root, "slot-b", "toolchains")
	baked := filepath.Join(root, "baked", "stable-x86_64-unknown-linux-gnu")

	if err := os.MkdirAll(slotA, 0o755); err != nil {
		t.Fatalf("mkdir slotA: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(baked, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir baked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baked, "bin", "rustc"), []byte("baked"), 0o755); err != nil {
		t.Fatalf("write baked rustc: %v", err)
	}

	// Symlinked baked toolchain must not be promoted.
	if err := os.Symlink(baked, filepath.Join(slotA, "stable-x86_64-unknown-linux-gnu")); err != nil {
		t.Fatalf("symlink baked toolchain: %v", err)
	}
	// Incomplete toolchain missing bin/rustc must not be promoted.
	incomplete := filepath.Join(slotA, "nightly-x86_64-unknown-linux-gnu")
	if err := os.MkdirAll(filepath.Join(incomplete, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir incomplete: %v", err)
	}
	// Valid pinned toolchain with bin/rustc must be promoted.
	pinned := filepath.Join(slotA, "1.100.0-x86_64-unknown-linux-gnu")
	if err := os.MkdirAll(filepath.Join(pinned, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir pinned: %v", err)
	}
	pinnedRustc := filepath.Join(pinned, "bin", "rustc")
	if err := os.WriteFile(pinnedRustc, []byte("rustc-1.100.0"), 0o755); err != nil {
		t.Fatalf("write pinned rustc: %v", err)
	}

	if got := PromoteRustupToolchainsToShared(slotA, shared); got != 1 {
		t.Fatalf("expected 1 promoted rustup toolchain, got %d", got)
	}
	if _, err := os.Stat(filepath.Join(shared, "stable-x86_64-unknown-linux-gnu")); !os.IsNotExist(err) {
		t.Fatalf("expected symlinked baked toolchain skipped")
	}
	if _, err := os.Stat(filepath.Join(shared, "nightly-x86_64-unknown-linux-gnu")); !os.IsNotExist(err) {
		t.Fatalf("expected incomplete toolchain without bin/rustc skipped")
	}
	sharedRustc := filepath.Join(shared, "1.100.0-x86_64-unknown-linux-gnu", "bin", "rustc")
	if _, err := os.Stat(sharedRustc); err != nil {
		t.Fatalf("expected shared rustc: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shared, "1.100.0-x86_64-unknown-linux-gnu.complete")); err != nil {
		t.Fatalf("expected shared toolchain .complete marker: %v", err)
	}

	// Put a stale symlink in slotB and ensure SeedRustupToolchainsFromShared replaces it with hardlinks.
	if err := os.MkdirAll(slotB, 0o755); err != nil {
		t.Fatalf("mkdir slotB: %v", err)
	}
	staleLink := filepath.Join(slotB, "1.100.0-x86_64-unknown-linux-gnu")
	if err := os.Symlink(filepath.Join(root, "does-not-exist"), staleLink); err != nil {
		t.Fatalf("create stale symlink: %v", err)
	}
	if got := SeedRustupToolchainsFromShared(shared, slotB); got != 1 {
		t.Fatalf("expected 1 seeded rustup toolchain replacing stale symlink, got %d", got)
	}
	linfo, err := os.Lstat(staleLink)
	if err != nil {
		t.Fatalf("lstat seeded toolchain: %v", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected stale symlink replaced with real directory")
	}
	srcInfo, err := os.Stat(sharedRustc)
	if err != nil {
		t.Fatalf("stat shared rustc: %v", err)
	}
	dstInfo, err := os.Stat(filepath.Join(staleLink, "bin", "rustc"))
	if err != nil {
		t.Fatalf("stat slotB rustc: %v", err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatalf("expected zero-copy hardlink for seeded rustup toolchain")
	}
}

func TestPromoteGoModMirrorFromSlotAndSkipsMutableFiles(t *testing.T) {
	root := t.TempDir()
	slotMod := filepath.Join(root, "gomod", "slot-0")
	mirror := filepath.Join(root, "shared", "gomod-mirror")
	vDir := filepath.Join(slotMod, "cache", "download", "golang.org", "x", "sync", "@v")
	if err := os.MkdirAll(vDir, 0o755); err != nil {
		t.Fatalf("mkdir vDir: %v", err)
	}
	for name, body := range map[string]string{
		"v0.25.0.info":    `{"Version":"v0.25.0"}`,
		"v0.25.0.mod":     "module golang.org/x/sync",
		"v0.25.0.zip":     "zipdata",
		"v0.25.0.ziphash": "h1:abc=",
		"list":            "v0.25.0\n",
		"v0.25.0.lock":    "",
		"v0.25.0.tmp":     "partial",
	} {
		if err := os.WriteFile(filepath.Join(vDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	if got := PromoteGoModMirrorFromSlot(slotMod, mirror); got != 4 {
		t.Fatalf("expected 4 immutable GOPROXY files promoted, got %d", got)
	}
	for _, keep := range []string{"v0.25.0.info", "v0.25.0.mod", "v0.25.0.zip", "v0.25.0.ziphash"} {
		srcInfo, err := os.Stat(filepath.Join(vDir, keep))
		if err != nil {
			t.Fatalf("stat src %s: %v", keep, err)
		}
		dstInfo, err := os.Stat(filepath.Join(mirror, "golang.org", "x", "sync", "@v", keep))
		if err != nil {
			t.Fatalf("stat mirror %s: %v", keep, err)
		}
		if !os.SameFile(srcInfo, dstInfo) {
			t.Fatalf("expected zero-copy hardlink for %s", keep)
		}
	}
	for _, skip := range []string{"list", "v0.25.0.lock", "v0.25.0.tmp"} {
		if _, err := os.Stat(filepath.Join(mirror, "golang.org", "x", "sync", "@v", skip)); !os.IsNotExist(err) {
			t.Fatalf("expected %s skipped in mirror, err=%v", skip, err)
		}
	}
	// Repeat call is a no-op.
	if got := PromoteGoModMirrorFromSlot(slotMod, mirror); got != 0 {
		t.Fatalf("expected 0 promoted on repeat call, got %d", got)
	}
}

func TestMakeGoModCacheWritable(t *testing.T) {
	root := t.TempDir()
	roDir := filepath.Join(root, "mod@v1.0.0")
	roFile := filepath.Join(roDir, "go.mod")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatalf("mkdir roDir: %v", err)
	}
	if err := os.WriteFile(roFile, []byte("module example.com/mod"), 0o444); err != nil {
		t.Fatalf("write roFile: %v", err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatalf("chmod roDir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(roDir, 0o755)
		_ = os.Chmod(roFile, 0o644)
	})

	MakeGoModCacheWritable(root)

	dInfo, err := os.Stat(roDir)
	if err != nil {
		t.Fatalf("stat roDir: %v", err)
	}
	if dInfo.Mode().Perm()&0o700 != 0o700 {
		t.Fatalf("expected dir u+rwx, got %o", dInfo.Mode().Perm())
	}
	fInfo, err := os.Stat(roFile)
	if err != nil {
		t.Fatalf("stat roFile: %v", err)
	}
	if fInfo.Mode().Perm()&0o600 != 0o600 {
		t.Fatalf("expected file u+rw, got %o", fInfo.Mode().Perm())
	}
}

func TestTrimGoBuildCache(t *testing.T) {
	root := t.TempDir()
	mkFile := func(rel string, size int, age time.Duration) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		ts := time.Now().Add(-age)
		_ = os.Chtimes(p, ts, ts)
		return p
	}

	trimTxt := mkFile("trim.txt", 32, 100*time.Hour)
	oldFile := mkFile("00/old", 1024, 72*time.Hour)
	midFile := mkFile("01/mid", 1024, 10*time.Hour)
	newFile := mkFile("02/new", 1024, 1*time.Hour)

	removed, freed := TrimGoBuildCache(root, 1600, 48*time.Hour)
	if removed != 2 || freed != 2048 {
		t.Fatalf("expected 2 files / 2048 bytes trimmed (old + mid), got removed=%d freed=%d", removed, freed)
	}
	if _, err := os.Stat(trimTxt); err != nil {
		t.Fatalf("expected trim.txt preserved: %v", err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldFile removed")
	}
	if _, err := os.Stat(midFile); !os.IsNotExist(err) {
		t.Fatalf("expected midFile removed to hit 2/3 cap")
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("expected newest file preserved: %v", err)
	}
}
