package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/nomad/api"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
	"github.com/updetalab/upnomad/internal/sshx"
)

type fakeSSH struct{}

func (fakeSSH) Run(_ context.Context, _ string) (string, error)               { return "", nil }
func (fakeSSH) RunCmd(_ context.Context, _, _ string) (string, error)         { return "", nil }
func (fakeSSH) Interactive(_ context.Context, _ string) error                 { return nil }
func (fakeSSH) Upload(_ context.Context, _ string, _ string, _ []byte) error { return nil }

type fakeBWS struct {
	items map[string]string
}

func (f *fakeBWS) ListSecrets(_ context.Context, _ string) (map[string]db.BWSSecret, error) {
	out := make(map[string]db.BWSSecret, len(f.items))
	for k, v := range f.items {
		out[k] = db.BWSSecret{ID: "id-" + k, Key: k, Value: v}
	}
	return out, nil
}

func (f *fakeBWS) UpsertSecret(_ context.Context, _, key, value, _ string) (string, error) {
	action := "created"
	if _, ok := f.items[key]; ok {
		action = "updated"
	}
	f.items[key] = value
	return action, nil
}

func callMCPTool(t *testing.T, srv *Server, name string, args map[string]any) mcp.CallToolResult {
	t.Helper()
	rawArgs, _ := json.Marshal(args)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": json.RawMessage(rawArgs),
		},
	}
	rawReq, _ := json.Marshal(req)
	resp := srv.MCPServer().HandleMessage(context.Background(), rawReq)
	jr, ok := resp.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("expected JSONRPCResponse for tool %s, got %T (%+v)", name, resp, resp)
	}
	b, _ := json.Marshal(jr.Result)
	var res mcp.CallToolResult
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("unmarshal CallToolResult: %v", err)
	}
	return res
}

func firstText(t *testing.T, res mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool result content")
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		b, _ := json.Marshal(res.Content[0])
		return string(b)
	}
	return tc.Text
}

func TestReadOnlyModeFiltersWriteTools(t *testing.T) {
	ro := New(Options{ReadOnly: true})
	tools := ro.MCPServer().ListTools()
	if _, ok := tools["doctor"]; !ok {
		t.Fatalf("expected read tool doctor in read-only mode")
	}
	if _, ok := tools["deploy_plan"]; !ok {
		t.Fatalf("expected plan tool deploy_plan in read-only mode")
	}
	for _, blocked := range []string{"vm_rename", "db_create", "db_dsn_sync_bws", "deploy_apply", "job_scale"} {
		if _, ok := tools[blocked]; ok {
			t.Fatalf("write tool %q must not be exposed in read-only mode", blocked)
		}
	}
}

