package db

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/sshx"
)

// DatabaseInfo describes a user database returned by `un db ls`.
type DatabaseInfo struct {
	Name        string `json:"database"`
	Owner       string `json:"owner"`
	Size        string `json:"size"`
	Connections int    `json:"connections"`
}

// BackupEntry describes a local backup file returned by `un db backups`.
type BackupEntry struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// BackupResult summarizes a manual `un db backup` run.
type BackupResult struct {
	Host      string `json:"host"`
	Database  string `json:"database"`
	BackupDir string `json:"backup_dir"`
	S3Target  string `json:"s3_target"`
	Output    string `json:"output"`
}

// CreateDatabaseOptions configures `un db create`.
type CreateDatabaseOptions struct {
	Name        string
	User        string
	Password    string
	Extensions  []string
	Pooler      bool
	IfNotExists bool
}

// CreateDatabaseResult contains the newly created database details and connection strings.
type CreateDatabaseResult struct {
	Host      string `json:"host"`
	DataHost  string `json:"data_host"`
	Database  string `json:"database"`
	User      string `json:"user"`
	Port      int    `json:"port"`
	DSN       string `json:"dsn"`
	DSNDirect string `json:"dsn_direct"`
	DSNPooler string `json:"dsn_pooler"`
}

// BWSClient abstracts optional Bitwarden Secrets Manager (`bws`) CLI integration.
type BWSClient interface {
	ListSecrets(ctx context.Context, projectID string) (map[string]BWSSecret, error)
	UpsertSecret(ctx context.Context, projectID, key, value, note string) (string, error)
}

// BWSSecret represents a single secret entry from `bws secret list`.
type BWSSecret struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

// CLIBWSClient invokes the local `bws` binary when optional BWS integration is requested.
type CLIBWSClient struct{}

// ResolveBWSProjectID resolves the BWS project ID and verifies BWS_ACCESS_TOKEN + binary.
func ResolveBWSProjectID(explicit string) (string, error) {
	pid := strings.TrimSpace(explicit)
	if pid == "" {
		pid = strings.TrimSpace(os.Getenv("BWS_PROJECT_ID"))
	}
	if pid == "" {
		return "", fmt.Errorf("--bws-project-id or BWS_PROJECT_ID env var is required for BWS integration")
	}
	if strings.TrimSpace(os.Getenv("BWS_ACCESS_TOKEN")) == "" {
		return "", fmt.Errorf("BWS_ACCESS_TOKEN env var is required for BWS integration")
	}
	if _, err := exec.LookPath("bws"); err != nil {
		return "", fmt.Errorf("bws binary not found in PATH (https://bitwarden.com/help/secrets-manager-cli/)")
	}
	return pid, nil
}

// ListSecrets returns all secrets in a BWS project keyed by secret key.
func (CLIBWSClient) ListSecrets(ctx context.Context, projectID string) (map[string]BWSSecret, error) {
	cmd := exec.CommandContext(ctx, "bws", "secret", "list", projectID, "--output", "json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("bws secret list failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var items []BWSSecret
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parse bws output: %w", err)
	}
	res := make(map[string]BWSSecret, len(items))
	for _, it := range items {
		if it.Key != "" {
			res[it.Key] = it
		}
	}
	return res, nil
}

// UpsertSecret creates or updates a secret in BWS, returning "created" or "updated".
func (c CLIBWSClient) UpsertSecret(ctx context.Context, projectID, key, value, note string) (string, error) {
	existing, err := c.ListSecrets(ctx, projectID)
	if err != nil {
		return "", err
	}
	if prev, ok := existing[key]; ok {
		args := []string{"secret", "edit", "--value", value}
		if note != "" {
			args = append(args, "--note", note)
		}
		args = append(args, prev.ID, "--output", "json")
		out, err := exec.CommandContext(ctx, "bws", args...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("bws secret edit %q failed: %w (%s)", key, err, strings.TrimSpace(string(out)))
		}
		return "updated", nil
	}
	args := []string{"secret", "create", key, value, projectID, "--output", "json"}
	if note != "" {
		args = append(args, "--note", note)
	}
	out, err := exec.CommandContext(ctx, "bws", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("bws secret create %q failed: %w (%s)", key, err, strings.TrimSpace(string(out)))
	}
	return "created", nil
}

