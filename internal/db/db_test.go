package db

import (
	"context"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

type fakeRunner struct {
	tailscaleIP string
	existingEnv string
	dbListOut   string
	backupOut   string
	backupsOut  string
	scripts     []string
	cmds        []string
	stdins      []string
	uploads     map[string]string
}

func (f *fakeRunner) Run(_ context.Context, script string) (string, error) {
	f.scripts = append(f.scripts, script)
	if strings.Contains(script, "tailscale ip -4") {
		return f.tailscaleIP + "\n", nil
	}
	if strings.Contains(script, "tailscale up") {
		return f.tailscaleIP + "\n", nil
	}
	if strings.Contains(script, "sudo cat") && strings.Contains(script, ".env") {
		return f.existingEnv, nil
	}
	return "", nil
}

func (f *fakeRunner) RunCmd(_ context.Context, remoteCmd, stdin string) (string, error) {
	f.cmds = append(f.cmds, remoteCmd)
	f.stdins = append(f.stdins, stdin)
	if strings.Contains(stdin, "pg_database") {
		return f.dbListOut, nil
	}
	if strings.Contains(remoteCmd, "backup.sh") {
		return f.backupOut, nil
	}
	if strings.Contains(remoteCmd, "find ") {
		return f.backupsOut, nil
	}
	return "", nil
}

func (f *fakeRunner) Interactive(_ context.Context, _ string) error {
	return nil
}

func (f *fakeRunner) Upload(_ context.Context, remotePath, _ string, data []byte) error {
	if f.uploads == nil {
		f.uploads = map[string]string{}
	}
	f.uploads[remotePath] = string(data)
	return nil
}

func TestValidateIdentAndCreateSQL(t *testing.T) {
	if _, err := ValidateIdent("halal-stg", "database name"); err == nil {
		t.Fatal("expected hyphenated identifier to fail")
	}
	if _, err := ValidateIdent("postgres", "database name"); err == nil {
		t.Fatal("expected reserved system name to fail")
	}
	exts, err := ParseExtensions("pgvector, pg_trgm")
	if err != nil || len(exts) != 2 {
		t.Fatalf("unexpected ParseExtensions: %v %v", exts, err)
	}

	sql, err := BuildCreateDBSQL("halalsyst_stg", "halal_user", "p'w\"123", exts, true)
	if err != nil {
		t.Fatalf("BuildCreateDBSQL: %v", err)
	}
	for _, want := range []string{
		"PASSWORD 'p''w\"123'",
		`\gexec`,
		`\c halalsyst_stg`,
		`CREATE EXTENSION IF NOT EXISTS "pgvector";`,
		`CREATE EXTENSION IF NOT EXISTS "pg_trgm";`,
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("expected %q in SQL:\n%s", want, sql)
		}
	}
}

func TestBuildAndReplaceDSN(t *testing.T) {
	dsn := BuildDSN("app_user", "p@ss/123", "100.66.174.44", 5432, "halalsyst_stg")
	want := "postgresql://app_user:p%40ss%2F123@100.66.174.44:5432/halalsyst_stg?sslmode=disable"
	if dsn != want {
		t.Fatalf("expected %q, got %q", want, dsn)
	}
	if got := ReplaceDSNPort(dsn, 6432); got != "postgresql://app_user:p%40ss%2F123@100.66.174.44:6432/halalsyst_stg?sslmode=disable" {
		t.Fatalf("unexpected ReplaceDSNPort: %q", got)
	}
}

