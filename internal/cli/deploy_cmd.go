package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/deploy"
	"github.com/updetalab/upnomad/internal/nomad"
	"github.com/updetalab/upnomad/internal/sshx"
)

var nonDNSCharsRe = regexp.MustCompile(`[^a-z0-9-]+`)

func newInitCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		nameFlag     string
		imageFlag    string
		portFlag     int
		replicasFlag int
		projectFlag  string
		dcFlag       string
		envFlag      string
		regionFlag   string
		networkFlag  string
		domainFlag   string
		fileFlag     string
		forceFlag    bool
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Scaffold a declarative un.yaml manifest inheriting active context defaults",
		Example: `  un init
  un init --name web-api --image ghcr.io/org/api:v1 --port 3000 --domain api.example.com`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			outPath := strings.TrimSpace(fileFlag)
			if outPath == "" {
				outPath = "un.yaml"
			}
			if !forceFlag {
				if _, err := os.Stat(outPath); err == nil {
					return fmt.Errorf("%s already exists (pass --force to overwrite)", outPath)
				}
			}

			name := strings.TrimSpace(nameFlag)
			if name == "" {
				if cwd, err := os.Getwd(); err == nil {
					name = sanitizeJobName(filepath.Base(cwd))
				}
				if name == "" {
					name = "my-service"
				}
			}

			var activeCtx *config.ContextSpec
			if spec, _, err := config.ResolveActiveContext(rootOpts.contextName); err == nil {
				activeCtx = spec
			}

			content := deploy.ScaffoldYAML(deploy.InitOptions{
				Name:       name,
				Image:      imageFlag,
				Port:       portFlag,
				Replicas:   replicasFlag,
				Project:    projectFlag,
				Datacenter: dcFlag,
				Env:        envFlag,
				Region:     regionFlag,
				Network:    networkFlag,
				Domain:     domainFlag,
			}, activeCtx)

			if err := os.WriteFile(outPath, []byte(content), 0644); err != nil {
				return fmt.Errorf("write %s: %w", outPath, err)
			}

			out := mustOut(cmd)
			_, _ = fmt.Fprintf(out, "Created %s (service=%q)\n", outPath, name)
			_, _ = fmt.Fprintf(out, "\nNext steps:\n")
			_, _ = fmt.Fprintf(out, "  1. Review %s and add any domains, env_vars, env_file, or bws secrets\n", outPath)
			_, _ = fmt.Fprintf(out, "  2. Preview HCL : un deploy %s --render-only\n", outPath)
			_, _ = fmt.Fprintf(out, "  3. Plan / ship : un deploy %s --dry-run  ->  un deploy %s -y\n", outPath, outPath)
			return nil
		},
	}

	cmd.Flags().StringVar(&nameFlag, "name", "", "Service / Nomad job name (defaults to sanitized directory name)")
	cmd.Flags().StringVar(&imageFlag, "image", "nginx:alpine", "Container image")
	cmd.Flags().IntVarP(&portFlag, "port", "p", 80, "Exposed HTTP/container port")
	cmd.Flags().IntVar(&replicasFlag, "replicas", 1, "Initial task group replica count")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project label (`meta.project`, defaults to active context)")
	cmd.Flags().StringVar(&dcFlag, "datacenter", "", "Nomad datacenter (defaults to active context)")
	cmd.Flags().StringVar(&envFlag, "env", "", "Placement meta.env constraint (`staging` | `prod`)")
	cmd.Flags().StringVar(&regionFlag, "region", "", "Placement meta.region constraint")
	cmd.Flags().StringVar(&networkFlag, "network", "", "Network mode (`mesh` | `default`)")
	cmd.Flags().StringVar(&domainFlag, "domain", "", "Optional ingress hostname (`host=` service tag)")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "un.yaml", "Output manifest path")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "Overwrite existing manifest file")
	return cmd
}

func newDeployCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		renderOnlyFlag   bool
		showSecretsFlag  bool
		dryRunFlag       bool
		yesFlag          bool
		waitFlag         bool
		waitTimeout      time.Duration
		secretsModeFlag  string
		bwsProjectIDFlag string
		varFileFlags     []string
		varFlags         []string
	)

	cmd := &cobra.Command{
		Use:   "deploy [un.yaml | job.hcl]",
		Short: "Compile un.yaml (or load .hcl), plan, and deploy a job to Nomad",
		Example: `  un deploy
  un deploy un.yaml --render-only
  un deploy un.yaml --dry-run
  un deploy service.nomad.hcl -y`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return formatArgError(cmd, fmt.Sprintf("unexpected extra argument(s) %s for `un deploy` (expected at most 1 manifest path)", formatQuotedArgs(args[1:])), "un deploy un.yaml --dry-run")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			manifestPath := "un.yaml"
			if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
				manifestPath = args[0]
			}

			out := mustOut(cmd)
			lower := strings.ToLower(manifestPath)
			isRawHCL := strings.HasSuffix(lower, ".hcl") || strings.HasSuffix(lower, ".nomad")

			var (
				hcl          string
				envSummary   string
				varPath      string
				secretValues map[string]string
				useNomadVar  bool
			)
			if isRawHCL {
				raw, err := os.ReadFile(manifestPath)
				if err != nil {
					return fmt.Errorf("read Nomad HCL %s: %w", manifestPath, err)
				}
				hcl = string(raw)
			} else {
				m, err := deploy.LoadManifest(manifestPath)
				if err != nil {
					return err
				}
				if cmd.Flags().Changed("secrets-mode") {
					m.SecretsMode = strings.ToLower(strings.TrimSpace(secretsModeFlag))
					if err := m.Validate(); err != nil {
						return err
					}
				}
				envRes, err := deploy.ResolveEnv(cmd.Context(), m, filepath.Dir(manifestPath), newBWSClient(), bwsProjectIDFlag)
				if err != nil {
					return err
				}
				_, secretValues = envRes.SplitEnv()
				useNomadVar = m.SecretsMode == "nomad-var" && len(secretValues) > 0
				varPath = m.NomadVarPath()

				if envRes.FromEnvVars > 0 || envRes.FromEnvFile > 0 || envRes.FromBWS > 0 {
					envSummary = fmt.Sprintf("Resolved env: %d env_vars, %d env_file, %d bws (mode=%s)", envRes.FromEnvVars, envRes.FromEnvFile, envRes.FromBWS, m.SecretsMode)
				}
				if renderOnlyFlag {
					rendered := deploy.CompileHCL(m, envRes, showSecretsFlag)
					if envSummary != "" {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", envSummary)
					}
					_, _ = fmt.Fprint(out, rendered)
					return nil
				}
				hcl = deploy.CompileHCL(m, envRes, true)
			}

			if renderOnlyFlag {
				_, _ = fmt.Fprint(out, hcl)
				return nil
			}

			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			var varsHCL strings.Builder
			for _, vf := range varFileFlags {
				rawVars, err := os.ReadFile(vf)
				if err != nil {
					return fmt.Errorf("read --var-file %s: %w", vf, err)
				}
				varsHCL.Write(rawVars)
				varsHCL.WriteByte('\n')
			}
			for _, kv := range varFlags {
				k, v, ok := strings.Cut(kv, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" {
					return fmt.Errorf("invalid --var %q (expected KEY=VALUE)", kv)
				}
				fmt.Fprintf(&varsHCL, "%s = %s\n", k, strconv.Quote(v))
			}

			job, plan, err := nomad.PlanJobHCLWithVars(client, hcl, varsHCL.String())
			if err != nil {
				return err
			}

			if envSummary != "" {
				_, _ = fmt.Fprintln(out, envSummary)
			}
			if useNomadVar {
				_, _ = fmt.Fprintf(out, "Nomad Variable : %s (%d secret key(s))\n", varPath, len(secretValues))
			}
			_, _ = fmt.Fprint(out, nomad.FormatPlanSummary(job, plan))

			if dryRunFlag {
				_, _ = fmt.Fprintln(out, "\nDry-run complete (no changes applied).")
				return nil
			}

			jobName := derefStr(job.ID)
			if !yesFlag {
				ok, pErr := confirmPrompt(cmd, fmt.Sprintf("Deploy job %q to Nomad? [y/N] ", jobName))
				if pErr != nil {
					return pErr
				}
				if !ok {
					_, _ = fmt.Fprintln(out, "Cancelled.")
					return nil
				}
			}

			if useNomadVar {
				if err := nomad.UpsertJobSecrets(client, varPath, secretValues); err != nil {
					return err
				}
			}

			resp, err := nomad.DeployJob(client, job, plan.JobModifyIndex)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(out, "\nSubmitted job %q (eval=%s).\n", jobName, shortID(resp.EvalID))
			if strings.TrimSpace(resp.Warnings) != "" {
				_, _ = fmt.Fprintf(out, "Warnings: %s\n", strings.TrimSpace(resp.Warnings))
			}

			if waitFlag {
				wCtx, stopSig := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
				defer stopSig()
				wCtx, cancelTimeout := context.WithTimeout(wCtx, waitTimeout)
				defer cancelTimeout()

				prog := newStepProgress(cmd.ErrOrStderr())
				prog.Step(1, 1, fmt.Sprintf("Waiting for %s deployment to become healthy", jobName))
				depID, wErr := nomad.WaitForDeployment(wCtx, client, resp.EvalID, 2*time.Second)
				prog.Finish(wErr)
				if wErr != nil {
					return wErr
				}
				if depID != "" {
					_, _ = fmt.Fprintf(out, "Deployment %s succeeded!\n", shortID(depID))
				}
			}
			_, _ = fmt.Fprintf(out, "\nNext: un ps %s   |   un inspect %s   |   un logs %s -f\n", jobName, jobName, jobName)
			return nil
		},
	}

	cmd.Flags().BoolVar(&renderOnlyFlag, "render-only", false, "Compile un.yaml to Nomad HCL and print to stdout without touching cluster")
	cmd.Flags().BoolVar(&showSecretsFlag, "show-secrets", false, "Reveal .env and bws secret values in --render-only output")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false, "Parse & run Nomad deployment plan without registering changes")
	cmd.Flags().BoolVarP(&yesFlag, "yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&waitFlag, "wait", true, "Wait for rolling deployment health checks to pass (`--wait=false` returns after submit)")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "Maximum time to wait for healthy deployment")
	cmd.Flags().StringVar(&secretsModeFlag, "secrets-mode", "", "Override manifest secret storage mode (`env` | `nomad-var`)")
	cmd.Flags().StringVar(&bwsProjectIDFlag, "bws-project-id", "", "Override Bitwarden Secrets Manager project UUID")
	cmd.Flags().StringArrayVar(&varFileFlags, "var-file", nil, "HCL2 variable file for .hcl/.nomad jobs (repeatable)")
	cmd.Flags().StringArrayVar(&varFlags, "var", nil, "HCL2 variable override (`key=value`, repeatable)")
	return cmd
}

