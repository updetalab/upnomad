package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/provisioner"
	"github.com/updetalab/upnomad/internal/sshx"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func newMasterCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "master",
		Short: "Bootstrap and inspect Nomad Master (server) nodes",
	}
	cmd.AddCommand(
		newMasterInitCmd(rootOpts),
		newMasterJoinCmd(rootOpts),
		newMasterLsCmd(rootOpts),
		newMasterEnableWorkerCmd(rootOpts),
		newMasterDisableWorkerCmd(rootOpts),
		newMasterPreflightCmd(rootOpts),
	)
	return cmd
}

func newMasterInitCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort         int
		keyPath         string
		nodeName        string
		datacenter      string
		contextName     string
		mesh            string
		tailscaleKey    string
		loginServer     string
		wgIface         string
		noSaveTailscale bool
		advertiseIP     string
		swapMB          int
		nomadVersion    string
		serversCount    int
		volumeFlags     []string
		env             string
		region          string
		postScript      string
		skipPreflight   bool
		withWorker      bool
		forceSpecs      bool
		copyID          bool
		dryRun          bool
		forcePKI        bool
	)

	cmd := &cobra.Command{
		Use:   "init <user@host[:port]|machine_alias>",
		Short: "Provision a fresh VPS (including NAT) as a Nomad Master with mTLS + ACL",
		Args:  requireExactArg("un master init ubuntu@203.0.113.10:20187 -i ~/.ssh/id_ed25519 --name master-01"),
		RunE: func(cmd *cobra.Command, args []string) error {
			activeCtx, _, _ := config.ResolveActiveContext(rootOpts.contextName)
			target, savedMachine, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, activeCtx)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("name") && savedMachine != nil && savedMachine.Name != "" {
				nodeName = defaultNodeNameForVM("master", savedMachine.Name)
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
			}
			if strings.TrimSpace(tailscaleKey) == "" && activeCtx != nil {
				tailscaleKey = strings.TrimSpace(activeCtx.TailscaleKey)
			}
			if !cmd.Flags().Changed("mesh") && strings.TrimSpace(loginServer) != "" {
				mesh = "headscale"
			}
			if err := validateMeshMode(mesh); err != nil {
				return err
			}
			ctxName := strings.TrimSpace(contextName)
			if ctxName == "" {
				ctxName = strings.TrimSpace(rootOpts.contextName)
			}
			if ctxName == "" {
				ctxName = "lab"
			}

			if !dryRun {
				cli := &sshx.CLI{Target: target}
				if err := cli.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
					return confirmPrompt(cmd, msg)
				}); err != nil {
					return err
				}
			}

			var prog *stepProgress
			var onStep func(int, int, string)
			if !dryRun {
				prog = newStepProgress(cmd.ErrOrStderr())
				onStep = prog.Step
			}

			masterEnv := ""
			if withWorker || cmd.Flags().Changed("env") {
				masterEnv = env
			}
			masterRegion := ""
			if withWorker || cmd.Flags().Changed("region") {
				masterRegion = region
			}

			hostVolumes, vErr := parseVolumeFlags(volumeFlags)
			if vErr != nil {
				return vErr
			}
			res, err := provisioner.ProvisionMaster(cmd.Context(), &sshx.CLI{Target: target}, provisioner.MasterOptions{
				ContextName:      ctxName,
				NodeName:         nodeName,
				Datacenter:       datacenter,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				LoginServer:      loginServer,
				WGInterface:      wgIface,
				SaveTailscaleKey: !noSaveTailscale,
				AdvertiseIP:      advertiseIP,
				SwapMB:           swapMB,
				NomadVersion:     nomadVersion,
				BootstrapExpect:  serversCount,
				HostVolumes:      hostVolumes,
				WithWorker:       withWorker,
				Env:              masterEnv,
				Region:           masterRegion,
				PostScript:       postScript,
				SkipPreflight:    skipPreflight,
				ForceSpecs:       forceSpecs,
				Force:            forceSpecs,
				DryRun:           dryRun,
				ForcePKI:         forcePKI,
				OnStep:           onStep,
			})
			if prog != nil {
				prog.Finish(err)
			}
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if dryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run Nomad Master plan (context=%s, advertise=%s)\n\n%s", res.ContextName, res.AdvertiseIP, res.HCL)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Nomad Master provisioned and active!\n")
			_, _ = fmt.Fprintf(out, "  Context   : %s (saved & activated)\n", res.ContextName)
			_, _ = fmt.Fprintf(out, "  Advertise : %s\n", res.AdvertiseIP)
			_, _ = fmt.Fprintf(out, "  CA Cert   : %s\n", res.CACertPath)
			_, _ = fmt.Fprintf(out, "  Token     : %s\n", res.TokenPath)
			if withWorker {
				_, _ = fmt.Fprintf(out, "  Worker    : enabled (colocated on Master; env=%s, region=%s)\n", env, region)
				_, _ = fmt.Fprintf(out, "\nNext: run `un status`, `un machine ls`, or `un deploy`\n")
			} else {
				_, _ = fmt.Fprintf(out, "\nNext: run `un status` or join a worker via `un worker add <user@host[:port]>`\n")
			}
			return nil
		},
	}

	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides port in target, e.g. 22145 for NAT)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path (defaults to active context / ~/.ssh/id_ed25519)")
	cmd.Flags().StringVar(&nodeName, "name", "master-01", "Nomad node name")
	cmd.Flags().StringVar(&datacenter, "datacenter", "lab", "Nomad datacenter name")
	cmd.Flags().StringVar(&contextName, "context-name", "", "Context name to save (defaults to -c or `lab`)")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `headscale` | `wireguard` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale/Headscale auth key (or set env TS_AUTHKEY)")
	cmd.Flags().StringVar(&loginServer, "login-server", "", "Headscale control plane URL (implies --mesh headscale if --mesh is omitted)")
	cmd.Flags().StringVar(&wgIface, "wg-iface", "wg0", "WireGuard interface name when --mesh wireguard is used")
	cmd.Flags().BoolVar(&noSaveTailscale, "no-save-tailscale-key", false, "Do not save Tailscale auth key in context config")
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "Explicit advertise IP override")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB (0 skips swap creation)")
	cmd.Flags().StringVar(&nomadVersion, "nomad-version", provisioner.DefaultNomadVersion, "HashiCorp Nomad version to install")
	cmd.Flags().IntVar(&serversCount, "servers", 1, "Expected HA Nomad server count (e.g. 3 with `un master join`)")
	cmd.Flags().StringArrayVar(&volumeFlags, "volume", nil, "Host volume for colocated worker (`name=/host/path`, repeatable)")
	cmd.Flags().BoolVar(&withWorker, "with-worker", false, "Also enable Nomad Worker (client + Docker) on this Master VPS (requires >= 1800 MB RAM)")
	cmd.Flags().StringVar(&env, "env", "staging", "Node metadata env label when --with-worker is set")
	cmd.Flags().StringVar(&region, "region", "default", "Node metadata region label when --with-worker is set")
	cmd.Flags().StringVar(&postScript, "post-script", "", "Optional local shell script path or inline hook executed after provisioning (saved to context)")
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Skip pre-provision host readiness diagnostics")
	cmd.Flags().BoolVar(&forceSpecs, "force", false, "Allow --with-worker on low-spec VPS or re-provision an existing Nomad host")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered nomad.hcl without touching the VPS")
	cmd.Flags().BoolVar(&forcePKI, "force-pki", false, "Regenerate CA certificate even if one already exists")
	return cmd
}

func newMasterEnableWorkerCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		nodeName   string
		env        string
		region     string
		forceSpecs bool
		dryRun     bool
	)
	cmd := &cobra.Command{
		Use:   "enable-worker",
		Short: "Enable colocated Worker (client + Docker) mode on the active Master VPS",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if spec.SSH == nil || strings.TrimSpace(spec.SSH.Host) == "" {
				return fmt.Errorf("context %q has no Master SSH target configured", spec.Name)
			}

			var prog *stepProgress
			var onStep func(int, int, string)
			if !dryRun {
				prog = newStepProgress(cmd.ErrOrStderr())
				onStep = prog.Step
			}

			res, err := provisioner.EnableMasterWorker(cmd.Context(), &sshx.CLI{Target: *spec.SSH}, provisioner.MasterWorkerOptions{
				MasterContext: spec,
				NodeName:      nodeName,
				Env:           env,
				Region:        region,
				ForceSpecs:    forceSpecs,
				DryRun:        dryRun,
				OnStep:        onStep,
			})
			if prog != nil {
				prog.Finish(err)
			}
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if dryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run Master+Worker plan (context=%s, advertise=%s)\n\n%s", res.ContextName, res.AdvertiseIP, res.HCL)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Worker scheduling enabled on Master (%s; env=%s, region=%s).\n", res.ContextName, env, region)
			_, _ = fmt.Fprintf(out, "Verify with: un machine ls\n")
			return nil
		},
	}
	cmd.Flags().StringVar(&nodeName, "name", "", "Override Master node name (defaults to context master_node)")
	cmd.Flags().StringVar(&env, "env", "staging", "Node metadata env label")
	cmd.Flags().StringVar(&region, "region", "default", "Node metadata region label")
	cmd.Flags().BoolVar(&forceSpecs, "force", false, "Bypass Master RAM/CPU minimum spec check")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered mixed nomad.hcl without modifying the Master")
	return cmd
}

func newMasterDisableWorkerCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		nodeName string
		dryRun   bool
		yes      bool
	)
	cmd := &cobra.Command{
		Use:   "disable-worker",
		Short: "Drain colocated workloads and revert the Master node to server-only mode",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if spec.SSH == nil || strings.TrimSpace(spec.SSH.Host) == "" {
				return fmt.Errorf("context %q has no Master SSH target configured", spec.Name)
			}
			if !dryRun && !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Drain colocated workloads and revert Master (%s) to server-only mode?", spec.Name))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			var runner = &sshx.CLI{Target: *spec.SSH}
			var res *provisioner.MasterResult
			if dryRun {
				res, err = provisioner.DisableMasterWorker(cmd.Context(), runner, nil, provisioner.MasterWorkerOptions{
					MasterContext: spec,
					NodeName:      nodeName,
					DryRun:        true,
				})
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(mustOut(cmd), "# Dry-run server-only Master plan (context=%s, advertise=%s)\n\n%s", res.ContextName, res.AdvertiseIP, res.HCL)
				return nil
			}

			sess, err := tunnel.Open(cmd.Context(), spec)
			if err != nil {
				return err
			}
			defer sess.Close()
			client, err := tunnel.NewNomadClient(sess.Address, spec)
			if err != nil {
				return err
			}

			prog := newStepProgress(cmd.ErrOrStderr())
			res, err = provisioner.DisableMasterWorker(cmd.Context(), runner, client, provisioner.MasterWorkerOptions{
				MasterContext: spec,
				NodeName:      nodeName,
				OnStep:        prog.Step,
			})
			prog.Finish(err)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Master (%s) reverted to dedicated server-only mode.\n", res.ContextName)
			return nil
		},
	}
	cmd.Flags().StringVar(&nodeName, "name", "", "Override Master node name (defaults to context master_node)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered server-only nomad.hcl without modifying the Master")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newWorkerCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Provision, inspect, drain, and remove Nomad Worker (client) nodes",
	}
	cmd.AddCommand(
		newWorkerAddCmd(rootOpts),
		newWorkerLsCmd(rootOpts),
		newWorkerDrainCmd(rootOpts),
		newWorkerReadyCmd(rootOpts),
		newWorkerRmCmd(rootOpts),
	)
	return cmd
}

func newWorkerAddCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort      int
		keyPath      string
		nodeName     string
		mesh          string
		tailscaleKey  string
		loginServer   string
		wgIface       string
		advertiseIP   string
		masterRPC     string
		env           string
		region        string
		swapMB        int
		nomadVersion  string
		volumeFlags   []string
		postScript    string
		skipPreflight bool
		force         bool
		copyID       bool
		dryRun       bool
	)

	cmd := &cobra.Command{
		Use:   "add <user@host[:port]|machine_alias>",
		Short: "Provision a fresh VPS (including NAT) as a Nomad Worker and join Master",
		Args:  requireExactArg("un worker add ubuntu@203.0.113.11:20188 -i ~/.ssh/id_ed25519 --name worker-01"),
		RunE: func(cmd *cobra.Command, args []string) error {
			masterCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if masterCtx == nil {
				return fmt.Errorf("select a Master context first (`un context use <name>` or `-c <name>`)")
			}

			target, savedMachine, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, masterCtx)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("name") && savedMachine != nil && savedMachine.Name != "" {
				nodeName = defaultNodeNameForVM("worker", savedMachine.Name)
			}
			if !cmd.Flags().Changed("env") && savedMachine != nil && savedMachine.Env != "" {
				env = savedMachine.Env
			}
			if !cmd.Flags().Changed("region") && savedMachine != nil && savedMachine.Region != "" {
				region = savedMachine.Region
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(masterCtx.TailscaleKey)
			}
			if !cmd.Flags().Changed("login-server") && strings.TrimSpace(masterCtx.LoginServer) != "" {
				loginServer = strings.TrimSpace(masterCtx.LoginServer)
			}
			if !cmd.Flags().Changed("wg-iface") && strings.TrimSpace(masterCtx.WGInterface) != "" {
				wgIface = strings.TrimSpace(masterCtx.WGInterface)
			}
			if !cmd.Flags().Changed("mesh") {
				if strings.TrimSpace(masterCtx.MeshMode) != "" {
					mesh = strings.TrimSpace(masterCtx.MeshMode)
				} else if strings.TrimSpace(loginServer) != "" {
					mesh = "headscale"
				}
			}
			if err := validateMeshMode(mesh); err != nil {
				return err
			}

			if !dryRun {
				if err := ensureWorkerNameFreeInCluster(cmd, masterCtx, nodeName, force); err != nil {
					return err
				}
				cli := &sshx.CLI{Target: target}
				if err := cli.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
					return confirmPrompt(cmd, msg)
				}); err != nil {
					return err
				}
			}

			var prog *stepProgress
			var onStep func(int, int, string)
			if !dryRun {
				prog = newStepProgress(cmd.ErrOrStderr())
				onStep = prog.Step
			}

			hostVolumes, vErr := parseVolumeFlags(volumeFlags)
			if vErr != nil {
				return vErr
			}
			res, err := provisioner.ProvisionWorker(cmd.Context(), &sshx.CLI{Target: target}, provisioner.WorkerOptions{
				MasterContext:    masterCtx,
				NodeName:         nodeName,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				LoginServer:      loginServer,
				WGInterface:      wgIface,
				AdvertiseIP:      advertiseIP,
				MasterRPCAddr:    masterRPC,
				Env:              env,
				Region:           region,
				SwapMB:           swapMB,
				NomadVersion:     nomadVersion,
				HostVolumes:      hostVolumes,
				PostScript:       postScript,
				SkipPreflight:    skipPreflight,
				Force:            force,
				DryRun:           dryRun,
				OnStep:           onStep,
			})
			if prog != nil {
				prog.Finish(err)
			}
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if dryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run Nomad Worker plan (node=%s, master_rpc=%s)\n\n%s", res.NodeName, res.MasterRPC, res.HCL)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Nomad Worker %q provisioned and joined Master (%s)!\n", res.NodeName, res.MasterRPC)
			_, _ = fmt.Fprintf(out, "  Advertise : %s\n", res.AdvertiseIP)
			_, _ = fmt.Fprintf(out, "\nVerify with: un worker ls (or un machine ls)\n")
			return nil
		},
	}

	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides port in target, e.g. 22146 for NAT)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path (defaults to active context / ~/.ssh/id_ed25519)")
	cmd.Flags().StringVar(&nodeName, "name", "worker-01", "Nomad node name")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `headscale` | `wireguard` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale/Headscale auth key (or set env TS_AUTHKEY)")
	cmd.Flags().StringVar(&loginServer, "login-server", "", "Headscale control plane URL (defaults to active context)")
	cmd.Flags().StringVar(&wgIface, "wg-iface", "wg0", "WireGuard interface name when --mesh wireguard is used")
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "Explicit advertise IP override")
	cmd.Flags().StringVar(&masterRPC, "master-rpc", "", "Override Master RPC address (default: from active Master context)")
	cmd.Flags().StringVar(&env, "env", "staging", "Nomad node meta.env (`staging` | `prod` | `shared`)")
	cmd.Flags().StringVar(&region, "region", "nat-lab", "Nomad node meta.region")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB (0 skips swap creation)")
	cmd.Flags().StringVar(&nomadVersion, "nomad-version", provisioner.DefaultNomadVersion, "HashiCorp Nomad version to install")
	cmd.Flags().StringArrayVar(&volumeFlags, "volume", nil, "Declare a Nomad host_volume (`name=/host/path`, repeatable)")
	cmd.Flags().StringVar(&postScript, "post-script", "", "Optional local shell script path or inline hook executed after joining")
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Skip pre-provision host readiness diagnostics")
	cmd.Flags().BoolVar(&force, "force", false, "Re-provision even if Nomad is already installed/active on this VM")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered nomad.hcl without touching the VPS")
	return cmd
}

