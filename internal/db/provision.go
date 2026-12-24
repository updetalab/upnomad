package db

import (
	"context"
	"fmt"
	"net"
	"path"
	"regexp"
	"strings"

	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/pki"
	"github.com/updetalab/upnomad/internal/provisioner"
	"github.com/updetalab/upnomad/internal/sshx"
)

const (
	DefaultPGVersion      = "17"
	DefaultPgBouncerImage = "edoburu/pgbouncer:latest"
	DefaultBackupCron     = "0 2 * * *"
	DefaultRetentionDays  = 7
)

// InitNodeOptions configures `un db init-node`.
type InitNodeOptions struct {
	HostName         string
	Target           config.SSHTarget
	Mesh             string // "tailscale" | "none"
	TailscaleAuthKey string
	BindIP           string
	Env              string
	PGVersion        string
	PGImage          string
	PGPort           int
	PgBouncerPort    int
	SwapMB           int
	BaseDir          string
	DataDir          string
	BackupCron       string
	RetentionDays    int
	S3Endpoint       string
	S3Bucket         string
	S3AccessKey      string
	S3SecretKey      string
	S3Region         string
	S3Prefix         string
	SetDefault       bool
	EnableTLS        bool
	DryRun           bool
	OnStep           func(step, total int, label string)
}

func reportStep(cb func(step, total int, label string), step, total int, label string) {
	if cb != nil {
		cb(step, total, label)
	}
}

// InitNodeResult summarizes a provisioned dedicated PostgreSQL VPS.
type InitNodeResult struct {
	HostName      string
	BindIP        string
	PGPort        int
	PgBouncerPort int
	BaseDir       string
	ComposeYAML   string
}

var (
	pgPassLineRe        = regexp.MustCompile(`(?m)^POSTGRES_PASSWORD=(.+)$`)
	pgBouncerPassLineRe = regexp.MustCompile(`(?m)^PGBOUNCER_AUTH_PASSWORD=(.+)$`)
)

