package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func runCLIForTest(args ...string) (string, string, error) {
	cmd := NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestCLIUnknownSubcommandAndMissingArgsDifferentiation(t *testing.T) {
	t.Run("group help without args succeeds", func(t *testing.T) {
		out, _, err := runCLIForTest("vm")
		if err != nil {
			t.Fatalf("expected nil error for `un vm`, got %v", err)
		}
		if !strings.Contains(out, "Available Commands:") || !strings.Contains(out, "register") {
			t.Fatalf("expected `un vm` help output, got:\n%s", out)
		}
	})

	t.Run("accidental extra arg or double prefix on parent command fails clearly", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "./bin/un", "vm", "register")
		if err == nil {
			t.Fatalf("expected error for unknown subcommand")
		}
		msg := err.Error()
		if !strings.Contains(msg, "unknown command \"./bin/un\" for `un vm`") || !strings.Contains(msg, "available subcommands:") {
			t.Fatalf("unexpected error message: %s", msg)
		}
	})

	t.Run("typo on parent command suggests matching subcommand", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "regster")
		if err == nil {
			t.Fatalf("expected error for typo subcommand")
		}
		if !strings.Contains(err.Error(), `did you mean "register"`) {
			t.Fatalf("expected typo suggestion, got: %v", err)
		}
	})

	t.Run("context parent rejects unknown subcommand", func(t *testing.T) {
		_, _, err := runCLIForTest("context", "bogus")
		if err == nil || !strings.Contains(err.Error(), "unknown command \"bogus\" for `un context`") {
			t.Fatalf("expected unknown command error on context, got: %v", err)
		}
	})

	t.Run("vm register with 0 args reports both missing placeholders", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register")
		if err == nil {
			t.Fatalf("expected missing args error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "<name>, <user@host[:port]>") {
			t.Fatalf("expected both missing placeholders, got: %s", msg)
		}
	})

	t.Run("vm register with 1 arg identifies missing SSH target and shows provided name and flags", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register", "dd")
		if err == nil {
			t.Fatalf("expected missing target error")
		}
		msg := err.Error()
		if !strings.Contains(msg, "missing required argument(s) <user@host[:port]>") ||
			!strings.Contains(msg, `<name>="dd"`) ||
			!strings.Contains(msg, "flags  :") ||
			!strings.Contains(msg, "--copy-id") {
			t.Fatalf("expected specific missing arg message with flags, got: %s", msg)
		}
		if strings.Contains(msg, "--role") {
			t.Fatalf("vm register should auto-detect role instead of exposing --role override, got: %s", msg)
		}
	})

	t.Run("vm register with too many args reports extra arg", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "register", "dd", "ubuntu@1.2.3.4", "extra")
		if err == nil || !strings.Contains(err.Error(), `unexpected extra argument(s) "extra"`) {
			t.Fatalf("expected extra arg error, got: %v", err)
		}
	})

	t.Run("zero-arg leaf command rejects stray positional arg", func(t *testing.T) {
		_, _, err := runCLIForTest("vm", "ls", "stray")
		if err == nil || !strings.Contains(err.Error(), `unexpected argument(s) "stray"`) {
			t.Fatalf("expected unexpected arg error on `un vm ls`, got: %v", err)
		}
	})
}

func TestCheckVMCollision(t *testing.T) {
	st := &config.VMStore{
		VMs: map[string]*config.VMSpec{
			"dua": {
				Name:    "dua",
				Roles:   []string{"stock"},
				Context: "lab",
				SSH:     config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
				MeshIP:  "100.107.61.39",
			},
		},
	}

	if err := checkVMCollision(st, "dua", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "", false); err == nil ||
		!strings.Contains(err.Error(), `VM alias "dua" is already registered`) {
		t.Fatalf("expected duplicate alias error, got: %v", err)
	}

	if err := checkVMCollision(st, "tiga", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "", false); err == nil ||
		!strings.Contains(err.Error(), `already registered under alias "dua"`) {
		t.Fatalf("expected duplicate SSH endpoint error, got: %v", err)
	}

	if err := checkVMCollision(st, "tiga", config.SSHTarget{User: "ubuntu", Host: "10.0.0.5", Port: 22}, "100.107.61.39", false); err == nil ||
		!strings.Contains(err.Error(), `mesh IP 100.107.61.39 is already registered under alias "dua"`) {
		t.Fatalf("expected duplicate mesh IP error, got: %v", err)
	}

	if err := checkVMCollision(st, "dua", config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250}, "100.107.61.39", true); err != nil {
		t.Fatalf("expected --force to bypass collision check, got: %v", err)
	}
}

