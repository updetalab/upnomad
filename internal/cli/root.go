// Package cli implements Cobra commands for upnomad (`un`).
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// Version identifies the current upnomad release build (overridable via -ldflags -X).
var Version = "v0.6.1-dev"

type rootOptions struct {
	contextName string
}

// NewRootCmd constructs the root `un` CLI command tree.
func NewRootCmd() *cobra.Command {
	opts := &rootOptions{}

	cmd := &cobra.Command{
		Use:           "un",
		Short:         "Operate your HashiCorp Nomad stack with ease",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.PersistentFlags().StringVarP(&opts.contextName, "context", "c", "", "Override active context for this command ('all' clears filters)")

	cmd.AddCommand(
		newVersionCmd(),
		newContextCmd(opts),
		newVMCmd(opts),
		newMasterCmd(opts),
		newWorkerCmd(opts),
		newMachineCmd(opts),
		newClusterCmd(opts),
		newDBCmd(opts),
		newTunnelCmd(opts),
		newStatusCmd(opts),
		newLsCmd(opts),
		newPsCmd(opts),
		newInspectCmd(opts),
		newLogsCmd(opts),
		newExecCmd(opts),
		newUICmd(opts),
		newInitCmd(opts),
		newDeployCmd(opts),
		newScaleCmd(opts),
		newRestartCmd(opts),
		newRollbackCmd(opts),
		newStopCmd(opts),
		newCaddyCmd(opts),
		newDoctorCmd(opts),
		newBackupCmd(opts),
		newRestoreCmd(opts),
		newMCPCmd(opts),
	)
	enforceSubcommandErrors(cmd)
	return cmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print upnomad CLI version",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "upnomad %s\n", Version)
		},
	}
}

func printTable(out io.Writer, headers []string, rows [][]string) {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, strings.Join(headers, "\t"))
	for _, r := range rows {
		_, _ = fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	_ = w.Flush()
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func valueOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func mustOut(cmd *cobra.Command) io.Writer {
	if w := cmd.OutOrStdout(); w != nil {
		return w
	}
	return os.Stdout
}

func enforceSubcommandErrors(cmd *cobra.Command) {
	if cmd.HasSubCommands() {
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		if cmd.Args == nil {
			cmd.Args = rejectUnknownSubcommand
		}
		// Ensure group-only parent commands invoke Args validation instead of silently printing Help on unknown args.
		if !cmd.Runnable() {
			cmd.RunE = func(c *cobra.Command, args []string) error {
				if len(args) > 0 {
					return rejectUnknownSubcommand(c, args)
				}
				return c.Help()
			}
		}
		for _, sub := range cmd.Commands() {
			enforceSubcommandErrors(sub)
		}
		return
	}
	if cmd.Args == nil && cmd.Runnable() {
		cmd.Args = func(c *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf(
					"unexpected argument(s) %s for `%s` (takes no positional arguments)\n  usage: %s",
					formatQuotedArgs(args), c.CommandPath(), c.UseLine(),
				)
			}
			return nil
		}
	}
}

func rejectUnknownSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	var subs []string
	for _, sub := range cmd.Commands() {
		if sub.IsAvailableCommand() {
			subs = append(subs, sub.Name())
		}
	}
	hint := fmt.Sprintf("available subcommands: %s", strings.Join(subs, ", "))
	if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
		hint = fmt.Sprintf("did you mean %q? (%s)", suggestions[0], hint)
	}
	return fmt.Errorf("unknown command %q for `%s`\n  %s\n  run `%s --help` for usage", args[0], cmd.CommandPath(), hint, cmd.CommandPath())
}

func parseUsePlaceholders(use string) []string {
	fields := strings.Fields(use)
	if len(fields) <= 1 {
		return nil
	}
	var out []string
	for _, tok := range fields[1:] {
		if strings.HasPrefix(tok, "<") {
			out = append(out, tok)
		}
	}
	return out
}

func formatQuotedArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = fmt.Sprintf("%q", a)
	}
	return strings.Join(quoted, ", ")
}

func formatArgError(cmd *cobra.Command, summary, example string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n  usage  : %s\n  example: %s", summary, cmd.UseLine(), example)
	if usages := strings.TrimRight(cmd.NonInheritedFlags().FlagUsages(), "\n"); usages != "" {
		fmt.Fprintf(&b, "\n  flags  :\n%s", usages)
	}
	return fmt.Errorf("%s", b.String())
}

func requireExactArgs(expected int, example string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == expected {
			return nil
		}
		placeholders := parseUsePlaceholders(cmd.Use)
		if len(args) < expected {
			missingDesc := fmt.Sprintf("%d argument(s)", expected-len(args))
			if len(placeholders) >= expected {
				missingDesc = strings.Join(placeholders[len(args):expected], ", ")
			}
			providedDesc := ""
			if len(args) > 0 {
				parts := make([]string, len(args))
				for i, a := range args {
					if i < len(placeholders) {
						parts[i] = fmt.Sprintf("%s=%q", placeholders[i], a)
					} else {
						parts[i] = fmt.Sprintf("%q", a)
					}
				}
				providedDesc = fmt.Sprintf(" (got %s)", strings.Join(parts, ", "))
			}
			summary := fmt.Sprintf("missing required argument(s) %s for `%s`%s", missingDesc, cmd.CommandPath(), providedDesc)
			return formatArgError(cmd, summary, example)
		}
		summary := fmt.Sprintf("unexpected extra argument(s) %s for `%s` (expected %d)", formatQuotedArgs(args[expected:]), cmd.CommandPath(), expected)
		return formatArgError(cmd, summary, example)
	}
}

func requireExactArg(example string) cobra.PositionalArgs {
	return requireExactArgs(1, example)
}

func requireMinArgs(minimum int, example string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= minimum {
			return nil
		}
		placeholders := parseUsePlaceholders(cmd.Use)
		missingDesc := fmt.Sprintf("at least %d argument(s)", minimum)
		if len(placeholders) >= minimum {
			missingDesc = strings.Join(placeholders[len(args):minimum], ", ")
		}
		summary := fmt.Sprintf("missing required argument(s) %s for `%s`", missingDesc, cmd.CommandPath())
		return formatArgError(cmd, summary, example)
	}
}
