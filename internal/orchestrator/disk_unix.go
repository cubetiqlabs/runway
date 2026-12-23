//go:build unix

package orchestrator

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

func statDiskUsage(path string) (usedBytes, totalBytes uint64, usagePct float64, ok bool) {
	target := path
	for target != "" && target != "/" {
		if info, err := os.Stat(target); err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(target)
		if parent == target {
			break
		}
		target = parent
	}
	if target == "" {
		target = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		if err := syscall.Statfs("/", &st); err != nil {
			return 0, 0, 0, false
		}
	}
	if st.Blocks == 0 {
		return 0, 0, 0, false
	}
	bsize := uint64(st.Bsize)
	totalBytes = st.Blocks * bsize
	freeBytes := st.Bfree * bsize
	if totalBytes > freeBytes {
		usedBytes = totalBytes - freeBytes
	}
	usagePct = float64(usedBytes) * 100.0 / float64(totalBytes)
	return usedBytes, totalBytes, usagePct, true
}

func detectUnixSocketGID(socketPath string) string {
	info, err := os.Stat(socketPath)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return strconv.FormatUint(uint64(st.Gid), 10)
}