func TestParseVMProbeOutput(t *testing.T) {
	masterOut := `TS_IP=100.110.126.112
NOMAD_ACTIVE=1
---NOMAD_HCL_BEGIN---
datacenter = "lab"
name = "master01"
server {
  enabled = true
  bootstrap_expect = 1
}
client {
  enabled = false
}
---NOMAD_HCL_END---`
	m := parseVMProbeOutput(masterOut)
	if len(m.Roles) != 1 || m.Roles[0] != "master" || m.MeshIP != "100.110.126.112" || m.NodeName != "master01" {
		t.Fatalf("expected [master] probe with node_name master01, got %+v", m)
	}

	workerOut := `TS_IP=100.107.61.39
NOMAD_ACTIVE=1
---NOMAD_HCL_BEGIN---
client {
  enabled = true
  host_network "mesh" {
    interface = "tailscale0"
  }
  meta {
    env    = "staging"
    region = "nat-lab"
  }
}
---NOMAD_HCL_END---`
	w := parseVMProbeOutput(workerOut)
	if len(w.Roles) != 1 || w.Roles[0] != "worker" || w.Env != "staging" || w.Region != "nat-lab" || w.MeshIP != "100.107.61.39" {
		t.Fatalf("expected [worker] probe with metadata, got %+v", w)
	}

	mixedOut := `TS_IP=100.64.0.99
NOMAD_ACTIVE=1
---NOMAD_HCL_BEGIN---
server {
  enabled = true
}
client {
  enabled = true
  meta {
    env    = "prod"
    region = "id-jkt"
  }
  reserved {
    memory = 384
  }
}
---NOMAD_HCL_END---
PG_ACTIVE=1`
	mx := parseVMProbeOutput(mixedOut)
	want := []string{"master", "worker", "db"}
	if strings.Join(mx.Roles, ",") != strings.Join(want, ",") || mx.Env != "prod" || mx.Region != "id-jkt" {
		t.Fatalf("expected %v probe, got %+v", want, mx)
	}

	if pg := parseVMProbeOutput("PG_ACTIVE=1\n"); strings.Join(pg.Roles, ",") != "db" {
		t.Fatalf("expected [db] probe, got %+v", pg)
	}
	if !strings.Contains(vmProbeScript, "upnomad-postgres") || !strings.Contains(vmProbeScript, "/opt/upnomad/postgres/docker-compose.yml") {
		t.Fatalf("vmProbeScript must detect Dockerized upnomad-postgres deployments")
	}
	if stock := parseVMProbeOutput("TS_IP=100.64.0.5\n"); strings.Join(stock.Roles, ",") != "stock" || stock.MeshIP != "100.64.0.5" {
		t.Fatalf("expected [stock] probe, got %+v", stock)
	}
}

