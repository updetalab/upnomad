package provisioner

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"slices"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

type fakeSSHRunner struct {
	tailscaleIP  string
	specsOut     string
	nomadPresent bool
	scripts      []string
	uploads      map[string]string
}

func (f *fakeSSHRunner) Run(_ context.Context, script string) (string, error) {
	return f.RunCmd(context.Background(), "bash -se", script)
}

func (f *fakeSSHRunner) RunCmd(_ context.Context, _ string, stdin string) (string, error) {
	f.scripts = append(f.scripts, stdin)
	if strings.Contains(stdin, "SUDO_OK=") && strings.Contains(stdin, "DISK_FREE_MB=") {
		return "OS=Ubuntu 24.04 (x86_64)\nOS_ID=ubuntu\nSUDO_OK=1\nRAM_MB=2048\nSWAP_MB=1024\nCPU_CORES=2\nDISK_FREE_MB=10000\nBUSY_PORTS=\nTS_BIN=1\nWG_IP=\nSYSTEMCTL_OK=1\n", nil
	}
	if strings.Contains(stdin, "NOMAD_PRESENT=1") {
		if f.nomadPresent {
			return "NOMAD_PRESENT=1\n", nil
		}
		return "", nil
	}
	if strings.Contains(stdin, "MemTotal:") && strings.Contains(stdin, "nproc") {
		if f.specsOut != "" {
			return f.specsOut, nil
		}
		return "2048\n2\n", nil
	}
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

	// Re-running ProvisionWorker on the same VM without --force must fail fast.
	_, dupErr := ProvisionWorker(context.Background(), workerRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "worker-01",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.4", Port: 22146},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
	})
	if dupErr == nil || !strings.Contains(dupErr.Error(), "already provisioned as Nomad Worker") {
		t.Fatalf("expected duplicate worker rejection without --force, got: %v", dupErr)
	}
	// Passing Force: true overrides cleanly.
	if _, err := ProvisionWorker(context.Background(), workerRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "worker-01",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.4", Port: 22146},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
		Force:            true,
	}); err != nil {
		t.Fatalf("expected Force: true to re-provision worker cleanly, got: %v", err)
	}

	liveRunner := &fakeSSHRunner{tailscaleIP: "100.64.0.88", nomadPresent: true}
	_, liveErr := ProvisionWorker(context.Background(), liveRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "worker-unlisted",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.99", Port: 22},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
	})
	if liveErr == nil || !strings.Contains(liveErr.Error(), "already installed/active") {
		t.Fatalf("expected live SSH NOMAD_PRESENT rejection, got: %v", liveErr)
	}

	// Reject ambiguous node names colliding with VM aliases or other active Nomad machines.
	if err := config.UpsertVM(&config.VMSpec{
		Name:  "tiga",
		Roles: []string{"stock"},
		SSH:   config.SSHTarget{User: "ubuntu", Host: "103.1.2.150", Port: 22},
	}); err != nil {
		t.Fatal(err)
	}
	_, aliasCollErr := ProvisionWorker(context.Background(), liveRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "tiga",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.150", Port: 22},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
	})
	if aliasCollErr == nil || !strings.Contains(aliasCollErr.Error(), "matches VM alias") {
		t.Fatalf("expected node name vs VM alias collision error, got: %v", aliasCollErr)
	}
	if err := config.UpsertVM(&config.VMSpec{
		Name:     "empat",
		Roles:    []string{"worker"},
		NodeName: "worker-empat",
		Context:  active.Name,
		SSH:      config.SSHTarget{User: "ubuntu", Host: "103.1.2.151", Port: 22},
	}); err != nil {
		t.Fatal(err)
	}
	_, usedCollErr := ProvisionWorker(context.Background(), liveRunner, WorkerOptions{
		MasterContext:    active,
		NodeName:         "worker-empat",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.150", Port: 22},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
	})
	if usedCollErr == nil || !strings.Contains(usedCollErr.Error(), "already used by VM") {
		t.Fatalf("expected duplicate Nomad node name collision error, got: %v", usedCollErr)
	}
}

