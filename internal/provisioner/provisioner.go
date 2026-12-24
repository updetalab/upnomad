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
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/pki"
	"github.com/updetalab/upnomad/internal/sshx"
)

const (
	DefaultNomadVersion    = "2.0.7"
	DefaultSwapMB          = 1024
	MinMixedMasterRAMMB    = 1800
	MinMixedMasterCPUCores = 1
	MixedMasterReservedMB  = 384
	remoteTLSDir           = "/etc/nomad.d/tls"
	remoteNomadHCL         = "/etc/nomad.d/nomad.hcl"
)

// HostSpecs holds detected hardware resources from a remote Linux VPS.
type HostSpecs struct {
	RAMMB    int
	CPUCores int
}

// MasterOptions configures `un master init`.
type MasterOptions struct {
	ContextName      string
	NodeName         string
	Datacenter       string
	Target           config.SSHTarget
	Mesh             string // "tailscale" | "headscale" | "wireguard" | "none"
	TailscaleAuthKey string
	LoginServer      string
	WGInterface      string
	AdvertiseIP      string
	SwapMB           int
	NomadVersion     string
	BootstrapExpect  int
	RetryJoin        []string
	MasterContext    *config.ContextSpec // Used by `un master join`
	WithWorker       bool
	HostVolumes      map[string]string
	Env              string
	Region           string
	PostScript       string
	SkipPreflight    bool
	ForceSpecs       bool
	Force            bool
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
	Mesh             string // "tailscale" | "headscale" | "wireguard" | "none"
	TailscaleAuthKey string
	LoginServer      string
	WGInterface      string
	AdvertiseIP      string
	MasterRPCAddr    string
	Env              string
	Region           string
	SwapMB           int
	NomadVersion     string
	PostScript       string
	SkipPreflight    bool
	HostVolumes      map[string]string
	Force            bool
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
	Preflight   *PreflightReport
}

// WorkerResult summarizes a provisioned Nomad Worker.
type WorkerResult struct {
	NodeName    string
	AdvertiseIP string
	MeshIP      string
	MasterRPC   string
	HCL         string
	Preflight   *PreflightReport
}

func meshInterfaceName(mesh, wgIface string) string {
	switch strings.ToLower(strings.TrimSpace(mesh)) {
	case "tailscale", "headscale":
		return "tailscale0"
	case "wireguard":
		if strings.TrimSpace(wgIface) != "" {
			return strings.TrimSpace(wgIface)
		}
		return "wg0"
	default:
		return ""
	}
}

// RenderMasterHCL builds `/etc/nomad.d/nomad.hcl` for a dedicated server-only Nomad Master.
func RenderMasterHCL(datacenter, nodeName, advertiseIP string, verifyHTTPSClient bool) string {
	return RenderMasterConfig(MasterOptions{
		Datacenter: datacenter,
		NodeName:   nodeName,
	}, advertiseIP, verifyHTTPSClient)
}

// RenderMasterConfig builds `/etc/nomad.d/nomad.hcl` for either server-only or mixed Master+Worker mode.
func RenderMasterConfig(opts MasterOptions, advertiseIP string, verifyHTTPSClient bool) string {
	clientBlock := "client {\n  enabled = false\n}"
	dockerPlugin := ""
	roleComment := "Nomad server-only config"
	bindAddr := "0.0.0.0"

	if opts.WithWorker {
		roleComment = "Nomad mixed server+worker config"
		env := opts.Env
		if env == "" {
			env = "staging"
		}
		region := opts.Region
		if region == "" {
			region = "default"
		}
		ifaceLine := ""
		meshNetBlock := ""
		if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
			ifaceLine = fmt.Sprintf("\n  network_interface = %q", iface)
			meshNetBlock = fmt.Sprintf("\n  host_network \"mesh\" {\n    interface = %q\n  }\n", iface)
		}
		volBlock := renderHostVolumesHCL(opts.HostVolumes, "  ")
		clientBlock = fmt.Sprintf(`client {
  enabled = true%s
%s
  meta {
    env    = %q
    region = %q
  }
%s
  reserved {
    memory = %d
  }
}`, ifaceLine, meshNetBlock, env, region, volBlock, MixedMasterReservedMB)
		dockerPlugin = `
plugin "docker" {
  config {
    allow_privileged = false
    volumes {
      enabled = true
    }
  }
}
`
	}

	bootstrapExpect := opts.BootstrapExpect
	if bootstrapExpect <= 0 {
		bootstrapExpect = 1
	}
	retryJoinBlock := ""
	if len(opts.RetryJoin) > 0 {
		quoted := make([]string, 0, len(opts.RetryJoin))
		for _, peer := range opts.RetryJoin {
			quoted = append(quoted, fmt.Sprintf("%q", peer))
		}
		retryJoinBlock = fmt.Sprintf("\n  server_join {\n    retry_join = [%s]\n  }\n", strings.Join(quoted, ", "))
	}

	return fmt.Sprintf(`# Code generated by upnomad (v0.0.1) — %s. DO NOT EDIT manually.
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

server {
  enabled          = true
  bootstrap_expect = %d%s
}

%s
%s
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
`, roleComment, opts.Datacenter, opts.NodeName, bindAddr, advertiseIP, advertiseIP, advertiseIP, bootstrapExpect, retryJoinBlock, clientBlock, dockerPlugin, verifyHTTPSClient)
}