func validateMeshMode(mesh string) error {
	switch strings.ToLower(strings.TrimSpace(mesh)) {
	case "tailscale", "headscale", "wireguard", "none":
		return nil
	default:
		return fmt.Errorf("invalid --mesh %q (supported: tailscale, headscale, wireguard, none)", mesh)
	}
}

func newMasterPreflightCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort  int
		keyPath  string
		mesh     string
		wgIface  string
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:     "preflight <user@host[:port]|vm_alias>",
		Short:   "Run pre-provision OS, sudo, RAM/disk, port, and mesh diagnostics on a target VPS",
		Example: `  un master preflight satu`,
		Args:    requireExactArg("un master preflight ubuntu@203.0.113.10:20187 -i ~/.ssh/id_ed25519"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateMeshMode(mesh); err != nil {
				return err
			}
			activeCtx, _, _ := config.ResolveActiveContext(rootOpts.contextName)
			target, _, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, activeCtx)
			if err != nil {
				return err
			}
			report, err := provisioner.RunPreflight(cmd.Context(), &sshx.CLI{Target: target}, target.Destination(), mesh, wgIface, true)
			if err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, report)
			}
			rows := make([][]string, 0, len(report.Checks))
			for _, c := range report.Checks {
				rows = append(rows, []string{strings.ToUpper(c.Status), c.Name, c.Detail})
			}
			printTable(out, []string{"STATUS", "CHECK", "DETAIL"}, rows)
			return report.SummaryErrors()
		},
	}
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port override")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh mode to verify (`tailscale` | `headscale` | `wireguard` | `none`)")
	cmd.Flags().StringVar(&wgIface, "wg-iface", "wg0", "WireGuard interface name")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newMasterJoinCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort       int
		keyPath       string
		nodeName      string
		mesh          string
		tailscaleKey  string
		loginServer   string
		wgIface       string
		advertiseIP   string
		swapMB        int
		nomadVersion  string
		serversCount  int
		postScript    string
		skipPreflight bool
		force         bool
		copyID        bool
		dryRun        bool
	)
	cmd := &cobra.Command{
		Use:     "join <user@host[:port]|vm_alias>",
		Short:   "Join an additional Nomad Server VPS to the active Master HA quorum",
		Example: `  un master join master-02 --servers 3`,
		Args:    requireExactArg("un master join ubuntu@203.0.113.15:22 --name master-02 --servers 3"),
		RunE: func(cmd *cobra.Command, args []string) error {
			masterCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if masterCtx == nil {
				return fmt.Errorf("select an active Master context first (`un context use <name>` or `-c <name>`)")
			}
			target, savedVM, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, masterCtx)
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("name") && savedVM != nil && savedVM.Name != "" {
				nodeName = defaultNodeNameForVM("master", savedVM.Name)
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(masterCtx.TailscaleKey)
			}
			if !cmd.Flags().Changed("login-server") && masterCtx.LoginServer != "" {
				loginServer = masterCtx.LoginServer
			}
			if !cmd.Flags().Changed("wg-iface") && masterCtx.WGInterface != "" {
				wgIface = masterCtx.WGInterface
			}
			if !cmd.Flags().Changed("mesh") && masterCtx.MeshMode != "" {
				mesh = masterCtx.MeshMode
			}
			if err := validateMeshMode(mesh); err != nil {
				return err
			}

			if !dryRun {
				cli := &sshx.CLI{Target: target}
				if err := cli.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
					return confirmPrompt(cmd, msg)
				}); err != nil {
					return err
				}
			}

			var prog *stepProgress
			var onStep func(int, int, string)
			if !dryRun {
				prog = newStepProgress(cmd.ErrOrStderr())
				onStep = prog.Step
			}

			res, err := provisioner.ProvisionMasterJoin(cmd.Context(), &sshx.CLI{Target: target}, provisioner.MasterOptions{
				MasterContext:    masterCtx,
				NodeName:         nodeName,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				LoginServer:      loginServer,
				WGInterface:      wgIface,
				AdvertiseIP:      advertiseIP,
				SwapMB:           swapMB,
				NomadVersion:     nomadVersion,
				BootstrapExpect:  serversCount,
				PostScript:       postScript,
				SkipPreflight:    skipPreflight,
				Force:            force,
				DryRun:           dryRun,
				OnStep:           onStep,
			})
			if prog != nil {
				prog.Finish(err)
			}
			if err != nil {
				return err
			}
			out := mustOut(cmd)
			if dryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run Nomad Master peer plan (advertise=%s)\n\n%s", res.AdvertiseIP, res.HCL)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Nomad Master peer provisioned and joined HA quorum (%s)!\n", res.AdvertiseIP)
			_, _ = fmt.Fprintf(out, "Verify with: un master ls\n")
			return nil
		},
	}
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port override")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path")
	cmd.Flags().StringVar(&nodeName, "name", "master-02", "Nomad server node name")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `headscale` | `wireguard` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale/Headscale auth key")
	cmd.Flags().StringVar(&loginServer, "login-server", "", "Headscale login server URL")
	cmd.Flags().StringVar(&wgIface, "wg-iface", "wg0", "WireGuard interface name")
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "Explicit advertise IP override")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB")
	cmd.Flags().StringVar(&nomadVersion, "nomad-version", provisioner.DefaultNomadVersion, "Nomad binary version")
	cmd.Flags().IntVar(&serversCount, "servers", 3, "Expected HA Nomad server quorum count (`bootstrap_expect`)")
	cmd.Flags().StringVar(&postScript, "post-script", "", "Optional post-provision shell hook")
	cmd.Flags().BoolVar(&skipPreflight, "skip-preflight", false, "Skip pre-provision host checks")
	cmd.Flags().BoolVar(&force, "force", false, "Re-provision existing Nomad server")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Auto-copy matching .pub SSH key if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview nomad.hcl without touching the VPS")
	return cmd
}

