package nomad

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
)

// PlanJobHCL parses HCL2 server-side via Nomad and computes a deployment plan diff.
func PlanJobHCL(client *api.Client, hcl string) (*api.Job, *api.JobPlanResponse, error) {
	return PlanJobHCLWithVars(client, hcl, "")
}

// PlanJobHCLWithVars parses HCL2 with optional HCL2 variable assignments and computes a plan diff.
func PlanJobHCLWithVars(client *api.Client, hcl, varsHCL string) (*api.Job, *api.JobPlanResponse, error) {
	var (
		job *api.Job
		err error
	)
	if strings.TrimSpace(varsHCL) != "" {
		job, err = client.Jobs().ParseHCLOpts(&api.JobsParseRequest{
			JobHCL:       hcl,
			Variables:    varsHCL,
			Canonicalize: true,
		})
	} else {
		job, err = client.Jobs().ParseHCL(hcl, true)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("parse Nomad HCL: %w", err)
	}
	plan, _, err := client.Jobs().Plan(job, true, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("plan Nomad job: %w", err)
	}
	return job, plan, nil
}

// DeployJob registers a parsed Nomad job cleanly.
func DeployJob(client *api.Client, job *api.Job, modifyIndex uint64) (*api.JobRegisterResponse, error) {
	if modifyIndex > 0 {
		job.JobModifyIndex = &modifyIndex
	}
	resp, _, err := client.Jobs().Register(job, nil)
	if err != nil {
		return nil, fmt.Errorf("register job: %w", err)
	}
	return resp, nil
}

// UpsertJobSecrets stores runtime secret items in Nomad Variables (`nomad/jobs/<job>`).
func UpsertJobSecrets(client *api.Client, varPath string, items map[string]string) error {
	if len(items) == 0 {
		return nil
	}
	if _, _, err := client.Variables().Create(&api.Variable{
		Path:  varPath,
		Items: api.VariableItems(items),
	}, nil); err != nil {
		return fmt.Errorf("upsert Nomad Variable %q: %w", varPath, err)
	}
	return nil
}