func renderHostVolumesHCL(volumes map[string]string, indent string) string {
	if len(volumes) == 0 {
		return ""
	}
	names := make([]string, 0, len(volumes))
	for k := range volumes {
		names = append(names, k)
	}
	// deterministic order without extra import overhead: insertion sort on small list
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "\n%shost_volume %q {\n", indent, name)
		fmt.Fprintf(&b, "%s  path      = %q\n", indent, volumes[name])
		fmt.Fprintf(&b, "%s  read_only = false\n", indent)
		fmt.Fprintf(&b, "%s}\n", indent)
	}
	return b.String()
}

// RenderWorkerHCL builds `/etc/nomad.d/nomad.hcl` for a Docker-capable Nomad client.
func RenderWorkerHCL(opts WorkerOptions, workerIP, masterRPC string) string {
	ifaceBlock := ""
	hostMeshBlock := ""
	bindAddr := "0.0.0.0"
	if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
		bindAddr = workerIP
		ifaceBlock = fmt.Sprintf("\n  network_interface = %q", iface)
		hostMeshBlock = fmt.Sprintf(`
  host_network "mesh" {
    interface = %q
  }
`, iface)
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

	workerVolBlock := renderHostVolumesHCL(opts.HostVolumes, "  ")
	return fmt.Sprintf(`# Code generated by upnomad (v0.0.1) — Nomad worker config. DO NOT EDIT manually.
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
%s}

plugin "docker" {
  config {
    allow_privileged = false
    volumes {
      enabled = true
    }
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
`, dc, opts.NodeName, bindAddr, workerIP, workerIP, workerIP, masterRPC, ifaceBlock, hostMeshBlock, env, region, workerVolBlock)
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
			switch opts.Mesh {
			case "tailscale", "headscale":
				adv = "<tailscale_ipv4>"
			case "wireguard":
				adv = "<wireguard_ipv4>"
			default:
				adv = opts.Target.Host
			}
		}
		hcl := RenderMasterConfig(opts, adv, false)
		return &MasterResult{
			ContextName: opts.ContextName,
			ClusterDir:  clusterDir,
			CACertPath:  filepath.Join(pkiDir, "ca.pem"),
			TokenPath:   tokenPath,
			AdvertiseIP: adv,
			HCL:         hcl,
		}, nil
	}

	var pfReport *PreflightReport
	if !opts.SkipPreflight {
		var pfErr error
		pfReport, pfErr = RunPreflight(ctx, runner, opts.Target.Host, opts.Mesh, opts.WGInterface, !(opts.Force || opts.ForcePKI))
		if pfErr != nil {
			return nil, pfErr
		}
		if err := pfReport.SummaryErrors(); err != nil {
			return nil, err
		}
	}

	totalSteps := 6
	if opts.WithWorker {
		totalSteps++
	}
	if strings.TrimSpace(opts.PostScript) != "" {
		totalSteps++
	}
	if err := validateNodeNameUnique(opts.ContextName, opts.NodeName, "master", opts.Target, opts.Force || opts.ForcePKI); err != nil {
		return nil, err
	}
	if err := ensureNomadNotAlreadyProvisioned(ctx, runner, opts.Target, "master", opts.Force || opts.ForcePKI); err != nil {
		return nil, err
	}
	if opts.WithWorker {
		specs, specErr := InspectHostSpecs(ctx, runner)
		if specErr != nil {
			return nil, specErr
		}
		if err := ValidateMixedMasterSpecs(specs, opts.ForceSpecs); err != nil {
			return nil, err
		}
	}

	reportStep(opts.OnStep, 1, totalSteps, "Preparing base system & swap")
	if _, err := runner.Run(ctx, BaseSystemScript(opts.SwapMB)); err != nil {
		return nil, fmt.Errorf("prepare base system: %w", err)
	}

	stepIdx := 2
	if opts.WithWorker {
		reportStep(opts.OnStep, stepIdx, totalSteps, "Installing Docker Engine for Master+Worker mode")
		if _, err := runner.Run(ctx, DockerInstallScript(false)); err != nil {
			return nil, fmt.Errorf("install docker on master: %w", err)
		}
		stepIdx++
	}

	var meshIP string
	advertiseIP := opts.AdvertiseIP
	switch opts.Mesh {
	case "tailscale", "headscale":
		label := "Installing Tailscale and joining mesh"
		if opts.Mesh == "headscale" {
			label = "Installing Tailscale client and joining Headscale"
		}
		reportStep(opts.OnStep, stepIdx, totalSteps, label)
		ip, err := resolveTailscaleMeshIPWithServer(ctx, runner, opts.NodeName, opts.TailscaleAuthKey, opts.LoginServer, opts.Target)
		if err != nil {
			return nil, err
		}
		meshIP = ip
		if advertiseIP == "" {
			advertiseIP = meshIP
		}
	case "wireguard":
		wgIface := meshInterfaceName(opts.Mesh, opts.WGInterface)
		reportStep(opts.OnStep, stepIdx, totalSteps, "Resolving WireGuard mesh interface "+wgIface)
		out, err := runner.Run(ctx, WireGuardMeshIPScript(wgIface))
		if err != nil {
			return nil, fmt.Errorf("resolve wireguard mesh IP on %s: %w", wgIface, err)
		}
		meshIP = strings.TrimSpace(lastNonEmptyLine(out))
		if advertiseIP == "" {
			advertiseIP = meshIP
		}
	default:
		reportStep(opts.OnStep, stepIdx, totalSteps, "Resolving advertise IP")
		if advertiseIP == "" {
			advertiseIP = opts.Target.Host
		}
	}
	stepIdx++

	reportStep(opts.OnStep, stepIdx, totalSteps, "Generating mTLS CA and server certificates")
	stepIdx++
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
	dnsNames := []string{"server.global.nomad", "localhost", opts.NodeName}
	if opts.WithWorker {
		dnsNames = append(dnsNames, "client.global.nomad")
	}
	srvCert, srvKey, err := pki.IssueLeaf(caCert, caKey, pki.LeafSpec{
		CommonName:  "server.global.nomad",
		DNSNames:    dnsNames,
		IPAddresses: ips,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := pki.SavePair(pkiDir, "server", srvCert, srvKey); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, stepIdx, totalSteps, "Installing Nomad "+opts.NomadVersion+" and uploading mTLS config")
	stepIdx++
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

	hcl := RenderMasterConfig(opts, advertiseIP, false)
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, stepIdx, totalSteps, "Starting Nomad server & firewall")
	stepIdx++
	rpcRule := "ufw allow 4647/tcp || true"
	if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
		if opts.WithWorker {
			rpcRule = fmt.Sprintf("ufw allow in on %s to any port 4646:4648 proto tcp || true", iface)
		} else {
			rpcRule = fmt.Sprintf("ufw allow in on %s to any port 4647 proto tcp || true", iface)
		}
	}
	if _, err := runner.Run(ctx, SystemdAndFirewallScript(opts.Target.Port, rpcRule)); err != nil {
		return nil, fmt.Errorf("start nomad server: %w", err)
	}

	reportStep(opts.OnStep, stepIdx, totalSteps, "Bootstrapping Nomad ACL & saving context")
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
		MasterNode:   opts.NodeName,
		MeshIP:       meshIP,
		MeshMode:     opts.Mesh,
		LoginServer:  opts.LoginServer,
		WGInterface:  opts.WGInterface,
		MachineHook:  strings.TrimSpace(opts.PostScript),
		TailscaleKey: savedTSKey,
	}
	st.Current = opts.ContextName
	if err := config.SaveStore(st); err != nil {
		return nil, err
	}
	vmName := opts.NodeName
	roles := []string{"master"}
	if opts.WithWorker {
		roles = []string{"master", "worker"}
	}
	if existingStore, lErr := config.LoadVMStore(); lErr == nil {
		if ex := existingStore.FindBySSHEndpoint(sshCopy.Host, sshCopy.Port, meshIP); ex != nil {
			vmName = ex.Name
			if ex.HasRole("db") {
				roles = append(roles, "db")
			}
		} else if ex := existingStore.VMs[opts.NodeName]; ex != nil && ex.HasRole("db") {
			roles = append(roles, "db")
		}
	}
	if err := config.UpsertVM(&config.VMSpec{
		Name:     vmName,
		SSH:      sshCopy,
		Roles:    roles,
		NodeName: opts.NodeName,
		Context:  opts.ContextName,
		Env:      opts.Env,
		Region:   opts.Region,
		MeshIP:   meshIP,
	}); err != nil {
		return nil, err
	}

	if strings.TrimSpace(opts.PostScript) != "" {
		reportStep(opts.OnStep, totalSteps, totalSteps, "Running post-provision machine hook")
		if err := RunExternalHook(ctx, runner, opts.PostScript); err != nil {
			return nil, err
		}
	}

	return &MasterResult{
		ContextName: opts.ContextName,
		ClusterDir:  clusterDir,
		CACertPath:  filepath.Join(pkiDir, "ca.pem"),
		TokenPath:   tokenPath,
		AdvertiseIP: advertiseIP,
		MeshIP:      meshIP,
		HCL:         hcl,
		Preflight:   pfReport,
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
		case meshInterfaceName(opts.Mesh, opts.WGInterface) != "" && opts.MasterContext.MeshIP != "":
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
			switch opts.Mesh {
			case "tailscale", "headscale":
				workerIP = "<worker_tailscale_ipv4>"
			case "wireguard":
				workerIP = "<worker_wireguard_ipv4>"
			default:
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
	if err := validateNodeNameUnique(opts.MasterContext.Name, opts.NodeName, "worker", opts.Target, opts.Force); err != nil {
		return nil, err
	}
	if err := ensureNomadNotAlreadyProvisioned(ctx, runner, opts.Target, "worker", opts.Force); err != nil {
		return nil, err
	}

	var pfReport *PreflightReport
	if !opts.SkipPreflight {
		var pfErr error
		pfReport, pfErr = RunPreflight(ctx, runner, opts.Target.Host, opts.Mesh, opts.WGInterface, !opts.Force)
		if pfErr != nil {
			return nil, pfErr
		}
		if err := pfReport.SummaryErrors(); err != nil {
			return nil, err
		}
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

	hookSpec := strings.TrimSpace(opts.PostScript)
	if hookSpec == "" && opts.MasterContext != nil {
		hookSpec = strings.TrimSpace(opts.MasterContext.MachineHook)
	}
	totalSteps := 6
	if hookSpec != "" {
		totalSteps = 7
	}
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
	switch opts.Mesh {
	case "tailscale", "headscale":
		reportStep(opts.OnStep, 3, totalSteps, "Installing Tailscale and joining mesh")
		ip, err := resolveTailscaleMeshIPWithServer(ctx, runner, opts.NodeName, opts.TailscaleAuthKey, opts.LoginServer, opts.Target)
		if err != nil {
			return nil, err
		}
		meshIP = ip
		if workerIP == "" {
			workerIP = meshIP
		}
	case "wireguard":
		wgIface := meshInterfaceName(opts.Mesh, opts.WGInterface)
		reportStep(opts.OnStep, 3, totalSteps, "Resolving WireGuard mesh interface "+wgIface)
		out, err := runner.Run(ctx, WireGuardMeshIPScript(wgIface))
		if err != nil {
			return nil, fmt.Errorf("resolve wireguard mesh IP on %s: %w", wgIface, err)
		}
		meshIP = strings.TrimSpace(lastNonEmptyLine(out))
		if workerIP == "" {
			workerIP = meshIP
		}
	default:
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
	for _, hostPath := range opts.HostVolumes {
		if _, err := runner.Run(ctx, fmt.Sprintf("sudo install -d -m 755 %q", hostPath)); err != nil {
			return nil, fmt.Errorf("create host volume dir %s: %w", hostPath, err)
		}
	}
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 6, totalSteps, "Starting Nomad worker & firewall")
	rpcRule := "true"
	if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
		rpcRule = fmt.Sprintf("ufw allow in on %s to any port 4646:4648 proto tcp || true", iface)
	}
	if _, err := runner.Run(ctx, SystemdAndFirewallScript(opts.Target.Port, rpcRule)); err != nil {
		return nil, fmt.Errorf("start nomad worker: %w", err)
	}

	vmName := opts.NodeName
	workerRoles := []string{"worker"}
	if existingStore, lErr := config.LoadVMStore(); lErr == nil {
		if ex := existingStore.FindBySSHEndpoint(opts.Target.Host, opts.Target.Port, meshIP); ex != nil {
			vmName = ex.Name
			if ex.HasRole("db") {
				workerRoles = append(workerRoles, "db")
			}
		} else if ex := existingStore.VMs[opts.NodeName]; ex != nil && ex.HasRole("db") {
			workerRoles = append(workerRoles, "db")
		}
	}
	if err := config.UpsertVM(&config.VMSpec{
		Name:     vmName,
		SSH:      opts.Target,
		Roles:    workerRoles,
		NodeName: opts.NodeName,
		Context:  opts.MasterContext.Name,
		Env:      opts.Env,
		Region:   opts.Region,
		MeshIP:   meshIP,
	}); err != nil {
		return nil, err
	}

	if hookSpec != "" {
		reportStep(opts.OnStep, 7, totalSteps, "Running post-provision machine hook")
		if err := RunExternalHook(ctx, runner, hookSpec); err != nil {
			return nil, err
		}
	}

	return &WorkerResult{
		NodeName:    opts.NodeName,
		AdvertiseIP: workerIP,
		MeshIP:      meshIP,
		MasterRPC:   masterRPC,
		HCL:         hcl,
		Preflight:   pfReport,
	}, nil
}

func resolveTailscaleMeshIP(ctx context.Context, runner sshx.Runner, nodeName, authKey string, target config.SSHTarget) (string, error) {
	return resolveTailscaleMeshIPWithServer(ctx, runner, nodeName, authKey, "", target)
}

// ProvisionMasterJoin provisions an additional Nomad Server VPS and joins it to an existing HA Master quorum.
func ProvisionMasterJoin(ctx context.Context, runner sshx.Runner, opts MasterOptions) (*MasterResult, error) {
	if opts.MasterContext == nil || opts.MasterContext.ClusterDir == "" {
		return nil, fmt.Errorf("active Master context with cluster PKI is required for `un master join`")
	}
	if opts.NodeName == "" {
		opts.NodeName = "master-02"
	}
	if opts.Datacenter == "" {
		opts.Datacenter = opts.MasterContext.Datacenter
	}
	if opts.Datacenter == "" {
		opts.Datacenter = opts.MasterContext.Name
	}
	if opts.NomadVersion == "" {
		opts.NomadVersion = DefaultNomadVersion
	}
	if opts.BootstrapExpect <= 0 {
		opts.BootstrapExpect = 3
	}
	if len(opts.RetryJoin) == 0 {
		peerHost := strings.TrimSpace(opts.MasterContext.MeshIP)
		if peerHost == "" && opts.MasterContext.SSH != nil {
			peerHost = strings.TrimSpace(opts.MasterContext.SSH.Host)
		}
		if peerHost == "" {
			return nil, fmt.Errorf("cannot determine existing Master serf peer IP for retry_join")
		}
		opts.RetryJoin = []string{peerHost + ":4648"}
	}

	pkiDir := filepath.Join(opts.MasterContext.ClusterDir, "pki")
	if opts.DryRun {
		adv := opts.AdvertiseIP
		if adv == "" {
			adv = opts.Target.Host
			if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
				adv = "<mesh_ipv4>"
			}
		}
		hcl := RenderMasterConfig(opts, adv, false)
		return &MasterResult{
			ContextName: opts.MasterContext.Name,
			ClusterDir:  opts.MasterContext.ClusterDir,
			CACertPath:  filepath.Join(pkiDir, "ca.pem"),
			TokenPath:   opts.MasterContext.TokenFile,
			AdvertiseIP: adv,
			HCL:         hcl,
		}, nil
	}

	if err := validateNodeNameUnique(opts.MasterContext.Name, opts.NodeName, "master", opts.Target, opts.Force); err != nil {
		return nil, err
	}
	if err := ensureNomadNotAlreadyProvisioned(ctx, runner, opts.Target, "master", opts.Force); err != nil {
		return nil, err
	}
	var pfReport *PreflightReport
	if !opts.SkipPreflight {
		var pfErr error
		pfReport, pfErr = RunPreflight(ctx, runner, opts.Target.Host, opts.Mesh, opts.WGInterface, !opts.Force)
		if pfErr != nil {
			return nil, pfErr
		}
		if err := pfReport.SummaryErrors(); err != nil {
			return nil, err
		}
	}

	caCert, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem"))
	if err != nil {
		return nil, fmt.Errorf("read cluster CA cert: %w", err)
	}
	caKey, err := os.ReadFile(filepath.Join(pkiDir, "ca-key.pem"))
	if err != nil {
		return nil, fmt.Errorf("read cluster CA key: %w", err)
	}

	hookSpec := strings.TrimSpace(opts.PostScript)
	if hookSpec == "" {
		hookSpec = strings.TrimSpace(opts.MasterContext.MachineHook)
	}
	totalSteps := 5
	if hookSpec != "" {
		totalSteps = 6
	}

	reportStep(opts.OnStep, 1, totalSteps, "Preparing base system & swap")
	if _, err := runner.Run(ctx, BaseSystemScript(opts.SwapMB)); err != nil {
		return nil, fmt.Errorf("prepare master peer base system: %w", err)
	}

	var meshIP string
	advertiseIP := opts.AdvertiseIP
	switch opts.Mesh {
	case "tailscale", "headscale":
		reportStep(opts.OnStep, 2, totalSteps, "Setting up Tailscale/Headscale mesh")
		ip, err := resolveTailscaleMeshIPWithServer(ctx, runner, opts.NodeName, opts.TailscaleAuthKey, opts.LoginServer, opts.Target)
		if err != nil {
			return nil, err
		}
		meshIP = ip
		if advertiseIP == "" {
			advertiseIP = meshIP
		}
	case "wireguard":
		wgIface := meshInterfaceName(opts.Mesh, opts.WGInterface)
		reportStep(opts.OnStep, 2, totalSteps, "Resolving WireGuard mesh "+wgIface)
		out, err := runner.Run(ctx, WireGuardMeshIPScript(wgIface))
		if err != nil {
			return nil, fmt.Errorf("resolve wireguard mesh IP: %w", err)
		}
		meshIP = strings.TrimSpace(lastNonEmptyLine(out))
		if advertiseIP == "" {
			advertiseIP = meshIP
		}
	default:
		reportStep(opts.OnStep, 2, totalSteps, "Resolving advertise IP")
		if advertiseIP == "" {
			advertiseIP = opts.Target.Host
		}
	}

	reportStep(opts.OnStep, 3, totalSteps, "Signing Master peer mTLS certificate")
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
	peerPKIDir := filepath.Join(pkiDir, "servers", opts.NodeName)
	if _, _, err := pki.SavePair(peerPKIDir, "server", srvCert, srvKey); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 4, totalSteps, "Installing Nomad & uploading HA server config")
	if _, err := runner.Run(ctx, NomadInstallScript(opts.NomadVersion)); err != nil {
		return nil, fmt.Errorf("install nomad binary: %w", err)
	}
	for _, up := range []struct {
		path string
		mode string
		data []byte
	}{
		{filepath.Join(remoteTLSDir, "ca.pem"), "0644", caCert},
		{filepath.Join(remoteTLSDir, "server.pem"), "0644", srvCert},
		{filepath.Join(remoteTLSDir, "server-key.pem"), "0600", srvKey},
	} {
		if err := runner.Upload(ctx, up.path, up.mode, up.data); err != nil {
			return nil, err
		}
	}
	hcl := RenderMasterConfig(opts, advertiseIP, false)
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 5, totalSteps, "Starting Nomad Server & joining HA quorum")
	rpcRule := "ufw allow 4646:4648/tcp || true"
	if iface := meshInterfaceName(opts.Mesh, opts.WGInterface); iface != "" {
		rpcRule = fmt.Sprintf("ufw allow in on %s to any port 4646:4648 proto tcp || true", iface)
	}
	if _, err := runner.Run(ctx, SystemdAndFirewallScript(opts.Target.Port, rpcRule)); err != nil {
		return nil, fmt.Errorf("start master peer: %w", err)
	}

	if st, sErr := config.LoadStore(); sErr == nil && st.Contexts[opts.MasterContext.Name] != nil {
		c := st.Contexts[opts.MasterContext.Name]
		c.MasterPeers = appendUniqueStr(c.MasterPeers, advertiseIP)
		_ = config.SaveStore(st)
	}
	_ = config.UpsertVM(&config.VMSpec{
		Name:     opts.NodeName,
		SSH:      opts.Target,
		Roles:    []string{"master"},
		NodeName: opts.NodeName,
		Context:  opts.MasterContext.Name,
		MeshIP:   meshIP,
	})
	if hookSpec != "" {
		reportStep(opts.OnStep, totalSteps, totalSteps, "Running post-provision machine hook")
		if err := RunExternalHook(ctx, runner, hookSpec); err != nil {
			return nil, err
		}
	}

	return &MasterResult{
		ContextName: opts.MasterContext.Name,
		ClusterDir:  opts.MasterContext.ClusterDir,
		CACertPath:  filepath.Join(pkiDir, "ca.pem"),
		TokenPath:   opts.MasterContext.TokenFile,
		AdvertiseIP: advertiseIP,
		MeshIP:      meshIP,
		HCL:         hcl,
		Preflight:   pfReport,
	}, nil
}

