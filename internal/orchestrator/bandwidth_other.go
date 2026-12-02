//go:build !linux

package orchestrator

import "context"

func applyContainerBandwidthLimitOS(_ context.Context, _ string, downloadMbps, uploadMbps int) BandwidthApplyResult {
	return BandwidthApplyResult{
		DownloadMbps: downloadMbps,
		UploadMbps:   uploadMbps,
		Method:       "unsupported_os",
		Applied:      false,
	}
}
