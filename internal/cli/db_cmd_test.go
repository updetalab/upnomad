package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
	"github.com/updetalab/upnomad/internal/sshx"
)

type cliFakeRunner struct {
	uploads map[string]string
	cmds    []string
}

func (f *cliFakeRunner) Run(_ context.Context, script string) (string, error) {
	if strings.Contains(script, "tailscale ip -4") {
		return "100.66.174.44\n", nil
	}
	return "", nil
}

func (f *cliFakeRunner) RunCmd(_ context.Context, remoteCmd, stdin string) (string, error) {
	f.cmds = append(f.cmds, remoteCmd)
	if strings.Contains(stdin, "pg_database") {
		return "halalsyst_stg\thalalsyst_stg\t8512 kB\t1\n", nil
	}
	if strings.Contains(remoteCmd, "backup.sh") {
		return "BACKUP_DIR=/opt/upnomad/postgres/backups/20261223-020000\nS3_TARGET=local-only\n", nil
	}
	if strings.Contains(remoteCmd, "find ") {
		return "20261223-020000/halalsyst_stg.dump\t20480\n", nil
	}
	return "", nil
}

func (f *cliFakeRunner) Interactive(_ context.Context, _ string) error {
	return nil
}

func (f *cliFakeRunner) Upload(_ context.Context, remotePath, _ string, data []byte) error {
	if f.uploads == nil {
		f.uploads = map[string]string{}
	}
	f.uploads[remotePath] = string(data)
	return nil
}

type fakeBWS struct {
	upserted map[string]string
}

func (b *fakeBWS) ListSecrets(_ context.Context, _ string) (map[string]db.BWSSecret, error) {
	return map[string]db.BWSSecret{
		"HALAL_DB_DSN_STG": {ID: "sec-1", Key: "HALAL_DB_DSN_STG", Value: "postgresql://u:p@100.66.174.44:5432/halalsyst_stg?sslmode=disable"},
	}, nil
}

func (b *fakeBWS) UpsertSecret(_ context.Context, _, key, value, _ string) (string, error) {
	if b.upserted == nil {
		b.upserted = map[string]string{}
	}
	b.upserted[key] = value
	return "created", nil
}

func runCLI(t *testing.T, args ...string) string {
	t.Helper()
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("un %s failed: %v", strings.Join(args, " "), err)
	}
	return buf.String()
}

func TestDBCLIEndToEndWithMockRunner(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")
	t.Setenv("BWS_ACCESS_TOKEN", "bws-token")
	t.Setenv("BWS_PROJECT_ID", "proj-uuid")

	origRunner := newDBRunner
	origBWS := newBWSClient
	runner := &cliFakeRunner{}
	bwsMock := &fakeBWS{}
	newDBRunner = func(config.SSHTarget) sshx.Runner { return runner }
	newBWSClient = func() db.BWSClient { return bwsMock }
	defer func() {
		newDBRunner = origRunner
		newBWSClient = origBWS
	}()

	dry := runCLI(t, "db", "init-node", "ubuntu@43.173.8.10", "--name", "db-jkt", "--dry-run")
	if !strings.Contains(dry, "upnomad-pgbouncer") {
		t.Fatalf("expected dry-run compose output, got:\n%s", dry)
	}

	initOut := runCLI(t, "db", "init-node", "ubuntu@43.173.8.10", "--name", "db-jkt", "--env", "staging", "-y")
	if !strings.Contains(initOut, "100.66.174.44") {
		t.Fatalf("expected tailscale IP in init output, got:\n%s", initOut)
	}

	hostsOut := runCLI(t, "db", "hosts")
	if !strings.Contains(hostsOut, "db-jkt") || !strings.Contains(hostsOut, "100.66.174.44") {
		t.Fatalf("unexpected hosts output:\n%s", hostsOut)
	}

	createOut := runCLI(t, "db", "create", "halalsyst_stg", "--pooler", "--extensions", "pgvector", "--json")
	var created map[string]any
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatalf("parse create json: %v\n%s", err, createOut)
	}
	if created["database"] != "halalsyst_stg" || created["port"] != float64(6432) {
		t.Fatalf("unexpected create payload: %+v", created)
	}

	lsOut := runCLI(t, "db", "ls")
	if !strings.Contains(lsOut, "halalsyst_stg") {
		t.Fatalf("expected halalsyst_stg in ls:\n%s", lsOut)
	}

	rotOut := runCLI(t, "db", "dsn", "halalsyst_stg", "--pooler", "--rotate-password")
	if !strings.Contains(rotOut, ":6432/halalsyst_stg") {
		t.Fatalf("unexpected rotated DSN:\n%s", rotOut)
	}

	bakOut := runCLI(t, "db", "backup", "halalsyst_stg", "--local-only", "--json")
	if !strings.Contains(bakOut, "20261223-020000") {
		t.Fatalf("unexpected backup output:\n%s", bakOut)
	}

	baksOut := runCLI(t, "db", "backups")
	if !strings.Contains(baksOut, "halalsyst_stg.dump") {
		t.Fatalf("unexpected backups output:\n%s", baksOut)
	}

	runCLI(t, "db", "restore", "halalsyst_stg", "20261223-020000/halalsyst_stg.dump", "--create", "--clean", "-y")
	runCLI(t, "db", "drop", "halalsyst_stg", "--force", "--drop-user", "-y")
}

func TestImprovedCLIErrorMessages(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("UN_CONTEXT", "")

	cmd := NewRootCmd()
	cmd.SetArgs([]string{"master", "init"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "example:") {
		t.Fatalf("expected example hint for missing master init arg, got: %v", err)
	}

	t.Setenv("NOMAD_ADDR", "https://127.0.0.1:59999")
	cmd2 := NewRootCmd()
	cmd2.SetArgs([]string{"status"})
	err2 := cmd2.Execute()
	if err2 == nil || !strings.Contains(err2.Error(), "NOMAD_ADDR") {
		t.Fatalf("expected actionable NOMAD_ADDR error, got: %v", err2)
	}

	cmd3 := NewRootCmd()
	cmd3.SetArgs([]string{"vm", "register", "satu"})
	err3 := cmd3.Execute()
	if err3 == nil || !strings.Contains(err3.Error(), "un vm register worker01") {
		t.Fatalf("expected example hint for vm register, got: %v", err3)
	}

	cmd4 := NewRootCmd()
	cmd4.SetArgs([]string{"worker", "rm"})
	err4 := cmd4.Execute()
	if err4 == nil || !strings.Contains(err4.Error(), "un worker rm worker-01") {
		t.Fatalf("expected example hint for worker rm, got: %v", err4)
	}
}
