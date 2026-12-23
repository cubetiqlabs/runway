package orchestrator

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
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