func TestInitNodeDryRunAndIdempotentProvision(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)

	dryRes, err := InitNode(context.Background(), &fakeRunner{}, InitNodeOptions{
		HostName: "db-01",
		Target:   config.SSHTarget{User: "ubuntu", Host: "203.0.113.10", Port: 22},
		Mesh:     "tailscale",
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("InitNode dry-run: %v", err)
	}
	if !strings.Contains(dryRes.ComposeYAML, "AUTH_DBNAME: postgres") ||
		!strings.Contains(dryRes.ComposeYAML, `"/opt/upnomad/volumes/postgres:/var/lib/postgresql/data"`) {
		t.Fatalf("expected PG 17 mount and AUTH_DBNAME in compose:\n%s", dryRes.ComposeYAML)
	}

	pg18Res, err := InitNode(context.Background(), &fakeRunner{}, InitNodeOptions{
		HostName:  "db-18",
		Target:    config.SSHTarget{User: "ubuntu", Host: "43.173.8.11", Port: 22},
		Mesh:      "none",
		PGVersion: "18",
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("InitNode PG 18 dry-run: %v", err)
	}
	if !strings.Contains(pg18Res.ComposeYAML, "postgres:18-alpine") ||
		!strings.Contains(pg18Res.ComposeYAML, `"/opt/upnomad/volumes/postgres:/var/lib/postgresql"`) ||
		strings.Contains(pg18Res.ComposeYAML, "/var/lib/postgresql/data") {
		t.Fatalf("expected postgres:18-alpine with PG 18 /var/lib/postgresql mount:\n%s", pg18Res.ComposeYAML)
	}

	runner := &fakeRunner{
		tailscaleIP: "100.66.174.44",
		existingEnv: "POSTGRES_USER=postgres\nPOSTGRES_PASSWORD=keep-me-pg\nPGBOUNCER_AUTH_PASSWORD=keep-me-pb\n",
	}
	res, err := InitNode(context.Background(), runner, InitNodeOptions{
		HostName:   "db-01",
		Target:     config.SSHTarget{User: "ubuntu", Host: "43.173.8.10", Port: 22},
		Mesh:       "tailscale",
		Env:        "staging",
		S3Endpoint: "http://100.66.174.99:3900",
		S3Bucket:   "db-backups",
	})
	if err != nil {
		t.Fatalf("InitNode: %v", err)
	}
	if res.BindIP != "100.66.174.44" {
		t.Fatalf("expected tailscale BindIP 100.66.174.44, got %q", res.BindIP)
	}
	if !strings.Contains(runner.uploads["/opt/upnomad/postgres/.env"], "POSTGRES_PASSWORD=keep-me-pg") {
		t.Fatalf("expected existing POSTGRES_PASSWORD to be preserved:\n%s", runner.uploads["/opt/upnomad/postgres/.env"])
	}
	if !strings.Contains(runner.uploads["/opt/upnomad/postgres/docker-compose.yml"], `"100.66.174.44:6432:5432"`) {
		t.Fatalf("expected tailscale pgbouncer bind:\n%s", runner.uploads["/opt/upnomad/postgres/docker-compose.yml"])
	}
	if !strings.Contains(runner.uploads["/opt/upnomad/postgres/bin/backup.sh"], "RCLONE_CONFIG_UPNOMADS3_ENDPOINT") {
		t.Fatalf("expected rclone env vars in backup.sh")
	}

	resolved, err := config.ResolveDbHost("", nil)
	if err != nil || resolved.Name != "db-01" || resolved.MeshIP != "100.66.174.44" {
		t.Fatalf("expected saved db host db-01, got %+v (%v)", resolved, err)
	}
}

func TestDatabaseOperations(t *testing.T) {
	host := &config.DbHostSpec{
		Name:          "db-01",
		SSH:           config.SSHTarget{User: "ubuntu", Host: "43.173.8.10", Port: 22},
		MeshIP:        "100.66.174.44",
		PGPort:        5432,
		PgBouncerPort: 6432,
	}
	runner := &fakeRunner{
		dbListOut:  "halalsyst_stg\thalalsyst_stg\t8512 kB\t2\n",
		backupOut:  "BACKUP_DIR=/opt/upnomad/postgres/backups/20261223-020000\nS3_TARGET=s3://backups/postgres/db-01/20261223-020000\n",
		backupsOut: "20261223-020000/halalsyst_stg.dump\t10240\n",
	}

	dbs, err := ListDatabases(context.Background(), runner)
	if err != nil || len(dbs) != 1 || dbs[0].Name != "halalsyst_stg" {
		t.Fatalf("unexpected ListDatabases: %+v (%v)", dbs, err)
	}

	created, err := CreateDatabase(context.Background(), runner, host, CreateDatabaseOptions{
		Name:       "halalsyst_stg",
		Extensions: []string{"pgvector"},
		Pooler:     true,
	})
	if err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	if created.Port != 6432 || !strings.Contains(created.DSN, "@100.66.174.44:6432/halalsyst_stg") {
		t.Fatalf("unexpected CreateDatabase result: %+v", created)
	}

	rotated, err := RotatePassword(context.Background(), runner, host, "halalsyst_stg", "", true)
	if err != nil || !strings.Contains(rotated, ":6432/halalsyst_stg") {
		t.Fatalf("unexpected RotatePassword: %q (%v)", rotated, err)
	}

	bak, err := RunBackup(context.Background(), runner, host, "halalsyst_stg", false)
	if err != nil || bak.BackupDir == "" || !strings.HasPrefix(bak.S3Target, "s3://") {
		t.Fatalf("unexpected RunBackup: %+v (%v)", bak, err)
	}

	baks, err := ListBackups(context.Background(), runner, host)
	if err != nil || len(baks) != 1 || baks[0].Bytes != 10240 {
		t.Fatalf("unexpected ListBackups: %+v (%v)", baks, err)
	}

	if _, err := RunRestore(context.Background(), runner, host, "halalsyst_stg", "20261223-020000/halalsyst_stg.dump", true, true); err != nil {
		t.Fatalf("RunRestore: %v", err)
	}
	if err := DropDatabase(context.Background(), runner, "halalsyst_stg", "", true, true); err != nil {
		t.Fatalf("DropDatabase: %v", err)
	}
}

func TestPostgresTLSComposeAndDSN(t *testing.T) {
	compose := RenderCompose(ComposeOptions{
		PostgresImage:  "postgres:17-alpine",
		PGMajor:        17,
		PgBouncerImage: DefaultPgBouncerImage,
		BindIP:         "100.107.61.39",
		PostgresPort:   5432,
		PgBouncerPort:  6432,
		DataDir:        "/opt/upnomad/volumes/postgres",
		BaseDir:        "/opt/upnomad/postgres",
		EnableTLS:      true,
	})
	for _, want := range []string{
		`./tls:/etc/postgresql/tls:ro`,
		`ssl=on`,
		`ssl_cert_file=/etc/postgresql/tls/server.crt`,
		`ssl_key_file=/etc/postgresql/tls/server.key`,
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("TLS compose missing %q:\n%s", want, compose)
		}
	}

	tlsDSN := BuildDSNWithTLS("app", "p@ss", "100.107.61.39", 5432, "appdb", true)
	if !strings.HasSuffix(tlsDSN, "?sslmode=require") {
		t.Fatalf("expected sslmode=require in TLS DSN, got %q", tlsDSN)
	}
}
