// Package provisioner installs and bootstraps Nomad Masters (servers) and
// Nomad Workers (clients) over SSH on Ubuntu/Debian hosts, including optional
// Tailscale mesh setup and Go-native crypto/x509 mTLS certificates.
package provisioner

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/pki"
	"github.com/updetalab/upnomad/internal/sshx"
)

const (
	DefaultNomadVersion = "2.0.7"
	DefaultSwapMB       = 1024
	remoteTLSDir        = "/etc/nomad.d/tls"
	remoteNomadHCL      = "/etc/nomad.d/nomad.hcl"
)

// MasterOptions configures `un master init`.
type MasterOptions struct {
	ContextName      string
	NodeName         string
	Datacenter       string
	Target           config.SSHTarget
	Mesh             string // "tailscale" | "none"
	TailscaleAuthKey string
	AdvertiseIP      string
	SwapMB           int
	NomadVersion     string
	DryRun           bool
	ForcePKI         bool
	SaveTailscaleKey bool
	OnStep           func(step, total int, label string)
}

// WorkerOptions configures `un worker add`.
type WorkerOptions struct {
	MasterContext    *config.ContextSpec
	NodeName         string
	Target           config.SSHTarget
	Mesh             string // "tailscale" | "none"
	TailscaleAuthKey string
	AdvertiseIP      string
	MasterRPCAddr    string
	Env              string
	Region           string
	SwapMB           int
	NomadVersion     string
	DryRun           bool
	OnStep           func(step, total int, label string)
}

func reportStep(cb func(step, total int, label string), step, total int, label string) {
	if cb != nil {
		cb(step, total, label)
	}
}

// MasterResult summarizes a provisioned Nomad Master and its local artifacts.
type MasterResult struct {
	ContextName string
	ClusterDir  string
	CACertPath  string
	TokenPath   string
	AdvertiseIP string
	MeshIP      string
	HCL         string
}

// WorkerResult summarizes a provisioned Nomad Worker.
type WorkerResult struct {
	NodeName    string
	AdvertiseIP string
	MeshIP      string
	MasterRPC   string
	HCL         string
}

// RenderMasterHCL builds the `/etc/nomad.d/nomad.hcl` configuration for a dedicated Nomad server.
func RenderMasterHCL(datacenter, nodeName, advertiseIP string, verifyHTTPSClient bool) string {
	return fmt.Sprintf(`# Managed by upnomad (v0.0.1) — Nomad server-only config
datacenter = %q
region     = "global"
data_dir   = "/opt/nomad/data"
name       = %q

bind_addr = "0.0.0.0"

advertise {
  http = "%s:4646"
  rpc  = "%s:4647"
  serf = "%s:4648"
}

server {
  enabled          = true
  bootstrap_expect = 1
}

client {
  enabled = false
}

acl {
  enabled = true
}

tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/ca.pem"
  cert_file = "/etc/nomad.d/tls/server.pem"
  key_file  = "/etc/nomad.d/tls/server-key.pem"

  verify_server_hostname = true
  verify_https_client    = %t
}
`, datacenter, nodeName, advertiseIP, advertiseIP, advertiseIP, verifyHTTPSClient)
}

// RenderWorkerHCL builds `/etc/nomad.d/nomad.hcl` for a Docker-capable Nomad client.
func RenderWorkerHCL(opts WorkerOptions, workerIP, masterRPC string) string {
	useTailscale := opts.Mesh == "tailscale"
	ifaceBlock := ""
	hostMeshBlock := ""
	bindAddr := "0.0.0.0"
	if useTailscale {
		bindAddr = workerIP
		ifaceBlock = "\n  network_interface = \"tailscale0\""
		hostMeshBlock = `
  host_network "mesh" {
    interface = "tailscale0"
  }
`
	}

	env := opts.Env
	if env == "" {
		env = "staging"
	}
	region := opts.Region
	if region == "" {
		region = "default"
	}
	dc := opts.MasterContext.Datacenter
	if dc == "" {
		dc = "lab"
	}

	return fmt.Sprintf(`# Managed by upnomad (v0.0.1) — Nomad worker config
datacenter = %q
region     = "global"
data_dir   = "/opt/nomad/data"
name       = %q

bind_addr = %q

advertise {
  http = "%s:4646"
  rpc  = "%s:4647"
  serf = "%s:4648"
}

client {
  enabled = true
  servers = [%q]%s
%s
  meta {
    env    = %q
    region = %q
  }
}

plugin "docker" {
  config {
    allow_privileged = false
  }
}

acl {
  enabled = true
}

tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/ca.pem"
  cert_file = "/etc/nomad.d/tls/client.pem"
  key_file  = "/etc/nomad.d/tls/client-key.pem"

  verify_server_hostname = true
  verify_https_client    = true
}
`, dc, opts.NodeName, bindAddr, workerIP, workerIP, workerIP, masterRPC, ifaceBlock, hostMeshBlock, env, region)
}