// RunPSQL executes a SQL script via stdin inside the remote Postgres container.
func RunPSQL(ctx context.Context, runner sshx.Runner, dbName, sql string, tuplesOnly bool) (string, error) {
	if dbName == "" {
		dbName = "postgres"
	}
	flags := ""
	if tuplesOnly {
		flags = " -AtF '\t'"
	}
	cmd := fmt.Sprintf("sudo docker exec -i %s psql -U %s -d %q -v ON_ERROR_STOP=1%s",
		PostgresContainer, PostgresAdminUser, dbName, flags)
	return runner.RunCmd(ctx, cmd, sql)
}

// ListDatabases queries non-template user databases on the target Postgres host.
func ListDatabases(ctx context.Context, runner sshx.Runner) ([]DatabaseInfo, error) {
	sql := `SELECT d.datname, pg_get_userbyid(d.datdba),
pg_size_pretty(pg_database_size(d.datname)),
COALESCE(s.numbackends, 0)
FROM pg_database d
LEFT JOIN pg_stat_database s ON s.datid = d.oid
WHERE d.datistemplate = false AND d.datname <> 'postgres'
ORDER BY d.datname;
`
	out, err := RunPSQL(ctx, runner, "postgres", sql, true)
	if err != nil {
		return nil, err
	}
	var res []DatabaseInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 4 {
			continue
		}
		conns, _ := strconv.Atoi(strings.TrimSpace(parts[3]))
		res = append(res, DatabaseInfo{
			Name:        parts[0],
			Owner:       parts[1],
			Size:        parts[2],
			Connections: conns,
		})
	}
	return res, nil
}

// CreateDatabase provisions a database, owner role, schema permissions, and extensions.
func CreateDatabase(ctx context.Context, runner sshx.Runner, host *config.DbHostSpec, opts CreateDatabaseOptions) (*CreateDatabaseResult, error) {
	dbName, err := ValidateIdent(opts.Name, "database name")
	if err != nil {
		return nil, err
	}
	userName := opts.User
	if strings.TrimSpace(userName) == "" {
		userName = dbName
	}
	userName, err = ValidateIdent(userName, "user name")
	if err != nil {
		return nil, err
	}
	password := opts.Password
	if password == "" {
		password, err = RandomPassword(18)
		if err != nil {
			return nil, err
		}
	}

	sql, err := BuildCreateDBSQL(dbName, userName, password, opts.Extensions, opts.IfNotExists)
	if err != nil {
		return nil, err
	}
	if _, err := RunPSQL(ctx, runner, "postgres", sql, false); err != nil {
		return nil, err
	}

	dataHost := host.EffectiveDataHost()
	pgPort := host.EffectivePGPort()
	poolPort := host.EffectivePgBouncerPort()
	dsnDirect := BuildDSNWithTLS(userName, password, dataHost, pgPort, dbName, host != nil && host.TLS)
	dsnPooler := BuildDSNWithTLS(userName, password, dataHost, poolPort, dbName, host != nil && host.TLS)
	chosenPort := pgPort
	chosenDSN := dsnDirect
	if opts.Pooler {
		chosenPort = poolPort
		chosenDSN = dsnPooler
	}

	return &CreateDatabaseResult{
		Host:      host.Name,
		DataHost:  dataHost,
		Database:  dbName,
		User:      userName,
		Port:      chosenPort,
		DSN:       chosenDSN,
		DSNDirect: dsnDirect,
		DSNPooler: dsnPooler,
	}, nil
}

// DropDatabase drops a PostgreSQL database and optionally its owner role.
func DropDatabase(ctx context.Context, runner sshx.Runner, dbName, user string, force, dropUser bool) error {
	sql, err := BuildDropDBSQL(dbName, user, force, dropUser)
	if err != nil {
		return err
	}
	_, err = RunPSQL(ctx, runner, "postgres", sql, false)
	return err
}

