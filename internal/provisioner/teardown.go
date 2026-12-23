package provisioner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/sshx"
)

// TeardownNode uninstalls Nomad on a remote VPS and optionally logs out of Tailscale.
func TeardownNode(ctx context.Context, runner sshx.Runner, logoutTailscale bool) error {
	if _, err := runner.Run(ctx, UninstallNomadScript()); err != nil {
		return fmt.Errorf("uninstall nomad: %w", err)
	}
	if logoutTailscale {
		if _, err := runner.Run(ctx, TailscaleLogoutScript()); err != nil {
			return fmt.Errorf("tailscale logout: %w", err)
		}
	}
	return nil
}

// LookupNode resolves a Nomad worker node by exact ID, ID prefix, or exact Name.
func LookupNode(client *api.Client, nameOrID string) (*api.NodeListStub, error) {
	nodes, _, err := client.Nodes().List(nil)
	if err != nil {
		return nil, fmt.Errorf("list nomad nodes: %w", err)
	}
	target := strings.TrimSpace(nameOrID)
	var prefixMatches []*api.NodeListStub
	for _, n := range nodes {
		if n.ID == target || n.Name == target {
			return n, nil
		}
		if strings.HasPrefix(n.ID, target) {
			prefixMatches = append(prefixMatches, n)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], nil
	}
	if len(prefixMatches) > 1 {
		return nil, fmt.Errorf("node prefix %q is ambiguous (%d matches)", target, len(prefixMatches))
	}
	return nil, fmt.Errorf("worker node %q not found in Nomad", target)
}

// DrainNode marks a Nomad node ineligible and drains active allocations until complete or deadline.
func DrainNode(ctx context.Context, client *api.Client, nodeID string, deadline time.Duration, ignoreSystem bool) error {
	resp, err := client.Nodes().UpdateDrain(nodeID, &api.DrainSpec{
		Deadline:         deadline,
		IgnoreSystemJobs: ignoreSystem,
	}, false, nil)
	if err != nil {
		return fmt.Errorf("enable drain on %s: %w", nodeID, err)
	}
	ch := client.Nodes().MonitorDrain(ctx, nodeID, resp.LastIndex, ignoreSystem)
	for msg := range ch {
		if msg != nil && msg.Level == api.MonitorMsgLevelError {
			return fmt.Errorf("drain monitor error: %s", msg.Message)
		}
	}
	return nil
}

// ReadyNode disables drain and marks a Nomad node eligible for scheduling.
func ReadyNode(client *api.Client, nodeID string) error {
	if _, err := client.Nodes().UpdateDrain(nodeID, nil, true, nil); err != nil {
		return fmt.Errorf("mark node %s ready: %w", nodeID, err)
	}
	return nil
}