// ProvisionMaster installs Tailscale (optional), mTLS PKI, Nomad Server, and bootstraps ACL.
func ProvisionMaster(ctx context.Context, runner sshx.Runner, opts MasterOptions) (*MasterResult, error) {
	if opts.ContextName == "" {
		opts.ContextName = "lab"
	}
	if opts.NodeName == "" {
		opts.NodeName = "master-01"
	}
	if opts.Datacenter == "" {
		opts.Datacenter = opts.ContextName
	}
	if opts.NomadVersion == "" {
		opts.NomadVersion = DefaultNomadVersion
	}

	cfgDir, err := config.ConfigDir()
	if err != nil {
		return nil, err
	}
	clusterDir := filepath.Join(cfgDir, "clusters", opts.ContextName)
	pkiDir := filepath.Join(clusterDir, "pki")
	tokenPath := filepath.Join(clusterDir, "token")

	if opts.DryRun {
		adv := opts.AdvertiseIP
		if adv == "" {
			if opts.Mesh == "tailscale" {
				adv = "<tailscale_ipv4>"
			} else {
				adv = opts.Target.Host
			}
		}
		hcl := RenderMasterHCL(opts.Datacenter, opts.NodeName, adv, false)
		return &MasterResult{
			ContextName: opts.ContextName,
			ClusterDir:  clusterDir,
			CACertPath:  filepath.Join(pkiDir, "ca.pem"),
			TokenPath:   tokenPath,
			AdvertiseIP: adv,
			HCL:         hcl,
		}, nil
	}

	const totalSteps = 6
	reportStep(opts.OnStep, 1, totalSteps, "Preparing base system & swap")
	if _, err := runner.Run(ctx, BaseSystemScript(opts.SwapMB)); err != nil {
		return nil, fmt.Errorf("prepare base system: %w", err)
	}

	var meshIP string
	advertiseIP := opts.AdvertiseIP
	if opts.Mesh == "tailscale" {
		reportStep(opts.OnStep, 2, totalSteps, "Installing Tailscale and joining mesh")
		ip, err := resolveTailscaleMeshIP(ctx, runner, opts.NodeName, opts.TailscaleAuthKey, opts.Target)
		if err != nil {
			return nil, err
		}
		meshIP = ip
		if advertiseIP == "" {
			advertiseIP = meshIP
		}
	} else {
		reportStep(opts.OnStep, 2, totalSteps, "Resolving advertise IP")
		if advertiseIP == "" {
			advertiseIP = opts.Target.Host
		}
	}

	reportStep(opts.OnStep, 3, totalSteps, "Generating mTLS CA and server certificates")
	caCert, caKey, err := ensureCA(pkiDir, opts.ForcePKI)
	if err != nil {
		return nil, err
	}

	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, candidate := range []string{advertiseIP, meshIP, opts.Target.Host} {
		if parsed := net.ParseIP(candidate); parsed != nil {
			ips = append(ips, parsed)
		}
	}
	srvCert, srvKey, err := pki.IssueLeaf(caCert, caKey, pki.LeafSpec{
		CommonName:  "server.global.nomad",
		DNSNames:    []string{"server.global.nomad", "localhost", opts.NodeName},
		IPAddresses: ips,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := pki.SavePair(pkiDir, "server", srvCert, srvKey); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 4, totalSteps, "Installing Nomad "+opts.NomadVersion+" and uploading mTLS config")
	if _, err := runner.Run(ctx, NomadInstallScript(opts.NomadVersion)); err != nil {
		return nil, fmt.Errorf("install nomad binary: %w", err)
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "ca.pem"), "0644", caCert); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "server.pem"), "0644", srvCert); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "server-key.pem"), "0600", srvKey); err != nil {
		return nil, err
	}

	hcl := RenderMasterHCL(opts.Datacenter, opts.NodeName, advertiseIP, false)
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 5, totalSteps, "Starting Nomad server & firewall")
	rpcRule := fmt.Sprintf("ufw allow 4647/tcp || true")
	if opts.Mesh == "tailscale" {
		rpcRule = "ufw allow in on tailscale0 to any port 4647 proto tcp || true"
	}
	if _, err := runner.Run(ctx, SystemdAndFirewallScript(opts.Target.Port, rpcRule)); err != nil {
		return nil, fmt.Errorf("start nomad server: %w", err)
	}

	reportStep(opts.OnStep, 6, totalSteps, "Bootstrapping Nomad ACL & saving context")
	secretID, err := bootstrapACLRemote(ctx, runner, tokenPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(clusterDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(tokenPath, []byte(secretID+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("save operator token: %w", err)
	}

	st, err := config.LoadStore()
	if err != nil {
		return nil, err
	}
	sshCopy := opts.Target
	savedTSKey := ""
	if opts.SaveTailscaleKey && strings.TrimSpace(opts.TailscaleAuthKey) != "" {
		savedTSKey = strings.TrimSpace(opts.TailscaleAuthKey)
	}
	st.Contexts[opts.ContextName] = &config.ContextSpec{
		Name:         opts.ContextName,
		Description:  fmt.Sprintf("Nomad Master %s (%s)", opts.NodeName, opts.Mesh),
		Datacenter:   opts.Datacenter,
		SSH:          &sshCopy,
		CACert:       filepath.Join(pkiDir, "ca.pem"),
		TokenFile:    tokenPath,
		ClusterDir:   clusterDir,
		MeshIP:       meshIP,
		TailscaleKey: savedTSKey,
	}
	st.Current = opts.ContextName
	if err := config.SaveStore(st); err != nil {
		return nil, err
	}
	if err := config.UpsertVM(&config.VMSpec{
		Name:    opts.NodeName,
		SSH:     sshCopy,
		Role:    "master",
		Context: opts.ContextName,
		MeshIP:  meshIP,
	}); err != nil {
		return nil, err
	}

	return &MasterResult{
		ContextName: opts.ContextName,
		ClusterDir:  clusterDir,
		CACertPath:  filepath.Join(pkiDir, "ca.pem"),
		TokenPath:   tokenPath,
		AdvertiseIP: advertiseIP,
		MeshIP:      meshIP,
		HCL:         hcl,
	}, nil
}

// ProvisionWorker installs Docker, Tailscale (optional), client mTLS certs, and joins the Master.
func ProvisionWorker(ctx context.Context, runner sshx.Runner, opts WorkerOptions) (*WorkerResult, error) {
	if opts.MasterContext == nil {
		return nil, fmt.Errorf("active Master context is required (pass -c <context> or run `un master init` first)")
	}
	if opts.NodeName == "" {
		opts.NodeName = "worker-01"
	}
	if opts.NomadVersion == "" {
		opts.NomadVersion = DefaultNomadVersion
	}

	masterRPC := strings.TrimSpace(opts.MasterRPCAddr)
	if masterRPC == "" {
		switch {
		case opts.Mesh == "tailscale" && opts.MasterContext.MeshIP != "":
			masterRPC = opts.MasterContext.MeshIP + ":4647"
		case opts.MasterContext.SSH != nil && opts.MasterContext.SSH.Host != "":
			masterRPC = opts.MasterContext.SSH.Host + ":4647"
		default:
			return nil, fmt.Errorf("cannot determine master RPC address (specify --master-rpc)")
		}
	}

	if opts.DryRun {
		workerIP := opts.AdvertiseIP
		if workerIP == "" {
			if opts.Mesh == "tailscale" {
				workerIP = "<worker_tailscale_ipv4>"
			} else {
				workerIP = opts.Target.Host
			}
		}
		hcl := RenderWorkerHCL(opts, workerIP, masterRPC)
		return &WorkerResult{
			NodeName:    opts.NodeName,
			AdvertiseIP: workerIP,
			MasterRPC:   masterRPC,
			HCL:         hcl,
		}, nil
	}

	if opts.MasterContext.ClusterDir == "" {
		return nil, fmt.Errorf("context %q has no cluster_dir / CA key to sign worker mTLS certs", opts.MasterContext.Name)
	}

	pkiDir := filepath.Join(opts.MasterContext.ClusterDir, "pki")
	caCert, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem"))
	if err != nil {
		return nil, fmt.Errorf("read CA cert: %w", err)
	}
	caKey, err := os.ReadFile(filepath.Join(pkiDir, "ca-key.pem"))
	if err != nil {
		return nil, fmt.Errorf("read CA private key: %w", err)
	}

	const totalSteps = 6
	reportStep(opts.OnStep, 1, totalSteps, "Preparing base system & swap")
	if _, err := runner.Run(ctx, BaseSystemScript(opts.SwapMB)); err != nil {
		return nil, fmt.Errorf("prepare worker system: %w", err)
	}

	reportStep(opts.OnStep, 2, totalSteps, "Installing Docker Engine")
	if _, err := runner.Run(ctx, DockerInstallScript(false)); err != nil {
		return nil, fmt.Errorf("install docker: %w", err)
	}

	var meshIP string
	workerIP := opts.AdvertiseIP
	if opts.Mesh == "tailscale" {
		reportStep(opts.OnStep, 3, totalSteps, "Installing Tailscale and joining mesh")
		ip, err := resolveTailscaleMeshIP(ctx, runner, opts.NodeName, opts.TailscaleAuthKey, opts.Target)
		if err != nil {
			return nil, err
		}
		meshIP = ip
		if workerIP == "" {
			workerIP = meshIP
		}
	} else {
		reportStep(opts.OnStep, 3, totalSteps, "Resolving worker IP")
		if workerIP == "" {
			workerIP = opts.Target.Host
		}
	}

	reportStep(opts.OnStep, 4, totalSteps, "Signing worker mTLS certificate")
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, candidate := range []string{workerIP, meshIP, opts.Target.Host} {
		if parsed := net.ParseIP(candidate); parsed != nil {
			ips = append(ips, parsed)
		}
	}
	cliCert, cliKey, err := pki.IssueLeaf(caCert, caKey, pki.LeafSpec{
		CommonName:  "client.global.nomad",
		DNSNames:    []string{"client.global.nomad", "localhost", opts.NodeName},
		IPAddresses: ips,
	})
	if err != nil {
		return nil, err
	}
	workerPKIDir := filepath.Join(pkiDir, "workers", opts.NodeName)
	if _, _, err := pki.SavePair(workerPKIDir, "client", cliCert, cliKey); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 5, totalSteps, "Installing Nomad "+opts.NomadVersion+" and uploading config")
	if _, err := runner.Run(ctx, NomadInstallScript(opts.NomadVersion)); err != nil {
		return nil, fmt.Errorf("install nomad binary: %w", err)
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "ca.pem"), "0644", caCert); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "client.pem"), "0644", cliCert); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "client-key.pem"), "0600", cliKey); err != nil {
		return nil, err
	}

	hcl := RenderWorkerHCL(opts, workerIP, masterRPC)
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 6, totalSteps, "Starting Nomad worker & firewall")
	rpcRule := "true"
	if opts.Mesh == "tailscale" {
		rpcRule = "ufw allow in on tailscale0 to any port 4646:4648 proto tcp || true"
	}
	if _, err := runner.Run(ctx, SystemdAndFirewallScript(opts.Target.Port, rpcRule)); err != nil {
		return nil, fmt.Errorf("start nomad worker: %w", err)
	}

	if err := config.UpsertVM(&config.VMSpec{
		Name:    opts.NodeName,
		SSH:     opts.Target,
		Role:    "worker",
		Context: opts.MasterContext.Name,
		Env:     opts.Env,
		Region:  opts.Region,
		MeshIP:  meshIP,
	}); err != nil {
		return nil, err
	}

	return &WorkerResult{
		NodeName:    opts.NodeName,
		AdvertiseIP: workerIP,
		MeshIP:      meshIP,
		MasterRPC:   masterRPC,
		HCL:         hcl,
	}, nil
}

