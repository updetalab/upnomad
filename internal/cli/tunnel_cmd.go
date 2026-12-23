package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func newTunnelCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tunnel",
		Short: "Manage persistent background SSH tunnels for DB and Nomad endpoints",
	}
	cmd.AddCommand(
		newTunnelUpCmd(rootOpts),
		newTunnelLsCmd(),
		newTunnelRmCmd(),
	)
	return cmd
}

func newTunnelUpCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		localPort int
		direct    bool
		nameFlag  string
	)
	cmd := &cobra.Command{
		Use:     "up <db|nomad> [target]",
		Aliases: []string{"start", "open"},
		Short:   "Open a detached background SSH tunnel to a DB host or Nomad Master",
		Example: strings.Trim(`
  # Forward Postgres/PgBouncer (:6432) from default DB host to 127.0.0.1:16432+
  un tunnel up db
  un tunnel up db db-stg --port 16432

  # Forward directly to PostgreSQL (:5432, bypassing PgBouncer)
  un tunnel up db db-stg --direct --port 15432

  # Forward Nomad Web UI / HTTPS API (:4646) from active or named context
  un tunnel up nomad lab
`, "\n"),
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := strings.ToLower(strings.TrimSpace(args[0]))
			if kind != "db" && kind != "nomad" {
				return fmt.Errorf("invalid tunnel target type %q (supported: `db`, `nomad`)\n  usage: %s", args[0], cmd.UseLine())
			}

			var targetArg string
			if len(args) == 2 {
				targetArg = strings.TrimSpace(args[1])
			}

			activeCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}

			var opts tunnel.ManagedOptions
			switch kind {
			case "db":
				host, err := config.ResolveDbHost(targetArg, activeCtx)
				if err != nil {
					return err
				}
				opts = tunnel.ManagedOptions{
					Name:             strings.TrimSpace(nameFlag),
					Kind:             "db",
					Target:           host.Name,
					SSH:              host.SSH,
					LocalPort:        localPort,
					DefaultLocalPort: 16432,
					RemotePort:       host.EffectivePgBouncerPort(),
				}
				if opts.Name == "" {
					opts.Name = host.Name
				}
				if direct {
					opts.DefaultLocalPort = 15432
					opts.RemotePort = host.EffectivePGPort()
					if strings.TrimSpace(nameFlag) == "" {
						opts.Name = host.Name + "-direct"
					}
				}
			case "nomad":
				ctxLookup := rootOpts.contextName
				if targetArg != "" {
					ctxLookup = targetArg
				}
				spec, _, err := config.ResolveActiveContext(ctxLookup)
				if err != nil {
					return err
				}
				if spec == nil {
					return fmt.Errorf("no Nomad context active for `un tunnel up nomad`\n  Run `un master init <vm_or_ssh>` first, or pass a context name (`un context ls`)")
				}
				if spec.SSH == nil || strings.TrimSpace(spec.SSH.Host) == "" {
					return fmt.Errorf("context %q has no SSH Master target configured\n  Bootstrap a Master with `un master init <vm_or_ssh> --context-name %s`, or set `--ssh` via `un context create %s --ssh user@host[:port]`", spec.Name, spec.Name, spec.Name)
				}
				remotePort := spec.RemotePort
				if remotePort <= 0 {
					remotePort = 4646
				}
				tName := strings.TrimSpace(nameFlag)
				if tName == "" {
					tName = "nomad-" + spec.Name
				}
				opts = tunnel.ManagedOptions{
					Name:             tName,
					Kind:             "nomad",
					Target:           spec.Name,
					Context:          spec.Name,
					SSH:              *spec.SSH,
					LocalPort:        localPort,
					DefaultLocalPort: 14646,
					RemotePort:       remotePort,
				}
			}

			var entry *tunnel.TunnelEntry
			if err := runWithProgress(cmd, false, fmt.Sprintf("Opening %s tunnel %q (%s)", opts.Kind, opts.Name, opts.SSH.Destination()), func() error {
				var sErr error
				entry, sErr = tunnel.StartManaged(cmd.Context(), opts)
				return sErr
			}); err != nil {
				return err
			}

			out := mustOut(cmd)
			_, _ = fmt.Fprintf(out, "Tunnel %q active in background (PID %d)\n", entry.Name, entry.PID)
			_, _ = fmt.Fprintf(out, "  Local  : 127.0.0.1:%d\n", entry.LocalPort)
			_, _ = fmt.Fprintf(out, "  Remote : 127.0.0.1:%d via %s\n", entry.RemotePort, entry.SSHDest)
			if entry.Kind == "db" {
				_, _ = fmt.Fprintf(out, "\nConnect GUI/sqlit -> Server: 127.0.0.1, Port: %d (TLS: disable, SSH: off)\n", entry.LocalPort)
			} else {
				_, _ = fmt.Fprintf(out, "\nOpen Nomad UI -> https://127.0.0.1:%d\n", entry.LocalPort)
			}
			_, _ = fmt.Fprintf(out, "Stop with    -> un tunnel rm %s\n", entry.Name)
			return nil
		},
	}
	cmd.Flags().IntVarP(&localPort, "port", "p", 0, "Local listen port (auto-picks free port from 16432/15432/14646 if omitted)")
	cmd.Flags().BoolVar(&direct, "direct", false, "For db: forward directly to PostgreSQL (:5432) instead of PgBouncer (:6432)")
	cmd.Flags().StringVar(&nameFlag, "name", "", "Custom tunnel name")
	return cmd
}

