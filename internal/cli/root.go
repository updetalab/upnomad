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

// Version identifies the current upnomad release build.
const Version = "v0.0.1"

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
		newStatusCmd(opts),
		newLsCmd(opts),
	)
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

func requireExactArgs(expected int, example string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != expected {
			return fmt.Errorf(
				"expected %d argument(s) for `%s` (usage: `%s`), got %d\n  example: %s",
				expected, cmd.CommandPath(), cmd.Use, len(args), example,
			)
		}
		return nil
	}
}

func requireExactArg(example string) cobra.PositionalArgs {
	return requireExactArgs(1, example)
}

func requireMinArgs(minimum int, example string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < minimum {
			return fmt.Errorf(
				"expected at least %d argument(s) for `%s` (usage: `%s`), got %d\n  example: %s",
				minimum, cmd.CommandPath(), cmd.Use, len(args), example,
			)
		}
		return nil
	}
}