func resolveTailscaleMeshIP(ctx context.Context, runner sshx.Runner, nodeName, authKey string, target config.SSHTarget) (string, error) {
	existing, _ := runner.Run(ctx, "tailscale ip -4 2>/dev/null | head -n1 || true")
	existing = strings.TrimSpace(lastNonEmptyLine(existing))
	if net.ParseIP(existing) != nil && strings.HasPrefix(existing, "100.") {
		return existing, nil
	}
	if strings.TrimSpace(authKey) == "" {
		portHint := ""
		if target.Port > 0 && target.Port != 22 {
			portHint = fmt.Sprintf("  note: non-standard SSH port %d detected (likely NAT VPS) — Tailscale mesh is recommended.\n", target.Port)
		}
		return "", fmt.Errorf(
			"--mesh tailscale requires a Tailscale auth key (Tailscale is not yet active on %s):\n"+
				"%s"+
				"  1. Create a reusable pre-authorized key at https://login.tailscale.com/admin/settings/keys\n"+
				"  2. Pass `--tailscale-key tskey-auth-...` or `export TS_AUTHKEY=tskey-auth-...` (saved in context for workers)\n"+
				"  (Or pass `--mesh none` if nodes can reach each other directly without Tailscale)",
			target.Host, portHint,
		)
	}
	out, err := runner.Run(ctx, TailscaleSetupScript(nodeName, authKey))
	if err != nil {
		return "", fmt.Errorf("setup tailscale: %w", err)
	}
	meshIP := strings.TrimSpace(lastNonEmptyLine(out))
	if net.ParseIP(meshIP) == nil {
		return "", fmt.Errorf("unexpected tailscale IPv4 output: %q", out)
	}
	return meshIP, nil
}

