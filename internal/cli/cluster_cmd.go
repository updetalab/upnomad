package cli

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/nomad"
	"github.com/updetalab/upnomad/internal/provisioner"
	"github.com/updetalab/upnomad/internal/sshx"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func newMasterLsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		verbose  bool
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List Nomad Master (server) members and leader status",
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
			membersResp, err := client.Agent().Members()
			if err != nil {
				return fmt.Errorf("query server members: %w", err)
			}
			leader, _ := client.Status().Leader()
			vmStore, _ := config.LoadVMStore()

			members := append([]*api.AgentMember(nil), membersResp.Members...)
			sort.Slice(members, func(i, j int) bool { return members[i].Name < members[j].Name })

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"leader":  leader,
					"servers": members,
				})
			}
			if len(members) == 0 {
				_, _ = fmt.Fprintln(out, "No Nomad Master (server) members found.")
				return nil
			}
			printTable(out, masterHeaders(verbose), buildMasterRows(members, leader, vmStore, verbose))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Include full SSH endpoint details from ~/.config/un/vms.yaml")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newMachineCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "machine",
		Short: "Common cluster node commands across Masters and Workers",
	}
	cmd.AddCommand(newMachineLsCmd(rootOpts))
	return cmd
}

func newMachineLsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		verbose  bool
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List all Nomad nodes in the cluster (Masters and Workers)",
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
			membersResp, err := client.Agent().Members()
			if err != nil {
				return fmt.Errorf("query server members: %w", err)
			}
			leader, _ := client.Status().Leader()
			nodes, _, err := client.Nodes().List(nil)
			if err != nil {
				return fmt.Errorf("list worker nodes: %w", err)
			}
			vmStore, _ := config.LoadVMStore()

			members := append([]*api.AgentMember(nil), membersResp.Members...)
			sort.Slice(members, func(i, j int) bool { return members[i].Name < members[j].Name })
			sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"leader":  leader,
					"servers": members,
					"workers": nodes,
				})
			}

			_, _ = fmt.Fprintln(out, "=== Masters (Nomad Servers) ===")
			if len(members) == 0 {
				_, _ = fmt.Fprintln(out, "No Nomad Master (server) members found.")
			} else {
				printTable(out, masterHeaders(verbose), buildMasterRows(members, leader, vmStore, verbose))
			}

			_, _ = fmt.Fprintln(out, "\n=== Workers (Nomad Clients) ===")
			if len(nodes) == 0 {
				_, _ = fmt.Fprintln(out, "No worker (client) nodes joined yet. Join one via `un worker add <vm_or_ssh>`.")
			} else {
				printTable(out, workerHeaders(verbose), buildWorkerRows(client, nodes, vmStore, verbose))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Include full SSH endpoint details from ~/.config/un/vms.yaml")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func masterHeaders(verbose bool) []string {
	if verbose {
		return []string{"NAME", "VM", "SSH", "ADDRESS", "PORT", "STATUS", "LEADER", "BUILD", "DC", "REGION"}
	}
	return []string{"NAME", "VM", "ADDRESS", "PORT", "STATUS", "LEADER", "BUILD", "DC", "REGION"}
}

func workerHeaders(verbose bool) []string {
	if verbose {
		return []string{"ID", "NAME", "VM", "SSH", "DC", "STATUS", "ELIGIBILITY", "ENV", "REGION", "ADDRESS"}
	}
	return []string{"ID", "NAME", "VM", "DC", "STATUS", "ELIGIBILITY", "ENV", "REGION", "ADDRESS"}
}

func buildMasterRows(members []*api.AgentMember, leader string, vmStore *config.VMStore, verbose bool) [][]string {
	rows := make([][]string, 0, len(members))
	for _, m := range members {
		isLeader := "false"
		if leader != "" && strings.HasPrefix(leader, m.Addr+":") {
			isLeader = "true"
		}
		vm := vmStore.FindByNomadNode(m.Name, m.Addr)
		vmName := "-"
		sshEndpoint := "-"
		if vm != nil {
			vmName = vm.Name
			sshEndpoint = vm.FormatEndpoint()
		}
		row := []string{m.Name, vmName}
		if verbose {
			row = append(row, sshEndpoint)
		}
		row = append(row,
			m.Addr,
			strconv.Itoa(int(m.Port)),
			m.Status,
			isLeader,
			valueOrDash(m.Tags["build"]),
			valueOrDash(m.Tags["dc"]),
			valueOrDash(m.Tags["region"]),
		)
		rows = append(rows, row)
	}
	return rows
}

