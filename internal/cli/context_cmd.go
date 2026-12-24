package cli

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
)

func newContextCmd(rootOpts *rootOptions) *cobra.Command {
	var shortFlag bool
	var jsonFlag bool

	cmd := &cobra.Command{
		Use:   "context",
		Short: "Inspect and manage saved Nomad cluster/project contexts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runContextCurrent(cmd, rootOpts.contextName, shortFlag, jsonFlag)
		},
	}
	cmd.Flags().BoolVar(&shortFlag, "short", false, "Print active context name only")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")

	cmd.AddCommand(
		newContextCurrentCmd(rootOpts),
		newContextLsCmd(rootOpts),
		newContextCreateCmd(),
		newContextUseCmd(),
		newContextUnsetCmd(),
		newContextRmCmd(),
	)
	return cmd
}

func newContextCurrentCmd(rootOpts *rootOptions) *cobra.Command {
	var shortFlag bool
	var jsonFlag bool

	cmd := &cobra.Command{
		Use:     "current",
		Aliases: []string{"show"},
		Short:   "Show the currently active context",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runContextCurrent(cmd, rootOpts.contextName, shortFlag, jsonFlag)
		},
	}
	cmd.Flags().BoolVar(&shortFlag, "short", false, "Print active context name only")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func runContextCurrent(cmd *cobra.Command, cliCtx string, shortOut, jsonOut bool) error {
	active, source, err := config.ResolveActiveContext(cliCtx)
	if err != nil {
		return err
	}
	out := mustOut(cmd)
	name := "all"
	if active != nil {
		name = active.Name
	}
	if shortOut {
		_, err = fmt.Fprintln(out, name)
		return err
	}
	cfgFile, _ := config.ContextsFile()
	if jsonOut {
		payload := map[string]any{
			"active":      name,
			"source":      source,
			"config_file": cfgFile,
		}
		if active != nil {
			payload["context"] = active
		}
		return printJSON(out, payload)
	}
	if active == nil {
		_, err = fmt.Fprintf(out, "Active context : all (cluster-wide) [source: %s]\n", source)
		return err
	}
	var parts []string
	if active.Datacenter != "" {
		parts = append(parts, "dc="+active.Datacenter)
	}
	if active.Project != "" {
		parts = append(parts, "project="+active.Project)
	}
	if active.MeshIP != "" {
		parts = append(parts, "mesh="+active.MeshIP)
	}
	if active.DBHost != "" {
		parts = append(parts, "db_host="+active.DBHost)
	}
	if active.TailscaleKey != "" {
		parts = append(parts, "ts_key=saved")
	}
	if active.SSH != nil && active.SSH.Host != "" {
		parts = append(parts, fmt.Sprintf("ssh=%s:%d", active.SSH.Destination(), active.SSH.Port))
	} else if active.Address != "" {
		parts = append(parts, "address="+active.Address)
	}
	extra := ""
	if len(parts) > 0 {
		extra = " (" + strings.Join(parts, ", ") + ")"
	}
	_, _ = fmt.Fprintf(out, "Active context : %s%s [source: %s]\n", active.Name, extra, source)
	if active.Description != "" {
		_, _ = fmt.Fprintf(out, "Description    : %s\n", active.Description)
	}
	return nil
}