func appendUniqueStr(items []string, val string) []string {
	for _, it := range items {
		if it == val {
			return items
		}
	}
	return append(items, val)
}

func resolveTailscaleMeshIPWithServer(ctx context.Context, runner sshx.Runner, nodeName, authKey, loginServer string, target config.SSHTarget) (string, error) {
	existing, _ := runner.Run(ctx, "tailscale ip -4 2>/dev/null | head -n1 || true")
	existing = strings.TrimSpace(lastNonEmptyLine(existing))
	if net.ParseIP(existing) != nil && strings.HasPrefix(existing, "100.") {
		return existing, nil
	}
	if strings.TrimSpace(authKey) == "" {
		portHint := ""
		if target.Port > 0 && target.Port != 22 {
			portHint = fmt.Sprintf("  note: non-standard SSH port %d detected (likely NAT VPS) — Tailscale/Headscale mesh is recommended.\n", target.Port)
		}
		return "", fmt.Errorf(
			"--mesh tailscale/headscale requires an auth key (Tailscale is not yet active on %s):\n"+
				"%s"+
				"  1. Create a reusable pre-authorized key at https://login.tailscale.com/admin/settings/keys (or your Headscale server)\n"+
				"  2. Pass `--tailscale-key tskey-auth-...` or `export TS_AUTHKEY=tskey-auth-...` (saved in context for workers)\n"+
				"  (Or pass `--mesh none` / `--mesh wireguard`)",
			target.Host, portHint,
		)
	}
	out, err := runner.Run(ctx, TailscaleSetupWithServerScript(nodeName, authKey, loginServer))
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

func ensureNomadNotAlreadyProvisioned(ctx context.Context, runner sshx.Runner, target config.SSHTarget, targetRole string, force bool) error {
	if force {
		return nil
	}
	if st, err := config.LoadVMStore(); err == nil {
		if vm := st.FindBySSHEndpoint(target.Host, target.Port, ""); vm != nil {
			if targetRole == "worker" && vm.HasRole("master") {
				return fmt.Errorf(
					"VM %q (%s) is already a Nomad Master; use `un master enable-worker` (requires >= 2 GB RAM) to schedule workloads on it, or pass `--force` to override",
					vm.Name, target.Destination(),
				)
			}
			if targetRole == "worker" && vm.HasRole("worker") {
				return fmt.Errorf(
					"VM %q (%s) is already provisioned as Nomad Worker %q (one VM runs only one worker agent); pass `--force` to re-provision it",
					vm.Name, target.Destination(), vm.NodeName,
				)
			}
			if targetRole == "master" && (vm.HasRole("master") || vm.HasRole("worker")) {
				return fmt.Errorf(
					"VM %q (%s) already has Nomad provisioned (roles=%s); pass `--force` to re-provision it",
					vm.Name, target.Destination(), vm.RoleSummary(),
				)
			}
		}
	}
	out, err := runner.Run(ctx, `if systemctl is-active --quiet nomad 2>/dev/null || [ -f /etc/nomad.d/nomad.hcl ]; then echo "NOMAD_PRESENT=1"; fi`)
	if err == nil && strings.Contains(out, "NOMAD_PRESENT=1") {
		return fmt.Errorf(
			"Nomad is already installed/active on %s (one VM runs at most one Nomad agent); pass `--force` to re-provision/overwrite it",
			target.Destination(),
		)
	}
	return nil
}

func validateNodeNameUnique(contextName, nodeName, rolePrefix string, target config.SSHTarget, force bool) error {
	st, err := config.LoadVMStore()
	if err != nil || st == nil || len(st.VMs) == 0 {
		return nil
	}
	selfVM := st.FindBySSHEndpoint(target.Host, target.Port, "")
	cleanNode := strings.TrimSuffix(strings.TrimSpace(nodeName), ".global")

	for _, vm := range st.VMs {
		if vm == nil {
			continue
		}
		isSelf := selfVM != nil && vm.Name == selfVM.Name
		// Prevent creating a Nomad node name identical to a registered VM alias (e.g. `dua`).
		if strings.EqualFold(vm.Name, cleanNode) {
			if isSelf && force && strings.EqualFold(strings.TrimSuffix(vm.NodeName, ".global"), cleanNode) {
				continue
			}
			// Backward compat: standalone auto-created VM entry (same name as NodeName and already owns that role).
			if isSelf && strings.EqualFold(strings.TrimSuffix(vm.NodeName, ".global"), cleanNode) && (vm.HasRole("master") || vm.HasRole("worker")) {
				continue
			}
			suggested := rolePrefix + "-" + vm.Name
			if strings.HasPrefix(strings.ToLower(vm.Name), rolePrefix+"-") {
				suggested = "node-" + vm.Name
			}
			return fmt.Errorf(
				"node name %q matches VM alias %q in ~/.config/un/vms.yaml; pass `--name %s` to keep VM and Nomad node names unambiguous",
				nodeName, vm.Name, suggested,
			)
		}
		// Prevent assigning the same Nomad node name to two different VMs in the same context.
		if !isSelf && vm.NodeName != "" && strings.EqualFold(strings.TrimSuffix(vm.NodeName, ".global"), cleanNode) {
			if contextName == "" || vm.Context == "" || vm.Context == contextName {
				return fmt.Errorf(
					"Nomad node name %q is already used by VM %q (context=%s); choose a unique `--name`",
					nodeName, vm.Name, vm.Context,
				)
			}
		}
	}
	return nil
}

// MasterWorkerOptions configures toggling worker (client) scheduling on an existing Master node.
type MasterWorkerOptions struct {
	MasterContext *config.ContextSpec
	NodeName      string
	Env           string
	Region        string
	ForceSpecs    bool
	DryRun        bool
	OnStep        func(step, total int, label string)
}

// InspectHostSpecs queries total RAM (in MiB) and CPU core count on a remote Linux host via SSH.
func InspectHostSpecs(ctx context.Context, runner sshx.Runner) (*HostSpecs, error) {
	out, err := runner.Run(ctx, `awk '/^MemTotal:/ {printf "%d\n", int($2/1024)}' /proc/meminfo && nproc`)
	if err != nil {
		return nil, fmt.Errorf("inspect host RAM/CPU specs: %w", err)
	}
	var vals []int
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if n, convErr := strconv.Atoi(line); convErr == nil {
			vals = append(vals, n)
		}
	}
	if len(vals) < 2 || vals[0] <= 0 || vals[1] <= 0 {
		return nil, fmt.Errorf("unexpected host spec output %q (expected RAM_MB and CPU_CORES)", strings.TrimSpace(out))
	}
	return &HostSpecs{RAMMB: vals[0], CPUCores: vals[1]}, nil
}

