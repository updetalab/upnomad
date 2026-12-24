package cli

import (
	"context"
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
		newVMSetCmd(),
		newVMRenameCmd(),
		newVMSyncCmd(),
		newVMRmCmd(),
		newVMSSHCmd(rootOpts),
	)
	return cmd
}

func newVMRegisterCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshPort int
		keyPath string
		env     string
		region  string
		copyID  bool
		force   bool
	)
	cmd := &cobra.Command{
		Use:     "register <name> <user@host[:port]>",
		Aliases: []string{"add"},
		Short:   "Verify SSH/sudo access, auto-detect active roles (Nomad/Postgres/stock), and save a VM alias",
		Example: strings.Trim(`
  # Register a VPS (automatically detects stock, master, worker, and/or db roles + Tailscale IP)
  un vm register worker01 ubuntu@203.0.113.11:20250 -i ~/.ssh/id_ed25519

  # Register a VPS with optional environment/region labels
  un vm register worker-01 ubuntu@203.0.113.11:20250 -i ~/.ssh/updeta_vm --env staging --region nat-lab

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
			vmStore, err := config.LoadVMStore()
			if err != nil {
				return err
			}
			if err := checkVMCollision(vmStore, name, target, "", force); err != nil {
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
			cli := &sshx.CLI{
				Target:            target,
				BeforeInteractive: func() { prog.Finish(nil) },
			}
			if err := cli.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
				prog.Finish(nil)
				return confirmPrompt(cmd, msg)
			}); err != nil {
				opErr = err
				return err
			}

			prog.Step(2, 2, fmt.Sprintf("Inspecting host role & saving VM alias %q", name))
			probe, _ := probeVMState(cmd.Context(), cli)
			meshIP := probe.MeshIP
			if err := checkVMCollision(vmStore, name, target, meshIP, force); err != nil {
				opErr = err
				return err
			}

			roles := config.NormalizeRoles(probe.Roles)
			if !cmd.Flags().Changed("env") && env == "" && probe.Env != "" {
				env = probe.Env
			}
			if !cmd.Flags().Changed("region") && region == "" && probe.Region != "" {
				region = probe.Region
			}

			ctxName := ""
			if activeCtx != nil {
				ctxName = activeCtx.Name
			}
			spec := &config.VMSpec{
				Name:     name,
				SSH:      target,
				Roles:    roles,
				NodeName: probe.NodeName,
				Context:  ctxName,
				Env:      env,
				Region:   region,
				MeshIP:   meshIP,
			}
			if err := config.UpsertVM(spec); err != nil {
				opErr = err
				return err
			}
			prog.Finish(nil)
			roleSummary := spec.RoleSummary()
			if roleSummary == "stock" {
				_, _ = fmt.Fprintf(
					mustOut(cmd),
					"Registered VM %q (%s, role=stock) — ready for `un master init %s`, `un worker add %s`, or `un db init-node %s`\n",
					name, target.Destination(), name, name, name,
				)
			} else {
				_, _ = fmt.Fprintf(
					mustOut(cmd),
					"Registered VM %q (%s, detected roles=%s) in ~/.config/un/vms.yaml\n",
					name, target.Destination(), roleSummary,
				)
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides :PORT in <user@host[:port]> if both are specified)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path (defaults to active context / ~/.ssh/id_ed25519)")
	cmd.Flags().StringVar(&env, "env", "", "Optional environment label")
	cmd.Flags().StringVar(&region, "region", "", "Optional region label")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password without prompting")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing VM alias or allow registering a duplicate IP/endpoint")
	return cmd
}

func newVMLsCmd() *cobra.Command {
	var (
		roleFilter string
		verbose    bool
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
				if roleFilter != "" && !vm.HasRole(roleFilter) {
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
				row := []string{
					name,
					vm.RoleSummary(),
					valueOrDash(vm.Context),
					fmt.Sprintf("%s:%s", vm.SSH.Destination(), portStr),
					valueOrDash(vm.MeshIP),
					valueOrDash(vm.Env),
					valueOrDash(vm.Region),
				}
				if verbose {
					row = append(row, valueOrDash(vm.NodeName), valueOrDash(vm.SSH.KeyPath))
				}
				rows = append(rows, row)
			}
			headers := []string{"NAME", "ROLE", "CONTEXT", "SSH", "MESH_IP", "ENV", "REGION"}
			if verbose {
				headers = append(headers, "NODE", "SSH_KEY")
			}
			printTable(out, headers, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&roleFilter, "role", "", "Filter by role (stock | master | worker | db)")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show Nomad node name and SSH private key path")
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

func checkVMCollision(st *config.VMStore, name string, target config.SSHTarget, meshIP string, force bool) error {
	if force || st == nil || len(st.VMs) == 0 {
		return nil
	}
	if existing, ok := st.VMs[name]; ok && existing != nil {
		return fmt.Errorf(
			"VM alias %q is already registered (%s, role=%s, context=%s); pass `--force` to overwrite it, or choose a different alias",
			name, formatSSHEndpoint(existing.SSH), existing.RoleSummary(), valueOrDash(existing.Context),
		)
	}

	names := make([]string, 0, len(st.VMs))
	for k := range st.VMs {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, otherName := range names {
		vm := st.VMs[otherName]
		if vm == nil || otherName == name {
			continue
		}
		if target.Host != "" && strings.EqualFold(vm.SSH.Host, target.Host) && effectivePort(vm.SSH.Port) == effectivePort(target.Port) {
			return fmt.Errorf(
				"SSH endpoint %s is already registered under alias %q (role=%s, context=%s); pass `--force` to register a duplicate alias or remove it via `un vm rm %s`",
				formatSSHEndpoint(target), otherName, vm.RoleSummary(), valueOrDash(vm.Context), otherName,
			)
		}
		if meshIP != "" && vm.MeshIP == meshIP {
			return fmt.Errorf(
				"host mesh IP %s is already registered under alias %q (%s); pass `--force` to register a duplicate alias",
				meshIP, otherName, formatSSHEndpoint(vm.SSH),
			)
		}
	}
	return nil
}

func effectivePort(p int) int {
	if p <= 0 {
		return 22
	}
	return p
}

func formatSSHEndpoint(t config.SSHTarget) string {
	if t.Port > 0 {
		return fmt.Sprintf("%s:%d", t.Destination(), t.Port)
	}
	return t.Destination()
}

type vmProbeResult struct {
	MeshIP   string
	Roles    []string
	NodeName string
	Env      string
	Region   string
}

const vmProbeScript = `set +e
ts_ip=$(tailscale ip -4 2>/dev/null | head -n1 || true)
host_name=$(hostname -s 2>/dev/null || hostname 2>/dev/null || true)
echo "TS_IP=${ts_ip}"
echo "HOST_NAME=${host_name}"
if systemctl is-active --quiet nomad 2>/dev/null && (sudo -n test -f /etc/nomad.d/nomad.hcl 2>/dev/null || [ -f /etc/nomad.d/nomad.hcl ]); then
  echo "NOMAD_ACTIVE=1"
  echo "---NOMAD_HCL_BEGIN---"
  sudo -n cat /etc/nomad.d/nomad.hcl 2>/dev/null || cat /etc/nomad.d/nomad.hcl 2>/dev/null || true
  echo ""
  echo "---NOMAD_HCL_END---"
fi
if systemctl is-active --quiet postgresql 2>/dev/null || [ -d /etc/postgresql ] || [ -f /opt/upnomad/postgres/docker-compose.yml ] || (docker ps --filter name=^/upnomad-postgres$ --filter status=running -q 2>/dev/null || sudo -n docker ps --filter name=^/upnomad-postgres$ --filter status=running -q 2>/dev/null) | grep -q .; then
  echo "PG_ACTIVE=1"
fi
`

func probeVMState(ctx context.Context, runner sshx.Runner) (vmProbeResult, error) {
	out, err := runner.Run(ctx, vmProbeScript)
	if err != nil && strings.TrimSpace(out) == "" {
		return vmProbeResult{Roles: []string{"stock"}}, err
	}
	return parseVMProbeOutput(out), nil
}

func parseVMProbeOutput(out string) vmProbeResult {
	res := vmProbeResult{Roles: []string{"stock"}}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")

	var (
		nomadActive bool
		pgActive    bool
		inHCL       bool
		hostName    string
		hclLines    []string
	)
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		switch {
		case trimmed == "---NOMAD_HCL_BEGIN---":
			inHCL = true
			continue
		case trimmed == "---NOMAD_HCL_END---":
			inHCL = false
			continue
		case inHCL:
			hclLines = append(hclLines, raw)
			continue
		case strings.HasPrefix(trimmed, "TS_IP="):
			ip := strings.TrimSpace(strings.TrimPrefix(trimmed, "TS_IP="))
			if strings.HasPrefix(ip, "100.") {
				res.MeshIP = ip
			}
		case strings.HasPrefix(trimmed, "HOST_NAME="):
			hostName = strings.TrimSpace(strings.TrimPrefix(trimmed, "HOST_NAME="))
		case trimmed == "NOMAD_ACTIVE=1":
			nomadActive = true
		case trimmed == "PG_ACTIVE=1":
			pgActive = true
		}
	}

	var detected []string
	if nomadActive {
		srv, cli, nodeName, env, reg := parseNomadHCLRole(strings.Join(hclLines, "\n"))
		if nodeName == "" {
			nodeName = hostName
		}
		res.NodeName = nodeName
		res.Env = env
		res.Region = reg
		if srv {
			detected = append(detected, "master")
		}
		if cli {
			detected = append(detected, "worker")
		}
	}
	if pgActive {
		detected = append(detected, "db")
	}
	res.Roles = config.NormalizeRoles(detected)
	return res
}

func parseNomadHCLRole(hcl string) (serverEnabled, clientEnabled bool, nodeName, env, region string) {
	section := ""
	depth := 0
	inMeta := false

	for _, raw := range strings.Split(hcl, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if depth == 0 {
			if k, v, ok := parseHCLStringKV(line); ok && k == "name" {
				nodeName = v
				continue
			}
			switch {
			case strings.HasPrefix(line, "server") && strings.Contains(line, "{"):
				section = "server"
				depth = 1
				continue
			case strings.HasPrefix(line, "client") && strings.Contains(line, "{"):
				section = "client"
				depth = 1
				inMeta = false
				continue
			}
		}
		if section == "client" && depth == 1 && strings.HasPrefix(line, "meta") && strings.Contains(line, "{") {
			inMeta = true
			depth = 2
			continue
		}

		opens := strings.Count(line, "{")
		closes := strings.Count(line, "}")
		if section == "server" && depth == 1 {
			if isHCLEnabledTrue(line) {
				serverEnabled = true
			}
		} else if section == "client" && depth == 1 {
			if isHCLEnabledTrue(line) {
				clientEnabled = true
			}
		} else if section == "client" && inMeta {
			if k, v, ok := parseHCLStringKV(line); ok {
				switch k {
				case "env":
					env = v
				case "region":
					region = v
				}
			}
		}

		depth += opens - closes
		if depth <= 1 {
			inMeta = false
		}
		if depth <= 0 {
			section = ""
			depth = 0
			inMeta = false
		}
	}
	return serverEnabled, clientEnabled, nodeName, env, region
}

func isHCLEnabledTrue(line string) bool {
	if idx := strings.IndexByte(line, '#'); idx >= 0 {
		line = line[:idx]
	}
	parts := strings.SplitN(line, "=", 2)
	if len(parts) != 2 {
		return false
	}
	return strings.TrimSpace(parts[0]) == "enabled" && strings.TrimSpace(parts[1]) == "true"
}

func parseHCLStringKV(line string) (string, string, bool) {
	if idx := strings.IndexByte(line, '#'); idx >= 0 {
		line = line[:idx]
	}
	parts := strings.SplitN(line, "=", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	k := strings.TrimSpace(parts[0])
	v := strings.Trim(strings.TrimSpace(parts[1]), `"`)
	return k, v, k != ""
}

func newVMSyncCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "sync [vm_alias]",
		Short: "Probe registered VMs via SSH and sync ROLE, MESH_IP, ENV, and REGION in ~/.config/un/vms.yaml",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := config.LoadVMStore()
			if err != nil {
				return err
			}
			var names []string
			if len(args) == 1 {
				name := strings.TrimSpace(args[0])
				if _, ok := st.VMs[name]; !ok {
					return fmt.Errorf("VM %q not found in vms.yaml", name)
				}
				names = []string{name}
			} else {
				for k, vm := range st.VMs {
					if vm != nil {
						names = append(names, k)
					}
				}
				sort.Strings(names)
			}
			if len(names) == 0 {
				_, _ = fmt.Fprintln(mustOut(cmd), "No VMs registered in ~/.config/un/vms.yaml.")
				return nil
			}

			prog := newStepProgress(cmd.ErrOrStderr())
			total := len(names)
			out := mustOut(cmd)
			for i, name := range names {
				vm := st.VMs[name]
				prog.Step(i+1, total, fmt.Sprintf("Syncing %s (%s)", name, vm.SSH.Destination()))
				probe, probeErr := probeVMState(cmd.Context(), &sshx.CLI{Target: vm.SSH})
				if probeErr != nil {
					prog.Finish(probeErr)
					return fmt.Errorf("sync %q: %w", name, probeErr)
				}
				vm.Roles = probe.Roles
				vm.NodeName = probe.NodeName
				if probe.MeshIP != "" {
					vm.MeshIP = probe.MeshIP
				}
				if probe.Env != "" {
					vm.Env = probe.Env
				}
				if probe.Region != "" {
					vm.Region = probe.Region
				}
				_, _ = fmt.Fprintf(out, "%s: role=%s mesh=%s env=%s region=%s\n",
					name, vm.RoleSummary(), valueOrDash(vm.MeshIP), valueOrDash(vm.Env), valueOrDash(vm.Region))
			}
			if err := config.SaveVMStore(st); err != nil {
				prog.Finish(err)
				return err
			}
			prog.Finish(nil)
			return nil
		},
	}
}

