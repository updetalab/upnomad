// Package mcpserver exposes UpNomad (`un`) cluster, workload, database,
// and Bitwarden Secrets (`bws`) workflows over Model Context Protocol (MCP) stdio.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
	"github.com/updetalab/upnomad/internal/deploy"
	"github.com/updetalab/upnomad/internal/nomad"
	"github.com/updetalab/upnomad/internal/sshx"
	"github.com/updetalab/upnomad/internal/tunnel"
)

// NomadOpener resolves a Nomad API client and close hook for a given context name.
type NomadOpener func(ctx context.Context, contextName string) (*config.ContextSpec, string, *api.Client, func(), error)

// Options configures the MCP server and optional test/runtime overrides.
type Options struct {
	Version     string
	ReadOnly    bool
	OpenNomad   NomadOpener
	NewDBRunner func(target config.SSHTarget) sshx.Runner
	NewBWS      func() db.BWSClient
}

// Server wraps an MCPServer wired to UpNomad operations.
type Server struct {
	mcpServer *server.MCPServer
	opts      Options
}

// New constructs an UpNomad MCP server registering read and (unless ReadOnly) mutating tools.
func New(opts Options) *Server {
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.OpenNomad == nil {
		opts.OpenNomad = defaultOpenNomad
	}
	if opts.NewDBRunner == nil {
		opts.NewDBRunner = func(t config.SSHTarget) sshx.Runner { return &sshx.CLI{Target: t} }
	}
	if opts.NewBWS == nil {
		opts.NewBWS = func() db.BWSClient { return db.CLIBWSClient{} }
	}

	s := &Server{
		mcpServer: server.NewMCPServer("upnomad", opts.Version, server.WithToolCapabilities(false)),
		opts:      opts,
	}
	s.registerReadTools()
	if !opts.ReadOnly {
		s.registerWriteTools()
	}
	return s
}

// MCPServer returns the underlying mcp-go server instance (useful for testing/ServeStdio).
func (s *Server) MCPServer() *server.MCPServer {
	return s.mcpServer
}

// ServeStdio starts the MCP JSON-RPC stdio loop until EOF or SIGINT/SIGTERM.
func (s *Server) ServeStdio() error {
	return server.ServeStdio(s.mcpServer)
}

func defaultOpenNomad(ctx context.Context, contextName string) (*config.ContextSpec, string, *api.Client, func(), error) {
	spec, source, err := config.ResolveActiveContext(contextName)
	if err != nil {
		return nil, "", nil, nil, err
	}
	ctxName := source
	if spec != nil && strings.TrimSpace(spec.Name) != "" {
		ctxName = spec.Name
	}
	sess, err := tunnel.Open(ctx, spec)
	if err != nil {
		return nil, "", nil, nil, err
	}
	client, err := tunnel.NewNomadClient(sess.Address, spec)
	if err != nil {
		sess.Close()
		return nil, "", nil, nil, err
	}
	return spec, ctxName, client, sess.Close, nil
}

func jsonResult(v any) *mcp.CallToolResult {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encode json: %v", err))
	}
	return mcp.NewToolResultText(string(raw))
}

func errResult(err error) *mcp.CallToolResult {
	return mcp.NewToolResultError(err.Error())
}