// ValidateMixedMasterSpecs verifies that a VPS has enough RAM and CPU to safely co-locate
// a Nomad Master and Worker, unless force is set.
func ValidateMixedMasterSpecs(specs *HostSpecs, force bool) error {
	if specs == nil {
		return fmt.Errorf("host specs are unavailable")
	}
	if specs.RAMMB >= MinMixedMasterRAMMB && specs.CPUCores >= MinMixedMasterCPUCores {
		return nil
	}
	if force {
		return nil
	}
	return fmt.Errorf(
		"insufficient Master VPS specs for mixed Master+Worker mode: detected %d MB RAM, %d CPU core(s) "+
			"(minimum recommended: %d MB (~2 GB) RAM, %d+ CPU core).\n"+
			"  Running workloads on a 1 GB Master risks OOM-killing Raft/ACL or Docker containers.\n"+
			"  Recommended: add a dedicated worker via `un worker add <vm>`, or pass `--force` to override anyway.",
		specs.RAMMB, specs.CPUCores, MinMixedMasterRAMMB, MinMixedMasterCPUCores,
	)
}

func resolveMasterToggleParams(opts MasterWorkerOptions) (MasterOptions, string, error) {
	if opts.MasterContext == nil {
		return MasterOptions{}, "", fmt.Errorf("active Master context is required (pass -c <context> or run `un master init` first)")
	}
	if opts.MasterContext.SSH == nil || strings.TrimSpace(opts.MasterContext.SSH.Host) == "" {
		return MasterOptions{}, "", fmt.Errorf("context %q has no Master SSH target configured", opts.MasterContext.Name)
	}

	nodeName := strings.TrimSpace(opts.NodeName)
	if nodeName == "" {
		nodeName = strings.TrimSpace(opts.MasterContext.MasterNode)
	}
	if nodeName == "" {
		if store, err := config.LoadVMStore(); err == nil {
			for _, vm := range store.VMs {
				if vm != nil && vm.Context == opts.MasterContext.Name && vm.HasRole("master") {
					nodeName = vm.Name
					break
				}
			}
		}
	}
	if nodeName == "" {
		nodeName = "master-01"
	}

	dc := strings.TrimSpace(opts.MasterContext.Datacenter)
	if dc == "" {
		dc = opts.MasterContext.Name
	}
	if dc == "" {
		dc = "lab"
	}

	mesh := "none"
	advertiseIP := opts.MasterContext.SSH.Host
	if strings.TrimSpace(opts.MasterContext.MeshIP) != "" {
		mesh = "tailscale"
		advertiseIP = strings.TrimSpace(opts.MasterContext.MeshIP)
	}

	mOpts := MasterOptions{
		ContextName: opts.MasterContext.Name,
		NodeName:    nodeName,
		Datacenter:  dc,
		Target:      *opts.MasterContext.SSH,
		Mesh:        mesh,
		AdvertiseIP: advertiseIP,
		Env:         opts.Env,
		Region:      opts.Region,
		ForceSpecs:  opts.ForceSpecs,
		DryRun:      opts.DryRun,
	}
	return mOpts, advertiseIP, nil
}

