package provisioner

import (
	"context"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

type fakeSSHRunner struct {
	tailscaleIP string
	scripts     []string
	uploads     map[string]string
}

func (f *fakeSSHRunner) Run(_ context.Context, script string) (string, error) {
	return f.RunCmd(context.Background(), "bash -se", script)
}

func (f *fakeSSHRunner) RunCmd(_ context.Context, _ string, stdin string) (string, error) {
	f.scripts = append(f.scripts, stdin)
	if strings.Contains(stdin, "tailscale ip -4") && !strings.Contains(stdin, "tailscale up") {
		// Simulate Tailscale already active only when tailscaleIP == "100.64.0.12"
		if f.tailscaleIP == "100.64.0.12" {
			return f.tailscaleIP + "\n", nil
		}
		return "", nil
	}
	if strings.Contains(stdin, "tailscale up") {
		return f.tailscaleIP + "\n", nil
	}
	if strings.Contains(stdin, "nomad acl bootstrap") {
		return "Accessor ID  = 11111111-1111-1111-1111-111111111111\nSecret ID    = 22222222-2222-2222-2222-222222222222\n", nil
	}
	return "", nil
}

func (f *fakeSSHRunner) Interactive(_ context.Context, _ string) error {
	return nil
}

func (f *fakeSSHRunner) Upload(_ context.Context, remotePath, _ string, data []byte) error {
	if f.uploads == nil {
		f.uploads = map[string]string{}
	}
	f.uploads[remotePath] = string(data)
	return nil
}

func TestProvisionMasterAndWorkerNATFlow(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")

	masterRunner := &fakeSSHRunner{tailscaleIP: "100.64.0.10"}
	mRes, err := ProvisionMaster(context.Background(), masterRunner, MasterOptions{
		ContextName:      "nat-lab",
		NodeName:         "master-01",
		Datacenter:       "lab",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.3", Port: 22145},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
		SwapMB:           1024,
	})
	if err != nil {
		t.Fatalf("ProvisionMaster: %v", err)
	}
	if mRes.AdvertiseIP != "100.64.0.10" {
		t.Fatalf("expected advertise IP 100.64.0.10, got %q", mRes.AdvertiseIP)
	}
	for _, p := range []string{"/etc/nomad.d/tls/ca.pem", "/etc/nomad.d/tls/server.pem", "/etc/nomad.d/tls/server-key.pem", "/etc/nomad.d/nomad.hcl"} {
		if masterRunner.uploads[p] == "" {
			t.Fatalf("expected master file uploaded: %s", p)
		}
	}
	if !strings.Contains(masterRunner.uploads["/etc/nomad.d/nomad.hcl"], `bootstrap_expect = 1`) {
		t.Fatalf("missing bootstrap_expect in master HCL:\n%s", masterRunner.uploads["/etc/nomad.d/nomad.hcl"])
	}

	active, _, err := config.ResolveActiveContext("")
	if err != nil || active == nil || active.Name != "nat-lab" {
		t.Fatalf("expected active context nat-lab after ProvisionMaster, got %v (%v)", active, err)
	}

	workerRunner := &fakeSSHRunner{tailscaleIP: "100.64.0.11"}
	wRes, err := ProvisionWorker(context.Background(), workerRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "worker-01",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.4", Port: 22146},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
		Env:              "staging",
		Region:           "nat-lab",
		SwapMB:           1024,
	})
	if err != nil {
		t.Fatalf("ProvisionWorker: %v", err)
	}
	if wRes.MasterRPC != "100.64.0.10:4647" {
		t.Fatalf("expected worker to dial master 100.64.0.10:4647, got %q", wRes.MasterRPC)
	}
	wHCL := workerRunner.uploads["/etc/nomad.d/nomad.hcl"]
	if !strings.Contains(wHCL, `servers = ["100.64.0.10:4647"]`) || !strings.Contains(wHCL, "  network_interface = \"tailscale0\"") {
		t.Fatalf("unexpected worker HCL:\n%s", wHCL)
	}

	// Verify already-running Tailscale skips auth key requirement and TeardownNode uninstalls Nomad.
	reuseRunner := &fakeSSHRunner{tailscaleIP: "100.64.0.12"}
	ip, err := resolveTailscaleMeshIP(context.Background(), reuseRunner, "worker-02", "", config.SSHTarget{Host: "1.2.3.4", Port: 20250})
	if err != nil || ip != "100.64.0.12" {
		t.Fatalf("expected Tailscale reuse without key, got %q (%v)", ip, err)
	}
	if err := TeardownNode(context.Background(), reuseRunner, true); err != nil {
		t.Fatalf("TeardownNode: %v", err)
	}
	joined := strings.Join(reuseRunner.scripts, "\n")
	if !strings.Contains(joined, "rm -rf /etc/nomad.d /opt/nomad") || !strings.Contains(joined, "tailscale logout") {
		t.Fatalf("expected uninstall + tailscale logout scripts, got:\n%s", joined)
	}
}