func newContextLsCmd(rootOpts *rootOptions) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List all saved contexts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := config.LoadStore()
			if err != nil {
				return err
			}
			active, source, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			activeName := "all"
			if active != nil {
				activeName = active.Name
			}
			names := make([]string, 0, len(st.Contexts))
			for k := range st.Contexts {
				names = append(names, k)
			}
			sort.Strings(names)

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"current":  activeName,
					"source":   source,
					"contexts": st.Contexts,
				})
			}

			rows := [][]string{
				{markIf(activeName == "all"), "all", "-", "-", "-", "All jobs/projects (default)"},
			}
			for _, n := range names {
				c := st.Contexts[n]
				endpoint := c.Address
				if endpoint == "" && c.SSH != nil {
					endpoint = fmt.Sprintf("ssh://%s:%d", c.SSH.Destination(), c.SSH.Port)
				}
				rows = append(rows, []string{
					markIf(n == activeName),
					n,
					valueOrDash(c.Project),
					valueOrDash(c.Datacenter),
					valueOrDash(endpoint),
					valueOrDash(c.Description),
				})
			}
			printTable(out, []string{"CUR", "NAME", "PROJECT", "DC", "ENDPOINT", "DESCRIPTION"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newContextCreateCmd() *cobra.Command {
	var (
		sshRaw      string
		sshPort     int
		sshKey      string
		address     string
		caCert      string
		token       string
		tokenFile   string
		tokenEnv    string
		datacenter  string
		project     string
		prefix      string
		env         string
		region      string
		dbHost       string
		tailscaleKey string
		machineHook  string
		meshMode     string
		loginServer  string
		wgIface      string
		tags         []string
		description string
		useNow      bool
	)

	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create or update a context",
		Args:  requireExactArg("un context create staging --ssh ubuntu@203.0.113.10 --use"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" || name == "all" || name == "none" || name == "default" {
				return fmt.Errorf("invalid context name %q", name)
			}
			st, err := config.LoadStore()
			if err != nil {
				return err
			}
			spec := st.Contexts[name]
			if spec == nil {
				spec = &config.ContextSpec{Name: name}
			}
			if cmd.Flags().Changed("ssh") {
				t, err := config.ParseSSHTarget(sshRaw, sshPort, sshKey)
				if err != nil {
					return err
				}
				spec.SSH = &t
			} else if spec.SSH != nil {
				if cmd.Flags().Changed("ssh-port") {
					spec.SSH.Port = sshPort
				}
				if cmd.Flags().Changed("ssh-key") {
					expanded, err := config.ExpandPath(sshKey)
					if err != nil {
						return err
					}
					spec.SSH.KeyPath = expanded
				}
			}
			setIfChanged(cmd, "address", &spec.Address, address)
			setIfChanged(cmd, "ca-cert", &spec.CACert, caCert)
			setIfChanged(cmd, "token", &spec.Token, token)
			setIfChanged(cmd, "token-file", &spec.TokenFile, tokenFile)
			setIfChanged(cmd, "token-env", &spec.TokenEnv, tokenEnv)
			setIfChanged(cmd, "datacenter", &spec.Datacenter, datacenter)
			setIfChanged(cmd, "project", &spec.Project, project)
			setIfChanged(cmd, "prefix", &spec.Prefix, prefix)
			setIfChanged(cmd, "env", &spec.Env, env)
			setIfChanged(cmd, "region", &spec.Region, region)
			setIfChanged(cmd, "db-host", &spec.DBHost, dbHost)
			setIfChanged(cmd, "tailscale-key", &spec.TailscaleKey, tailscaleKey)
			setIfChanged(cmd, "machine-hook", &spec.MachineHook, machineHook)
			setIfChanged(cmd, "mesh", &spec.MeshMode, meshMode)
			setIfChanged(cmd, "login-server", &spec.LoginServer, loginServer)
			setIfChanged(cmd, "wg-iface", &spec.WGInterface, wgIface)
			setIfChanged(cmd, "description", &spec.Description, description)
			if cmd.Flags().Changed("tag") {
				spec.Tags = tags
			}

			st.Contexts[name] = spec
			if useNow {
				st.Current = name
			}
			if err := config.SaveStore(st); err != nil {
				return err
			}
			out := mustOut(cmd)
			if useNow {
				_, _ = fmt.Fprintf(out, "Saved and activated context %q\n", name)
			} else {
				_, _ = fmt.Fprintf(out, "Saved context %q\n", name)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&sshRaw, "ssh", "", "SSH target ([user@]host[:port]) for automatic tunnel")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 0, "Override SSH port")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "SSH private key path")
	cmd.Flags().StringVar(&address, "address", "", "Direct Nomad HTTPS URL (no SSH tunnel)")
	cmd.Flags().StringVar(&caCert, "ca-cert", "", "Path to Nomad CA PEM file")
	cmd.Flags().StringVar(&token, "token", "", "Static Nomad ACL token")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to Nomad token file or .nomad-tokens.yml")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "Environment variable name holding Nomad token")
	cmd.Flags().StringVar(&datacenter, "datacenter", "", "Default Nomad datacenter")
	cmd.Flags().StringVarP(&project, "project", "p", "", "Filter/default project name")
	cmd.Flags().StringVar(&prefix, "prefix", "", "Filter jobs by name prefix")
	cmd.Flags().StringVar(&env, "env", "", "Default env constraint")
	cmd.Flags().StringVar(&region, "region", "", "Default region constraint")
	cmd.Flags().StringVar(&dbHost, "db-host", "", "Default PostgreSQL host for `un db`")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Default reusable Tailscale auth key for this context")
	cmd.Flags().StringVar(&machineHook, "machine-hook", "", "Default post-provision shell script/command executed on new nodes")
	cmd.Flags().StringVar(&meshMode, "mesh", "", "Default mesh networking mode (`tailscale` | `headscale` | `wireguard` | `none`)")
	cmd.Flags().StringVar(&loginServer, "login-server", "", "Default Headscale control URL")
	cmd.Flags().StringVar(&wgIface, "wg-iface", "", "Default WireGuard interface name (e.g. wg0)")
	cmd.Flags().StringArrayVarP(&tags, "tag", "t", nil, "Default/filter service tag")
	cmd.Flags().StringVarP(&description, "description", "d", "", "Context description")
	cmd.Flags().BoolVar(&useNow, "use", false, "Set as active context immediately")
	return cmd
}

func newContextUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use <name>",
		Short: "Switch active context (`all` resets to cluster-wide)",
		Args:  requireExactArg("un context use lab"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			st, err := config.LoadStore()
			if err != nil {
				return err
			}
			out := mustOut(cmd)
			if name == "all" || name == "none" || name == "default" {
				st.Current = ""
				if err := config.SaveStore(st); err != nil {
					return err
				}
				_, _ = fmt.Fprintln(out, "Active context reset to `all`")
				return nil
			}
			if _, ok := st.Contexts[name]; !ok {
				return fmt.Errorf("context %q not found", name)
			}
			st.Current = name
			if err := config.SaveStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "Switched active context to %q\n", name)
			return nil
		},
	}
}

func newContextUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset",
		Short: "Reset active context back to `all`",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := config.LoadStore()
			if err != nil {
				return err
			}
			st.Current = ""
			if err := config.SaveStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(mustOut(cmd), "Active context reset to `all`")
			return nil
		},
	}
}

func newContextRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a saved context",
		Args:  requireExactArg("un context rm lab"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			st, err := config.LoadStore()
			if err != nil {
				return err
			}
			if _, ok := st.Contexts[name]; !ok {
				return fmt.Errorf("context %q not found", name)
			}
			delete(st.Contexts, name)
			if st.Current == name {
				st.Current = ""
			}
			if err := config.SaveStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Removed context %q\n", name)
			return nil
		},
	}
}

func setIfChanged(cmd *cobra.Command, flagName string, dst *string, val string) {
	if cmd.Flags().Changed(flagName) {
		*dst = val
	}
}

func markIf(cond bool) string {
	if cond {
		return "*"
	}
	return ""
}
