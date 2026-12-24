package provisioner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

func TestParsePreflightOutputAndMeshModes(t *testing.T) {
	goodOut := `OS=Ubuntu 24.04 (x86_64)
OS_ID=ubuntu
SUDO_OK=1
RAM_MB=1950
SWAP_MB=1024
CPU_CORES=2
DISK_FREE_MB=12000
BUSY_PORTS=
TS_BIN=1
WG_IP=10.8.0.2
SYSTEMCTL_OK=1
`
	rep := ParsePreflightOutput("203.0.113.10", goodOut, "wireguard", "wg0", true)
	if !rep.Passed || rep.HasErrors() {
		t.Fatalf("expected wireguard preflight pass, got %+v", rep.Checks)
	}

	badOut := `OS=Alpine 3.20 (x86_64)
OS_ID=alpine
SUDO_OK=0
RAM_MB=300
SWAP_MB=0
CPU_CORES=1
DISK_FREE_MB=500
BUSY_PORTS=4646,
TS_BIN=0
WG_IP=
SYSTEMCTL_OK=0
`
	badRep := ParsePreflightOutput("203.0.113.11", badOut, "wireguard", "wg0", true)
	if badRep.Passed || !badRep.HasErrors() {
		t.Fatalf("expected failing preflight report")
	}
	err := badRep.SummaryErrors()
	if err == nil || !strings.Contains(err.Error(), "4646") || !strings.Contains(err.Error(), "--skip-preflight") {
		t.Fatalf("unexpected preflight summary error: %v", err)
	}
}

func TestHeadscaleAndWireGuardScriptsAndHCL(t *testing.T) {
	hsScript := TailscaleSetupWithServerScript("master-01", "hskey-123", "https://hs.example.com")
	if !strings.Contains(hsScript, `--login-server="https://hs.example.com"`) {
		t.Fatalf("expected --login-server flag in Headscale script:\n%s", hsScript)
	}

	wgMasterHCL := RenderMasterConfig(MasterOptions{
		ContextName: "wg-ctx",
		NodeName:    "master-wg",
		Datacenter:  "eu",
		Mesh:        "wireguard",
		WGInterface: "wg1",
		WithWorker:  true,
	}, "10.66.0.1", false)
	if !strings.Contains(wgMasterHCL, `network_interface = "wg1"`) || !strings.Contains(wgMasterHCL, `interface = "wg1"`) {
		t.Fatalf("expected wg1 in WireGuard Master+Worker HCL:\n%s", wgMasterHCL)
	}

	wgWorkerHCL := RenderWorkerHCL(WorkerOptions{
		MasterContext: &config.ContextSpec{Datacenter: "eu"},
		NodeName:      "worker-wg",
		Mesh:          "wireguard",
		WGInterface:   "wg1",
	}, "10.66.0.2", "10.66.0.1:4647")
	if !strings.Contains(wgWorkerHCL, `bind_addr = "10.66.0.2"`) || !strings.Contains(wgWorkerHCL, `interface = "wg1"`) {
		t.Fatalf("expected wg1 and mesh IP in WireGuard Worker HCL:\n%s", wgWorkerHCL)
	}
}

func TestRunExternalHookFromFileAndInline(t *testing.T) {
	dir := t.TempDir()
	hookPath := filepath.Join(dir, "beszel.sh")
	if err := os.WriteFile(hookPath, []byte("echo installing-beszel-agent\n"), 0755); err != nil {
		t.Fatal(err)
	}

	runner := &fakeSSHRunner{}
	if err := RunExternalHook(context.Background(), runner, hookPath); err != nil {
		t.Fatal(err)
	}
	if len(runner.scripts) != 1 || !strings.Contains(runner.scripts[0], "installing-beszel-agent") {
		t.Fatalf("expected file hook content to execute remotely, got: %v", runner.scripts)
	}

	if err := RunExternalHook(context.Background(), runner, "ufw allow 80/tcp"); err != nil {
		t.Fatal(err)
	}
	if len(runner.scripts) != 2 || !strings.Contains(runner.scripts[1], "ufw allow 80/tcp") {
		t.Fatalf("expected inline hook to execute remotely, got: %v", runner.scripts)
	}
}

func TestMasterJoinHAQuorumAndWorkerVolumes(t *testing.T) {
	haHCL := RenderMasterConfig(MasterOptions{
		ContextName:     "prod-ha",
		NodeName:        "master-02",
		Datacenter:      "prod",
		BootstrapExpect: 3,
		RetryJoin:       []string{"100.110.126.112:4648"},
	}, "100.110.126.113", false)
	for _, want := range []string{
		`bootstrap_expect = 3`,
		`retry_join = ["100.110.126.112:4648"]`,
	} {
		if !strings.Contains(haHCL, want) {
			t.Fatalf("HA Master HCL missing %q:\n%s", want, haHCL)
		}
	}

	workerHCL := RenderWorkerHCL(WorkerOptions{
		MasterContext: &config.ContextSpec{Datacenter: "prod"},
		NodeName:      "worker-storage",
		Mesh:          "tailscale",
		HostVolumes:   map[string]string{"uploads": "/opt/upnomad/volumes/uploads"},
	}, "100.107.61.40", "100.110.126.112:4647")
	if !strings.Contains(workerHCL, `host_volume "uploads"`) || !strings.Contains(workerHCL, `path      = "/opt/upnomad/volumes/uploads"`) {
		t.Fatalf("Worker HCL missing host_volume block:\n%s", workerHCL)
	}
}
