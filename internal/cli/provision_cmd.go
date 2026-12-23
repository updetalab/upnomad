package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/provisioner"
	"github.com/updetalab/upnomad/internal/sshx"
)

func newMasterCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "master",
		Short: "Bootstrap and inspect Nomad Master (server) nodes",
	}
	cmd.AddCommand(
		newMasterInitCmd(rootOpts),
		newMasterLsCmd(rootOpts),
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
		noSaveTailscale bool
		advertiseIP     string
		swapMB          int
		nomadVersion    string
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
				nodeName = savedMachine.Name
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
			}
			if strings.TrimSpace(tailscaleKey) == "" && activeCtx != nil {
				tailscaleKey = strings.TrimSpace(activeCtx.TailscaleKey)
			}
			if mesh != "tailscale" && mesh != "none" {
				return fmt.Errorf("invalid --mesh %q (supported: tailscale, none)", mesh)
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

			res, err := provisioner.ProvisionMaster(cmd.Context(), &sshx.CLI{Target: target}, provisioner.MasterOptions{
				ContextName:      ctxName,
				NodeName:         nodeName,
				Datacenter:       datacenter,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				SaveTailscaleKey: !noSaveTailscale,
				AdvertiseIP:      advertiseIP,
				SwapMB:           swapMB,
				NomadVersion:     nomadVersion,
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
			_, _ = fmt.Fprintf(out, "\nNext: run `un status` or join a worker via `un worker add <user@host[:port]>`\n")
			return nil
		},
	}

	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides port in target, e.g. 22145 for NAT)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path (defaults to active context / ~/.ssh/id_ed25519)")
	cmd.Flags().StringVar(&nodeName, "name", "master-01", "Nomad node name")
	cmd.Flags().StringVar(&datacenter, "datacenter", "lab", "Nomad datacenter name")
	cmd.Flags().StringVar(&contextName, "context-name", "", "Context name to save (defaults to -c or `lab`)")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale auth key (or set env TS_AUTHKEY)")
	cmd.Flags().BoolVar(&noSaveTailscale, "no-save-tailscale-key", false, "Do not save Tailscale auth key in context config")
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "Explicit advertise IP override")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB (0 skips swap creation)")
	cmd.Flags().StringVar(&nomadVersion, "nomad-version", provisioner.DefaultNomadVersion, "HashiCorp Nomad version to install")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered nomad.hcl without touching the VPS")
	cmd.Flags().BoolVar(&forcePKI, "force-pki", false, "Regenerate CA certificate even if one already exists")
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
		mesh         string
		tailscaleKey string
		advertiseIP  string
		masterRPC    string
		env          string
		region       string
		swapMB       int
		nomadVersion string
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
				nodeName = savedMachine.Name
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
			if mesh != "tailscale" && mesh != "none" {
				return fmt.Errorf("invalid --mesh %q (supported: tailscale, none)", mesh)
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

			res, err := provisioner.ProvisionWorker(cmd.Context(), &sshx.CLI{Target: target}, provisioner.WorkerOptions{
				MasterContext:    masterCtx,
				NodeName:         nodeName,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				AdvertiseIP:      advertiseIP,
				MasterRPCAddr:    masterRPC,
				Env:              env,
				Region:           region,
				SwapMB:           swapMB,
				NomadVersion:     nomadVersion,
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
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale auth key (or set env TS_AUTHKEY)")
	cmd.Flags().StringVar(&advertiseIP, "advertise-ip", "", "Explicit advertise IP override")
	cmd.Flags().StringVar(&masterRPC, "master-rpc", "", "Override Master RPC address (default: from active Master context)")
	cmd.Flags().StringVar(&env, "env", "staging", "Nomad node meta.env (`staging` | `prod` | `shared`)")
	cmd.Flags().StringVar(&region, "region", "nat-lab", "Nomad node meta.region")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB (0 skips swap creation)")
	cmd.Flags().StringVar(&nomadVersion, "nomad-version", provisioner.DefaultNomadVersion, "HashiCorp Nomad version to install")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered nomad.hcl without touching the VPS")
	return cmd
}