func buildWorkerRows(client *api.Client, nodes []*api.NodeListStub, vmStore *config.VMStore, verbose bool) [][]string {
	rows := make([][]string, 0, len(nodes))
	for _, n := range nodes {
		envVal, regVal := "", ""
		if full, _, infoErr := client.Nodes().Info(n.ID, nil); infoErr == nil && full != nil {
			envVal = full.Meta["env"]
			regVal = full.Meta["region"]
		}
		vm := vmStore.FindByNomadNode(n.Name, n.Address)
		vmName := "-"
		sshEndpoint := "-"
		if vm != nil {
			vmName = vm.Name
			sshEndpoint = vm.FormatEndpoint()
		}
		row := []string{shortID(n.ID), n.Name, vmName}
		if verbose {
			row = append(row, sshEndpoint)
		}
		row = append(row,
			n.Datacenter,
			n.Status,
			n.SchedulingEligibility,
			valueOrDash(envVal),
			valueOrDash(regVal),
			valueOrDash(n.Address),
		)
		rows = append(rows, row)
	}
	return rows
}

func newWorkerLsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		verbose  bool
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List live Nomad worker (client) nodes",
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
				return fmt.Errorf("list worker nodes: %w", err)
			}
			vmStore, _ := config.LoadVMStore()
			sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, nodes)
			}
			if len(nodes) == 0 {
				_, _ = fmt.Fprintln(out, "No worker (client) nodes joined yet. Join one via `un worker add <vm_or_ssh>`.")
				return nil
			}
			printTable(out, workerHeaders(verbose), buildWorkerRows(client, nodes, vmStore, verbose))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Include full SSH endpoint details from ~/.config/un/vms.yaml")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newWorkerDrainCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		deadline     time.Duration
		ignoreSystem bool
		yes          bool
	)
	cmd := &cobra.Command{
		Use:   "drain <node_name_or_id>",
		Short: "Drain allocations off a Nomad worker node before maintenance or removal",
		Args:  requireExactArg("un worker drain worker-01"),
		RunE: func(cmd *cobra.Command, args []string) error {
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
			vmStore, _ := config.LoadVMStore()
			node, _, err := resolveWorkerTarget(client, vmStore, "drain", args[0])
			if err != nil {
				return err
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Drain worker node %s (%s)?", node.Name, shortID(node.ID)))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}
			prog := newStepProgress(cmd.ErrOrStderr())
			prog.Step(1, 1, fmt.Sprintf("Draining %s (%s)", node.Name, shortID(node.ID)))
			err = provisioner.DrainNode(cmd.Context(), client, node.ID, deadline, ignoreSystem)
			prog.Finish(err)
			return err
		},
	}
	cmd.Flags().DurationVar(&deadline, "deadline", 2*time.Minute, "Drain deadline")
	cmd.Flags().BoolVar(&ignoreSystem, "ignore-system", false, "Leave system jobs running during drain")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newWorkerReadyCmd(rootOpts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "ready <node_name_or_id>",
		Short: "Disable drain and re-enable scheduling on a Nomad worker node",
		Args:  requireExactArg("un worker ready worker-01"),
		RunE: func(cmd *cobra.Command, args []string) error {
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
			vmStore, _ := config.LoadVMStore()
			node, _, err := resolveWorkerTarget(client, vmStore, "ready", args[0])
			if err != nil {
				return err
			}
			if err := provisioner.ReadyNode(client, node.ID); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Node %s (%s) is eligible and ready.\n", node.Name, shortID(node.ID))
			return nil
		},
	}
}

func newWorkerRmCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		sshRaw          string
		sshPort         int
		keyPath         string
		removeVM        bool
		keepNomad       bool
		logoutTailscale bool
		force           bool
		yes             bool
	)
	cmd := &cobra.Command{
		Use:     "rm <node_name_or_id>",
		Aliases: []string{"remove"},
		Short:   "Drain, uninstall Nomad on the VPS, and purge a worker node from Master",
		Args:    requireExactArg("un worker rm worker-01 -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetName := strings.TrimSpace(args[0])
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			vmStore, _ := config.LoadVMStore()
			if isMixedMasterNode(spec, targetName) {
				return fmt.Errorf("%q is a Nomad Master node; use `un master disable-worker` to remove worker scheduling instead of `un worker rm`", targetName)
			}
			if vmErr := rejectBareVMAlias(nil, vmStore, "rm", targetName); vmErr != nil {
				return vmErr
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

			node, matchedVM, lookupErr := resolveWorkerTarget(client, vmStore, "rm", targetName)
			if lookupErr != nil {
				if isVMAliasError(lookupErr) || !force {
					return lookupErr
				}
			}

			nodeName := targetName
			nodeAddr := ""
			if matchedVM != nil && matchedVM.HasRole("master") {
				return fmt.Errorf("%q (VM %q) is a Nomad Master node; use `un master disable-worker` to remove worker scheduling instead of `un worker rm`", targetName, matchedVM.Name)
			}
			if node != nil {
				nodeName = node.Name
				nodeAddr = node.Address
				if isMixedMasterNode(spec, nodeName) {
					return fmt.Errorf("%q is a Nomad Master node; use `un master disable-worker` to remove worker scheduling instead of `un worker rm`", nodeName)
				}
				if full, _, infoErr := client.Nodes().Info(node.ID, nil); infoErr == nil && full != nil && len(full.HostVolumes) > 0 && !force {
					return fmt.Errorf("node %s has stateful host_volumes configured; pass `--force` if you really intend to remove it", nodeName)
				}
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Remove worker node %q from cluster and uninstall Nomad on the VPS?", nodeName))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			prog := newStepProgress(cmd.ErrOrStderr())
			var opErr error
			defer func() { prog.Finish(opErr) }()

			if node != nil {
				prog.Step(1, 3, fmt.Sprintf("Draining %s", nodeName))
				if err := provisioner.DrainNode(cmd.Context(), client, node.ID, 2*time.Minute, false); err != nil && !force {
					opErr = err
					return err
				}
			}

			if !keepNomad {
				prog.Step(2, 3, fmt.Sprintf("Uninstalling Nomad on %s", nodeName))
				var sshTarget config.SSHTarget
				var haveSSH bool
				if strings.TrimSpace(sshRaw) != "" {
					if t, _, tErr := config.ResolveSSHTarget(sshRaw, sshPort, keyPath, spec); tErr == nil {
						sshTarget, haveSSH = t, true
					}
				} else if matchedVM != nil {
					if t, _, tErr := config.ResolveSSHTarget(matchedVM.Name, sshPort, keyPath, spec); tErr == nil {
						sshTarget, haveSSH = t, true
					}
				} else if t, saved, tErr := config.ResolveSSHTarget(nodeName, sshPort, keyPath, spec); tErr == nil && saved != nil {
					sshTarget, haveSSH = t, true
				} else if nodeAddr != "" && spec != nil && spec.SSH != nil {
					sshTarget = config.SSHTarget{User: spec.SSH.User, Host: nodeAddr, Port: sshPort, KeyPath: spec.SSH.KeyPath}
					if strings.TrimSpace(keyPath) != "" {
						if norm, kErr := config.NormalizePrivateKeyPath(keyPath); kErr == nil {
							sshTarget.KeyPath = norm
						}
					}
					haveSSH = true
				}

				if !haveSSH {
					if !force {
						opErr = fmt.Errorf("SSH target for %q unknown; register the VM via `un vm register` or pass `--ssh <vm_alias|user@host[:port]>` or `--keep-nomad`", nodeName)
						return opErr
					}
				} else if err := provisioner.TeardownNode(cmd.Context(), &sshx.CLI{Target: sshTarget}, logoutTailscale); err != nil && !force {
					opErr = err
					return err
				}
			}

			prog.Step(3, 3, fmt.Sprintf("Purging %s from Nomad & local store", nodeName))
			if node != nil {
				if _, _, err := client.Nodes().Purge(node.ID, nil); err != nil {
					_ = client.System().GarbageCollect()
				}
			}
			vmKey := nodeName
			if matchedVM != nil {
				vmKey = matchedVM.Name
			}
			var remainingRole string
			if vmStore != nil && vmStore.VMs[vmKey] != nil {
				revertOrRemoveVM(vmStore, vmKey, []string{"worker"}, removeVM, logoutTailscale)
				_ = config.SaveVMStore(vmStore)
				if remaining := vmStore.VMs[vmKey]; remaining != nil {
					remainingRole = remaining.RoleSummary()
				}
			}
			if spec != nil && spec.ClusterDir != "" {
				_ = os.RemoveAll(fmt.Sprintf("%s/pki/workers/%s", spec.ClusterDir, nodeName))
			}

			prog.Finish(nil)
			if remainingRole != "" {
				_, _ = fmt.Fprintf(mustOut(cmd), "Removed worker %q (VM %q kept in inventory as role=%s).\n", nodeName, vmKey, remainingRole)
			} else {
				_, _ = fmt.Fprintf(mustOut(cmd), "Removed worker %q.\n", nodeName)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sshRaw, "ssh", "", "Override SSH target ([user@]host[:port]) if not in vms.yaml")
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "Override SSH port")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "Override SSH private key path")
	cmd.Flags().BoolVar(&removeVM, "remove-vm", false, "Also delete VM alias from ~/.config/un/vms.yaml (by default VM stays as stock)")
	cmd.Flags().BoolVar(&keepNomad, "keep-nomad", false, "Only purge from Master without uninstalling Nomad on VPS")
	cmd.Flags().BoolVar(&logoutTailscale, "logout-tailscale", false, "Also run `tailscale logout` on the VPS")
	cmd.Flags().BoolVar(&force, "force", false, "Proceed even if node is unreachable or has host_volumes")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newClusterCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Cluster-wide lifecycle operations",
	}
	cmd.AddCommand(newClusterDestroyCmd(rootOpts))
	return cmd
}

func newClusterDestroyCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		logoutTailscale bool
		keepContext     bool
		removeVMs       bool
		force           bool
		yes             bool
	)
	cmd := &cobra.Command{
		Use:     "destroy",
		Aliases: []string{"down"},
		Short:   "Uninstall Nomad from all Workers and Master in the active context and clean local state",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
			if err != nil {
				return err
			}
			if spec == nil {
				return fmt.Errorf("select a cluster context first (`un context use <name>` or `-c <name>`)")
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Destroy cluster %q (uninstall Nomad on all workers + Master)?", spec.Name))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			mStore, _ := config.LoadVMStore()
			var workers []*config.VMSpec
			if mStore != nil {
				for _, m := range mStore.VMs {
					if m != nil && m.Context == spec.Name && m.HasRole("worker") && !m.HasRole("master") {
						workers = append(workers, m)
					}
				}
			}
			sort.Slice(workers, func(i, j int) bool { return workers[i].Name < workers[j].Name })

			total := len(workers) + 2
			prog := newStepProgress(cmd.ErrOrStderr())
			stepIdx := 1
			for _, w := range workers {
				prog.Step(stepIdx, total, fmt.Sprintf("Uninstalling Nomad on worker %s", w.Name))
				stepIdx++
				if err := provisioner.TeardownNode(cmd.Context(), &sshx.CLI{Target: w.SSH}, logoutTailscale); err != nil && !force {
					prog.Finish(err)
					return err
				}
			}

			if spec.SSH != nil && spec.SSH.Host != "" {
				prog.Step(stepIdx, total, fmt.Sprintf("Uninstalling Nomad on Master (%s)", spec.SSH.Destination()))
				stepIdx++
				if err := provisioner.TeardownNode(cmd.Context(), &sshx.CLI{Target: *spec.SSH}, logoutTailscale); err != nil && !force {
					prog.Finish(err)
					return err
				}
			}

			prog.Step(stepIdx, total, "Cleaning local PKI, vms.yaml & context")
			if mStore != nil {
				for name, m := range mStore.VMs {
					if m != nil && m.Context == spec.Name && (m.HasRole("worker") || m.HasRole("master")) {
						revertOrRemoveVM(mStore, name, []string{"master", "worker"}, removeVMs, logoutTailscale)
					}
				}
				_ = config.SaveVMStore(mStore)
			}
			if spec.ClusterDir != "" {
				_ = os.RemoveAll(spec.ClusterDir)
			}
			if !keepContext {
				st, err := config.LoadStore()
				if err == nil {
					delete(st.Contexts, spec.Name)
					if st.Current == spec.Name {
						st.Current = ""
					}
					_ = config.SaveStore(st)
				}
			}
			prog.Finish(nil)
			_, _ = fmt.Fprintf(mustOut(cmd), "Cluster %q destroyed (VPSes reverted to non-Nomad).\n", spec.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&logoutTailscale, "logout-tailscale", false, "Also run `tailscale logout` on all cluster VPSes")
	cmd.Flags().BoolVar(&keepContext, "keep-context", false, "Keep context entry in contexts.yaml")
	cmd.Flags().BoolVar(&removeVMs, "remove-vms", false, "Also remove cluster VM aliases from ~/.config/un/vms.yaml (by default VMs revert to stock)")
	cmd.Flags().BoolVar(&force, "force", false, "Continue even if a VPS is unreachable over SSH")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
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
			for _, m := range members.Members {
				_, _ = fmt.Fprintf(out, "  - %s (%s, status=%s)\n", m.Name, m.Addr, m.Status)
			}
			_, _ = fmt.Fprintf(out, "Workers: %d/%d ready\n", readyNodes, len(nodes))
			_, _ = fmt.Fprintf(out, "Jobs   : %d\n", len(jobs))
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newLsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		projectFlag string
		prefixFlag  string
		tagFlags    []string
		jsonFlag    bool
	)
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
			filter := nomad.MergeFilter(spec, projectFlag, prefixFlag, tagFlags)
			jobs, _, err := nomad.ListJobsFiltered(client, filter)
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, jobs)
			}
			if len(jobs) == 0 {
				if filter.Project != "" || filter.Prefix != "" || len(filter.Tags) > 0 {
					_, _ = fmt.Fprintln(out, "No Nomad jobs match the active context/filter.")
					return nil
				}
				_, _ = fmt.Fprintln(out, "No Nomad jobs deployed yet.")
				return nil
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
	cmd.Flags().StringVarP(&projectFlag, "project", "p", "", "Filter by Nomad job meta.project (overrides context)")
	cmd.Flags().StringVar(&prefixFlag, "prefix", "", "Filter by job name/ID prefix (overrides context)")
	cmd.Flags().StringSliceVarP(&tagFlags, "tag", "t", nil, "Filter by job meta/service tag (repeatable or comma-separated)")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func isMixedMasterNode(spec *config.ContextSpec, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if spec != nil && spec.MasterNode != "" && strings.EqualFold(spec.MasterNode, name) {
		return true
	}
	store, err := config.LoadVMStore()
	if err != nil {
		return false
	}
	for _, vm := range store.VMs {
		if vm == nil || !vm.HasRole("master") {
			continue
		}
		if spec != nil && spec.Name != "" && vm.Context != "" && vm.Context != spec.Name {
			continue
		}
		if strings.EqualFold(vm.Name, name) || (vm.NodeName != "" && strings.EqualFold(strings.TrimSuffix(vm.NodeName, ".global"), strings.TrimSuffix(name, ".global"))) {
			return true
		}
	}
	return false
}

func resolveWorkerTarget(client *api.Client, vmStore *config.VMStore, verb, raw string) (*api.NodeListStub, *config.VMSpec, error) {
	target := strings.TrimSpace(raw)
	node, err := provisioner.LookupNode(client, target)
	if err == nil {
		var vm *config.VMSpec
		if vmStore != nil {
			vm = vmStore.FindByNomadNode(node.Name, node.Address)
		}
		return node, vm, nil
	}
	if vmErr := rejectBareVMAlias(client, vmStore, verb, target); vmErr != nil {
		return nil, nil, vmErr
	}
	return nil, nil, err
}

func rejectBareVMAlias(client *api.Client, vmStore *config.VMStore, verb, target string) error {
	if vmStore == nil {
		return nil
	}
	vm := vmStore.VMs[target]
	if vm == nil {
		return nil
	}
	if vm.HasRole("master") {
		return fmt.Errorf("%q is a VM alias for Nomad Master (%s), not a worker node; use `un master disable-worker` or `un cluster destroy`", target, valueOrDash(vm.NodeName))
	}
	workerName := strings.TrimSpace(vm.NodeName)
	if workerName == "" && client != nil {
		if nodes, _, lErr := client.Nodes().List(nil); lErr == nil {
			for _, n := range nodes {
				if (vm.MeshIP != "" && n.Address == vm.MeshIP) || (vm.SSH.Host != "" && n.Address == vm.SSH.Host) {
					workerName = n.Name
					break
				}
			}
		}
	}
	// Only block cleanly when target differs from Nomad node name (or when no client check has happened yet and NodeName is known).
	if workerName != "" && !strings.EqualFold(workerName, target) {
		return fmt.Errorf(
			"%q is a VM alias in `un vm ls`, not a Nomad worker node name.\n  Please use the worker node name instead: `un worker %s %s` (list workers with `un worker ls`)",
			target, verb, workerName,
		)
	}
	if client != nil && workerName == "" {
		return fmt.Errorf(
			"%q is a VM alias (role=%s) in `un vm ls`, not an active Nomad worker node; use `un vm rm %s` to remove the VM from inventory",
			target, vm.RoleSummary(), target,
		)
	}
	return nil
}

func isVMAliasError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is a VM alias")
}

func revertOrRemoveVM(st *config.VMStore, key string, rolesToDrop []string, removeVM, clearMesh bool) {
	if st == nil {
		return
	}
	vm, ok := st.VMs[key]
	if !ok || vm == nil {
		return
	}
	for _, role := range rolesToDrop {
		vm.RemoveRole(role)
	}
	if removeVM && !vm.HasRole("db") && !vm.HasRole("master") && !vm.HasRole("worker") {
		delete(st.VMs, key)
		return
	}
	vm.NodeName = ""
	if !vm.HasRole("master") && !vm.HasRole("worker") {
		vm.Context = ""
		vm.Env = ""
		vm.Region = ""
	}
	if clearMesh {
		vm.MeshIP = ""
	}
}