func parseVolumeFlags(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		name, hostPath, ok := strings.Cut(strings.TrimSpace(entry), "=")
		name = strings.TrimSpace(name)
		hostPath = strings.TrimSpace(hostPath)
		if !ok || name == "" || !strings.HasPrefix(hostPath, "/") {
			return nil, fmt.Errorf("invalid --volume %q: expected `name=/absolute/host/path`", entry)
		}
		out[name] = hostPath
	}
	return out, nil
}

func defaultNodeNameForVM(rolePrefix, vmName string) string {
	vmName = strings.TrimSpace(vmName)
	prefix := rolePrefix + "-"
	if strings.HasPrefix(strings.ToLower(vmName), prefix) {
		return vmName
	}
	return prefix + vmName
}

func ensureWorkerNameFreeInCluster(cmd *cobra.Command, masterCtx *config.ContextSpec, nodeName string, force bool) error {
	if force || masterCtx == nil {
		return nil
	}
	cleanName := strings.TrimSuffix(strings.TrimSpace(nodeName), ".global")
	if masterCtx.MasterNode != "" && strings.EqualFold(strings.TrimSuffix(masterCtx.MasterNode, ".global"), cleanName) {
		return fmt.Errorf("worker node name %q collides with Master node %q; choose a unique `--name`", nodeName, masterCtx.MasterNode)
	}
	sess, err := tunnel.Open(cmd.Context(), masterCtx)
	if err != nil {
		return nil
	}
	defer sess.Close()
	client, err := tunnel.NewNomadClient(sess.Address, masterCtx)
	if err != nil {
		return nil
	}
	if members, mErr := client.Agent().Members(); mErr == nil && members != nil {
		for _, m := range members.Members {
			if strings.EqualFold(strings.TrimSuffix(m.Name, ".global"), cleanName) {
				return fmt.Errorf("Nomad Master %q already uses name %q in context %q; choose a unique `--name`", m.Name, nodeName, masterCtx.Name)
			}
		}
	}
	if nodes, _, nErr := client.Nodes().List(nil); nErr == nil {
		for _, n := range nodes {
			if strings.EqualFold(n.Name, cleanName) {
				return fmt.Errorf("Nomad worker %q (%s) already exists in context %q; choose a unique `--name` or pass `--force` to re-provision", n.Name, n.Address, masterCtx.Name)
			}
		}
	}
	return nil
}
