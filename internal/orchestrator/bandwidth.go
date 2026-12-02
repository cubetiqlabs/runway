package orchestrator

import (
	"context"
	"strconv"
)

const (
	// GVisorQdiscAnnotation enables gVisor netstack egress traffic shaping via OCI annotations.
	GVisorQdiscAnnotation      = "dev.gvisor.flag.qdisc"
	GVisorQdiscTBFRateAnnot    = "dev.gvisor.flag.qdisc-tbf-rate"
	GVisorQdiscTBFBurstAnnot   = "dev.gvisor.flag.qdisc-tbf-burst"
	gvisorDefaultBurstRatioDiv = 10
	gvisorMinBurstBytes        = int64(64 * 1024)
)

// BandwidthApplyResult reports how network rate limits were applied to a runner pod.
type BandwidthApplyResult struct {
	DownloadMbps int    `json:"download_mbps,omitempty"`
	UploadMbps   int    `json:"upload_mbps,omitempty"`
	Method       string `json:"method,omitempty"`
	Applied      bool   `json:"applied"`
	Error        string `json:"error,omitempty"`
}

// ResolveEffectiveBandwidth computes the effective download/upload caps (Mbps) by intersecting
// positive policy limits with optional positive agent host ceiling limits (0 means unlimited).
func ResolveEffectiveBandwidth(policyDownloadMbps, policyUploadMbps, agentMaxDownloadMbps, agentMaxUploadMbps int) (downloadMbps, uploadMbps int) {
	return minPositive(policyDownloadMbps, agentMaxDownloadMbps), minPositive(policyUploadMbps, agentMaxUploadMbps)
}

func minPositive(a, b int) int {
	switch {
	case a > 0 && b > 0:
		if a < b {
			return a
		}
		return b
	case a > 0:
		return a
	case b > 0:
		return b
	default:
		return 0
	}
}

// GVisorTBFAnnotations returns gVisor netstack OCI flag annotations configuring token bucket
// egress shaping (upload rate limit from container perspective). Returns nil when unlimited.
func GVisorTBFAnnotations(uploadMbps int) map[string]string {
	if uploadMbps <= 0 {
		return nil
	}
	bytesPerSec := int64(uploadMbps) * 125_000
	burstBytes := bytesPerSec / gvisorDefaultBurstRatioDiv
	if burstBytes < gvisorMinBurstBytes {
		burstBytes = gvisorMinBurstBytes
	}
	return map[string]string{
		GVisorQdiscAnnotation:    "tbf",
		GVisorQdiscTBFRateAnnot:  strconv.FormatInt(bytesPerSec, 10),
		GVisorQdiscTBFBurstAnnot: strconv.FormatInt(burstBytes, 10),
	}
}

// stripGVisorQdiscAnnotations removes gVisor qdisc annotations from a Docker create payload
// in place when the host runtime rejects flag overrides, returning true if any key was removed.
func stripGVisorQdiscAnnotations(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	hc, ok := payload["HostConfig"].(map[string]any)
	if !ok || hc == nil {
		return false
	}
	ann, ok := hc["Annotations"].(map[string]string)
	if !ok || len(ann) == 0 {
		return false
	}
	removed := false
	for _, k := range []string{GVisorQdiscAnnotation, GVisorQdiscTBFRateAnnot, GVisorQdiscTBFBurstAnnot} {
		if _, exists := ann[k]; exists {
			delete(ann, k)
			removed = true
		}
	}
	if len(ann) == 0 {
		delete(hc, "Annotations")
	}
	return removed
}

// ApplyContainerBandwidthLimit enforces download (host->container egress on veth) and upload
// (container->host ingress policing on veth) limits for the network namespace at sandboxKey.
func ApplyContainerBandwidthLimit(ctx context.Context, sandboxKey string, downloadMbps, uploadMbps int) BandwidthApplyResult {
	return applyContainerBandwidthLimitOS(ctx, sandboxKey, downloadMbps, uploadMbps)
}
