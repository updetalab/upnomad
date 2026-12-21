package cli

import (
	"fmt"
	"sort"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func newMachineCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "machine",
		Short: "Inspect Nomad worker nodes",
	}
	cmd.AddCommand(newMachineLsCmd(rootOpts))
	return cmd
}

func newMachineLsCmd(rootOpts *rootOptions) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List live Nomad nodes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			sess, err := tunnel.Open(cmd.Context(), spec)
			if err != nil {
				return err
			}
			defer sess.Close()

			client, err := tunnel.NewNomadClient(sess.Address, spec)
			if err != nil {
				return err
			}
			nodes, _, err := client.Nodes().List(nil)
			if err != nil {
				return fmt.Errorf("list nomad nodes: %w", err)
			}
			sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, nodes)
			}

			rows := make([][]string, 0, len(nodes))
			for _, n := range nodes {
				envVal, regVal := "", ""
				if full, _, infoErr := client.Nodes().Info(n.ID, nil); infoErr == nil && full != nil {
					envVal = full.Meta["env"]
					regVal = full.Meta["region"]
				}
				rows = append(rows, []string{
					shortID(n.ID),
					n.Name,
					n.Datacenter,
					n.Status,
					n.SchedulingEligibility,
					valueOrDash(envVal),
					valueOrDash(regVal),
					valueOrDash(n.Address),
				})
			}
			printTable(out, []string{"ID", "NAME", "DC", "STATUS", "ELIGIBILITY", "ENV", "REGION", "ADDRESS"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newStatusCmd(rootOpts *rootOptions) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show Nomad server leader, members, nodes, and job count",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			sess, err := tunnel.Open(cmd.Context(), spec)
			if err != nil {
				return err
			}
			defer sess.Close()

			client, err := tunnel.NewNomadClient(sess.Address, spec)
			if err != nil {
				return err
			}
			leader, err := client.Status().Leader()
			if err != nil {
				return fmt.Errorf("query nomad leader: %w", err)
			}
			members, err := client.Agent().Members()
			if err != nil {
				return fmt.Errorf("query server members: %w", err)
			}
			nodes, _, err := client.Nodes().List(nil)
			if err != nil {
				return fmt.Errorf("query nodes: %w", err)
			}
			jobs, _, err := client.Jobs().List(nil)
			if err != nil {
				return fmt.Errorf("query jobs: %w", err)
			}

			readyNodes := 0
			for _, n := range nodes {
				if n.Status == "ready" {
					readyNodes++
				}
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"leader":       leader,
					"servers":      len(members.Members),
					"nodes_total":  len(nodes),
					"nodes_ready":  readyNodes,
					"jobs_total":   len(jobs),
				})
			}

			_, _ = fmt.Fprintf(out, "Leader : %s\n", valueOrDash(leader))
			_, _ = fmt.Fprintf(out, "Servers: %d\n", len(members.Members))
			_, _ = fmt.Fprintf(out, "Workers: %d/%d ready\n", readyNodes, len(nodes))
			_, _ = fmt.Fprintf(out, "Jobs   : %d\n", len(jobs))
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newLsCmd(rootOpts *rootOptions) *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List Nomad jobs in the cluster",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			sess, err := tunnel.Open(cmd.Context(), spec)
			if err != nil {
				return err
			}
			defer sess.Close()

			client, err := tunnel.NewNomadClient(sess.Address, spec)
			if err != nil {
				return err
			}
			jobs, _, err := client.Jobs().List(nil)
			if err != nil {
				return fmt.Errorf("list jobs: %w", err)
			}
			sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, jobs)
			}

			rows := make([][]string, 0, len(jobs))
			for _, j := range jobs {
				running, desired := 0, 0
				if j.JobSummary != nil {
					for _, sum := range j.JobSummary.Summary {
						running += sum.Running
						desired += sum.Running + sum.Starting + sum.Queued
					}
				}
				rows = append(rows, []string{
					j.ID,
					j.Type,
					j.Status,
					fmt.Sprintf("%d/%d", running, desired),
				})
			}
			printTable(out, []string{"NAME", "TYPE", "STATUS", "REPLICAS"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
