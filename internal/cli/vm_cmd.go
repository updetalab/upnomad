package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/sshx"
)

func newVMCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vm",
		Short: "Register and manage raw VPS/VM SSH inventory (~/.config/un/vms.yaml)",
	}
	cmd.AddCommand(
		newVMRegisterCmd(rootOpts),
		newVMLsCmd(),
		newVMRmCmd(),
		newVMSSHCmd(rootOpts),
	)
	return cmd
}

func newVMRegisterCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort int
		keyPath string
		role    string
		env     string
		region  string
		copyID  bool
	)
	cmd := &cobra.Command{
		Use:     "register <name> <user@host[:port]>",
		Aliases: []string{"add"},
		Short:   "Verify SSH/sudo access (auto-injecting .pub key if needed) and save a VM alias",
		Example: strings.Trim(`
  # Register a fresh stock VPS (for later use with master init / worker add / db init-node)
  un vm register worker01 ubuntu@203.0.113.11:20250 -i ~/.ssh/id_ed25519

  # Register an existing Master or Worker with role & metadata labels
  un vm register master01 ubuntu@203.0.113.10:20187 -i ~/.ssh/updeta_vm --role master
  un vm register worker-01 ubuntu@203.0.113.11:20250 -i ~/.ssh/updeta_vm --role worker --env staging --region nat-lab

  # Auto-copy matching .pub key via SSH password if key auth is not yet installed
  un vm register worker02 ubuntu@203.0.113.12:20251 -i ~/.ssh/updeta_vm --copy-id
`, "\n"),
		Args: requireExactArgs(2, "un vm register worker01 ubuntu@203.0.113.11:20250 -i ~/.ssh/id_ed25519"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			activeCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if sshPort > 0 {
				if parsed, pErr := config.ParseSSHTarget(args[1], 0, ""); pErr == nil && parsed.Port > 0 && parsed.Port != sshPort {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: --port %d overrides :%d in %q\n", sshPort, parsed.Port, args[1])
				}
			}
			target, _, err := config.ResolveSSHTarget(args[1], sshPort, keyPath, activeCtx)
			if err != nil {
				return err
			}

			prog := newStepProgress(cmd.ErrOrStderr())
			var opErr error
			defer func() {
				if opErr != nil {
					prog.Finish(opErr)
				}
			}()

			prog.Step(1, 2, fmt.Sprintf("Verifying SSH/sudo access on %s", target.Destination()))
			cli := &sshx.CLI{Target: target}
			if err := cli.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
				prog.Finish(nil)
				return confirmPrompt(cmd, msg)
			}); err != nil {
				opErr = err
				return err
			}

			prog.Step(2, 2, fmt.Sprintf("Detecting mesh IP & saving VM alias %q", name))
			meshIP := ""
			if out, tsErr := cli.Run(cmd.Context(), "tailscale ip -4 2>/dev/null | head -n1 || true"); tsErr == nil {
				ip := strings.TrimSpace(out)
				if strings.HasPrefix(ip, "100.") {
					meshIP = ip
				}
			}

			ctxName := ""
			if activeCtx != nil {
				ctxName = activeCtx.Name
			}
			if err := config.UpsertVM(&config.VMSpec{
				Name:    name,
				SSH:     target,
				Role:    role,
				Context: ctxName,
				Env:     env,
				Region:  region,
				MeshIP:  meshIP,
			}); err != nil {
				opErr = err
				return err
			}
			prog.Finish(nil)
			_, _ = fmt.Fprintf(
				mustOut(cmd),
				"Registered VM %q (%s) — ready for `un master init %s`, `un worker add %s`, or `un db init-node %s`\n",
				name, target.Destination(), name, name, name,
			)
			return nil
		},
	}
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides :PORT in <user@host[:port]> if both are specified)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path (defaults to active context / ~/.ssh/id_ed25519)")
	cmd.Flags().StringVar(&role, "role", "stock", "Intended role (stock | master | worker | db)")
	cmd.Flags().StringVar(&env, "env", "", "Optional environment label")
	cmd.Flags().StringVar(&region, "region", "", "Optional region label")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password without prompting")
	return cmd
}

func newVMLsCmd() *cobra.Command {
	var (
		roleFilter string
		jsonFlag   bool
	)
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List saved VMs in ~/.config/un/vms.yaml",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := config.LoadVMStore()
			if err != nil {
				return err
			}
			names := make([]string, 0, len(st.VMs))
			for name, vm := range st.VMs {
				if vm == nil {
					continue
				}
				if roleFilter != "" && vm.Role != roleFilter {
					continue
				}
				names = append(names, name)
			}
			sort.Strings(names)

			out := mustOut(cmd)
			if jsonFlag {
				filtered := make(map[string]*config.VMSpec, len(names))
				for _, n := range names {
					filtered[n] = st.VMs[n]
				}
				return printJSON(out, map[string]any{"vms": filtered})
			}
			if len(names) == 0 {
				_, _ = fmt.Fprintln(out, "No VMs registered yet. Register one via `un vm register <name> <user@host[:port]>`.")
				return nil
			}
			rows := make([][]string, 0, len(names))
			for _, name := range names {
				vm := st.VMs[name]
				portStr := "22/cfg"
				if vm.SSH.Port > 0 {
					portStr = strconv.Itoa(vm.SSH.Port)
				}
				rows = append(rows, []string{
					name,
					valueOrDash(vm.Role),
					valueOrDash(vm.Context),
					fmt.Sprintf("%s:%s", vm.SSH.Destination(), portStr),
					valueOrDash(vm.MeshIP),
					valueOrDash(vm.Env),
					valueOrDash(vm.Region),
				})
			}
			printTable(out, []string{"NAME", "ROLE", "CONTEXT", "SSH", "MESH_IP", "ENV", "REGION"}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&roleFilter, "role", "", "Filter by role (stock | master | worker | db)")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newVMRmCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"remove"},
		Short:   "Remove a VM alias from ~/.config/un/vms.yaml (does not touch the remote server)",
		Args:    requireExactArg("un vm rm worker01 -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			st, err := config.LoadVMStore()
			if err != nil {
				return err
			}
			if _, ok := st.VMs[name]; !ok {
				return fmt.Errorf("VM %q not found in vms.yaml", name)
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Remove VM alias %q from ~/.config/un/vms.yaml?", name))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}
			if err := config.RemoveVM(name); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Removed VM alias %q.\n", name)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newVMSSHCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort int
		keyPath string
	)
	cmd := &cobra.Command{
		Use:   "ssh <vm_alias_or_target> [-- <cmd>]",
		Short: "Open an interactive SSH shell or run a command on a registered VM",
		Args:  requireMinArgs(1, "un vm ssh worker01"),
		RunE: func(cmd *cobra.Command, args []string) error {
			activeCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			target, _, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, activeCtx)
			if err != nil {
				return err
			}
			remoteCmd := strings.Join(args[1:], " ")
			cli := &sshx.CLI{Target: target}
			if remoteCmd == "" {
				return cli.Interactive(cmd.Context(), "")
			}
			out, err := cli.RunCmd(cmd.Context(), remoteCmd, "")
			if out != "" {
				_, _ = fmt.Fprint(mustOut(cmd), out)
			}
			return err
		},
	}
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "Override SSH port (takes precedence over saved alias or :PORT in target)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "Override SSH private key path")
	return cmd
}
