package provisioner

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/updetalab/upnomad/internal/sshx"
)

// PreflightCheck captures a single remote host readiness diagnostic result.
type PreflightCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "pass" | "warn" | "fail"
	Detail string `json:"detail"`
}

// PreflightReport summarizes host preflight diagnostics before provisioning.
type PreflightReport struct {
	Host   string           `json:"host"`
	Checks []PreflightCheck `json:"checks"`
	Passed bool             `json:"passed"`
}

// HasErrors returns true if any check ended with status "fail".
func (r *PreflightReport) HasErrors() bool {
	if r == nil {
		return false
	}
	for _, c := range r.Checks {
		if c.Status == "fail" {
			return true
		}
	}
	return false
}

// SummaryErrors formats failing preflight checks into a single actionable error.
func (r *PreflightReport) SummaryErrors() error {
	if !r.HasErrors() {
		return nil
	}
	var msgs []string
	for _, c := range r.Checks {
		if c.Status == "fail" {
			msgs = append(msgs, fmt.Sprintf("%s: %s", c.Name, c.Detail))
		}
	}
	return fmt.Errorf("preflight check failed on %s: %s (pass --skip-preflight to bypass)", r.Host, strings.Join(msgs, "; "))
}

// RunPreflight executes OS, sudo, memory, disk, port, and mesh diagnostics on target VPS.
func RunPreflight(ctx context.Context, runner sshx.Runner, host, meshMode, wgIface string, checkPorts bool) (*PreflightReport, error) {
	if wgIface == "" {
		wgIface = "wg0"
	}
	script := fmt.Sprintf(`set -euo pipefail
OS_ID="unknown"
OS_VER=""
if [ -r /etc/os-release ]; then
  . /etc/os-release
  OS_ID="${ID:-unknown}"
  OS_VER="${VERSION_ID:-}"
fi
ARCH=$(uname -m || echo unknown)
SUDO_OK=0
if sudo -n true 2>/dev/null; then SUDO_OK=1; fi
RAM_MB=$(awk '/MemTotal:/ { printf "%%d", $2/1024 }' /proc/meminfo 2>/dev/null || echo 0)
SWAP_MB=$(awk '/SwapTotal:/ { printf "%%d", $2/1024 }' /proc/meminfo 2>/dev/null || echo 0)
CPU_CORES=$(nproc 2>/dev/null || echo 1)
DISK_FREE_MB=$(df -Pm / | awk 'NR==2 { print $4 }' 2>/dev/null || echo 0)
BUSY_PORTS=""
if command -v ss >/dev/null 2>&1; then
  for p in 4646 4647 4648; do
    if ss -lnt 2>/dev/null | grep -qE "[:.]${p}[[:space:]]"; then
      BUSY_PORTS="${BUSY_PORTS}${p},"
    fi
  done
fi
TS_BIN=0
if command -v tailscale >/dev/null 2>&1; then TS_BIN=1; fi
WG_IP=$(ip -4 -o addr show dev %q 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n1 || true)
SYSTEMCTL_OK=0
if command -v systemctl >/dev/null 2>&1; then SYSTEMCTL_OK=1; fi

echo "OS=${OS_ID} ${OS_VER} (${ARCH})"
echo "OS_ID=${OS_ID}"
echo "SUDO_OK=${SUDO_OK}"
echo "RAM_MB=${RAM_MB}"
echo "SWAP_MB=${SWAP_MB}"
echo "CPU_CORES=${CPU_CORES}"
echo "DISK_FREE_MB=${DISK_FREE_MB}"
echo "BUSY_PORTS=${BUSY_PORTS}"
echo "TS_BIN=${TS_BIN}"
echo "WG_IP=${WG_IP}"
echo "SYSTEMCTL_OK=${SYSTEMCTL_OK}"
`, wgIface)

	out, err := runner.Run(ctx, script)
	if err != nil {
		return nil, fmt.Errorf("run preflight on %s: %w", host, err)
	}
	return ParsePreflightOutput(host, out, meshMode, wgIface, checkPorts), nil
}