func TestMCPDBCreateAndBWSSecretRedaction(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", cfgDir)
	t.Setenv("BWS_ACCESS_TOKEN", "bws-tok")
	t.Setenv("BWS_PROJECT_ID", "proj-1")

	// Mock bws binary in PATH for ResolveBWSProjectID binary presence check.
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "bws"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := config.SaveDbStore(&config.DbStore{
		Default: "db-stg",
		Hosts: map[string]*config.DbHostSpec{
			"db-stg":  {SSH: config.SSHTarget{User: "ubuntu", Host: "10.0.0.2"}, MeshIP: "100.10.0.2", PGPort: 5432, PgBouncerPort: 6432},
			"db-prod": {SSH: config.SSHTarget{User: "ubuntu", Host: "10.0.0.3"}, MeshIP: "100.10.0.3", PGPort: 5432, PgBouncerPort: 6432, TLS: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	bwsMock := &fakeBWS{items: map[string]string{}}
	srv := New(Options{
		NewDBRunner: func(config.SSHTarget) sshx.Runner { return fakeSSH{} },
		NewBWS:      func() db.BWSClient { return bwsMock },
	})

	stgRes := callMCPTool(t, srv, "db_create", map[string]any{
		"name":    "app_stg",
		"host":    "db-stg",
		"bws_key": "APP_DB_DSN_STG",
	})
	if stgRes.IsError {
		t.Fatalf("db_create stg failed: %s", firstText(t, stgRes))
	}
	stgOut := firstText(t, stgRes)
	if !strings.Contains(stgOut, `"dsn": "***STORED_IN_BWS***"`) || !strings.Contains(stgOut, `"bws_action": "created"`) {
		t.Fatalf("expected redacted DSN & BWS created in response:\n%s", stgOut)
	}
	if !strings.Contains(bwsMock.items["APP_DB_DSN_STG"], "@100.10.0.2:6432/app_stg?sslmode=disable") {
		t.Fatalf("unexpected staging DSN stored in BWS: %q", bwsMock.items["APP_DB_DSN_STG"])
	}

	prodRes := callMCPTool(t, srv, "db_create", map[string]any{
		"name":    "app_prod",
		"host":    "db-prod",
		"bws_key": "APP_DB_DSN_PROD",
	})
	if prodRes.IsError {
		t.Fatalf("db_create prod failed: %s", firstText(t, prodRes))
	}
	if !strings.Contains(bwsMock.items["APP_DB_DSN_PROD"], "@100.10.0.3:6432/app_prod?sslmode=require") {
		t.Fatalf("unexpected TLS prod DSN stored in BWS: %q", bwsMock.items["APP_DB_DSN_PROD"])
	}

	oldProdDSN := bwsMock.items["APP_DB_DSN_PROD"]
	rotRes := callMCPTool(t, srv, "db_dsn_sync_bws", map[string]any{
		"database": "app_prod",
		"host":     "db-prod",
		"bws_key":  "APP_DB_DSN_PROD",
	})
	if rotRes.IsError {
		t.Fatalf("db_dsn_sync_bws failed: %s", firstText(t, rotRes))
	}
	if !strings.Contains(firstText(t, rotRes), `"bws_action": "updated"`) || bwsMock.items["APP_DB_DSN_PROD"] == oldProdDSN {
		t.Fatalf("expected rotated DSN updated in BWS, old=%q new=%q", oldProdDSN, bwsMock.items["APP_DB_DSN_PROD"])
	}
}

func TestMCPNomadStatusAndDeployPlan(t *testing.T) {
	nomadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status/leader":
			_ = json.NewEncoder(w).Encode("100.118.26.45:4647")
		case "/v1/agent/members":
			_ = json.NewEncoder(w).Encode(&api.ServerMembers{Members: []*api.AgentMember{{Name: "app-server", Status: "alive"}}})
		case "/v1/nodes":
			_ = json.NewEncoder(w).Encode([]*api.NodeListStub{{ID: "n1", Status: "ready"}})
		case "/v1/jobs":
			_ = json.NewEncoder(w).Encode([]*api.JobListStub{{ID: "web-api", Type: "service", Status: "running"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nomadSrv.Close()

	cfg := api.DefaultConfig()
	cfg.Address = nomadSrv.URL
	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(Options{
		OpenNomad: func(context.Context, string) (*config.ContextSpec, string, *api.Client, func(), error) {
			return &config.ContextSpec{Name: "updeta"}, "updeta", client, func() {}, nil
		},
	})

	stRes := callMCPTool(t, srv, "status", map[string]any{})
	if stRes.IsError || !strings.Contains(firstText(t, stRes), `"nodes_ready": 1`) {
		t.Fatalf("unexpected MCP status result: %+v", stRes)
	}

	dir := t.TempDir()
	manifest := filepath.Join(dir, "un.yaml")
	if err := os.WriteFile(manifest, []byte("name: demo\nimage: nginx:alpine\nport: 80\n"), 0644); err != nil {
		t.Fatal(err)
	}
	planRes := callMCPTool(t, srv, "deploy_plan", map[string]any{
		"manifest_path": manifest,
		"render_only":   true,
	})
	if planRes.IsError || !strings.Contains(firstText(t, planRes), `job \"demo\"`) {
		t.Fatalf("unexpected MCP deploy_plan result: %s", firstText(t, planRes))
	}

	t.Setenv("UN_CONFIG_DIR", t.TempDir())
	if err := config.UpsertVM(&config.VMSpec{
		Name: "dua",
		SSH:  config.SSHTarget{User: "ubuntu", Host: "217.217.46.171", Port: 20250},
	}); err != nil {
		t.Fatal(err)
	}
	renRes := callMCPTool(t, srv, "vm_rename", map[string]any{
		"old_name": "dua",
		"new_name": "db-stg",
	})
	if renRes.IsError || !strings.Contains(firstText(t, renRes), `"new_name": "db-stg"`) {
		t.Fatalf("unexpected MCP vm_rename result: %s", firstText(t, renRes))
	}
}