func newVMSetCmd() *cobra.Command {
	var (
		env         string
		region      string
		clearEnv    bool
		clearRegion bool
	)
	cmd := &cobra.Command{
		Use:     "set <vm_alias>",
		Aliases: []string{"edit"},
		Short:   "Add, edit, or clear ENV and REGION inventory labels on a registered VM",
		Example: strings.Trim(`
  # Set or update ENV and REGION labels on any VM (stock, master, worker, or db)
  un vm set satu --env lab --region nat-lab

  # Clear ENV or REGION label (either --clear-* or empty string "")
  un vm set satu --clear-env --clear-region
  un vm set satu --env ""
`, "\n"),
		Args: requireExactArg("un vm set satu --env lab --region nat-lab"),
		RunE: func(cmd *cobra.Command, args []string) error {
			envChanged := cmd.Flags().Changed("env")
			regionChanged := cmd.Flags().Changed("region")
			if !envChanged && !regionChanged && !clearEnv && !clearRegion {
				return formatArgError(
					cmd,
					"specify at least one label update (--env, --region, --clear-env, or --clear-region)",
					"un vm set satu --env lab --region nat-lab",
				)
			}

			name := strings.TrimSpace(args[0])
			st, err := config.LoadVMStore()
			if err != nil {
				return err
			}
			vm, ok := st.VMs[name]
			if !ok || vm == nil {
				return fmt.Errorf("VM %q not found in ~/.config/un/vms.yaml (list with `un vm ls`)", name)
			}

			if clearEnv {
				vm.Env = ""
			} else if envChanged {
				vm.Env = strings.TrimSpace(env)
			}
			if clearRegion {
				vm.Region = ""
			} else if regionChanged {
				vm.Region = strings.TrimSpace(region)
			}

			if err := config.SaveVMStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(
				mustOut(cmd),
				"Updated VM %q labels: env=%s region=%s\n",
				name, valueOrDash(vm.Env), valueOrDash(vm.Region),
			)
			return nil
		},
	}
	cmd.Flags().StringVar(&env, "env", "", "Set or clear ENV label (pass \"\" or use --clear-env to remove)")
	cmd.Flags().StringVar(&region, "region", "", "Set or clear REGION label (pass \"\" or use --clear-region to remove)")
	cmd.Flags().BoolVar(&clearEnv, "clear-env", false, "Remove ENV label")
	cmd.Flags().BoolVar(&clearRegion, "clear-region", false, "Remove REGION label")
	return cmd
}

func newVMRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rename <old_name> <new_name>",
		Aliases: []string{"mv"},
		Short:   "Rename a saved VM alias in ~/.config/un/vms.yaml (does not change OS hostname)",
		Example: `  un vm rename dua db-stg`,
		Args:    requireExactArgs(2, "un vm rename dua db-stg"),
		RunE: func(cmd *cobra.Command, args []string) error {
			oldName := strings.TrimSpace(args[0])
			newName := strings.TrimSpace(args[1])
			vm, err := config.RenameVM(oldName, newName)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Renamed VM alias %q -> %q (%s, roles=%s)\n", oldName, newName, vm.SSH.Destination(), vm.RoleSummary())
			return nil
		},
	}
}