// WaitForDeployment polls a Nomad evaluation and its resulting deployment until healthy or terminal failure.
func WaitForDeployment(ctx context.Context, client *api.Client, evalID string, pollInterval time.Duration) (string, error) {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	var deploymentID string
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if deploymentID == "" && strings.TrimSpace(evalID) != "" {
			ev, _, err := client.Evaluations().Info(evalID, nil)
			if err != nil {
				return "", fmt.Errorf("query evaluation %s: %w", shortAllocID(evalID), err)
			}
			if len(ev.FailedTGAllocs) > 0 {
				return "", fmt.Errorf("evaluation %s failed to place task groups (check `un inspect` / worker resources)", shortAllocID(evalID))
			}
			if ev.DeploymentID != "" {
				deploymentID = ev.DeploymentID
			} else if ev.Status == "complete" {
				return "", nil
			} else if ev.Status == "failed" || ev.Status == "cancelled" {
				return "", fmt.Errorf("evaluation %s ended with status %s: %s", shortAllocID(evalID), ev.Status, ev.StatusDescription)
			}
		}

		if deploymentID != "" {
			dep, _, err := client.Deployments().Info(deploymentID, nil)
			if err != nil {
				return deploymentID, fmt.Errorf("query deployment %s: %w", shortAllocID(deploymentID), err)
			}
			switch dep.Status {
			case "successful":
				return deploymentID, nil
			case "failed", "cancelled":
				return deploymentID, fmt.Errorf("deployment %s %s: %s", shortAllocID(deploymentID), dep.Status, dep.StatusDescription)
			}
		}

		select {
		case <-ctx.Done():
			return deploymentID, fmt.Errorf("timed out or interrupted waiting for deployment: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// FormatPlanSummary renders a concise, human-readable summary of a Nomad JobPlanResponse.
func FormatPlanSummary(job *api.Job, plan *api.JobPlanResponse) string {
	var b strings.Builder
	jobID := "-"
	if job != nil && job.ID != nil {
		jobID = *job.ID
	}
	fmt.Fprintf(&b, "Job Plan: %s\n", jobID)
	if plan == nil {
		return b.String()
	}
	if plan.Diff != nil {
		fmt.Fprintf(&b, "  Action : %s\n", valueOrDefault(plan.Diff.Type, "None"))
		for _, tg := range plan.Diff.TaskGroups {
			if tg == nil {
				continue
			}
			var counts []string
			for k, v := range tg.Updates {
				if v > 0 {
					counts = append(counts, fmt.Sprintf("%s=%d", k, v))
				}
			}
			sort.Strings(counts)
			updateDesc := "no allocation changes"
			if len(counts) > 0 {
				updateDesc = strings.Join(counts, ", ")
			}
			fmt.Fprintf(&b, "  Group  : %s (%s: %s)\n", tg.Name, valueOrDefault(tg.Type, "None"), updateDesc)
		}
	}
	if len(plan.FailedTGAllocs) > 0 {
		fmt.Fprintf(&b, "  Placement Warnings / Failures:\n")
		groups := make([]string, 0, len(plan.FailedTGAllocs))
		for g := range plan.FailedTGAllocs {
			groups = append(groups, g)
		}
		sort.Strings(groups)
		for _, g := range groups {
			metric := plan.FailedTGAllocs[g]
			if metric == nil {
				continue
			}
			fmt.Fprintf(&b, "    - Task group %q (evaluated=%d, exhausted=%d)\n", g, metric.NodesEvaluated, metric.NodesExhausted)
			for cls, n := range metric.ConstraintFiltered {
				fmt.Fprintf(&b, "        constraint filtered (%s): %d nodes\n", cls, n)
			}
			for dim, n := range metric.DimensionExhausted {
				fmt.Fprintf(&b, "        exhausted (%s): %d nodes\n", dim, n)
			}
		}
	}
	if strings.TrimSpace(plan.Warnings) != "" {
		fmt.Fprintf(&b, "  Warnings: %s\n", strings.TrimSpace(plan.Warnings))
	}
	return b.String()
}

// ScaleJob updates desired replica count for a job task group (auto-picking group if omitted and unambiguous).
func ScaleJob(client *api.Client, jobID, group string, count int) (string, *api.JobRegisterResponse, error) {
	if count < 0 {
		return "", nil, fmt.Errorf("replica count must be >= 0 (got %d)", count)
	}
	group = strings.TrimSpace(group)
	if group == "" {
		job, _, err := client.Jobs().Info(jobID, nil)
		if err != nil {
			return "", nil, fmt.Errorf("inspect job %q: %w", jobID, err)
		}
		if len(job.TaskGroups) == 0 {
			return "", nil, fmt.Errorf("job %q has no task groups", jobID)
		}
		if len(job.TaskGroups) > 1 {
			var names []string
			for _, tg := range job.TaskGroups {
				if tg != nil && tg.Name != nil {
					names = append(names, *tg.Name)
				}
			}
			sort.Strings(names)
			return "", nil, fmt.Errorf("job %q has multiple task groups (%s); specify `--group <name>`", jobID, strings.Join(names, ", "))
		}
		if job.TaskGroups[0] != nil && job.TaskGroups[0].Name != nil {
			group = *job.TaskGroups[0].Name
		}
	}
	msg := fmt.Sprintf("scaled to %d via upnomad", count)
	resp, _, err := client.Jobs().Scale(jobID, group, &count, msg, false, nil, nil)
	if err != nil {
		return "", nil, fmt.Errorf("scale job %q group %q: %w", jobID, group, err)
	}
	return group, resp, nil
}

// RestartJob restarts one specific allocation or all running allocations for jobID.
func RestartJob(client *api.Client, jobID, allocOverride, taskOverride string) ([]string, error) {
	var targets []*api.Allocation
	if strings.TrimSpace(allocOverride) != "" {
		alloc, err := ResolveAllocation(client, jobID, allocOverride, true)
		if err != nil {
			return nil, err
		}
		targets = append(targets, alloc)
	} else {
		stubs, _, err := client.Jobs().Allocations(jobID, false, nil)
		if err != nil {
			return nil, fmt.Errorf("list allocations for %q: %w", jobID, err)
		}
		for _, s := range stubs {
			if s != nil && s.ClientStatus == "running" {
				full, _, infoErr := client.Allocations().Info(s.ID, nil)
				if infoErr != nil {
					return nil, fmt.Errorf("fetch allocation %s: %w", shortAllocID(s.ID), infoErr)
				}
				targets = append(targets, full)
			}
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("job %q has no running allocations to restart", jobID)
		}
	}

	restarted := make([]string, 0, len(targets))
	for _, alloc := range targets {
		taskName := ""
		if strings.TrimSpace(taskOverride) != "" {
			resolved, err := ResolveTask(alloc, taskOverride)
			if err != nil {
				return restarted, err
			}
			taskName = resolved
		}
		if err := client.Allocations().Restart(alloc, taskName, nil); err != nil {
			return restarted, fmt.Errorf("restart allocation %s: %w", shortAllocID(alloc.ID), err)
		}
		restarted = append(restarted, shortAllocID(alloc.ID))
	}
	return restarted, nil
}

// RollbackJob reverts jobID to the previous version or an explicit target version.
func RollbackJob(client *api.Client, jobID string, targetVersion *uint64) (uint64, *api.JobRegisterResponse, error) {
	var ver uint64
	if targetVersion != nil {
		ver = *targetVersion
	} else {
		versions, _, _, err := client.Jobs().Versions(jobID, false, nil)
		if err != nil {
			return 0, nil, fmt.Errorf("list job versions for %q: %w", jobID, err)
		}
		if len(versions) < 2 {
			return 0, nil, fmt.Errorf("job %q has no previous version to roll back to", jobID)
		}
		sort.Slice(versions, func(i, j int) bool {
			vi, vj := uint64(0), uint64(0)
			if versions[i].Version != nil {
				vi = *versions[i].Version
			}
			if versions[j].Version != nil {
				vj = *versions[j].Version
			}
			return vi > vj
		})
		if versions[1].Version == nil {
			return 0, nil, fmt.Errorf("previous version number unavailable for %q", jobID)
		}
		ver = *versions[1].Version
	}

	resp, _, err := client.Jobs().Revert(jobID, ver, nil, nil, "", "")
	if err != nil {
		return 0, nil, fmt.Errorf("revert job %q to version %d: %w", jobID, ver, err)
	}
	return ver, resp, nil
}

// StopJob deregisters a Nomad job (optionally purging job history).
func StopJob(client *api.Client, jobID string, purge bool) (string, error) {
	evalID, _, err := client.Jobs().Deregister(jobID, purge, nil)
	if err != nil {
		return "", fmt.Errorf("stop job %q: %w", jobID, err)
	}
	return evalID, nil
}

// IngressRoute describes an active or declared HTTP route derived from Nomad service tags.
type IngressRoute struct {
	Domain      string `json:"domain"`
	JobID       string `json:"job_id"`
	ServiceName string `json:"service_name"`
	PortLabel   string `json:"port_label,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	HealthPath  string `json:"health_path,omitempty"`
	AllocID     string `json:"alloc_id,omitempty"`
	NodeName    string `json:"node_name,omitempty"`
	Status      string `json:"status"`
}

// DiscoverIngressRoutes inspects jobs (optionally one jobID) and running allocations to map domains to upstreams.
func DiscoverIngressRoutes(client *api.Client, jobFilter string) ([]IngressRoute, error) {
	var jobIDs []string
	if strings.TrimSpace(jobFilter) != "" {
		jobIDs = []string{strings.TrimSpace(jobFilter)}
	} else {
		stubs, _, err := client.Jobs().List(nil)
		if err != nil {
			return nil, fmt.Errorf("list jobs: %w", err)
		}
		for _, s := range stubs {
			if s != nil {
				jobIDs = append(jobIDs, s.ID)
			}
		}
	}
	sort.Strings(jobIDs)

	var routes []IngressRoute
	for _, id := range jobIDs {
		job, _, err := client.Jobs().Info(id, nil)
		if err != nil || job == nil {
			continue
		}
		type svcMeta struct {
			serviceName string
			portLabel   string
			healthPath  string
			domains     []string
		}
		var declared []svcMeta
		collect := func(svcs []*api.Service) {
			for _, svc := range svcs {
				if svc == nil {
					continue
				}
				var domains []string
				for _, tag := range svc.Tags {
					for _, pfx := range []string{"host=", "domain="} {
						if strings.HasPrefix(strings.ToLower(tag), pfx) {
							if d := strings.TrimSpace(tag[len(pfx):]); d != "" {
								domains = append(domains, d)
							}
						}
					}
				}
				if len(domains) == 0 {
					continue
				}
				hp := ""
				for _, chk := range svc.Checks {
					if chk.Path != "" {
						hp = chk.Path
						break
					}
				}
				declared = append(declared, svcMeta{
					serviceName: svc.Name,
					portLabel:   svc.PortLabel,
					healthPath:  hp,
					domains:     domains,
				})
			}
		}
		for _, tg := range job.TaskGroups {
			if tg == nil {
				continue
			}
			collect(tg.Services)
			for _, t := range tg.Tasks {
				if t != nil {
					collect(t.Services)
				}
			}
		}
		if len(declared) == 0 {
			continue
		}

		// Find running allocations and match port labels from AllocatedResources.Shared.Ports.
		allocStubs, _, _ := client.Jobs().Allocations(id, false, nil)
		var runningAllocs []*api.Allocation
		for _, st := range allocStubs {
			if st == nil || st.ClientStatus != "running" {
				continue
			}
			if full, _, infoErr := client.Allocations().Info(st.ID, nil); infoErr == nil && full != nil {
				runningAllocs = append(runningAllocs, full)
			}
		}
		sort.Slice(runningAllocs, func(i, j int) bool { return runningAllocs[i].ID < runningAllocs[j].ID })

		for _, dSvc := range declared {
			for _, dom := range dSvc.domains {
				if len(runningAllocs) == 0 {
					routes = append(routes, IngressRoute{
						Domain:      dom,
						JobID:       id,
						ServiceName: dSvc.serviceName,
						PortLabel:   dSvc.portLabel,
						HealthPath:  dSvc.healthPath,
						Status:      "no-running-allocs",
					})
					continue
				}
				for _, alloc := range runningAllocs {
					up := resolveAllocPortAddr(alloc, dSvc.portLabel)
					routes = append(routes, IngressRoute{
						Domain:      dom,
						JobID:       id,
						ServiceName: dSvc.serviceName,
						PortLabel:   dSvc.portLabel,
						Upstream:    up,
						HealthPath:  dSvc.healthPath,
						AllocID:     shortAllocID(alloc.ID),
						NodeName:    alloc.NodeName,
						Status:      alloc.ClientStatus,
					})
				}
			}
		}
	}
	return routes, nil
}

func resolveAllocPortAddr(alloc *api.Allocation, portLabel string) string {
	if alloc == nil || alloc.AllocatedResources == nil {
		return ""
	}
	for _, p := range alloc.AllocatedResources.Shared.Ports {
		if portLabel == "" || p.Label == portLabel {
			if p.HostIP != "" && p.Value > 0 {
				return net.JoinHostPort(p.HostIP, strconv.Itoa(p.Value))
			}
		}
	}
	return ""
}

// RenderCaddyfileSnippet formats Caddy reverse_proxy server blocks for discovered or static routes.
func RenderCaddyfileSnippet(routes []IngressRoute) string {
	if len(routes) == 0 {
		return "# No domains configured (add `domains:` in un.yaml or `host=<domain>` service tags).\n"
	}
	type domainGroup struct {
		healthPath string
		upstreams  []string
	}
	byDomain := map[string]*domainGroup{}
	var domains []string
	for _, r := range routes {
		g, ok := byDomain[r.Domain]
		if !ok {
			g = &domainGroup{healthPath: r.HealthPath}
			byDomain[r.Domain] = g
			domains = append(domains, r.Domain)
		}
		if r.Upstream != "" {
			g.upstreams = append(g.upstreams, r.Upstream)
		}
		if g.healthPath == "" && r.HealthPath != "" {
			g.healthPath = r.HealthPath
		}
	}
	sort.Strings(domains)

	var b strings.Builder
	fmt.Fprintf(&b, "# Caddyfile snippet generated by upnomad (`un caddy snippet`)\n")
	for _, dom := range domains {
		g := byDomain[dom]
		target := "127.0.0.1:8080 # pending allocation"
		if len(g.upstreams) > 0 {
			target = strings.Join(g.upstreams, " ")
		}
		fmt.Fprintf(&b, "%s {\n", dom)
		if g.healthPath != "" && len(g.upstreams) > 0 {
			fmt.Fprintf(&b, "    reverse_proxy %s {\n", target)
			fmt.Fprintf(&b, "        health_uri %s\n", g.healthPath)
			fmt.Fprintf(&b, "        health_interval 10s\n")
			fmt.Fprintf(&b, "    }\n")
		} else {
			fmt.Fprintf(&b, "    reverse_proxy %s\n", target)
		}
		fmt.Fprintf(&b, "}\n\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func valueOrDefault(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