func newTunnelLsCmd() *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"status", "list"},
		Short:   "List managed background SSH tunnels and check live health",
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := tunnel.ListManaged()
			if err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{"tunnels": items})
			}
			if len(items) == 0 {
				_, _ = fmt.Fprintln(out, "No managed tunnels registered. Start one via `un tunnel up db` or `un tunnel up nomad`.")
				return nil
			}
			rows := make([][]string, 0, len(items))
			for _, it := range items {
				rows = append(rows, []string{
					it.Name,
					it.Kind,
					it.Target,
					valueOrDash(it.Context),
					fmt.Sprintf("127.0.0.1:%d", it.LocalPort),
					fmt.Sprintf("%s -> :%d", it.SSHDest, it.RemotePort),
					it.Status,
					fmt.Sprintf("%d", it.PID),
				})
			}
			printTable(out, []string{"NAME", "KIND", "TARGET", "CONTEXT", "LOCAL", "REMOTE", "STATUS", "PID"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newTunnelRmCmd() *cobra.Command {
	var (
		all   bool
		stale bool
	)
	cmd := &cobra.Command{
		Use:     "rm [tunnel_name]",
		Aliases: []string{"down", "stop", "close"},
		Short:   "Stop a background SSH tunnel and remove it from ~/.config/un/tunnels.yaml",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := mustOut(cmd)
			if all || stale {
				removed, err := tunnel.StopAllManaged(stale && !all)
				if err != nil {
					return err
				}
				if len(removed) == 0 {
					_, _ = fmt.Fprintln(out, "No matching tunnels to remove.")
					return nil
				}
				_, _ = fmt.Fprintf(out, "Stopped and removed %d tunnel(s): %s\n", len(removed), strings.Join(removed, ", "))
				return nil
			}
			if len(args) == 0 {
				return formatArgError(
					cmd,
					"specify a <tunnel_name> (or pass --all / --stale)",
					"un tunnel rm db-stg",
				)
			}
			entry, err := tunnel.StopManaged(strings.TrimSpace(args[0]))
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Stopped tunnel %q (127.0.0.1:%d, PID %d).\n", entry.Name, entry.LocalPort, entry.PID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Stop and remove all tunnels")
	cmd.Flags().BoolVar(&stale, "stale", false, "Remove only dead/stale tunnel entries")
	return cmd
}