// InitNode bootstraps an Ubuntu/Debian VPS as a standalone PostgreSQL + PgBouncer + backup host.
func InitNode(ctx context.Context, runner sshx.Runner, opts InitNodeOptions) (*InitNodeResult, error) {
	if strings.TrimSpace(opts.HostName) == "" {
		opts.HostName = opts.Target.Host
	}
	if opts.Mesh == "" {
		opts.Mesh = "tailscale"
	}
	if opts.Mesh != "tailscale" && opts.Mesh != "none" {
		return nil, fmt.Errorf("invalid --mesh %q (supported: tailscale, none)", opts.Mesh)
	}
	if opts.PGVersion == "" {
		opts.PGVersion = DefaultPGVersion
	}
	if opts.PGPort <= 0 {
		opts.PGPort = config.DefaultPGPort
	}
	if opts.PgBouncerPort <= 0 {
		opts.PgBouncerPort = config.DefaultPgBouncerPort
	}
	if opts.BaseDir == "" {
		opts.BaseDir = config.DefaultDBBaseDir
	}
	if opts.DataDir == "" {
		opts.DataDir = config.DefaultDBDataDir
	}
	if opts.BackupCron == "" {
		opts.BackupCron = DefaultBackupCron
	}
	if opts.RetentionDays <= 0 {
		opts.RetentionDays = DefaultRetentionDays
	}
	if opts.S3Prefix == "" {
		opts.S3Prefix = "postgres/" + opts.HostName
	}

	pgImage := strings.TrimSpace(opts.PGImage)
	if pgImage == "" {
		pgImage = fmt.Sprintf("postgres:%s-alpine", opts.PGVersion)
	}
	pgMajor := parsePGMajor(pgImage)
	if pgMajor == 0 {
		pgMajor = parsePGMajor(opts.PGVersion)
	}
	bindIP := strings.TrimSpace(opts.BindIP)
	if bindIP == "" && opts.DryRun {
		if opts.Mesh == "tailscale" {
			bindIP = "<tailscale-ip>"
		} else {
			bindIP = opts.Target.Host
		}
	}

	if opts.DryRun {
		compose := RenderCompose(ComposeOptions{
			PostgresImage:         pgImage,
			PGMajor:               pgMajor,
			PgBouncerImage:        DefaultPgBouncerImage,
			BindIP:                bindIP,
			PostgresPort:          opts.PGPort,
			PgBouncerPort:         opts.PgBouncerPort,
			DataDir:               opts.DataDir,
			BaseDir:               opts.BaseDir,
			PgBouncerAuthPassword: "<generated>",
			EnableTLS:             opts.EnableTLS,
		})
		return &InitNodeResult{
			HostName:      opts.HostName,
			BindIP:        bindIP,
			PGPort:        opts.PGPort,
			PgBouncerPort: opts.PgBouncerPort,
			BaseDir:       opts.BaseDir,
			ComposeYAML:   compose,
		}, nil
	}

	const totalSteps = 5
	reportStep(opts.OnStep, 1, totalSteps, "Preparing base OS, swap & Docker")
	if _, err := runner.Run(ctx, provisioner.BaseSystemScript(opts.SwapMB)); err != nil {
		return nil, fmt.Errorf("base OS setup: %w", err)
	}
	if _, err := runner.Run(ctx, provisioner.DockerInstallScript(true)); err != nil {
		return nil, fmt.Errorf("docker install: %w", err)
	}

	if opts.Mesh == "tailscale" && bindIP == "" {
		reportStep(opts.OnStep, 2, totalSteps, "Setting up Tailscale mesh")
		existingIP, _ := runner.Run(ctx, "tailscale ip -4 2>/dev/null | head -n1 || true")
		existingIP = strings.TrimSpace(existingIP)
		if strings.HasPrefix(existingIP, "100.") {
			bindIP = existingIP
		} else {
			if strings.TrimSpace(opts.TailscaleAuthKey) == "" {
				return nil, fmt.Errorf(
					"tailscale is not active on %s; generate a reusable pre-authorized key at https://login.tailscale.com/admin/settings/keys and pass `--tailscale-key tskey-auth-...` (or `export TS_AUTHKEY=...`, or `--mesh none`)",
					opts.Target.Host,
				)
			}
			tsOut, err := runner.Run(ctx, provisioner.TailscaleSetupScript(opts.HostName, opts.TailscaleAuthKey))
			if err != nil {
				return nil, fmt.Errorf("tailscale setup: %w", err)
			}
			bindIP = lastNonEmptyLine(tsOut)
		}
	}
	if bindIP == "" {
		bindIP = opts.Target.Host
	}

	reportStep(opts.OnStep, 3, totalSteps, "Installing rclone/psql & creating directories")
	prepScript := fmt.Sprintf(`set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
if ! command -v rclone >/dev/null 2>&1 || ! command -v psql >/dev/null 2>&1; then
  sudo apt-get update -qq
  sudo apt-get install -y -qq rclone postgresql-client
fi
sudo install -d -m 755 %q %q %q
sudo install -d -m 700 %q %q
`,
		opts.BaseDir,
		path.Join(opts.BaseDir, "bin"),
		path.Join(opts.BaseDir, "init"),
		path.Join(opts.BaseDir, "backups"),
		opts.DataDir,
	)
	if _, err := runner.Run(ctx, prepScript); err != nil {
		return nil, fmt.Errorf("prepare postgres host packages/dirs: %w", err)
	}

	reportStep(opts.OnStep, 4, totalSteps, "Uploading compose config & backup scripts")
	envPath := path.Join(opts.BaseDir, ".env")
	existingEnv, _ := runner.Run(ctx, fmt.Sprintf("sudo cat %q 2>/dev/null || true", envPath))
	pgPass := extractEnvMatch(pgPassLineRe, existingEnv)
	if pgPass == "" {
		var err error
		pgPass, err = RandomPassword(21)
		if err != nil {
			return nil, err
		}
	}
	pgBouncerPass := extractEnvMatch(pgBouncerPassLineRe, existingEnv)
	if pgBouncerPass == "" {
		var err error
		pgBouncerPass, err = RandomPassword(21)
		if err != nil {
			return nil, err
		}
	}

	envContent := fmt.Sprintf("POSTGRES_USER=%s\nPOSTGRES_PASSWORD=%s\nPOSTGRES_DB=postgres\nPGBOUNCER_AUTH_PASSWORD=%s\n",
		PostgresAdminUser, pgPass, pgBouncerPass)
	if err := runner.Upload(ctx, envPath, "600", []byte(envContent)); err != nil {
		return nil, err
	}

	backupEnvContent := fmt.Sprintf(
		"S3_ENDPOINT=%s\nS3_BUCKET=%s\nAWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\nAWS_DEFAULT_REGION=%s\nS3_PREFIX=%s\n",
		opts.S3Endpoint,
		opts.S3Bucket,
		opts.S3AccessKey,
		opts.S3SecretKey,
		defaultIfEmpty(opts.S3Region, "us-east-1"),
		opts.S3Prefix,
	)
	if err := runner.Upload(ctx, path.Join(opts.BaseDir, ".backup.env"), "600", []byte(backupEnvContent)); err != nil {
		return nil, err
	}

	authSQL := RenderPgBouncerAuthSQL(pgBouncerPass)
	if err := runner.Upload(ctx, path.Join(opts.BaseDir, "init", "01-pgbouncer-auth.sql"), "600", []byte(authSQL)); err != nil {
		return nil, err
	}

	compose := RenderCompose(ComposeOptions{
		PostgresImage:         pgImage,
		PGMajor:               pgMajor,
		PgBouncerImage:        DefaultPgBouncerImage,
		BindIP:                bindIP,
		PostgresPort:          opts.PGPort,
		PgBouncerPort:         opts.PgBouncerPort,
		DataDir:               opts.DataDir,
		BaseDir:               opts.BaseDir,
		PgBouncerAuthPassword: pgBouncerPass,
		EnableTLS:             opts.EnableTLS,
	})
	if opts.EnableTLS {
		caPEM, caKey, err := pki.GenerateCA("upnomad-db-ca", 3650)
		if err != nil {
			return nil, fmt.Errorf("generate postgres TLS CA: %w", err)
		}
		var ips []net.IP
		for _, cand := range []string{"127.0.0.1", bindIP, opts.Target.Host} {
			if parsed := net.ParseIP(cand); parsed != nil {
				ips = append(ips, parsed)
			}
		}
		certPEM, keyPEM, err := pki.IssueLeaf(caPEM, caKey, pki.LeafSpec{
			CommonName:  opts.HostName,
			DNSNames:    []string{opts.HostName, "postgres", "localhost"},
			IPAddresses: ips,
		})
		if err != nil {
			return nil, fmt.Errorf("issue postgres TLS cert: %w", err)
		}
		tlsDir := path.Join(opts.BaseDir, "tls")
		if err := runner.Upload(ctx, path.Join(tlsDir, "server.crt"), "644", certPEM); err != nil {
			return nil, err
		}
		if err := runner.Upload(ctx, path.Join(tlsDir, "server.key"), "600", keyPEM); err != nil {
			return nil, err
		}
		_, _ = runner.Run(ctx, fmt.Sprintf("PG_UID=$(docker run --rm --entrypoint id %q -u postgres 2>/dev/null || echo 70); sudo chown \"${PG_UID}:${PG_UID}\" %q && sudo chmod 600 %q", pgImage, path.Join(tlsDir, "server.key"), path.Join(tlsDir, "server.key")))
	}
	if err := runner.Upload(ctx, path.Join(opts.BaseDir, "docker-compose.yml"), "644", []byte(compose)); err != nil {
		return nil, err
	}

	if err := runner.Upload(ctx, path.Join(opts.BaseDir, "bin", "backup.sh"), "755", []byte(RenderBackupScript(opts.BaseDir, opts.RetentionDays))); err != nil {
		return nil, err
	}
	if err := runner.Upload(ctx, path.Join(opts.BaseDir, "bin", "restore.sh"), "755", []byte(RenderRestoreScript(opts.BaseDir))); err != nil {
		return nil, err
	}

	cronContent := fmt.Sprintf(
		"SHELL=/bin/bash\nPATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n%s root %s >> /var/log/upnomad-pg-backup.log 2>&1\n",
		opts.BackupCron,
		path.Join(opts.BaseDir, "bin", "backup.sh"),
	)
	if err := runner.Upload(ctx, "/etc/cron.d/upnomad-postgres-backup", "644", []byte(cronContent)); err != nil {
		return nil, err
	}

	ufwSnippet := ""
	if opts.Mesh == "tailscale" {
		ufwSnippet = fmt.Sprintf(`if command -v ufw >/dev/null 2>&1 && sudo ufw status | grep -q "Status: active"; then
  sudo ufw allow in on tailscale0 to any port %d proto tcp >/dev/null 2>&1 || true
  sudo ufw allow in on tailscale0 to any port %d proto tcp >/dev/null 2>&1 || true
fi`, opts.PGPort, opts.PgBouncerPort)
	}

	reportStep(opts.OnStep, 5, totalSteps, "Starting Postgres + PgBouncer stack")
	startScript := fmt.Sprintf(`set -euo pipefail
%s
cd %q
sudo docker compose up -d --wait postgres
sudo cat %q | sudo docker exec -i %s psql -U %s -d postgres -v ON_ERROR_STOP=1
sudo docker compose up -d --wait
`,
		ufwSnippet,
		opts.BaseDir,
		path.Join(opts.BaseDir, "init", "01-pgbouncer-auth.sql"),
		PostgresContainer,
		PostgresAdminUser,
	)
	if _, err := runner.Run(ctx, startScript); err != nil {
		return nil, fmt.Errorf("start postgres stack: %w", err)
	}

	st, err := config.LoadDbStore()
	if err != nil {
		return nil, err
	}
	st.Hosts[opts.HostName] = &config.DbHostSpec{
		Name:          opts.HostName,
		SSH:           opts.Target,
		Mesh:          opts.Mesh,
		MeshIP:        bindIP,
		PGPort:        opts.PGPort,
		PgBouncerPort: opts.PgBouncerPort,
		Env:           opts.Env,
		BaseDir:       opts.BaseDir,
		DataDir:       opts.DataDir,
		TLS:           opts.EnableTLS,
	}
	if opts.SetDefault || st.Default == "" {
		st.Default = opts.HostName
	}
	if err := config.SaveDbStore(st); err != nil {
		return nil, err
	}
	vmName := opts.HostName
	dbRoles := []string{"db"}
	var ctxName, nodeName, regionVal string
	envVal := opts.Env
	if existingStore, lErr := config.LoadVMStore(); lErr == nil {
		ex := existingStore.FindBySSHEndpoint(opts.Target.Host, opts.Target.Port, bindIP)
		if ex == nil {
			ex = existingStore.VMs[opts.HostName]
		}
		if ex != nil {
			vmName = ex.Name
			dbRoles = append(dbRoles, ex.Roles...)
			ctxName = ex.Context
			nodeName = ex.NodeName
			regionVal = ex.Region
			if envVal == "" {
				envVal = ex.Env
			}
		}
	}
	_ = config.UpsertVM(&config.VMSpec{
		Name:     vmName,
		SSH:      opts.Target,
		Roles:    dbRoles,
		NodeName: nodeName,
		Context:  ctxName,
		Env:      envVal,
		Region:   regionVal,
		MeshIP:   bindIP,
	})

	return &InitNodeResult{
		HostName:      opts.HostName,
		BindIP:        bindIP,
		PGPort:        opts.PGPort,
		PgBouncerPort: opts.PgBouncerPort,
		BaseDir:       opts.BaseDir,
		ComposeYAML:   compose,
	}, nil
}

func extractEnvMatch(re *regexp.Regexp, content string) string {
	m := re.FindStringSubmatch(content)
	if len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func defaultIfEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
