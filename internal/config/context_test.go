package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestParseSSHTarget(t *testing.T) {
	got, err := ParseSSHTarget("ubuntu@103.10.20.30:22145", 0, "")
	if err != nil {
		t.Fatalf("ParseSSHTarget: %v", err)
	}
	if got.User != "ubuntu" || got.Host != "103.10.20.30" || got.Port != 22145 {
		t.Fatalf("unexpected target: %+v", got)
	}

	override, err := ParseSSHTarget("root@10.0.0.5", 2222, "/tmp/key")
	if err != nil {
		t.Fatalf("ParseSSHTarget override: %v", err)
	}
	if override.Port != 2222 || override.KeyPath != "/tmp/key" {
		t.Fatalf("unexpected override: %+v", override)
	}

	if _, err := ParseSSHTarget("ubuntu@38.101.58.118:20187", 0, "/tmp/nonexistent-upnomad-key.pub"); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("expected .pub rejection when private key is missing, got: %v", err)
	}

	// Verify .pub automatically resolves to sibling private key when it exists, and alias/context inheritance works.
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	privKey := filepath.Join(tmp, "my_vm")
	if err := os.WriteFile(privKey, []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privKey+".pub", []byte("PUBLIC"), 0o644); err != nil {
		t.Fatal(err)
	}
	fromPub, err := ParseSSHTarget("my-alias", 0, privKey+".pub")
	if err != nil || fromPub.KeyPath != privKey || fromPub.Port != 0 {
		t.Fatalf("expected .pub auto-resolve and port=0 passthrough, got %+v (%v)", fromPub, err)
	}

	if err := UpsertVM(&VMSpec{
		Name:   "worker01",
		SSH:    SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
		Roles:  []string{"stock"},
		Env:    "staging",
		Region: "eu",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := &ContextSpec{Name: "lab", SSH: &SSHTarget{KeyPath: privKey}, TailscaleKey: "tskey-auth-saved"}
	resolved, saved, err := ResolveSSHTarget("worker01", 0, "", ctx)
	if err != nil || saved == nil || resolved.Host != "217.217.46.171" || resolved.Port != 20250 || resolved.KeyPath != privKey {
		t.Fatalf("unexpected ResolveSSHTarget(alias): %+v saved=%+v err=%v", resolved, saved, err)
	}
}

func TestContextStoreLifecycleAndPriority(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")
	t.Setenv("NOMAD_TOKEN", "")

	tokFile := filepath.Join(tmp, "tokens.yml")
	if err := os.WriteFile(tokFile, []byte("nomad_operator_token: tok-abc-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := LoadStore()
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	st.Contexts["nat-lab"] = &ContextSpec{
		Name:       "nat-lab",
		Datacenter: "lab",
		TokenFile:  tokFile,
	}
	st.Contexts["other"] = &ContextSpec{Name: "other", Datacenter: "dc2"}
	st.Current = "nat-lab"
	if err := SaveStore(st); err != nil {
		t.Fatalf("SaveStore: %v", err)
	}

	active, src, err := ResolveActiveContext("")
	if err != nil || active == nil || active.Name != "nat-lab" || src != "saved" {
		t.Fatalf("unexpected ResolveActiveContext(saved): active=%v src=%q err=%v", active, src, err)
	}

	tok, err := active.ResolveToken()
	if err != nil || tok != "tok-abc-123" {
		t.Fatalf("unexpected ResolveToken: %q err=%v", tok, err)
	}

	t.Setenv("UN_CONTEXT", "other")
	active, src, err = ResolveActiveContext("")
	if err != nil || active == nil || active.Name != "other" || src != "env UN_CONTEXT" {
		t.Fatalf("unexpected env override: active=%v src=%q err=%v", active, src, err)
	}

	active, src, err = ResolveActiveContext("all")
	if err != nil || active != nil || src != "flag -c" {
		t.Fatalf("expected nil context for -c all: active=%v src=%q err=%v", active, src, err)
	}
}

func TestVMStoreLegacyMigrationAndMultiRole(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)

	legacyYAML := `vms:
  mix:
    ssh:
      user: ubuntu
      host: 10.0.0.10
      port: 22
    role: master+worker
  spare:
    ssh:
      user: ubuntu
      host: 10.0.0.11
      port: 22
    role: stock
`
	path, err := VMsFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(legacyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadVMStore()
	if err != nil {
		t.Fatalf("LoadVMStore: %v", err)
	}
	mix := st.VMs["mix"]
	if !mix.HasRole("master") || !mix.HasRole("worker") || mix.RoleSummary() != "master,worker" {
		t.Fatalf("expected legacy master+worker migration, got %+v", mix)
	}
	mix.AddRole("db")
	if mix.RoleSummary() != "master,worker,db" {
		t.Fatalf("expected master,worker,db, got %q", mix.RoleSummary())
	}
	mix.RemoveRole("worker")
	if mix.RoleSummary() != "master,db" {
		t.Fatalf("expected master,db after removing worker, got %q", mix.RoleSummary())
	}
	if err := SaveVMStore(st); err != nil {
		t.Fatal(err)
	}
	rawVM, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(rawVM), generatedHeaderPrefix) {
		t.Fatalf("expected generated header in vms.yaml (%v):\n%s", err, string(rawVM))
	}
	if st.VMs["spare"].RoleSummary() != "stock" {
		t.Fatalf("expected stock, got %q", st.VMs["spare"].RoleSummary())
	}

	// Verify FindByNomadNode correlates Nomad node names & mesh IPs with VM aliases.
	st.VMs["dua"] = &VMSpec{
		Name:   "dua",
		Roles:  []string{"worker"},
		MeshIP: "100.107.61.39",
		SSH:    SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
	}
	st.VMs["satu"] = &VMSpec{
		Name:     "satu",
		Roles:    []string{"master"},
		NodeName: "master01",
		MeshIP:   "100.110.126.112",
		SSH:      SSHTarget{User: "ubuntu", Host: "38.101.58.118", Port: 20187},
	}
	if got := st.FindByNomadNode("worker-01", "100.107.61.39"); got == nil || got.Name != "dua" {
		t.Fatalf("expected FindByNomadNode to return dua by mesh IP, got %+v", got)
	}
	if got := st.FindByNomadNode("master01.global", "100.110.126.112"); got == nil || got.Name != "satu" {
		t.Fatalf("expected FindByNomadNode to return satu, got %+v", got)
	}
	if got := st.FindBySSHEndpoint("217.217.46.171", 20250, ""); got == nil || got.Name != "dua" {
		t.Fatalf("expected FindBySSHEndpoint to find dua, got %+v", got)
	}
}

func TestWriteFileAtomicLockedConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte("worker: " + string(rune('a'+id)) + "\n")
			if err := WriteFileAtomicLocked(path, payload, 0o600); err != nil {
				t.Errorf("concurrent write %d failed: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	raw, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(raw), "worker: ") {
		t.Fatalf("unexpected atomic locked file contents: %q err=%v", string(raw), err)
	}
}