// EnableMasterWorker converts an existing server-only Master into a mixed Master+Worker node
// after verifying VPS RAM/CPU specs (unless ForceSpecs is set).
func EnableMasterWorker(ctx context.Context, runner sshx.Runner, opts MasterWorkerOptions) (*MasterResult, error) {
	mOpts, advertiseIP, err := resolveMasterToggleParams(opts)
	if err != nil {
		return nil, err
	}
	mOpts.WithWorker = true

	hcl := RenderMasterConfig(mOpts, advertiseIP, false)
	if opts.DryRun {
		return &MasterResult{
			ContextName: mOpts.ContextName,
			ClusterDir:  opts.MasterContext.ClusterDir,
			AdvertiseIP: advertiseIP,
			MeshIP:      opts.MasterContext.MeshIP,
			HCL:         hcl,
		}, nil
	}

	specs, specErr := InspectHostSpecs(ctx, runner)
	if specErr != nil {
		return nil, specErr
	}
	if err := ValidateMixedMasterSpecs(specs, opts.ForceSpecs); err != nil {
		return nil, err
	}

	const totalSteps = 4
	reportStep(opts.OnStep, 1, totalSteps, "Installing Docker Engine for Master+Worker mode")
	if _, err := runner.Run(ctx, DockerInstallScript(false)); err != nil {
		return nil, fmt.Errorf("install docker on master: %w", err)
	}

	reportStep(opts.OnStep, 2, totalSteps, "Updating Master mTLS certificate with client SAN")
	pkiDir := filepath.Join(opts.MasterContext.ClusterDir, "pki")
	caCert, caKey, err := ensureCA(pkiDir, false)
	if err != nil {
		return nil, fmt.Errorf("load cluster CA: %w", err)
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, candidate := range []string{advertiseIP, opts.MasterContext.MeshIP, mOpts.Target.Host} {
		if parsed := net.ParseIP(candidate); parsed != nil {
			ips = append(ips, parsed)
		}
	}
	srvCert, srvKey, err := pki.IssueLeaf(caCert, caKey, pki.LeafSpec{
		CommonName:  "server.global.nomad",
		DNSNames:    []string{"server.global.nomad", "client.global.nomad", "localhost", mOpts.NodeName},
		IPAddresses: ips,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := pki.SavePair(pkiDir, "server", srvCert, srvKey); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "server.pem"), "0644", srvCert); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, filepath.Join(remoteTLSDir, "server-key.pem"), "0600", srvKey); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 3, totalSteps, "Uploading mixed Master+Worker nomad.hcl")
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 4, totalSteps, "Restarting Nomad & opening client ports")
	fwRule := "true"
	if mOpts.Mesh == "tailscale" {
		fwRule = "if command -v ufw >/dev/null 2>&1; then ufw allow in on tailscale0 to any port 4646:4648 proto tcp || true; fi"
	}
	restartCmd := fmt.Sprintf(`set -euo pipefail
%s
systemctl restart nomad
systemctl is-active --quiet nomad
`, fwRule)
	if _, err := runner.Run(ctx, restartCmd); err != nil {
		return nil, fmt.Errorf("restart nomad on master: %w", err)
	}

	if store, loadErr := config.LoadVMStore(); loadErr == nil {
		if vm, ok := store.VMs[mOpts.NodeName]; ok && vm != nil {
			vm.AddRole("master")
			vm.AddRole("worker")
			vm.Env = opts.Env
			vm.Region = opts.Region
			_ = config.SaveVMStore(store)
		}
	}

	return &MasterResult{
		ContextName: mOpts.ContextName,
		ClusterDir:  opts.MasterContext.ClusterDir,
		AdvertiseIP: advertiseIP,
		MeshIP:      opts.MasterContext.MeshIP,
		HCL:         hcl,
	}, nil
}

