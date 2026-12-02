//go:build linux

package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func applyContainerBandwidthLimitOS(ctx context.Context, sandboxKey string, downloadMbps, uploadMbps int) BandwidthApplyResult {
	res := BandwidthApplyResult{
		DownloadMbps: downloadMbps,
		UploadMbps:   uploadMbps,
		Method:       "none",
	}
	if downloadMbps <= 0 && uploadMbps <= 0 {
		return res
	}

	sandboxKey = strings.TrimSpace(sandboxKey)
	if sandboxKey == "" {
		res.Error = "empty sandbox network namespace path"
		return res
	}
	if _, err := os.Stat(sandboxKey); err != nil {
		res.Error = fmt.Sprintf("netns unavailable: %v", err)
		return res
	}

	tcPath, err := exec.LookPath("tc")
	if err != nil {
		res.Method = "tc_unavailable"
		res.Error = "iproute2 tc binary not found"
		return res
	}
	nsenterPath, err := exec.LookPath("nsenter")
	if err != nil {
		res.Method = "nsenter_unavailable"
		res.Error = "nsenter binary not found"
		return res
	}

	veth, err := findHostVethForSandbox(ctx, nsenterPath, sandboxKey)
	if err != nil {
		res.Method = "linux_tc"
		res.Error = err.Error()
		return res
	}

	if downloadMbps > 0 {
		burstK := downloadMbps * 16
		if burstK < 64 {
			burstK = 64
		}
		out, tcErr := exec.CommandContext(ctx, tcPath, "qdisc", "replace", "dev", veth, "root", "tbf",
			"rate", fmt.Sprintf("%dmbit", downloadMbps),
			"burst", fmt.Sprintf("%dk", burstK),
			"latency", "50ms",
		).CombinedOutput()
		if tcErr != nil {
			res.Method = "linux_tc"
			res.Error = fmt.Sprintf("tc egress (%s): %s: %v", veth, strings.TrimSpace(string(out)), tcErr)
			return res
		}
	}

	if uploadMbps > 0 {
		burstK := uploadMbps * 16
		if burstK < 64 {
			burstK = 64
		}
		_, _ = exec.CommandContext(ctx, tcPath, "qdisc", "del", "dev", veth, "ingress").CombinedOutput()
		if out, tcErr := exec.CommandContext(ctx, tcPath, "qdisc", "add", "dev", veth, "ingress").CombinedOutput(); tcErr != nil {
			res.Method = "linux_tc"
			res.Error = fmt.Sprintf("tc ingress qdisc (%s): %s: %v", veth, strings.TrimSpace(string(out)), tcErr)
			return res
		}
		if out, tcErr := exec.CommandContext(ctx, tcPath, "filter", "add", "dev", veth, "parent", "ffff:",
			"protocol", "all", "prio", "1", "u32", "match", "u32", "0", "0",
			"police", "rate", fmt.Sprintf("%dmbit", uploadMbps), "burst", fmt.Sprintf("%dk", burstK),
			"drop", "flowid", ":1",
		).CombinedOutput(); tcErr != nil {
			res.Method = "linux_tc"
			res.Error = fmt.Sprintf("tc ingress police (%s): %s: %v", veth, strings.TrimSpace(string(out)), tcErr)
			return res
		}
	}

	res.Method = "linux_tc"
	res.Applied = true
	return res
}

func findHostVethForSandbox(ctx context.Context, nsenterPath, sandboxKey string) (string, error) {
	out, err := exec.CommandContext(ctx, nsenterPath, "--net="+sandboxKey, "cat", "/sys/class/net/eth0/iflink").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("resolve eth0 iflink via nsenter: %s: %w", strings.TrimSpace(string(out)), err)
	}
	iflink, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || iflink <= 0 {
		return "", fmt.Errorf("invalid eth0 iflink %q", strings.TrimSpace(string(out)))
	}

	matches, err := filepath.Glob("/sys/class/net/*/ifindex")
	if err != nil {
		return "", fmt.Errorf("scan host network interfaces: %w", err)
	}
	target := strconv.Itoa(iflink)
	for _, p := range matches {
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			continue
		}
		if strings.TrimSpace(string(raw)) == target {
			iface := filepath.Base(filepath.Dir(p))
			if iface != "" && iface != "lo" {
				return iface, nil
			}
		}
	}
	return "", fmt.Errorf("host veth interface for ifindex %d not found", iflink)
}