func newScaleCmd(rootOpts *rootOptions) *cobra.Command {
	var groupFlag string
	cmd := &cobra.Command{
		Use:     "scale <job> <count>",
		Short:   "Scale a Nomad job task group to a target replica count",
		Example: `  un scale web-api 3`,
		Args:    requireExactArgs(2, "un scale web-api 3"),
		RunE: func(cmd *cobra.Command, args []string) error {
			count, err := strconv.Atoi(args[1])
			if err != nil {
				return formatArgError(cmd, fmt.Sprintf("invalid <count> %q: must be a non-negative integer", args[1]), "un scale web-api 3")
			}

			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			group, resp, err := nomad.ScaleJob(client, args[0], groupFlag, count)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Scaled %s (group=%s) -> %d replicas (eval=%s)\n", args[0], group, count, shortID(resp.EvalID))
			return nil
		},
	}
	cmd.Flags().StringVar(&groupFlag, "group", "", "Target task group name (auto-selected if job has one group)")
	return cmd
}

func newRestartCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		allocFlag string
		taskFlag  string
	)
	cmd := &cobra.Command{
		Use:     "restart <job>",
		Short:   "Restart running allocation(s) or a specific task of a Nomad job",
		Example: `  un restart web-api`,
		Args:    requireExactArg("un restart web-api"),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			ids, err := nomad.RestartJob(client, args[0], allocFlag, taskFlag)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Restarted %d allocation(s) for %q: %s\n", len(ids), args[0], strings.Join(ids, ", "))
			return nil
		},
	}
	cmd.Flags().StringVar(&allocFlag, "alloc", "", "Restart only a specific allocation ID or prefix")
	cmd.Flags().StringVar(&taskFlag, "task", "", "Restart only a specific task name")
	return cmd
}

func newRollbackCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		versionFlag uint64
		yesFlag     bool
	)
	cmd := &cobra.Command{
		Use:     "rollback <job>",
		Short:   "Revert a Nomad job to its previous (or specified) version",
		Example: `  un rollback web-api -y`,
		Args:    requireExactArg("un rollback web-api -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yesFlag {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Roll back job %q? [y/N] ", args[0]))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			var target *uint64
			if cmd.Flags().Changed("version") {
				target = &versionFlag
			}
			ver, resp, err := nomad.RollbackJob(client, args[0], target)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Rolled back %q to version %d (eval=%s)\n", args[0], ver, shortID(resp.EvalID))
			return nil
		},
	}
	cmd.Flags().Uint64Var(&versionFlag, "version", 0, "Specific Nomad job version to revert to (defaults to previous version)")
	cmd.Flags().BoolVarP(&yesFlag, "yes", "y", false, "Skip confirmation prompt")
	return cmd
}

func newStopCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		purgeFlag bool
		yesFlag   bool
	)
	cmd := &cobra.Command{
		Use:     "stop <job>",
		Short:   "Stop and deregister a Nomad job",
		Example: `  un stop web-api --purge -y`,
		Args:    requireExactArg("un stop web-api -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yesFlag {
				action := "Stop and deregister"
				if purgeFlag {
					action = "Stop and PERMANENTLY purge"
				}
				ok, err := confirmPrompt(cmd, fmt.Sprintf("%s job %q? [y/N] ", action, args[0]))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			evalID, err := nomad.StopJob(client, args[0], purgeFlag)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Stopped job %q (purge=%t, eval=%s)\n", args[0], purgeFlag, shortID(evalID))
			return nil
		},
	}
	cmd.Flags().BoolVar(&purgeFlag, "purge", false, "Immediately purge job from Nomad state")
	cmd.Flags().BoolVarP(&yesFlag, "yes", "y", false, "Skip confirmation prompt")
	return cmd
}

func newCaddyCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "caddy",
		Short: "Inspect cluster ingress routes and generate Caddyfile reverse-proxy snippets",
	}

	var (
		vmFlag   string
		jsonFlag bool
	)
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show Nomad service ingress routes and optional Caddy host status",
		Example: `  un caddy status
  un caddy status --vm satu`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := mustOut(cmd)

			type vmCaddyStatus struct {
				VM         string `json:"vm"`
				Active     string `json:"active"`
				Version    string `json:"version,omitempty"`
				HasConfig  bool   `json:"has_caddyfile"`
				ProbeError string `json:"error,omitempty"`
			}
			var hostInfo *vmCaddyStatus
			if strings.TrimSpace(vmFlag) != "" {
				var activeCtx *config.ContextSpec
				if spec, _, err := config.ResolveActiveContext(rootOpts.contextName); err == nil {
					activeCtx = spec
				}
				target, _, err := config.ResolveSSHTarget(vmFlag, 0, "", activeCtx)
				if err != nil {
					return err
				}
				hostInfo = &vmCaddyStatus{VM: vmFlag, Active: "unknown"}
				res, sErr := (&sshx.CLI{Target: target}).Run(cmd.Context(), `
ACTIVE=$(systemctl is-active caddy 2>/dev/null || echo "inactive")
VER=$(caddy version 2>/dev/null | head -n1 || true)
CFG=0
[ -f /etc/caddy/Caddyfile ] && CFG=1
echo "ACTIVE=$ACTIVE"
echo "VER=$VER"
echo "CFG=$CFG"
`)
				if sErr != nil {
					hostInfo.ProbeError = sErr.Error()
				} else {
					for _, line := range strings.Split(res, "\n") {
						line = strings.TrimSpace(line)
						switch {
						case strings.HasPrefix(line, "ACTIVE="):
							hostInfo.Active = strings.TrimPrefix(line, "ACTIVE=")
						case strings.HasPrefix(line, "VER="):
							hostInfo.Version = strings.TrimPrefix(line, "VER=")
						case line == "CFG=1":
							hostInfo.HasConfig = true
						}
					}
				}
			}

			var routes []nomad.IngressRoute
			var clusterErr error
			if _, _, sess, client, err := openNomadSession(cmd, rootOpts); err != nil {
				clusterErr = err
			} else {
				routes, clusterErr = nomad.DiscoverIngressRoutes(client, "")
				sess.Close()
			}
			if clusterErr != nil && hostInfo == nil {
				return clusterErr
			}

			if jsonFlag {
				return printJSON(out, map[string]any{
					"host":   hostInfo,
					"routes": routes,
				})
			}

			if hostInfo != nil {
				_, _ = fmt.Fprintf(out, "Caddy Host (%s): status=%s, version=%s, /etc/caddy/Caddyfile=%t\n",
					hostInfo.VM, hostInfo.Active, valueOrDash(hostInfo.Version), hostInfo.HasConfig)
				if hostInfo.ProbeError != "" {
					_, _ = fmt.Fprintf(out, "  SSH Probe Error: %s\n", hostInfo.ProbeError)
				}
				_, _ = fmt.Fprintln(out)
			}

			if clusterErr != nil {
				_, _ = fmt.Fprintf(out, "Cluster routes unavailable: %v\n", clusterErr)
				return nil
			}
			if len(routes) == 0 {
				_, _ = fmt.Fprintln(out, "No ingress routes declared (add `domains:` in un.yaml or `host=<domain>` service tags).")
				return nil
			}
			rows := make([][]string, 0, len(routes))
			for _, r := range routes {
				rows = append(rows, []string{
					r.Domain,
					r.JobID,
					valueOrDash(r.Upstream),
					valueOrDash(r.HealthPath),
					valueOrDash(r.NodeName),
					r.Status,
				})
			}
			printTable(out, []string{"DOMAIN", "JOB", "UPSTREAM", "HEALTH", "NODE", "STATUS"}, rows)
			return nil
		},
	}
	statusCmd.Flags().StringVar(&vmFlag, "vm", "", "Optional VM alias or SSH target to probe Caddy systemd status")
	statusCmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")

	var (
		domainFlag   string
		upstreamFlag string
	)
	snippetCmd := &cobra.Command{
		Use:   "snippet [job | un.yaml]",
		Short: "Generate a copy-pasteable Caddyfile reverse_proxy snippet",
		Example: `  un caddy snippet
  un caddy snippet web-api
  un caddy snippet ./un.yaml
  un caddy snippet --domain api.example.com --upstream 100.107.61.39:23456`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return formatArgError(cmd, fmt.Sprintf("unexpected extra argument(s) %s for `un caddy snippet` (expected at most 1)", formatQuotedArgs(args[1:])), "un caddy snippet web-api")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			out := mustOut(cmd)
			if strings.TrimSpace(domainFlag) != "" && strings.TrimSpace(upstreamFlag) != "" {
				routes := []nomad.IngressRoute{{
					Domain:   strings.TrimSpace(domainFlag),
					Upstream: strings.TrimSpace(upstreamFlag),
				}}
				_, _ = fmt.Fprint(out, nomad.RenderCaddyfileSnippet(routes))
				return nil
			}

			arg := ""
			if len(args) == 1 {
				arg = strings.TrimSpace(args[0])
			}
			if arg != "" && (strings.HasSuffix(strings.ToLower(arg), ".yaml") || strings.HasSuffix(strings.ToLower(arg), ".yml")) {
				m, err := deploy.LoadManifest(arg)
				if err != nil {
					return err
				}
				var routes []nomad.IngressRoute
				upstream := ""
				if m.Port > 0 {
					upstream = fmt.Sprintf("<worker-mesh-ip>:%d", m.Port)
				}
				for _, d := range m.Domains {
					routes = append(routes, nomad.IngressRoute{
						Domain:     d,
						JobID:      m.Name,
						Upstream:   upstream,
						HealthPath: m.Health.Path,
					})
				}
				_, _ = fmt.Fprint(out, nomad.RenderCaddyfileSnippet(routes))
				return nil
			}

			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			routes, err := nomad.DiscoverIngressRoutes(client, arg)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprint(out, nomad.RenderCaddyfileSnippet(routes))
			return nil
		},
	}
	snippetCmd.Flags().StringVar(&domainFlag, "domain", "", "Static domain for offline snippet generation")
	snippetCmd.Flags().StringVar(&upstreamFlag, "upstream", "", "Static upstream host:port for offline snippet generation")

	var (
		syncVMFlag    string
		caddyfilePath string
		syncDryRun    bool
		syncYes       bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "Generate ingress routes from Nomad `host=` service tags and reload Caddy over SSH",
		Example: `  un caddy sync --vm ingress-01 --dry-run
  un caddy sync --vm ingress-01 -y`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			routes, err := nomad.DiscoverIngressRoutes(client, "")
			if err != nil {
				return err
			}
			snippet := nomad.RenderCaddyfileSnippet(routes)

			vmTarget := strings.TrimSpace(syncVMFlag)
			if vmTarget == "" {
				if st, loadErr := config.LoadVMStore(); loadErr == nil {
					for _, name := range []string{"caddy", "ingress"} {
						if v := st.VMs[name]; v != nil {
							vmTarget = name
							break
						}
					}
				}
			}
			if vmTarget == "" && !syncDryRun {
				return fmt.Errorf("specify ingress VM via `--vm <alias|user@host[:port]>` (or use `--dry-run` to preview routes)")
			}

			existing := ""
			var target config.SSHTarget
			if vmTarget != "" {
				target, _, err = config.ResolveSSHTarget(vmTarget, 0, "", spec)
				if err != nil {
					return err
				}
				if outCfg, rErr := (&sshx.CLI{Target: target}).Run(cmd.Context(), fmt.Sprintf("sudo cat %q 2>/dev/null || true", caddyfilePath)); rErr == nil {
					existing = outCfg
				}
			}

			merged := nomad.MergeCaddyfileBlock(existing, snippet)
			out := mustOut(cmd)
			if syncDryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run Caddyfile merge (%d route(s), target=%s:%s)\n\n%s", len(routes), valueOrDash(vmTarget), caddyfilePath, merged)
				return nil
			}

			if !syncYes {
				ok, pErr := confirmPrompt(cmd, fmt.Sprintf("Sync %d Nomad ingress route(s) to %s:%s and reload Caddy? [y/N] ", len(routes), vmTarget, caddyfilePath))
				if pErr != nil {
					return pErr
				}
				if !ok {
					_, _ = fmt.Fprintln(out, "Cancelled.")
					return nil
				}
			}

			cli := &sshx.CLI{Target: target}
			tmpRemote := caddyfilePath + ".upnomad.tmp"
			uploadScript := fmt.Sprintf("set -euo pipefail\nsudo mkdir -p %q\ncat <<'__UPNOMAD_CADDY__' | sudo tee %q >/dev/null\n%s__UPNOMAD_CADDY__\nsudo caddy validate --config %q\nsudo mv %q %q\nsudo systemctl reload caddy || sudo systemctl restart caddy\n",
				filepath.Dir(caddyfilePath), tmpRemote, merged, tmpRemote, tmpRemote, caddyfilePath)
			if _, err := cli.Run(cmd.Context(), uploadScript); err != nil {
				return fmt.Errorf("apply Caddyfile on %s: %w", vmTarget, err)
			}
			_, _ = fmt.Fprintf(out, "Synced %d route(s) to %s:%s and reloaded Caddy cleanly.\n", len(routes), vmTarget, caddyfilePath)
			return nil
		},
	}
	syncCmd.Flags().StringVar(&syncVMFlag, "vm", "", "Target ingress VM alias or SSH destination running Caddy")
	syncCmd.Flags().StringVar(&caddyfilePath, "caddyfile", "/etc/caddy/Caddyfile", "Remote Caddyfile path")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "Preview merged Caddyfile without touching the ingress VPS")
	syncCmd.Flags().BoolVarP(&syncYes, "yes", "y", false, "Skip confirmation prompt")

	cmd.AddCommand(statusCmd, snippetCmd, syncCmd)
	return cmd
}

func sanitizeJobName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = nonDNSCharsRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}