// DisableMasterWorker drains colocated workloads on the Master node and switches `/etc/nomad.d/nomad.hcl`
// back to dedicated server-only mode, leaving the Nomad server cluster running.
func DisableMasterWorker(ctx context.Context, runner sshx.Runner, client *api.Client, opts MasterWorkerOptions) (*MasterResult, error) {
	mOpts, advertiseIP, err := resolveMasterToggleParams(opts)
	if err != nil {
		return nil, err
	}
	mOpts.WithWorker = false

	hcl := RenderMasterConfig(mOpts, advertiseIP, false)
	if opts.DryRun {
		return &MasterResult{
			ContextName: mOpts.ContextName,
			ClusterDir:  opts.MasterContext.ClusterDir,
			AdvertiseIP: advertiseIP,
			MeshIP:      opts.MasterContext.MeshIP,
			HCL:         hcl,
		}, nil
	}

	const totalSteps = 4
	var clientNode *api.NodeListStub
	if client != nil {
		if n, lookupErr := LookupNode(client, mOpts.NodeName); lookupErr == nil {
			clientNode = n
		}
	}

	reportStep(opts.OnStep, 1, totalSteps, fmt.Sprintf("Draining client workloads on %s", mOpts.NodeName))
	if client != nil && clientNode != nil {
		if err := DrainNode(ctx, client, clientNode.ID, 2*time.Minute, false); err != nil {
			return nil, fmt.Errorf("drain master client %s: %w", mOpts.NodeName, err)
		}
	}

	reportStep(opts.OnStep, 2, totalSteps, "Uploading server-only nomad.hcl")
	if err := runner.Upload(ctx, remoteNomadHCL, "0644", []byte(hcl)); err != nil {
		return nil, err
	}

	reportStep(opts.OnStep, 3, totalSteps, "Restarting Nomad in server-only mode")
	if _, err := runner.Run(ctx, "set -euo pipefail\nsystemctl restart nomad\nsystemctl is-active --quiet nomad\n"); err != nil {
		return nil, fmt.Errorf("restart nomad on master: %w", err)
	}

	reportStep(opts.OnStep, 4, totalSteps, "Purging client node record from Master")
	if client != nil && clientNode != nil {
		if _, _, err := client.Nodes().Purge(clientNode.ID, nil); err != nil {
			_ = client.System().GarbageCollect()
		}
	}

	if store, loadErr := config.LoadVMStore(); loadErr == nil {
		if vm, ok := store.VMs[mOpts.NodeName]; ok && vm != nil {
			vm.RemoveRole("worker")
			vm.Env = ""
			vm.Region = ""
			_ = config.SaveVMStore(store)
		}
	}

	return &MasterResult{
		ContextName: mOpts.ContextName,
		ClusterDir:  opts.MasterContext.ClusterDir,
		AdvertiseIP: advertiseIP,
		MeshIP:      opts.MasterContext.MeshIP,
		HCL:         hcl,
	}, nil
}