func ensureCA(pkiDir string, force bool) ([]byte, []byte, error) {
	caCertPath := filepath.Join(pkiDir, "ca.pem")
	caKeyPath := filepath.Join(pkiDir, "ca-key.pem")
	if !force {
		certBytes, err1 := os.ReadFile(caCertPath)
		keyBytes, err2 := os.ReadFile(caKeyPath)
		if err1 == nil && err2 == nil {
			return certBytes, keyBytes, nil
		}
	}
	certPEM, keyPEM, err := pki.GenerateCA("upnomad-ca", 3650)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := pki.SavePair(pkiDir, "ca", certPEM, keyPEM); err != nil {
		return nil, nil, err
	}
	return certPEM, keyPEM, nil
}

var secretIDRe = regexp.MustCompile(`(?im)^Secret ID\s*=\s*([0-9a-f-]+)`)

func bootstrapACLRemote(ctx context.Context, runner sshx.Runner, existingTokenPath string) (string, error) {
	out, err := runner.Run(ctx, `
set -euo pipefail
for i in $(seq 1 30); do
  if NOMAD_ADDR=https://127.0.0.1:4646 NOMAD_CACERT=/etc/nomad.d/tls/ca.pem nomad server members >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
NOMAD_ADDR=https://127.0.0.1:4646 NOMAD_CACERT=/etc/nomad.d/tls/ca.pem nomad acl bootstrap 2>&1 || true
`)
	if err != nil {
		return "", err
	}
	if m := secretIDRe.FindStringSubmatch(out); len(m) == 2 {
		return strings.TrimSpace(m[1]), nil
	}
	if strings.Contains(out, "ACL bootstrap already done") {
		if existing, readErr := os.ReadFile(existingTokenPath); readErr == nil {
			tok := strings.TrimSpace(string(existing))
			if tok != "" {
				return tok, nil
			}
		}
		return "", fmt.Errorf("ACL already bootstrapped on remote host and no local token found at %s", existingTokenPath)
	}
	return "", fmt.Errorf("unexpected nomad acl bootstrap output:\n%s", out)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if v := strings.TrimSpace(lines[i]); v != "" {
			return v
		}
	}
	return ""
}