// RotatePassword generates a new random password for the role and returns the updated DSN.
func RotatePassword(ctx context.Context, runner sshx.Runner, host *config.DbHostSpec, dbName, user string, pooler bool) (string, error) {
	validDB, err := ValidateIdent(dbName, "database name")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(user) == "" {
		user = validDB
	}
	validUser, err := ValidateIdent(user, "user name")
	if err != nil {
		return "", err
	}
	password, err := RandomPassword(18)
	if err != nil {
		return "", err
	}
	sql, err := BuildRotatePasswordSQL(validUser, password)
	if err != nil {
		return "", err
	}
	if _, err := RunPSQL(ctx, runner, "postgres", sql, false); err != nil {
		return "", err
	}
	port := host.EffectivePGPort()
	if pooler {
		port = host.EffectivePgBouncerPort()
	}
	return BuildDSNWithTLS(validUser, password, host.EffectiveDataHost(), port, validDB, host != nil && host.TLS), nil
}

// RunBackup invokes backup.sh on the DB host.
func RunBackup(ctx context.Context, runner sshx.Runner, host *config.DbHostSpec, dbName string, localOnly bool) (*BackupResult, error) {
	targetDB := ""
	if strings.TrimSpace(dbName) != "" {
		var err error
		targetDB, err = ValidateIdent(dbName, "database name")
		if err != nil {
			return nil, err
		}
	}
	envPrefix := ""
	if localOnly {
		envPrefix = "LOCAL_ONLY=1 "
	}
	scriptPath := path.Join(host.EffectiveBaseDir(), "bin", "backup.sh")
	cmd := fmt.Sprintf("sudo %s%s %s", envPrefix, scriptPath, targetDB)
	out, err := runner.RunCmd(ctx, strings.TrimSpace(cmd), "")
	if err != nil {
		return nil, err
	}
	res := &BackupResult{
		Host:     host.Name,
		Database: defaultIfEmpty(targetDB, "all"),
		Output:   out,
	}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			switch strings.TrimSpace(k) {
			case "BACKUP_DIR":
				res.BackupDir = strings.TrimSpace(v)
			case "S3_TARGET":
				res.S3Target = strings.TrimSpace(v)
			}
		}
	}
	return res, nil
}

// ListBackups lists local dump files stored on the DB host.
func ListBackups(ctx context.Context, runner sshx.Runner, host *config.DbHostSpec) ([]BackupEntry, error) {
	backupDir := path.Join(host.EffectiveBaseDir(), "backups")
	cmd := fmt.Sprintf(
		"sudo find %q -maxdepth 2 -type f \\( -name '*.dump' -o -name 'globals.sql' \\) -printf '%%P\\t%%s\\n' 2>/dev/null | sort -r",
		backupDir,
	)
	out, err := runner.RunCmd(ctx, cmd, "")
	if err != nil {
		return nil, err
	}
	var entries []BackupEntry
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		rel, sizeStr, _ := strings.Cut(line, "\t")
		sz, _ := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64)
		entries = append(entries, BackupEntry{Path: rel, Bytes: sz})
	}
	return entries, nil
}

// RunRestore executes restore.sh on the DB host.
func RunRestore(ctx context.Context, runner sshx.Runner, host *config.DbHostSpec, dbName, source string, createDB, clean bool) (string, error) {
	validDB, err := ValidateIdent(dbName, "database name")
	if err != nil {
		return "", err
	}
	scriptPath := path.Join(host.EffectiveBaseDir(), "bin", "restore.sh")
	args := []string{"sudo", scriptPath, fmt.Sprintf("%q", validDB), fmt.Sprintf("%q", source)}
	if createDB {
		args = append(args, "--create")
	}
	if clean {
		args = append(args, "--clean")
	}
	return runner.RunCmd(ctx, strings.Join(args, " "), "")
}