func TestValidateMixedMasterSpecsAndToggle(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")

	// 1. 1 GB VPS (~956 MB in /proc/meminfo) should be rejected unless ForceSpecs is true.
	lowRunner := &fakeSSHRunner{
		tailscaleIP: "100.64.0.20",
		specsOut:    "956\n1\n",
	}
	_, err := ProvisionMaster(context.Background(), lowRunner, MasterOptions{
		ContextName:      "low-lab",
		NodeName:         "master-low",
		Datacenter:       "lab",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.10", Port: 20187},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
		WithWorker:       true,
		Env:              "staging",
		Region:           "nat-lab",
	})
	if err == nil || !strings.Contains(err.Error(), "insufficient Master VPS specs") {
		t.Fatalf("expected insufficient specs error on 956MB master, got %v", err)
	}
	if len(lowRunner.scripts) != 3 {
		t.Fatalf("expected fast fail after 3 preflight checks only, ran %d scripts", len(lowRunner.scripts))
	}

	// 2. Forcing mixed mode on 1 GB should succeed and issue a cert containing client.global.nomad SAN.
	if _, err := ProvisionMaster(context.Background(), lowRunner, MasterOptions{
		ContextName:      "forced-lab",
		NodeName:         "master-forced",
		Datacenter:       "lab",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.10", Port: 20187},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
		WithWorker:       true,
		Env:              "prod",
		Region:           "id-jkt",
		ForceSpecs:       true,
	}); err != nil {
		t.Fatalf("ProvisionMaster --with-worker --force: %v", err)
	}
	mixedHCL := lowRunner.uploads["/etc/nomad.d/nomad.hcl"]
	for _, want := range []string{`enabled = true`, `memory = 384`, `plugin "docker"`, `env    = "prod"`, `region = "id-jkt"`, `bind_addr = "0.0.0.0"`} {
		if !strings.Contains(mixedHCL, want) {
			t.Fatalf("mixed HCL missing %q:\n%s", want, mixedHCL)
		}
	}
	block, _ := pem.Decode([]byte(lowRunner.uploads["/etc/nomad.d/tls/server.pem"]))
	if block == nil {
		t.Fatalf("failed to decode server.pem")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse server.pem: %v", err)
	}
	if !slices.Contains(cert.DNSNames, "client.global.nomad") || !slices.Contains(cert.DNSNames, "server.global.nomad") {
		t.Fatalf("expected both server.global.nomad and client.global.nomad SANs, got %v", cert.DNSNames)
	}

	// 3. Dedicated 2 GB Master -> EnableMasterWorker -> DisableMasterWorker roundtrip.
	okRunner := &fakeSSHRunner{
		tailscaleIP: "100.64.0.30",
		specsOut:    "1950\n2\n",
	}
	if _, err := ProvisionMaster(context.Background(), okRunner, MasterOptions{
		ContextName:      "two-gb",
		NodeName:         "master-2g",
		Datacenter:       "lab",
		Target:           config.SSHTarget{User: "ubuntu", Host: "103.1.2.11", Port: 22},
		Mesh:             "tailscale",
		TailscaleAuthKey: "tskey-auth-mock",
	}); err != nil {
		t.Fatalf("ProvisionMaster 2GB: %v", err)
	}
	active, _, err := config.ResolveActiveContext("")
	if err != nil || active.MasterNode != "master-2g" {
		t.Fatalf("expected active context MasterNode master-2g, got %+v (%v)", active, err)
	}
	if _, err := EnableMasterWorker(context.Background(), okRunner, MasterWorkerOptions{
		MasterContext: active,
		Env:           "staging",
		Region:        "sg-01",
	}); err != nil {
		t.Fatalf("EnableMasterWorker: %v", err)
	}
	if !strings.Contains(okRunner.uploads["/etc/nomad.d/nomad.hcl"], `region = "sg-01"`) {
		t.Fatalf("expected mixed HCL after EnableMasterWorker, got:\n%s", okRunner.uploads["/etc/nomad.d/nomad.hcl"])
	}
	if _, err := DisableMasterWorker(context.Background(), okRunner, nil, MasterWorkerOptions{
		MasterContext: active,
	}); err != nil {
		t.Fatalf("DisableMasterWorker: %v", err)
	}
	if !strings.Contains(okRunner.uploads["/etc/nomad.d/nomad.hcl"], "enabled = false") {
		t.Fatalf("expected server-only HCL after DisableMasterWorker, got:\n%s", okRunner.uploads["/etc/nomad.d/nomad.hcl"])
	}
}