func TestVMSetEnvAndRegionLabels(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)

	if err := config.UpsertVM(&config.VMSpec{
		Name:  "satu",
		Roles: []string{"master"},
		SSH:   config.SSHTarget{User: "ubuntu", Host: "38.101.58.118", Port: 20187},
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCLIForTest("vm", "set", "satu"); err == nil {
		t.Fatalf("expected error when no update flags are passed to `un vm set`")
	}

	out, _, err := runCLIForTest("vm", "set", "satu", "--env", "lab", "--region", "nat-lab")
	if err != nil || !strings.Contains(out, "env=lab region=nat-lab") {
		t.Fatalf("unexpected `un vm set` output: %q err=%v", out, err)
	}

	out, _, err = runCLIForTest("vm", "edit", "satu", "--clear-env", "--region", "de-fra")
	if err != nil || !strings.Contains(out, "env=- region=de-fra") {
		t.Fatalf("unexpected `un vm edit` output: %q err=%v", out, err)
	}

	out, _, err = runCLIForTest("vm", "set", "satu", "--region", "")
	if err != nil || !strings.Contains(out, "env=- region=-") {
		t.Fatalf("unexpected clear via empty string output: %q err=%v", out, err)
	}
}

func TestBuildMasterRowsVMAndVerbose(t *testing.T) {
	vmStore := &config.VMStore{
		VMs: map[string]*config.VMSpec{
			"satu": {
				Name:   "satu",
				MeshIP: "100.110.126.112",
				SSH:    config.SSHTarget{User: "ubuntu", Host: "38.101.58.118", Port: 20187},
			},
		},
	}
	members := []*api.AgentMember{
		{
			Name:   "master01.global",
			Addr:   "100.110.126.112",
			Port:   4648,
			Status: "alive",
			Tags:   map[string]string{"build": "2.0.7", "dc": "lab", "region": "global"},
		},
	}
	compact := buildMasterRows(members, "100.110.126.112:4647", vmStore, false)
	if len(compact) != 1 || compact[0][1] != "satu" || len(compact[0]) != 9 {
		t.Fatalf("unexpected compact master row: %+v", compact)
	}
	verbose := buildMasterRows(members, "100.110.126.112:4647", vmStore, true)
	if len(verbose) != 1 || verbose[0][1] != "satu" || verbose[0][2] != "ubuntu@38.101.58.118:20187" || len(verbose[0]) != 10 {
		t.Fatalf("unexpected verbose master row: %+v", verbose)
	}
}

func TestRevertOrRemoveVM(t *testing.T) {
	st := &config.VMStore{
		VMs: map[string]*config.VMSpec{
			"dua": {
				Name:     "dua",
				Roles:    []string{"worker"},
				NodeName: "worker-01",
				Context:  "lab",
				Env:      "staging",
				Region:   "nat-lab",
				MeshIP:   "100.107.61.39",
			},
			"hybrid": {
				Name:     "hybrid",
				Roles:    []string{"worker", "db"},
				NodeName: "worker-02",
				Context:  "lab",
				MeshIP:   "100.107.61.40",
			},
		},
	}

	// Default rm preserves dua as stock with MeshIP intact when tailscale stays active.
	revertOrRemoveVM(st, "dua", []string{"worker"}, false, false)
	if vm := st.VMs["dua"]; vm == nil || vm.RoleSummary() != "stock" || vm.Context != "" || vm.NodeName != "" || vm.MeshIP != "100.107.61.39" {
		t.Fatalf("expected dua to revert to stock, got %+v", vm)
	}

	// Removing worker with --remove-vm preserves hybrid because db role remains.
	revertOrRemoveVM(st, "hybrid", []string{"worker"}, true, false)
	if vm := st.VMs["hybrid"]; vm == nil || vm.RoleSummary() != "db" {
		t.Fatalf("expected hybrid to keep db role, got %+v", vm)
	}

	// Explicit --remove-vm deletes stock VM entry.
	revertOrRemoveVM(st, "dua", []string{"worker"}, true, true)
	if _, ok := st.VMs["dua"]; ok {
		t.Fatalf("expected dua to be deleted when removeVM=true")
	}

	// Verify rejectBareVMAlias warns cleanly instead of accepting VM alias for worker commands.
	vmStore := &config.VMStore{
		VMs: map[string]*config.VMSpec{
			"dua": {
				Name:     "dua",
				Roles:    []string{"worker"},
				NodeName: "worker-01",
			},
		},
	}
	err := rejectBareVMAlias(nil, vmStore, "rm", "dua")
	if err == nil || !strings.Contains(err.Error(), `is a VM alias`) || !strings.Contains(err.Error(), `un worker rm worker-01`) {
		t.Fatalf("expected VM alias warning directing to worker-01, got: %v", err)
	}
}

func TestDefaultNodeNameFromVMAlias(t *testing.T) {
	if got := defaultNodeNameForVM("worker", "dua"); got != "worker-dua" {
		t.Fatalf("expected worker-dua, got %q", got)
	}
	if got := defaultNodeNameForVM("master", "satu"); got != "master-satu" {
		t.Fatalf("expected master-satu, got %q", got)
	}
	if got := defaultNodeNameForVM("worker", "worker-01"); got != "worker-01" {
		t.Fatalf("expected worker-01 without double prefix, got %q", got)
	}

	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")

	if err := config.UpsertVM(&config.VMSpec{
		Name: "satu",
		SSH:  config.SSHTarget{User: "ubuntu", Host: "38.101.58.118", Port: 20187},
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.UpsertVM(&config.VMSpec{
		Name: "dua",
		SSH:  config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveStore(&config.Store{
		Current: "lab",
		Contexts: map[string]*config.ContextSpec{
			"lab": {Name: "lab", Datacenter: "lab", MeshIP: "100.110.126.112"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	mOut, _, err := runCLIForTest("master", "init", "satu", "--dry-run")
	if err != nil || !strings.Contains(mOut, `name       = "master-satu"`) {
		t.Fatalf("expected master-satu in dry-run HCL, err=%v\n%s", err, mOut)
	}
	wOut, _, err := runCLIForTest("worker", "add", "dua", "--dry-run")
	if err != nil || !strings.Contains(wOut, `name       = "worker-dua"`) {
		t.Fatalf("expected worker-dua in dry-run HCL, err=%v\n%s", err, wOut)
	}
}

func TestTunnelCLIListAndRemove(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)

	emptyOut, _, err := runCLIForTest("tunnel", "ls")
	if err != nil || !strings.Contains(emptyOut, "No managed tunnels") {
		t.Fatalf("unexpected empty `un tunnel ls`: %q err=%v", emptyOut, err)
	}

	if err := tunnel.SaveTunnelStore(&tunnel.TunnelStore{
		Tunnels: map[string]*tunnel.TunnelEntry{
			"db-stg": {
				Name:       "db-stg",
				Kind:       "db",
				Target:     "db-stg",
				SSHDest:    "ubuntu@217.217.46.171",
				LocalPort:  16432,
				RemotePort: 6432,
				PID:        999999,
				StartedAt:  time.Now().UTC(),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	lsOut, _, err := runCLIForTest("tunnel", "ls")
	if err != nil || !strings.Contains(lsOut, "db-stg") || !strings.Contains(lsOut, "stale") {
		t.Fatalf("unexpected `un tunnel ls`: %q err=%v", lsOut, err)
	}

	rmOut, _, err := runCLIForTest("tunnel", "rm", "db-stg")
	if err != nil || !strings.Contains(rmOut, `Stopped tunnel "db-stg"`) {
		t.Fatalf("unexpected `un tunnel rm`: %q err=%v", rmOut, err)
	}
}

func TestWorkloadCommandsHelpAndValidation(t *testing.T) {
	for _, pair := range []struct {
		args []string
		want string
	}{
		{[]string{"ls", "--help"}, "--project"},
		{[]string{"ps", "--help"}, "ALLOCATIONS"},
		{[]string{"inspect", "--help"}, "Inspect a Nomad job"},
		{[]string{"logs", "--help"}, "--stderr"},
		{[]string{"exec", "--help"}, "--tty"},
		{[]string{"ui", "--help"}, "--no-open"},
	} {
		out, _, err := runCLIForTest(pair.args...)
		if err != nil {
			t.Fatalf("help for %v failed: %v", pair.args, err)
		}
		if !strings.Contains(out, pair.want) && !strings.Contains(strings.ToUpper(out), strings.ToUpper(pair.want)) {
			t.Fatalf("help for %v missing %q:\n%s", pair.args, pair.want, out)
		}
	}

	if _, _, err := runCLIForTest("inspect"); err == nil || !strings.Contains(err.Error(), "<job>") {
		t.Fatalf("expected missing <job> error on `un inspect`, got: %v", err)
	}
	if _, _, err := runCLIForTest("logs"); err == nil || !strings.Contains(err.Error(), "<job>") {
		t.Fatalf("expected missing <job> error on `un logs`, got: %v", err)
	}
	if _, _, err := runCLIForTest("exec", "web-api"); err == nil || !strings.Contains(err.Error(), "<command>") {
		t.Fatalf("expected missing <command> error on `un exec`, got: %v", err)
	}
	if _, _, err := runCLIForTest("exec", "--", "ls"); err == nil || !strings.Contains(err.Error(), "missing required argument <job>") {
		t.Fatalf("expected missing <job> error on `un exec -- ls`, got: %v", err)
	}
	if _, _, err := runCLIForTest("ps", "a", "b"); err == nil || !strings.Contains(err.Error(), "unexpected extra argument(s)") {
		t.Fatalf("expected extra arg error on `un ps a b`, got: %v", err)
	}
}

func TestV02InitDeployRenderAndCaddySnippetOffline(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	if err := config.SaveStore(&config.Store{
		Current: "lab",
		Contexts: map[string]*config.ContextSpec{
			"lab": {
				Name:       "lab",
				Project:    "updeta",
				Datacenter: "lab",
				Env:        "staging",
				Region:     "nat-lab",
				MeshIP:     "100.110.126.112",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	manifestPath := filepath.Join(workDir, "un.yaml")
	envPath := filepath.Join(workDir, ".env")

	initOut, _, err := runCLIForTest(
		"init",
		"--name", "demo-app",
		"--image", "nginx:1.27-alpine",
		"--port", "8080",
		"--domain", "demo.updeta.id",
		"--file", manifestPath,
	)
	if err != nil || !strings.Contains(initOut, "Created "+manifestPath) {
		t.Fatalf("`un init` failed: %q err=%v", initOut, err)
	}

	if err := os.WriteFile(envPath, []byte("SECRET_KEY=super-secret-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedManifest := strings.Replace(string(rawManifest), "# env_file: .env", "env_file: .env", 1)
	if err := os.WriteFile(manifestPath, []byte(updatedManifest), 0644); err != nil {
		t.Fatal(err)
	}

	maskedHCL, _, err := runCLIForTest("deploy", manifestPath, "--render-only")
	if err != nil {
		t.Fatalf("`un deploy --render-only` failed: %v", err)
	}
	if !strings.Contains(maskedHCL, `"SECRET_KEY" = "***REDACTED***"`) || strings.Contains(maskedHCL, "super-secret-value") {
		t.Fatalf("expected redacted .env secret in `--render-only`, got:\n%s", maskedHCL)
	}

	revealedHCL, _, err := runCLIForTest("deploy", manifestPath, "--render-only", "--show-secrets")
	if err != nil {
		t.Fatalf("`un deploy --render-only --show-secrets` failed: %v", err)
	}
	if !strings.Contains(revealedHCL, `"SECRET_KEY" = "super-secret-value"`) {
		t.Fatalf("expected unmasked .env secret with `--show-secrets`, got:\n%s", revealedHCL)
	}

	snipFromYAML, _, err := runCLIForTest("caddy", "snippet", manifestPath)
	if err != nil || !strings.Contains(snipFromYAML, "demo.updeta.id {") {
		t.Fatalf("`un caddy snippet un.yaml` failed: %q err=%v", snipFromYAML, err)
	}

	snipOffline, _, err := runCLIForTest("caddy", "snippet", "--domain", "api.example.com", "--upstream", "100.107.61.39:24567")
	if err != nil || !strings.Contains(snipOffline, "reverse_proxy 100.107.61.39:24567") {
		t.Fatalf("`un caddy snippet --domain --upstream` failed: %q err=%v", snipOffline, err)
	}

	for _, pair := range []struct {
		args []string
		want string
	}{
		{[]string{"init", "--help"}, "--domain"},
		{[]string{"deploy", "--help"}, "--render-only"},
		{[]string{"scale", "--help"}, "<count>"},
		{[]string{"restart", "--help"}, "--alloc"},
		{[]string{"rollback", "--help"}, "--version"},
		{[]string{"stop", "--help"}, "--purge"},
		{[]string{"caddy", "--help"}, "snippet"},
	} {
		out, _, err := runCLIForTest(pair.args...)
		if err != nil || !strings.Contains(out, pair.want) {
			t.Fatalf("help check for %v failed: want %q got=%q err=%v", pair.args, pair.want, out, err)
		}
	}

	if _, _, err := runCLIForTest("scale", "web-api"); err == nil || !strings.Contains(err.Error(), "<count>") {
		t.Fatalf("expected missing <count> error on `un scale`, got: %v", err)
	}
	if _, _, err := runCLIForTest("stop"); err == nil || !strings.Contains(err.Error(), "<job>") {
		t.Fatalf("expected missing <job> error on `un stop`, got: %v", err)
	}
}

func TestV03V04V05CommandsHelpAndValidation(t *testing.T) {
	for _, pair := range []struct {
		args []string
		want string
	}{
		{[]string{"master", "init", "--help"}, "--login-server"},
		{[]string{"master", "init", "--help"}, "--servers"},
		{[]string{"master", "join", "--help"}, "--servers"},
		{[]string{"master", "preflight", "--help"}, "--wg-iface"},
		{[]string{"worker", "add", "--help"}, "--volume"},
		{[]string{"deploy", "--help"}, "--secrets-mode"},
		{[]string{"deploy", "--help"}, "--var-file"},
		{[]string{"deploy", "--help"}, "--wait-timeout"},
		{[]string{"db", "init-node", "--help"}, "--tls"},
		{[]string{"worker", "add", "--help"}, "--post-script"},
		{[]string{"context", "create", "--help"}, "--machine-hook"},
		{[]string{"doctor", "--help"}, "--cert-warn-days"},
		{[]string{"caddy", "sync", "--help"}, "--caddyfile"},
		{[]string{"backup", "--help"}, "--include-volumes"},
		{[]string{"restore", "--help"}, "--skip-raft"},
		{[]string{"mcp", "--help"}, "--read-only"},
	} {
		out, _, err := runCLIForTest(pair.args...)
		if err != nil || !strings.Contains(out, pair.want) {
			t.Fatalf("help check for %v failed: want %q got=%q err=%v", pair.args, pair.want, out, err)
		}
	}

	if _, _, err := runCLIForTest("master", "preflight"); err == nil || !strings.Contains(err.Error(), "<user@host[:port]|vm_alias>") {
		t.Fatalf("expected missing target error on `un master preflight`, got: %v", err)
	}
	if _, _, err := runCLIForTest("restore"); err == nil || !strings.Contains(err.Error(), "<bundle>") {
		t.Fatalf("expected missing <bundle> error on `un restore`, got: %v", err)
	}
}

func TestParseVMProbeAnsibleHostnameFallback(t *testing.T) {
	out := `TS_IP=100.118.26.45
HOST_NAME=app-server
NOMAD_ACTIVE=1
---NOMAD_HCL_BEGIN---
datacenter = "updeta"
server {
  enabled          = true # single server
  bootstrap_expect = 1
}
---NOMAD_HCL_END---
`
	res := parseVMProbeOutput(out)
	if len(res.Roles) != 1 || res.Roles[0] != "master" || res.NodeName != "app-server" || res.MeshIP != "100.118.26.45" {
		t.Fatalf("unexpected Ansible master probe result: %+v", res)
	}
}

func TestVMRenameCLI(t *testing.T) {
	t.Setenv("UN_CONFIG_DIR", t.TempDir())
	if err := config.UpsertVM(&config.VMSpec{
		Name:   "dua",
		Roles:  []string{"db"},
		SSH:    config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
		MeshIP: "100.107.61.39",
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCLIForTest("vm", "rename", "dua"); err == nil || !strings.Contains(err.Error(), "<new_name>") {
		t.Fatalf("expected missing <new_name> error, got: %v", err)
	}

	out, _, err := runCLIForTest("vm", "rename", "dua", "db-stg")
	if err != nil || !strings.Contains(out, `Renamed VM alias "dua" -> "db-stg"`) {
		t.Fatalf("`un vm rename` failed: %q err=%v", out, err)
	}

	st, err := config.LoadVMStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := st.VMs["dua"]; exists {
		t.Fatalf("old alias 'dua' should be removed")
	}
	if st.VMs["db-stg"] == nil || !st.VMs["db-stg"].HasRole("db") || st.VMs["db-stg"].MeshIP != "100.107.61.39" {
		t.Fatalf("renamed VM lost fields: %+v", st.VMs["db-stg"])
	}
}
