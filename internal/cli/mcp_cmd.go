package cli

import (
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/db"
	"github.com/updetalab/upnomad/internal/mcpserver"
	"github.com/updetalab/upnomad/internal/sshx"
)

func newMCPCmd(_ *rootOptions) *cobra.Command {
	var readOnly bool

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start an MCP (Model Context Protocol) stdio server for AI agents (e.g. kilo-cli)",
		Example: `  un mcp
  un mcp --read-only`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ro := readOnly
			if !cmd.Flags().Changed("read-only") {
				envVal := strings.TrimSpace(strings.ToLower(os.Getenv("UN_MCP_READ_ONLY")))
				ro = envVal == "1" || envVal == "true" || envVal == "yes"
			}
			srv := mcpserver.New(mcpserver.Options{
				Version:     Version,
				ReadOnly:    ro,
				NewDBRunner: newDBRunner,
				NewBWS:      newBWSClient,
			})
			return srv.ServeStdio()
		},
	}
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Expose only read-only and dry-run/plan MCP tools (also via UN_MCP_READ_ONLY=1)")
	return cmd
}

var _ = (*sshx.CLI)(nil)
var _ = (*db.CLIBWSClient)(nil)