// ParsePreflightOutput converts probed host facts into structured PreflightChecks.
func ParsePreflightOutput(host, out, meshMode, wgIface string, checkPorts bool) *PreflightReport {
	kv := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if idx := strings.IndexByte(line, '='); idx > 0 {
			kv[line[:idx]] = strings.TrimSpace(line[idx+1:])
		}
	}

	report := &PreflightReport{Host: host}

	osID := strings.ToLower(kv["OS_ID"])
	switch osID {
	case "ubuntu", "debian":
		report.Checks = append(report.Checks, PreflightCheck{Name: "os", Status: "pass", Detail: kv["OS"]})
	default:
		report.Checks = append(report.Checks, PreflightCheck{Name: "os", Status: "warn", Detail: fmt.Sprintf("%s (provisioner targets Ubuntu/Debian apt + systemd)", kv["OS"])})
	}

	if kv["SUDO_OK"] == "1" {
		report.Checks = append(report.Checks, PreflightCheck{Name: "sudo", Status: "pass", Detail: "passwordless sudo active"})
	} else {
		report.Checks = append(report.Checks, PreflightCheck{Name: "sudo", Status: "fail", Detail: "passwordless sudo (`sudo -n true`) required"})
	}

	if kv["SYSTEMCTL_OK"] == "1" {
		report.Checks = append(report.Checks, PreflightCheck{Name: "systemd", Status: "pass", Detail: "systemd available"})
	} else {
		report.Checks = append(report.Checks, PreflightCheck{Name: "systemd", Status: "fail", Detail: "systemctl not found"})
	}

	ramMB, _ := strconv.Atoi(kv["RAM_MB"])
	swapMB, _ := strconv.Atoi(kv["SWAP_MB"])
	cores, _ := strconv.Atoi(kv["CPU_CORES"])
	switch {
	case ramMB > 0 && ramMB < 450:
		report.Checks = append(report.Checks, PreflightCheck{Name: "memory", Status: "fail", Detail: fmt.Sprintf("%d MB RAM is too low for Nomad (< 450 MB)", ramMB)})
	case ramMB > 0 && ramMB < 900 && swapMB == 0:
		report.Checks = append(report.Checks, PreflightCheck{Name: "memory", Status: "warn", Detail: fmt.Sprintf("%d MB RAM, %d vCPU, 0 MB swap (swap will be added)", ramMB, cores)})
	default:
		report.Checks = append(report.Checks, PreflightCheck{Name: "memory", Status: "pass", Detail: fmt.Sprintf("%d MB RAM, %d vCPU, %d MB swap", ramMB, cores, swapMB)})
	}

	diskMB, _ := strconv.Atoi(kv["DISK_FREE_MB"])
	switch {
	case diskMB > 0 && diskMB < 1024:
		report.Checks = append(report.Checks, PreflightCheck{Name: "disk", Status: "fail", Detail: fmt.Sprintf("only %d MB free on / (need >= 1024 MB)", diskMB)})
	case diskMB > 0 && diskMB < 3072:
		report.Checks = append(report.Checks, PreflightCheck{Name: "disk", Status: "warn", Detail: fmt.Sprintf("%d MB free on / (< 3 GB may fill quickly with Docker images)", diskMB)})
	default:
		report.Checks = append(report.Checks, PreflightCheck{Name: "disk", Status: "pass", Detail: fmt.Sprintf("%d MB free on /", diskMB)})
	}

	if checkPorts {
		busy := strings.Trim(kv["BUSY_PORTS"], ",")
		if busy != "" {
			report.Checks = append(report.Checks, PreflightCheck{Name: "ports", Status: "fail", Detail: fmt.Sprintf("Nomad port(s) %s already listening (use --force to replace)", busy)})
		} else {
			report.Checks = append(report.Checks, PreflightCheck{Name: "ports", Status: "pass", Detail: "ports 4646/4647/4648 free"})
		}
	}

	switch meshMode {
	case "wireguard":
		if kv["WG_IP"] != "" {
			report.Checks = append(report.Checks, PreflightCheck{Name: "mesh", Status: "pass", Detail: fmt.Sprintf("WireGuard interface %s IPv4=%s", wgIface, kv["WG_IP"])})
		} else {
			report.Checks = append(report.Checks, PreflightCheck{Name: "mesh", Status: "fail", Detail: fmt.Sprintf("WireGuard interface %q has no IPv4 address", wgIface)})
		}
	case "headscale":
		report.Checks = append(report.Checks, PreflightCheck{Name: "mesh", Status: "pass", Detail: "Headscale mode (Tailscale client -> custom --login-server)"})
	case "tailscale":
		state := "will install tailscale"
		if kv["TS_BIN"] == "1" {
			state = "tailscale installed"
		}
		report.Checks = append(report.Checks, PreflightCheck{Name: "mesh", Status: "pass", Detail: state})
	default:
		report.Checks = append(report.Checks, PreflightCheck{Name: "mesh", Status: "warn", Detail: "mesh=none (cluster uses direct/LAN IP without encrypted overlay)"})
	}

	report.Passed = !report.HasErrors()
	return report
}

// RunExternalHook resolves hookSpec (a local file path or inline shell snippet) and runs it on the target VPS.
func RunExternalHook(ctx context.Context, runner sshx.Runner, hookSpec string) error {
	hookSpec = strings.TrimSpace(hookSpec)
	if hookSpec == "" {
		return nil
	}
	scriptBody := hookSpec
	if info, err := os.Stat(hookSpec); err == nil && !info.IsDir() {
		raw, rErr := os.ReadFile(hookSpec)
		if rErr != nil {
			return fmt.Errorf("read hook script %s: %w", hookSpec, rErr)
		}
		scriptBody = string(raw)
	}
	wrapped := fmt.Sprintf("set -euo pipefail\n%s\n", scriptBody)
	if _, err := runner.Run(ctx, wrapped); err != nil {
		return fmt.Errorf("run post-provision hook: %w", err)
	}
	return nil
}
