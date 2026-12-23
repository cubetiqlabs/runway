//go:build !unix

package orchestrator

func statDiskUsage(_ string) (usedBytes, totalBytes uint64, usagePct float64, ok bool) {
	return 0, 0, 0, false
}

func detectUnixSocketGID(_ string) string {
	return ""
}
