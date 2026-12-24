package cli

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/hashicorp/nomad/api"
	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/nomad"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func openNomadSession(cmd *cobra.Command, rootOpts *rootOptions) (*config.ContextSpec, string, *tunnel.Session, *api.Client, error) {
	spec, source, err := config.ResolveActiveContext(rootOpts.contextName)
	if err != nil {
		return nil, "", nil, nil, err
	}
	ctxName := source
	if spec != nil && strings.TrimSpace(spec.Name) != "" {
		ctxName = spec.Name
	}
	sess, err := tunnel.Open(cmd.Context(), spec)
	if err != nil {
		return nil, "", nil, nil, err
	}
	client, err := tunnel.NewNomadClient(sess.Address, spec)
	if err != nil {
		sess.Close()
		return nil, "", nil, nil, err
	}
	return spec, ctxName, sess, client, nil
}

func newPsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		allFlag     bool
		projectFlag string
		prefixFlag  string
		tagFlags    []string
		jsonFlag    bool
	)
	cmd := &cobra.Command{
		Use:   "ps [job]",
		Short: "List running allocations across Nomad jobs",
		Example: `  un ps
  un ps web-api -a
  un ps --project updeta --tag api`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return formatArgError(cmd, fmt.Sprintf("unexpected extra argument(s) %s for `un ps` (expected at most 1)", formatQuotedArgs(args[1:])), "un ps web-api -a")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			jobID := ""
			if len(args) == 1 {
				jobID = args[0]
			}
			filter := nomad.MergeFilter(spec, projectFlag, prefixFlag, tagFlags)
			allocs, err := nomad.ListAllocationsFiltered(client, jobID, allFlag, filter)
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, allocs)
			}
			if len(allocs) == 0 {
				if !allFlag {
					_, _ = fmt.Fprintln(out, "No running allocations found. Pass `-a` to include stopped/completed allocations.")
					return nil
				}
				_, _ = fmt.Fprintln(out, "No allocations found.")
				return nil
			}

			rows := make([][]string, 0, len(allocs))
			for _, a := range allocs {
				restarts := 0
				for _, st := range a.TaskStates {
					if st != nil {
						restarts += int(st.Restarts)
					}
				}
				node := a.NodeName
				if node == "" {
					node = shortID(a.NodeID)
				}
				rows = append(rows, []string{
					shortID(a.ID),
					a.JobID,
					a.TaskGroup,
					valueOrDash(node),
					a.ClientStatus,
					strconv.Itoa(restarts),
					nomad.FormatAge(a.CreateTime),
				})
			}
			printTable(out, []string{"ALLOC_ID", "JOB", "TASK_GROUP", "NODE", "STATUS", "RESTARTS", "AGE"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&allFlag, "all", "a", false, "Include stopped, failed, and completed allocations")
	cmd.Flags().StringVarP(&projectFlag, "project", "p", "", "Filter by Nomad job meta.project (overrides context)")
	cmd.Flags().StringVar(&prefixFlag, "prefix", "", "Filter by job name/ID prefix (overrides context)")
	cmd.Flags().StringSliceVarP(&tagFlags, "tag", "t", nil, "Filter by job meta/service tag (repeatable or comma-separated)")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newInspectCmd(rootOpts *rootOptions) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:     "inspect <job>",
		Short:   "Inspect a Nomad job, its endpoints, allocations, and deployment",
		Example: `  un inspect web-api`,
		Args:    requireExactArg("un inspect web-api"),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			view, err := nomad.InspectJob(client, args[0])
			if err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, view)
			}

			j := view.Job
			_, _ = fmt.Fprintf(out, "Job        : %s (%s)\n", valueOrDash(derefStr(j.ID)), valueOrDash(derefStr(j.Type)))
			_, _ = fmt.Fprintf(out, "Status     : %s\n", valueOrDash(derefStr(j.Status)))
			_, _ = fmt.Fprintf(out, "Namespace  : %s\n", valueOrDash(derefStr(j.Namespace)))
			if len(j.Datacenters) > 0 {
				_, _ = fmt.Fprintf(out, "Datacenters: %s\n", strings.Join(j.Datacenters, ", "))
			}
			if len(j.Meta) > 0 {
				keys := make([]string, 0, len(j.Meta))
				for k := range j.Meta {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				pairs := make([]string, 0, len(keys))
				for _, k := range keys {
					pairs = append(pairs, fmt.Sprintf("%s=%s", k, j.Meta[k]))
				}
				_, _ = fmt.Fprintf(out, "Meta       : %s\n", strings.Join(pairs, ", "))
			}
			if len(view.Endpoints) > 0 {
				_, _ = fmt.Fprintf(out, "Endpoints  : %s\n", strings.Join(view.Endpoints, ", "))
			}
			if view.Deployment != nil {
				_, _ = fmt.Fprintf(out, "Deployment : %s (%s)\n", shortID(view.Deployment.ID), view.Deployment.Status)
			}

			if len(j.TaskGroups) > 0 {
				_, _ = fmt.Fprintln(out, "\nTask Groups:")
				tgRows := make([][]string, 0, len(j.TaskGroups))
				for _, tg := range j.TaskGroups {
					if tg == nil {
						continue
					}
					count := 1
					if tg.Count != nil {
						count = *tg.Count
					}
					var tasks, images []string
					cpuSum, memSum := 0, 0
					for _, t := range tg.Tasks {
						if t == nil {
							continue
						}
						tasks = append(tasks, t.Name)
						if img, ok := t.Config["image"].(string); ok && img != "" {
							images = append(images, img)
						}
						if t.Resources != nil {
							if t.Resources.CPU != nil {
								cpuSum += *t.Resources.CPU
							}
							if t.Resources.MemoryMB != nil {
								memSum += *t.Resources.MemoryMB
							}
						}
					}
					tgRows = append(tgRows, []string{
						derefStr(tg.Name),
						strconv.Itoa(count),
						strings.Join(tasks, ","),
						fmt.Sprintf("%d MHz / %d MB", cpuSum, memSum),
						valueOrDash(strings.Join(images, ",")),
					})
				}
				printTable(out, []string{"GROUP", "COUNT", "TASKS", "RESOURCES", "IMAGES"}, tgRows)
			}

			_, _ = fmt.Fprintln(out, "\nAllocations:")
			if len(view.Allocations) == 0 {
				_, _ = fmt.Fprintln(out, "  (none)")
				return nil
			}
			allocRows := make([][]string, 0, len(view.Allocations))
			for _, a := range view.Allocations {
				node := a.NodeName
				if node == "" {
					node = shortID(a.NodeID)
				}
				allocRows = append(allocRows, []string{
					shortID(a.ID),
					a.TaskGroup,
					valueOrDash(node),
					a.ClientStatus,
					nomad.FormatAge(a.CreateTime),
				})
			}
			printTable(out, []string{"ALLOC_ID", "TASK_GROUP", "NODE", "STATUS", "AGE"}, allocRows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newLogsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		followFlag bool
		linesFlag  int
		stderrFlag bool
		taskFlag   string
		allocFlag  string
	)
	cmd := &cobra.Command{
		Use:   "logs <job>",
		Short: "Stream stdout or stderr logs from a job allocation",
		Example: `  un logs web-api
  un logs web-api -f -n 200
  un logs web-api --stderr --task api`,
		Args: requireExactArg("un logs web-api -f -n 100"),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			alloc, err := nomad.ResolveAllocation(client, args[0], allocFlag, false)
			if err != nil {
				return err
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			out := mustOut(cmd)
			opts := nomad.LogsOptions{
				Task:   taskFlag,
				Alloc:  allocFlag,
				Stderr: stderrFlag,
				Follow: followFlag,
				Lines:  linesFlag,
			}
			if followFlag {
				stream := "stdout"
				if stderrFlag {
					stream = "stderr"
				}
				if taskName, rErr := nomad.ResolveTask(alloc, taskFlag); rErr == nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Streaming %s logs for %s (alloc=%s, task=%s)... Ctrl+C to stop.\n", stream, args[0], shortID(alloc.ID), taskName)
				}
				return nomad.StreamLogs(ctx, client, alloc, opts, out)
			}

			var buf bytes.Buffer
			if err := nomad.StreamLogs(ctx, client, alloc, opts, &buf); err != nil {
				return err
			}
			if buf.Len() > 0 || stderrFlag {
				_, _ = out.Write(buf.Bytes())
				return nil
			}
			// Stdout was empty in non-follow mode; automatically check stderr for error output.
			opts.Stderr = true
			if err := nomad.StreamLogs(ctx, client, alloc, opts, &buf); err != nil {
				return err
			}
			if buf.Len() > 0 {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "(stdout empty; showing stderr)")
				_, _ = out.Write(buf.Bytes())
				return nil
			}
			_, _ = fmt.Fprintln(out, "(no stdout or stderr logs recorded yet)")
			return nil
		},
	}
	cmd.Flags().BoolVarP(&followFlag, "follow", "f", false, "Follow log output continuously")
	cmd.Flags().IntVarP(&linesFlag, "lines", "n", 100, "Number of recent lines to display")
	cmd.Flags().BoolVar(&stderrFlag, "stderr", false, "Read stderr instead of stdout")
	cmd.Flags().StringVar(&taskFlag, "task", "", "Target task name when allocation has multiple tasks")
	cmd.Flags().StringVar(&allocFlag, "alloc", "", "Target specific allocation ID or prefix")
	return cmd
}

func newExecCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		taskFlag  string
		allocFlag string
		ttyFlag   bool
	)
	cmd := &cobra.Command{
		Use:   "exec <job> -- <command> [args...]",
		Short: "Execute a command inside a running job container",
		Example: `  un exec web-api -- env
  un exec web-api -t -- /bin/sh`,
		Args: func(cmd *cobra.Command, args []string) error {
			if dash := cmd.ArgsLenAtDash(); dash == 0 {
				return formatArgError(cmd, "missing required argument <job> before `--`", "un exec web-api -- /bin/sh")
			}
			return requireMinArgs(2, "un exec web-api -- /bin/sh")(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			_, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			alloc, err := nomad.ResolveAllocation(client, args[0], allocFlag, true)
			if err != nil {
				return err
			}

			stdin := cmd.InOrStdin()
			if stdin == nil {
				stdin = os.Stdin
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			code, err := nomad.ExecTask(ctx, client, alloc, taskFlag, ttyFlag, args[1:], stdin, mustOut(cmd), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if code != 0 {
				return fmt.Errorf("remote command exited with code %d", code)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&taskFlag, "task", "", "Target task name when allocation has multiple tasks")
	cmd.Flags().StringVar(&allocFlag, "alloc", "", "Target specific allocation ID or prefix")
	cmd.Flags().BoolVarP(&ttyFlag, "tty", "t", false, "Allocate a pseudo-TTY for interactive commands")
	return cmd
}

func newUICmd(rootOpts *rootOptions) *cobra.Command {
	var (
		portFlag   int
		noOpenFlag bool
	)
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Open the official Nomad Web UI via authenticated local proxy",
		Example: `  un ui
  un ui --port 14646 --no-open`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, ctxName, sess, _, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			proxy, err := tunnel.StartUIProxy(ctx, sess.Address, spec, portFlag)
			if err != nil {
				return err
			}
			defer func() { _ = proxy.Close() }()

			out := mustOut(cmd)
			_, _ = fmt.Fprintln(out, "Nomad Web UI proxy ready (mTLS + ACL token injected automatically):")
			_, _ = fmt.Fprintf(out, "  URL      : %s\n", proxy.LaunchURL)
			_, _ = fmt.Fprintf(out, "  Context  : %s\n", valueOrDash(ctxName))
			_, _ = fmt.Fprintf(out, "  Upstream : %s\n", sess.Address)

			if !noOpenFlag {
				bin, binArgs := tunnel.BrowserOpenCommand(proxy.LaunchURL, runtime.GOOS)
				if startErr := exec.Command(bin, binArgs...).Start(); startErr != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARN: could not launch browser automatically (%v); open URL manually.\n", startErr)
				}
			}

			_, _ = fmt.Fprintln(out, "Press Ctrl+C to stop the proxy and close the tunnel.")
			<-ctx.Done()
			return nil
		},
	}
	cmd.Flags().IntVarP(&portFlag, "port", "p", 0, "Local HTTP listen port (auto-picks free port from 14646 if omitted)")
	cmd.Flags().BoolVar(&noOpenFlag, "no-open", false, "Print the authenticated UI URL without opening a browser")
	return cmd
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