func splitCSV(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) registerReadTools() {
	s.mcpServer.AddTool(mcp.NewTool("context_ls",
		mcp.WithDescription("List saved UpNomad contexts (~/.config/un/contexts.yaml) and show which context is active."),
	), s.handleContextLs)

	s.mcpServer.AddTool(mcp.NewTool("vm_ls",
		mcp.WithDescription("List registered VPS aliases in ~/.config/un/vms.yaml (roles, mesh IP, env, region, Nomad node name)."),
		mcp.WithString("role", mcp.Description("Optional role filter: stock | master | worker | db")),
	), s.handleVMLs)

	s.mcpServer.AddTool(mcp.NewTool("status",
		mcp.WithDescription("Show Nomad cluster leader, server members, ready worker counts, and total jobs."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleStatus)

	s.mcpServer.AddTool(mcp.NewTool("machine_ls",
		mcp.WithDescription("List all Nomad Masters (servers) and Workers (clients) enriched with local VM aliases."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleMachineLs)

	s.mcpServer.AddTool(mcp.NewTool("doctor",
		mcp.WithDescription("Audit cluster mTLS cert expiry/CA signatures, Raft quorum, node RAM/disk headroom, and ingress routes."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
		mcp.WithNumber("cert_warn_days", mcp.Description("Days before expiry to warn (default 30)")),
	), s.handleDoctor)

	s.mcpServer.AddTool(mcp.NewTool("job_ls",
		mcp.WithDescription("List Nomad jobs with optional project, prefix, or tag filtering."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
		mcp.WithString("project", mcp.Description("Filter by Nomad job meta.project")),
		mcp.WithString("prefix", mcp.Description("Filter by job name/ID prefix")),
		mcp.WithString("tags", mcp.Description("Comma-separated meta/service tags filter")),
	), s.handleJobLs)

	s.mcpServer.AddTool(mcp.NewTool("ps",
		mcp.WithDescription("List Nomad allocations (running containers, or all with all=true)."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
		mcp.WithString("job", mcp.Description("Optional single job ID filter")),
		mcp.WithBoolean("all", mcp.Description("Include stopped/completed/failed allocations")),
		mcp.WithString("project", mcp.Description("Filter by Nomad job meta.project")),
		mcp.WithString("prefix", mcp.Description("Filter by job name/ID prefix")),
		mcp.WithString("tags", mcp.Description("Comma-separated tag filter")),
	), s.handlePs)

	s.mcpServer.AddTool(mcp.NewTool("inspect",
		mcp.WithDescription("Inspect full Nomad job spec, endpoints, task groups, deployment, and allocations."),
		mcp.WithString("job", mcp.Required(), mcp.Description("Nomad job ID")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleInspect)

	s.mcpServer.AddTool(mcp.NewTool("logs",
		mcp.WithDescription("Fetch recent stdout or stderr logs from a job allocation (automatically falls back to stderr if stdout is empty)."),
		mcp.WithString("job", mcp.Required(), mcp.Description("Nomad job ID")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
		mcp.WithNumber("lines", mcp.Description("Number of trailing lines (default 100)")),
		mcp.WithBoolean("stderr", mcp.Description("Read stderr directly instead of stdout")),
		mcp.WithString("task", mcp.Description("Target task name when job has multiple tasks")),
		mcp.WithString("alloc", mcp.Description("Specific allocation ID or prefix")),
	), s.handleLogs)

	s.mcpServer.AddTool(mcp.NewTool("caddy_status",
		mcp.WithDescription("Inspect declared Nomad ingress routes (host= service tags and live upstream host:port)."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleCaddyStatus)

	s.mcpServer.AddTool(mcp.NewTool("caddy_snippet",
		mcp.WithDescription("Generate a Caddyfile reverse_proxy block from cluster jobs, a local un.yaml, or static domain+upstream."),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
		mcp.WithString("job", mcp.Description("Optional Nomad job ID")),
		mcp.WithString("manifest_path", mcp.Description("Optional local un.yaml path for offline snippet generation")),
		mcp.WithString("domain", mcp.Description("Static domain (requires upstream)")),
		mcp.WithString("upstream", mcp.Description("Static upstream host:port (requires domain)")),
	), s.handleCaddySnippet)

	s.mcpServer.AddTool(mcp.NewTool("db_hosts",
		mcp.WithDescription("List dedicated PostgreSQL + PgBouncer VPS hosts registered in ~/.config/un/db_hosts.yaml."),
	), s.handleDBHosts)

	s.mcpServer.AddTool(mcp.NewTool("db_ls",
		mcp.WithDescription("List PostgreSQL databases, owners, sizes, and active connections on a DB host."),
		mcp.WithString("host", mcp.Description("Target DB host alias (defaults to active default DB host)")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDBLs)

	s.mcpServer.AddTool(mcp.NewTool("db_backups",
		mcp.WithDescription("List local backup dumps stored on a dedicated PostgreSQL host."),
		mcp.WithString("host", mcp.Description("Target DB host alias")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDBBackups)

	s.mcpServer.AddTool(mcp.NewTool("tunnel_ls",
		mcp.WithDescription("List active and stale persistent background SSH tunnels (~/.config/un/tunnels.yaml)."),
	), s.handleTunnelLs)

	s.mcpServer.AddTool(mcp.NewTool("deploy_plan",
		mcp.WithDescription("Compile un.yaml (with redacted secrets) or load .hcl and preview Nomad placement/diff plan without mutating the cluster."),
		mcp.WithString("manifest_path", mcp.Description("Path to un.yaml or .hcl file (default un.yaml)")),
		mcp.WithBoolean("render_only", mcp.Description("Only return compiled Nomad HCL (with secrets redacted) without contacting Nomad")),
		mcp.WithString("secrets_mode", mcp.Description("Override secret storage mode: env | nomad-var")),
		mcp.WithString("bws_project_id", mcp.Description("Optional BWS project UUID override")),
		mcp.WithString("var_file", mcp.Description("Optional HCL2 variables file for .hcl manifests")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDeployPlan)
}

func (s *Server) registerWriteTools() {
	s.mcpServer.AddTool(mcp.NewTool("vm_rename",
		mcp.WithDescription("Rename a registered VM alias inside ~/.config/un/vms.yaml (does not modify the remote VPS OS hostname)."),
		mcp.WithString("old_name", mcp.Required(), mcp.Description("Existing VM alias in vms.yaml")),
		mcp.WithString("new_name", mcp.Required(), mcp.Description("New VM alias")),
	), s.handleVMRename)

	s.mcpServer.AddTool(mcp.NewTool("db_create",
		mcp.WithDescription("Create a PostgreSQL database and dedicated role on a registered DB host, optionally storing the PgBouncer/direct DSN directly into Bitwarden Secrets (bws)."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Database name (also default role name)")),
		mcp.WithString("host", mcp.Description("Target DB host alias (e.g. db-prod, db-stg; defaults to active default DB host)")),
		mcp.WithString("user", mcp.Description("Custom database role name (defaults to database name)")),
		mcp.WithString("extensions", mcp.Description("Comma-separated extensions to install (e.g. pg_trgm,uuid-ossp,pgvector)")),
		mcp.WithBoolean("pooler", mcp.Description("Prefer PgBouncer :6432 DSN when writing BWS/primary DSN (default true)")),
		mcp.WithBoolean("if_not_exists", mcp.Description("Skip error if database already exists")),
		mcp.WithString("bws_key", mcp.Description("Bitwarden Secrets key name to store/update the resulting DSN")),
		mcp.WithString("bws_project_id", mcp.Description("BWS project UUID (defaults to env BWS_PROJECT_ID)")),
		mcp.WithBoolean("reveal_dsn", mcp.Description("Include plaintext DSN in tool response (default false when bws_key is set so secrets stay out of LLM context)")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDBCreate)

	s.mcpServer.AddTool(mcp.NewTool("db_dsn_sync_bws",
		mcp.WithDescription("Rotate a PostgreSQL role password (or sync existing password/port) and update its DSN directly inside Bitwarden Secrets (bws)."),
		mcp.WithString("database", mcp.Required(), mcp.Description("Database name")),
		mcp.WithString("bws_key", mcp.Required(), mcp.Description("Bitwarden Secrets key name to create or update")),
		mcp.WithString("host", mcp.Description("Target DB host alias (defaults to active default DB host)")),
		mcp.WithString("user", mcp.Description("Role name override (defaults to database name)")),
		mcp.WithBoolean("pooler", mcp.Description("Use PgBouncer :6432 port instead of direct :5432 (default true)")),
		mcp.WithBoolean("rotate_password", mcp.Description("Generate a new random role password and update Postgres + BWS (default true)")),
		mcp.WithString("bws_project_id", mcp.Description("BWS project UUID (defaults to env BWS_PROJECT_ID)")),
		mcp.WithBoolean("reveal_dsn", mcp.Description("Include plaintext DSN in response (default false)")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDBDSNSyncBWS)

	s.mcpServer.AddTool(mcp.NewTool("db_backup",
		mcp.WithDescription("Trigger a pg_dump backup on a dedicated PostgreSQL host (and optionally sync to S3 via rclone)."),
		mcp.WithString("host", mcp.Description("Target DB host alias")),
		mcp.WithString("database", mcp.Description("Single database name (omit to back up all databases)")),
		mcp.WithBoolean("local_only", mcp.Description("Skip S3 upload even when configured")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDBBackup)

	s.mcpServer.AddTool(mcp.NewTool("deploy_apply",
		mcp.WithDescription("Compile un.yaml (or load .hcl), optionally store secrets in Nomad Variables, deploy job to Nomad, and wait for healthy rollout."),
		mcp.WithString("manifest_path", mcp.Description("Path to un.yaml or .hcl file (default un.yaml)")),
		mcp.WithBoolean("dry_run", mcp.Description("Run Nomad Plan only without submitting job")),
		mcp.WithBoolean("wait", mcp.Description("Wait for rolling deployment health checks to pass (default true)")),
		mcp.WithNumber("wait_timeout_seconds", mcp.Description("Max seconds to wait when wait=true (default 300)")),
		mcp.WithString("secrets_mode", mcp.Description("Override secret storage mode: env | nomad-var")),
		mcp.WithString("bws_project_id", mcp.Description("Optional BWS project UUID override")),
		mcp.WithString("var_file", mcp.Description("Optional HCL2 variables file for .hcl manifests")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleDeployApply)

	s.mcpServer.AddTool(mcp.NewTool("job_scale",
		mcp.WithDescription("Scale a Nomad job task group to a target replica count."),
		mcp.WithString("job", mcp.Required(), mcp.Description("Nomad job ID")),
		mcp.WithNumber("count", mcp.Required(), mcp.Description("Desired replica count (>= 0)")),
		mcp.WithString("group", mcp.Description("Task group name (auto-selected when job has one group)")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleJobScale)

	s.mcpServer.AddTool(mcp.NewTool("job_restart",
		mcp.WithDescription("Restart running allocation(s) or a specific task of a Nomad job."),
		mcp.WithString("job", mcp.Required(), mcp.Description("Nomad job ID")),
		mcp.WithString("alloc", mcp.Description("Specific allocation ID or prefix")),
		mcp.WithString("task", mcp.Description("Specific task name")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleJobRestart)

	s.mcpServer.AddTool(mcp.NewTool("job_rollback",
		mcp.WithDescription("Revert a Nomad job to its previous (or specified) version."),
		mcp.WithString("job", mcp.Required(), mcp.Description("Nomad job ID")),
		mcp.WithNumber("version", mcp.Description("Target Nomad job version (omit to roll back to previous version)")),
		mcp.WithString("context", mcp.Description("Optional UpNomad context override")),
	), s.handleJobRollback)
}

func (s *Server) handleContextLs(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := config.LoadStore()
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"current":  st.Current,
		"contexts": st.Contexts,
	}), nil
}

func (s *Server) handleVMLs(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := config.LoadVMStore()
	if err != nil {
		return errResult(err), nil
	}
	roleFilter := strings.ToLower(strings.TrimSpace(req.GetString("role", "")))
	names := make([]string, 0, len(st.VMs))
	for name, vm := range st.VMs {
		if vm == nil {
			continue
		}
		if roleFilter != "" && !vm.HasRole(roleFilter) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*config.VMSpec, 0, len(names))
	for _, n := range names {
		out = append(out, st.VMs[n])
	}
	return jsonResult(out), nil
}

func (s *Server) handleVMRename(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	oldName, err := req.RequireString("old_name")
	if err != nil {
		return errResult(err), nil
	}
	newName, err := req.RequireString("new_name")
	if err != nil {
		return errResult(err), nil
	}
	vm, err := config.RenameVM(oldName, newName)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"old_name": oldName,
		"new_name": vm.Name,
		"roles":    vm.Roles,
		"ssh":      vm.SSH,
	}), nil
}

func (s *Server) handleStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	_, ctxName, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	leader, err := client.Status().Leader()
	if err != nil {
		return errResult(fmt.Errorf("query nomad leader: %w", err)), nil
	}
	members, _ := client.Agent().Members()
	nodes, _, _ := client.Nodes().List(nil)
	jobs, _, _ := client.Jobs().List(nil)

	readyNodes := 0
	for _, n := range nodes {
		if n.Status == "ready" {
			readyNodes++
		}
	}
	memberCount := 0
	if members != nil {
		memberCount = len(members.Members)
	}
	return jsonResult(map[string]any{
		"context":        ctxName,
		"leader":         leader,
		"server_members": memberCount,
		"nodes_ready":    readyNodes,
		"nodes_total":    len(nodes),
		"jobs_total":     len(jobs),
	}), nil
}

func (s *Server) handleMachineLs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	members, err := client.Agent().Members()
	if err != nil {
		return errResult(fmt.Errorf("list nomad servers: %w", err)), nil
	}
	nodes, _, err := client.Nodes().List(nil)
	if err != nil {
		return errResult(fmt.Errorf("list nomad workers: %w", err)), nil
	}
	vmStore, _ := config.LoadVMStore()

	type masterItem struct {
		Name   string `json:"name"`
		VM     string `json:"vm,omitempty"`
		Addr   string `json:"address"`
		Status string `json:"status"`
	}
	type workerItem struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		VM      string `json:"vm,omitempty"`
		Addr    string `json:"address"`
		Status  string `json:"status"`
		Env     string `json:"env,omitempty"`
		Region  string `json:"region,omitempty"`
		Drain   bool   `json:"drain"`
		Elig    string `json:"eligibility"`
	}

	var masters []masterItem
	if members != nil {
		for _, m := range members.Members {
			vmAlias := ""
			if vm := vmStore.FindByNomadNode(m.Name, m.Addr); vm != nil {
				vmAlias = vm.Name
			}
			masters = append(masters, masterItem{Name: m.Name, VM: vmAlias, Addr: m.Addr, Status: m.Status})
		}
	}
	var workers []workerItem
	for _, n := range nodes {
		vmAlias, env, region := "", "", ""
		if vm := vmStore.FindByNomadNode(n.Name, n.Address); vm != nil {
			vmAlias = vm.Name
			env = vm.Env
			region = vm.Region
		}
		workers = append(workers, workerItem{
			ID:     n.ID,
			Name:   n.Name,
			VM:     vmAlias,
			Addr:   n.Address,
			Status: n.Status,
			Env:    env,
			Region: region,
			Drain:  n.Drain,
			Elig:   n.SchedulingEligibility,
		})
	}
	return jsonResult(map[string]any{
		"masters": masters,
		"workers": workers,
	}), nil
}

func (s *Server) handleDoctor(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	spec, ctxName, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	pkiDir := ""
	if spec != nil && spec.ClusterDir != "" {
		pkiDir = filepath.Join(spec.ClusterDir, "pki")
	}
	warnDays := req.GetInt("cert_warn_days", 30)
	report, err := nomad.RunDoctorChecks(client, ctxName, pkiDir, warnDays)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(report), nil
}

func (s *Server) handleJobLs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	spec, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	filter := nomad.MergeFilter(spec, req.GetString("project", ""), req.GetString("prefix", ""), splitCSV(req.GetString("tags", "")))
	jobs, _, err := nomad.ListJobsFiltered(client, filter)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(jobs), nil
}

func (s *Server) handlePs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	spec, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	filter := nomad.MergeFilter(spec, req.GetString("project", ""), req.GetString("prefix", ""), splitCSV(req.GetString("tags", "")))
	allocs, err := nomad.ListAllocationsFiltered(client, req.GetString("job", ""), req.GetBool("all", false), filter)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(allocs), nil
}

func (s *Server) handleInspect(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	jobID, err := req.RequireString("job")
	if err != nil {
		return errResult(err), nil
	}
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	view, err := nomad.InspectJob(client, jobID)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(view), nil
}

func (s *Server) handleLogs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	jobID, err := req.RequireString("job")
	if err != nil {
		return errResult(err), nil
	}
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	alloc, err := nomad.ResolveAllocation(client, jobID, req.GetString("alloc", ""), false)
	if err != nil {
		return errResult(err), nil
	}
	stderrMode := req.GetBool("stderr", false)
	lines := req.GetInt("lines", 100)
	task := req.GetString("task", "")

	var buf bytes.Buffer
	opts := nomad.LogsOptions{Task: task, Stderr: stderrMode, Lines: lines}
	if err := nomad.StreamLogs(ctx, client, alloc, opts, &buf); err != nil {
		return errResult(err), nil
	}
	streamName := "stdout"
	if stderrMode {
		streamName = "stderr"
	} else if buf.Len() == 0 {
		opts.Stderr = true
		if err := nomad.StreamLogs(ctx, client, alloc, opts, &buf); err == nil && buf.Len() > 0 {
			streamName = "stderr (auto-fallback)"
		}
	}
	return jsonResult(map[string]any{
		"job":      jobID,
		"alloc_id": alloc.ID,
		"stream":   streamName,
		"logs":     buf.String(),
	}), nil
}

func (s *Server) handleCaddyStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	routes, err := nomad.DiscoverIngressRoutes(client, "")
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(routes), nil
}

func (s *Server) handleCaddySnippet(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	dom := strings.TrimSpace(req.GetString("domain", ""))
	up := strings.TrimSpace(req.GetString("upstream", ""))
	if dom != "" && up != "" {
		return mcp.NewToolResultText(nomad.RenderCaddyfileSnippet([]nomad.IngressRoute{{Domain: dom, Upstream: up}})), nil
	}
	if mp := strings.TrimSpace(req.GetString("manifest_path", "")); mp != "" {
		m, err := deploy.LoadManifest(mp)
		if err != nil {
			return errResult(err), nil
		}
		var routes []nomad.IngressRoute
		upstream := ""
		if m.Port > 0 {
			upstream = fmt.Sprintf("<worker-mesh-ip>:%d", m.Port)
		}
		for _, d := range m.Domains {
			routes = append(routes, nomad.IngressRoute{Domain: d, JobID: m.Name, Upstream: upstream, HealthPath: m.Health.Path})
		}
		return mcp.NewToolResultText(nomad.RenderCaddyfileSnippet(routes)), nil
	}

	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()
	routes, err := nomad.DiscoverIngressRoutes(client, req.GetString("job", ""))
	if err != nil {
		return errResult(err), nil
	}
	return mcp.NewToolResultText(nomad.RenderCaddyfileSnippet(routes)), nil
}

func (s *Server) handleDBHosts(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := config.LoadDbStore()
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"default": st.Default,
		"hosts":   st.Hosts,
	}), nil
}

func (s *Server) handleDBLs(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	host, err := resolveDBHostForMCP(req.GetString("context", ""), req.GetString("host", ""))
	if err != nil {
		return errResult(err), nil
	}
	dbs, err := db.ListDatabases(ctx, s.opts.NewDBRunner(host.SSH))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"host":      host.Name,
		"data_host": host.EffectiveDataHost(),
		"databases": dbs,
	}), nil
}

func (s *Server) handleDBBackups(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	host, err := resolveDBHostForMCP(req.GetString("context", ""), req.GetString("host", ""))
	if err != nil {
		return errResult(err), nil
	}
	entries, err := db.ListBackups(ctx, s.opts.NewDBRunner(host.SSH), host)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"host":    host.Name,
		"backups": entries,
	}), nil
}

func (s *Server) handleTunnelLs(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	st, err := tunnel.LoadTunnelStore()
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(st.Tunnels), nil
}

func (s *Server) handleDBCreate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	dbName, err := req.RequireString("name")
	if err != nil {
		return errResult(err), nil
	}
	host, err := resolveDBHostForMCP(req.GetString("context", ""), req.GetString("host", ""))
	if err != nil {
		return errResult(err), nil
	}

	bwsKey := strings.TrimSpace(req.GetString("bws_key", ""))
	var bwsPID string
	if bwsKey != "" {
		bwsPID, err = db.ResolveBWSProjectID(req.GetString("bws_project_id", ""))
		if err != nil {
			return errResult(err), nil
		}
	}

	pooler := req.GetBool("pooler", true)
	res, err := db.CreateDatabase(ctx, s.opts.NewDBRunner(host.SSH), host, db.CreateDatabaseOptions{
		Name:        dbName,
		User:        req.GetString("user", ""),
		Extensions:  splitCSV(req.GetString("extensions", "")),
		Pooler:      pooler,
		IfNotExists: req.GetBool("if_not_exists", false),
	})
	if err != nil {
		return errResult(err), nil
	}

	bwsAction := ""
	if bwsKey != "" {
		note := fmt.Sprintf("Managed by upnomad un mcp (host=%s, db=%s, port=%d)", host.Name, dbName, res.Port)
		bwsAction, err = s.opts.NewBWS().UpsertSecret(ctx, bwsPID, bwsKey, res.DSN, note)
		if err != nil {
			return errResult(err), nil
		}
	}

	revealDSN := req.GetBool("reveal_dsn", bwsKey == "")
	payload := map[string]any{
		"host":       res.Host,
		"data_host":  res.DataHost,
		"database":   res.Database,
		"user":       res.User,
		"port":       res.Port,
		"pooler":     pooler,
		"bws_key":    bwsKey,
		"bws_action": bwsAction,
	}
	if revealDSN {
		payload["dsn"] = res.DSN
		payload["dsn_direct"] = res.DSNDirect
		payload["dsn_pooler"] = res.DSNPooler
	} else {
		payload["dsn"] = "***STORED_IN_BWS***"
	}
	return jsonResult(payload), nil
}

func (s *Server) handleDBDSNSyncBWS(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	dbName, err := req.RequireString("database")
	if err != nil {
		return errResult(err), nil
	}
	bwsKey, err := req.RequireString("bws_key")
	if err != nil {
		return errResult(err), nil
	}
	host, err := resolveDBHostForMCP(req.GetString("context", ""), req.GetString("host", ""))
	if err != nil {
		return errResult(err), nil
	}
	bwsPID, err := db.ResolveBWSProjectID(req.GetString("bws_project_id", ""))
	if err != nil {
		return errResult(err), nil
	}

	pooler := req.GetBool("pooler", true)
	rotate := req.GetBool("rotate_password", true)
	userName := strings.TrimSpace(req.GetString("user", ""))
	if userName == "" {
		userName = dbName
	}
	port := host.EffectivePGPort()
	if pooler {
		port = host.EffectivePgBouncerPort()
	}

	bwsClient := s.opts.NewBWS()
	var dsn string
	if rotate {
		dsn, err = db.RotatePassword(ctx, s.opts.NewDBRunner(host.SSH), host, dbName, userName, pooler)
		if err != nil {
			return errResult(err), nil
		}
	} else {
		secretsMap, lErr := bwsClient.ListSecrets(ctx, bwsPID)
		if lErr != nil {
			return errResult(lErr), nil
		}
		sec, ok := secretsMap[bwsKey]
		if !ok || sec.Value == "" {
			return errResult(fmt.Errorf("secret %q not found in BWS project %s (set rotate_password=true to mint a fresh password)", bwsKey, bwsPID)), nil
		}
		dsn = db.ReplaceDSNPort(sec.Value, port)
	}

	note := fmt.Sprintf("Synced by upnomad un mcp (host=%s, db=%s, port=%d)", host.Name, dbName, port)
	bwsAction, err := bwsClient.UpsertSecret(ctx, bwsPID, bwsKey, dsn, note)
	if err != nil {
		return errResult(err), nil
	}

	payload := map[string]any{
		"host":            host.Name,
		"database":        dbName,
		"user":            userName,
		"port":            port,
		"password_rotated": rotate,
		"bws_key":         bwsKey,
		"bws_action":      bwsAction,
	}
	if req.GetBool("reveal_dsn", false) {
		payload["dsn"] = dsn
	} else {
		payload["dsn"] = "***STORED_IN_BWS***"
	}
	return jsonResult(payload), nil
}

func (s *Server) handleDBBackup(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	host, err := resolveDBHostForMCP(req.GetString("context", ""), req.GetString("host", ""))
	if err != nil {
		return errResult(err), nil
	}
	res, err := db.RunBackup(ctx, s.opts.NewDBRunner(host.SSH), host, req.GetString("database", ""), req.GetBool("local_only", false))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(res), nil
}

func (s *Server) handleDeployPlan(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.runDeploy(ctx, req, true)
}

func (s *Server) handleDeployApply(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.runDeploy(ctx, req, req.GetBool("dry_run", false))
}

func (s *Server) runDeploy(ctx context.Context, req mcp.CallToolRequest, dryRun bool) (*mcp.CallToolResult, error) {
	manifestPath := strings.TrimSpace(req.GetString("manifest_path", ""))
	if manifestPath == "" {
		manifestPath = "un.yaml"
	}
	lower := strings.ToLower(manifestPath)
	isRawHCL := strings.HasSuffix(lower, ".hcl") || strings.HasSuffix(lower, ".nomad")

	var (
		hcl          string
		maskedHCL    string
		varPath      string
		secretValues map[string]string
		useNomadVar  bool
		envSummary   string
	)
	if isRawHCL {
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			return errResult(fmt.Errorf("read Nomad HCL %s: %w", manifestPath, err)), nil
		}
		hcl = string(raw)
		maskedHCL = hcl
	} else {
		m, err := deploy.LoadManifest(manifestPath)
		if err != nil {
			return errResult(err), nil
		}
		if sm := strings.TrimSpace(req.GetString("secrets_mode", "")); sm != "" {
			m.SecretsMode = strings.ToLower(sm)
			if err := m.Validate(); err != nil {
				return errResult(err), nil
			}
		}
		envRes, err := deploy.ResolveEnv(ctx, m, filepath.Dir(manifestPath), s.opts.NewBWS(), req.GetString("bws_project_id", ""))
		if err != nil {
			return errResult(err), nil
		}
		_, secretValues = envRes.SplitEnv()
		useNomadVar = m.SecretsMode == "nomad-var" && len(secretValues) > 0
		varPath = m.NomadVarPath()
		envSummary = fmt.Sprintf("env_vars=%d, env_file=%d, bws=%d (secrets_mode=%s)", envRes.FromEnvVars, envRes.FromEnvFile, envRes.FromBWS, m.SecretsMode)
		maskedHCL = deploy.CompileHCL(m, envRes, false)
		hcl = deploy.CompileHCL(m, envRes, true)
	}

	if req.GetBool("render_only", false) {
		return jsonResult(map[string]any{
			"manifest_path": manifestPath,
			"env_summary":   envSummary,
			"hcl":           maskedHCL,
		}), nil
	}

	var varsHCL string
	if vf := strings.TrimSpace(req.GetString("var_file", "")); vf != "" {
		rawVars, err := os.ReadFile(vf)
		if err != nil {
			return errResult(fmt.Errorf("read var_file %s: %w", vf, err)), nil
		}
		varsHCL = string(rawVars)
	}

	_, ctxName, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	job, plan, err := nomad.PlanJobHCLWithVars(client, hcl, varsHCL)
	if err != nil {
		return errResult(err), nil
	}
	planText := nomad.FormatPlanSummary(job, plan)

	if dryRun {
		return jsonResult(map[string]any{
			"context":        ctxName,
			"dry_run":        true,
			"env_summary":    envSummary,
			"nomad_var_path": varPathIfUsed(useNomadVar, varPath),
			"plan_summary":   planText,
		}), nil
	}

	if useNomadVar {
		if err := nomad.UpsertJobSecrets(client, varPath, secretValues); err != nil {
			return errResult(err), nil
		}
	}
	resp, err := nomad.DeployJob(client, job, plan.JobModifyIndex)
	if err != nil {
		return errResult(err), nil
	}

	depID := ""
	if req.GetBool("wait", true) {
		timeoutSec := req.GetInt("wait_timeout_seconds", 300)
		if timeoutSec <= 0 {
			timeoutSec = 300
		}
		wCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
		depID, err = nomad.WaitForDeployment(wCtx, client, resp.EvalID, 2*time.Second)
		if err != nil {
			return errResult(err), nil
		}
	}

	jobID := ""
	if job.ID != nil {
		jobID = *job.ID
	}
	return jsonResult(map[string]any{
		"context":       ctxName,
		"job":           jobID,
		"eval_id":       resp.EvalID,
		"deployment_id": depID,
		"warnings":      strings.TrimSpace(resp.Warnings),
		"env_summary":   envSummary,
	}), nil
}

func (s *Server) handleJobScale(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	jobID, err := req.RequireString("job")
	if err != nil {
		return errResult(err), nil
	}
	count, err := req.RequireInt("count")
	if err != nil {
		return errResult(err), nil
	}
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	group, resp, err := nomad.ScaleJob(client, jobID, req.GetString("group", ""), count)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"job":     jobID,
		"group":   group,
		"count":   count,
		"eval_id": resp.EvalID,
	}), nil
}

func (s *Server) handleJobRestart(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	jobID, err := req.RequireString("job")
	if err != nil {
		return errResult(err), nil
	}
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	ids, err := nomad.RestartJob(client, jobID, req.GetString("alloc", ""), req.GetString("task", ""))
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"job":              jobID,
		"restarted_allocs": ids,
	}), nil
}

func (s *Server) handleJobRollback(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	jobID, err := req.RequireString("job")
	if err != nil {
		return errResult(err), nil
	}
	_, _, client, closeFn, err := s.opts.OpenNomad(ctx, req.GetString("context", ""))
	if err != nil {
		return errResult(err), nil
	}
	defer closeFn()

	var target *uint64
	if rawVer := req.GetInt("version", -1); rawVer >= 0 {
		v := uint64(rawVer)
		target = &v
	}
	ver, resp, err := nomad.RollbackJob(client, jobID, target)
	if err != nil {
		return errResult(err), nil
	}
	return jsonResult(map[string]any{
		"job":              jobID,
		"reverted_version": ver,
		"eval_id":          resp.EvalID,
	}), nil
}

func resolveDBHostForMCP(contextName, hostName string) (*config.DbHostSpec, error) {
	activeCtx, _, err := config.ResolveActiveContext(contextName)
	if err != nil {
		return nil, err
	}
	return config.ResolveDbHost(hostName, activeCtx)
}

func varPathIfUsed(used bool, p string) string {
	if !used {
		return ""
	}
	return p
}
