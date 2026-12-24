package cli

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/db"
	"github.com/updetalab/upnomad/internal/provisioner"
	"github.com/updetalab/upnomad/internal/sshx"
)

var (
	newDBRunner = func(target config.SSHTarget) sshx.Runner {
		return &sshx.CLI{Target: target}
	}
	newBWSClient = func() db.BWSClient {
		return db.CLIBWSClient{}
	}
)

func newDBCmd(rootOpts *rootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Provision and manage standalone PostgreSQL VPS hosts & databases",
	}
	cmd.AddCommand(
		newDBHostsCmd(),
		newDBUseCmd(),
		newDBRmCmd(),
		newDBInitNodeCmd(rootOpts),
		newDBLsCmd(rootOpts),
		newDBCreateCmd(rootOpts),
		newDBDropCmd(rootOpts),
		newDBDSNCmd(rootOpts),
		newDBPSQLCmd(rootOpts),
		newDBBackupCmd(rootOpts),
		newDBBackupsCmd(rootOpts),
		newDBRestoreCmd(rootOpts),
	)
	return cmd
}

func newDBHostsCmd() *cobra.Command {
	var jsonFlag bool
	cmd := &cobra.Command{
		Use:     "hosts",
		Aliases: []string{"nodes"},
		Short:   "List registered PostgreSQL hosts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := config.LoadDbStore()
			if err != nil {
				return err
			}
			names := make([]string, 0, len(st.Hosts))
			for k := range st.Hosts {
				names = append(names, k)
			}
			sort.Strings(names)

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"default": st.Default,
					"hosts":   st.Hosts,
				})
			}
			if len(names) == 0 {
				_, _ = fmt.Fprintln(out, "No PostgreSQL hosts registered yet. Run `un db init-node <user@host[:port]>`.")
				return nil
			}
			rows := make([][]string, 0, len(names))
			for _, name := range names {
				h := st.Hosts[name]
				rows = append(rows, []string{
					markIf(name == st.Default),
					name,
					valueOrDash(h.EffectiveDataHost()),
					fmt.Sprintf("%s:%d", h.SSH.Destination(), h.SSH.Port),
					fmt.Sprintf("%d/%d", h.EffectivePGPort(), h.EffectivePgBouncerPort()),
					valueOrDash(h.Env),
				})
			}
			printTable(out, []string{"DEF", "NAME", "DATA_HOST", "SSH", "PG/POOL", "ENV"}, rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use <name>",
		Short: "Set the default PostgreSQL host",
		Args:  requireExactArg("un db use db-stg"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			st, err := config.LoadDbStore()
			if err != nil {
				return err
			}
			if _, ok := st.Hosts[name]; !ok {
				return fmt.Errorf("DB host %q not found (list: un db hosts)", name)
			}
			st.Default = name
			if err := config.SaveDbStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Default DB host set to %q\n", name)
			return nil
		},
	}
}

func newDBRmCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a local PostgreSQL host registration (does not wipe remote VPS data)",
		Args:  requireExactArg("un db rm db-stg -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			st, err := config.LoadDbStore()
			if err != nil {
				return err
			}
			if _, ok := st.Hosts[name]; !ok {
				return fmt.Errorf("DB host %q not found", name)
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Remove local DB host registration %q?", name))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}
			delete(st.Hosts, name)
			if st.Default == name {
				st.Default = ""
			}
			if err := config.SaveDbStore(st); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Removed DB host registration %q\n", name)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newDBInitNodeCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		name          string
		sshPort       int
		keyPath       string
		mesh          string
		tailscaleKey  string
		bindIP        string
		env           string
		pgVersion     string
		pgImage       string
		pgPort        int
		pgBouncerPort int
		swapMB        int
		baseDir       string
		dataDir       string
		backupCron    string
		retentionDays int
		s3Endpoint    string
		s3Bucket      string
		s3AccessKey   string
		s3SecretKey   string
		s3Region      string
		fromBWS       bool
		bwsProjectID  string
		setDefault    bool
		enableTLS     bool
		copyID        bool
		dryRun        bool
		yes           bool
	)

	cmd := &cobra.Command{
		Use:     "init-node <user@host[:port]|machine_alias>",
		Aliases: []string{"bootstrap"},
		Short:   "Bootstrap an Ubuntu/Debian VPS as a dedicated Postgres + PgBouncer + backup host",
		Args:    requireExactArg("un db init-node ubuntu@203.0.113.12:22 -i ~/.ssh/id_ed25519 --name db-stg --default"),
		RunE: func(cmd *cobra.Command, args []string) error {
			activeCtx, _, _ := config.ResolveActiveContext(rootOpts.contextName)
			target, savedMachine, err := config.ResolveSSHTarget(args[0], sshPort, keyPath, activeCtx)
			if err != nil {
				return err
			}
			if strings.TrimSpace(name) == "" {
				if savedMachine != nil && savedMachine.Name != "" {
					name = savedMachine.Name
				} else {
					name = target.Host
				}
			}
			if strings.TrimSpace(tailscaleKey) == "" {
				tailscaleKey = strings.TrimSpace(os.Getenv("TS_AUTHKEY"))
			}
			if strings.TrimSpace(tailscaleKey) == "" && activeCtx != nil {
				tailscaleKey = strings.TrimSpace(activeCtx.TailscaleKey)
			}

			if fromBWS {
				pid, err := db.ResolveBWSProjectID(bwsProjectID)
				if err != nil {
					return err
				}
				secMap, err := newBWSClient().ListSecrets(cmd.Context(), pid)
				if err != nil {
					return err
				}
				if tailscaleKey == "" {
					tailscaleKey = secMap["TS_AUTHKEY"].Value
				}
				if s3Endpoint == "" {
					s3Endpoint = secMap["S3_ENDPOINT"].Value
				}
				if s3Bucket == "" {
					s3Bucket = secMap["S3_BUCKET"].Value
				}
				if s3AccessKey == "" {
					s3AccessKey = secMap["S3_ACCESS_KEY_ID"].Value
				}
				if s3SecretKey == "" {
					s3SecretKey = secMap["S3_SECRET_ACCESS_KEY"].Value
				}
			}

			if !dryRun && !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Bootstrap Postgres + PgBouncer on %s (%s:%d)?", name, target.Destination(), target.Port))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			if !dryRun {
				if cliRunner, ok := newDBRunner(target).(*sshx.CLI); ok {
					if err := cliRunner.EnsureAccess(cmd.Context(), copyID, func(msg string) (bool, error) {
						return confirmPrompt(cmd, msg)
					}); err != nil {
						return err
					}
				}
			}

			var prog *stepProgress
			var onStep func(int, int, string)
			if !dryRun {
				prog = newStepProgress(cmd.ErrOrStderr())
				onStep = prog.Step
			}

			res, err := db.InitNode(cmd.Context(), newDBRunner(target), db.InitNodeOptions{
				HostName:         name,
				Target:           target,
				Mesh:             mesh,
				TailscaleAuthKey: tailscaleKey,
				BindIP:           bindIP,
				Env:              env,
				PGVersion:        pgVersion,
				PGImage:          pgImage,
				PGPort:           pgPort,
				PgBouncerPort:    pgBouncerPort,
				SwapMB:           swapMB,
				BaseDir:          baseDir,
				DataDir:          dataDir,
				BackupCron:       backupCron,
				RetentionDays:    retentionDays,
				S3Endpoint:       s3Endpoint,
				S3Bucket:         s3Bucket,
				S3AccessKey:      s3AccessKey,
				S3SecretKey:      s3SecretKey,
				S3Region:         s3Region,
				SetDefault:       setDefault,
				EnableTLS:        enableTLS,
				DryRun:           dryRun,
				OnStep:           onStep,
			})
			if prog != nil {
				prog.Finish(err)
			}
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if dryRun {
				_, _ = fmt.Fprintf(out, "# Dry-run docker-compose.yml (host=%s, bind=%s)\n\n%s", res.HostName, res.BindIP, res.ComposeYAML)
				return nil
			}
			_, _ = fmt.Fprintf(out, "PostgreSQL node %q is ready!\n", res.HostName)
			_, _ = fmt.Fprintf(out, "  Bind IP   : %s\n", res.BindIP)
			_, _ = fmt.Fprintf(out, "  Postgres  : %d\n", res.PGPort)
			_, _ = fmt.Fprintf(out, "  PgBouncer : %d\n", res.PgBouncerPort)
			_, _ = fmt.Fprintf(out, "\nNext: un db create myapp_stg --pooler\n")
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Host alias stored in db_hosts.yaml (default: target hostname/IP)")
	cmd.Flags().IntVarP(&sshPort, "port", "p", 0, "SSH port (overrides port in target)")
	cmd.Flags().StringVarP(&keyPath, "key", "i", "", "SSH private key path")
	cmd.Flags().StringVar(&mesh, "mesh", "tailscale", "Mesh networking mode (`tailscale` | `none`)")
	cmd.Flags().StringVar(&tailscaleKey, "tailscale-key", "", "Tailscale auth key (or set env TS_AUTHKEY)")
	cmd.Flags().StringVar(&bindIP, "bind-ip", "", "Explicit data-plane bind IP override")
	cmd.Flags().StringVar(&env, "env", "", "Environment label (`staging` | `prod` | `shared`)")
	cmd.Flags().StringVar(&pgVersion, "pg-version", db.DefaultPGVersion, "PostgreSQL Docker image major version (e.g. 17, 18)")
	cmd.Flags().StringVar(&pgImage, "pg-image", "", "Override full PostgreSQL Docker image (e.g. pgvector/pgvector:pg18)")
	cmd.Flags().IntVar(&pgPort, "pg-port", config.DefaultPGPort, "Direct PostgreSQL port")
	cmd.Flags().IntVar(&pgBouncerPort, "pgbouncer-port", config.DefaultPgBouncerPort, "PgBouncer pooler port")
	cmd.Flags().IntVar(&swapMB, "swap", provisioner.DefaultSwapMB, "Swap size in MB (0 skips swap creation)")
	cmd.Flags().StringVar(&baseDir, "base-dir", config.DefaultDBBaseDir, "Remote base directory for compose and scripts")
	cmd.Flags().StringVar(&dataDir, "data-dir", config.DefaultDBDataDir, "Remote persistent Postgres data directory")
	cmd.Flags().StringVar(&backupCron, "backup-cron", db.DefaultBackupCron, "Daily backup cron expression")
	cmd.Flags().IntVar(&retentionDays, "retention-days", db.DefaultRetentionDays, "Local backup retention in days")
	cmd.Flags().StringVar(&s3Endpoint, "s3-endpoint", "", "S3/Garage/R2 endpoint for backup sync")
	cmd.Flags().StringVar(&s3Bucket, "s3-bucket", "", "S3/Garage/R2 bucket name")
	cmd.Flags().StringVar(&s3AccessKey, "s3-access-key", "", "S3 access key ID")
	cmd.Flags().StringVar(&s3SecretKey, "s3-secret-key", "", "S3 secret access key")
	cmd.Flags().StringVar(&s3Region, "s3-region", "us-east-1", "S3 region")
	cmd.Flags().BoolVar(&fromBWS, "from-bws", false, "Load TS_AUTHKEY and S3_* from Bitwarden Secrets (`bws`)")
	cmd.Flags().StringVar(&bwsProjectID, "bws-project-id", "", "BWS project UUID (default: env BWS_PROJECT_ID)")
	cmd.Flags().BoolVar(&setDefault, "default", false, "Set as default DB host")
	cmd.Flags().BoolVar(&enableTLS, "tls", false, "Generate TLS server cert and require SSL (`sslmode=require`) on Postgres :5432")
	cmd.Flags().BoolVar(&copyID, "copy-id", false, "Automatically copy matching .pub key via SSH password if needed")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print rendered docker-compose.yml without modifying the VPS")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func resolveDBHostFromCmd(rootOpts *rootOptions, hostFlag string) (*config.DbHostSpec, error) {
	activeCtx, _, err := config.ResolveActiveContext(rootOpts.contextName)
	if err != nil {
		return nil, err
	}
	return config.ResolveDbHost(hostFlag, activeCtx)
}

func newDBLsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag string
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "List databases on a PostgreSQL host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			var dbs []db.DatabaseInfo
			if err := runWithProgress(cmd, jsonFlag, fmt.Sprintf("Querying databases on %s", host.Name), func() error {
				var qErr error
				dbs, qErr = db.ListDatabases(cmd.Context(), newDBRunner(host.SSH))
				return qErr
			}); err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"host":      host.Name,
					"data_host": host.EffectiveDataHost(),
					"databases": dbs,
				})
			}
			_, _ = fmt.Fprintf(out, "Host: %s (%s)\n", host.Name, host.EffectiveDataHost())
			rows := make([][]string, 0, len(dbs))
			for _, d := range dbs {
				rows = append(rows, []string{d.Name, d.Owner, d.Size, fmt.Sprintf("%d", d.Connections)})
			}
			printTable(out, []string{"DATABASE", "OWNER", "SIZE", "CONNECTIONS"}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBCreateCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag     string
		userFlag     string
		passwordFlag string
		extensions   string
		pooler       bool
		ifNotExists  bool
		bwsKey       string
		bwsProjectID string
		jsonFlag     bool
	)
	cmd := &cobra.Command{
		Use:   "create <db_name>",
		Short: "Create a database and role (optionally saving the DSN to BWS)",
		Args:  requireExactArg("un db create myapp_stg --extensions pg_trgm,uuid-ossp"),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			exts, err := db.ParseExtensions(extensions)
			if err != nil {
				return err
			}
			var bwsPID string
			if strings.TrimSpace(bwsKey) != "" {
				bwsPID, err = db.ResolveBWSProjectID(bwsProjectID)
				if err != nil {
					return err
				}
			}

			var res *db.CreateDatabaseResult
			if err := runWithProgress(cmd, jsonFlag, fmt.Sprintf("Creating database %q on %s", args[0], host.Name), func() error {
				var cErr error
				res, cErr = db.CreateDatabase(cmd.Context(), newDBRunner(host.SSH), host, db.CreateDatabaseOptions{
					Name:        args[0],
					User:        userFlag,
					Password:    passwordFlag,
					Extensions:  exts,
					Pooler:      pooler,
					IfNotExists: ifNotExists,
				})
				return cErr
			}); err != nil {
				return err
			}

			bwsAction := ""
			if bwsKey != "" {
				bwsAction, err = newBWSClient().UpsertSecret(
					cmd.Context(),
					bwsPID,
					bwsKey,
					res.DSN,
					fmt.Sprintf("Managed by upnomad (%s/%s)", host.Name, res.Database),
				)
				if err != nil {
					return err
				}
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"host":       res.Host,
					"data_host":  res.DataHost,
					"database":   res.Database,
					"user":       res.User,
					"port":       res.Port,
					"dsn":        res.DSN,
					"dsn_direct": res.DSNDirect,
					"dsn_pooler": res.DSNPooler,
					"bws_key":    bwsKey,
					"bws_action": bwsAction,
				})
			}

			_, _ = fmt.Fprintf(out, "Database %q ready on %s (%s)\n", res.Database, res.Host, res.DataHost)
			_, _ = fmt.Fprintf(out, "  DSN (direct :%d)   : %s\n", host.EffectivePGPort(), res.DSNDirect)
			_, _ = fmt.Fprintf(out, "  DSN (pgbouncer :%d): %s\n", host.EffectivePgBouncerPort(), res.DSNPooler)
			if bwsKey != "" {
				_, _ = fmt.Fprintf(out, "Secret %q %s in BWS\n", bwsKey, bwsAction)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().StringVar(&userFlag, "user", "", "Database role/user (default: same as DB name)")
	cmd.Flags().StringVar(&passwordFlag, "password", "", "Explicit password (default: auto-generated)")
	cmd.Flags().StringVar(&extensions, "extensions", "", "Comma-separated Postgres extensions (built-in: pg_trgm,uuid-ossp,pgcrypto,citext,hstore; pgvector needs --pg-image)")
	cmd.Flags().BoolVar(&pooler, "pooler", false, "Use PgBouncer port (6432) for primary DSN")
	cmd.Flags().BoolVar(&ifNotExists, "if-not-exists", false, "Succeed idempotently if the database already exists")
	cmd.Flags().StringVar(&bwsKey, "bws-key", "", "Save/update DSN in Bitwarden Secrets under this key")
	cmd.Flags().StringVar(&bwsProjectID, "bws-project-id", "", "BWS project UUID (default: env BWS_PROJECT_ID)")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBDropCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag string
		userFlag string
		dropUser bool
		force    bool
		yes      bool
	)
	cmd := &cobra.Command{
		Use:   "drop <db_name>",
		Short: "Drop a PostgreSQL database",
		Args:  requireExactArg("un db drop myapp_stg --force --drop-user -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			dbName, err := db.ValidateIdent(args[0], "database name")
			if err != nil {
				return err
			}
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Permanently drop database %q on %s?", dbName, host.Name))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}
			if err := runWithProgress(cmd, false, fmt.Sprintf("Dropping database %q on %s", dbName, host.Name), func() error {
				return db.DropDatabase(cmd.Context(), newDBRunner(host.SSH), dbName, userFlag, force, dropUser)
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(mustOut(cmd), "Dropped database %q from %s\n", dbName, host.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().StringVar(&userFlag, "user", "", "Role name if different from DB name")
	cmd.Flags().BoolVar(&dropUser, "drop-user", false, "Also drop the owner role")
	cmd.Flags().BoolVar(&force, "force", false, "Terminate active sessions before dropping")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func newDBDSNCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag       string
		userFlag       string
		pooler         bool
		rotatePassword bool
		bwsKey         string
		bwsProjectID   string
		jsonFlag       bool
	)
	cmd := &cobra.Command{
		Use:   "dsn <db_name>",
		Short: "Print or rotate a database DSN",
		Args:  requireExactArg("un db dsn myapp_stg --pooler --rotate-password"),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			dbName, err := db.ValidateIdent(args[0], "database name")
			if err != nil {
				return err
			}
			userName := userFlag
			if strings.TrimSpace(userName) == "" {
				userName = dbName
			}
			userName, err = db.ValidateIdent(userName, "user name")
			if err != nil {
				return err
			}

			port := host.EffectivePGPort()
			if pooler {
				port = host.EffectivePgBouncerPort()
			}
			var dsn string
			var bwsAction string

			switch {
			case rotatePassword:
				var bwsPID string
				if bwsKey != "" {
					bwsPID, err = db.ResolveBWSProjectID(bwsProjectID)
					if err != nil {
						return err
					}
				}
				if err := runWithProgress(cmd, jsonFlag, fmt.Sprintf("Rotating password for %q on %s", userName, host.Name), func() error {
					var rErr error
					dsn, rErr = db.RotatePassword(cmd.Context(), newDBRunner(host.SSH), host, dbName, userName, pooler)
					return rErr
				}); err != nil {
					return err
				}
				if bwsKey != "" {
					bwsAction, err = newBWSClient().UpsertSecret(
						cmd.Context(),
						bwsPID,
						bwsKey,
						dsn,
						fmt.Sprintf("Rotated by upnomad (%s/%s)", host.Name, dbName),
					)
					if err != nil {
						return err
					}
				}
			case bwsKey != "":
				bwsPID, err := db.ResolveBWSProjectID(bwsProjectID)
				if err != nil {
					return err
				}
				secretsMap, err := newBWSClient().ListSecrets(cmd.Context(), bwsPID)
				if err != nil {
					return err
				}
				sec, ok := secretsMap[bwsKey]
				if !ok || sec.Value == "" {
					return fmt.Errorf("secret %q not found in BWS project %s", bwsKey, bwsPID)
				}
				dsn = sec.Value
				if pooler {
					dsn = db.ReplaceDSNPort(dsn, port)
				}
			default:
				sslMode := "disable"
				if host.TLS {
					sslMode = "require"
				}
				dsn = fmt.Sprintf("postgresql://%s:<PASSWORD>@%s:%d/%s?sslmode=%s", userName, host.EffectiveDataHost(), port, dbName, sslMode)
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"host":       host.Name,
					"database":   dbName,
					"user":       userName,
					"port":       port,
					"dsn":        dsn,
					"bws_key":    bwsKey,
					"bws_action": bwsAction,
				})
			}
			_, _ = fmt.Fprintln(out, dsn)
			if bwsAction != "" {
				_, _ = fmt.Fprintf(out, "Secret %q %s in BWS\n", bwsKey, bwsAction)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().StringVar(&userFlag, "user", "", "Role name (default: same as DB name)")
	cmd.Flags().BoolVar(&pooler, "pooler", false, "Use PgBouncer port (6432)")
	cmd.Flags().BoolVar(&rotatePassword, "rotate-password", false, "Generate a new password and update the role")
	cmd.Flags().StringVar(&bwsKey, "bws-key", "", "Read or update DSN in Bitwarden Secrets")
	cmd.Flags().StringVar(&bwsProjectID, "bws-project-id", "", "BWS project UUID (default: env BWS_PROJECT_ID)")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBPSQLCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag string
		sqlQuery string
	)
	cmd := &cobra.Command{
		Use:   "psql [db_name]",
		Short: "Open an interactive psql shell or run a one-shot SQL query",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			dbName := "postgres"
			if len(args) == 1 && strings.TrimSpace(args[0]) != "" && strings.TrimSpace(args[0]) != "postgres" {
				dbName, err = db.ValidateIdent(args[0], "database name")
				if err != nil {
					return err
				}
			}
			runner := newDBRunner(host.SSH)
			if strings.TrimSpace(sqlQuery) != "" {
				if !strings.HasSuffix(sqlQuery, "\n") {
					sqlQuery += "\n"
				}
				res, err := db.RunPSQL(cmd.Context(), runner, dbName, sqlQuery, false)
				if err != nil {
					return err
				}
				if res != "" {
					_, _ = fmt.Fprint(mustOut(cmd), res)
				}
				return nil
			}
			remoteCmd := fmt.Sprintf("sudo docker exec -it %s psql -U %s -d %q", db.PostgresContainer, db.PostgresAdminUser, dbName)
			return runner.Interactive(cmd.Context(), remoteCmd)
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().StringVarP(&sqlQuery, "sql", "q", "", "Execute SQL query non-interactively")
	return cmd
}

func newDBBackupCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag  string
		localOnly bool
		jsonFlag  bool
	)
	cmd := &cobra.Command{
		Use:   "backup [db_name]",
		Short: "Run a manual PostgreSQL backup (+ S3/Garage sync if configured)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			targetDB := ""
			if len(args) == 1 {
				targetDB = args[0]
			}
			var res *db.BackupResult
			if err := runWithProgress(cmd, jsonFlag, fmt.Sprintf("Running backup on %s", host.Name), func() error {
				var bErr error
				res, bErr = db.RunBackup(cmd.Context(), newDBRunner(host.SSH), host, targetDB, localOnly)
				return bErr
			}); err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, res)
			}
			_, _ = fmt.Fprint(out, res.Output)
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "Keep backup locally without uploading to S3")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBBackupsCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag string
		jsonFlag bool
	)
	cmd := &cobra.Command{
		Use:   "backups",
		Short: "List local backup files on a PostgreSQL host",
		RunE: func(cmd *cobra.Command, _ []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			var entries []db.BackupEntry
			if err := runWithProgress(cmd, jsonFlag, fmt.Sprintf("Listing backups on %s", host.Name), func() error {
				var lErr error
				entries, lErr = db.ListBackups(cmd.Context(), newDBRunner(host.SSH), host)
				return lErr
			}); err != nil {
				return err
			}
			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, map[string]any{
					"host":    host.Name,
					"backups": entries,
				})
			}
			if len(entries) == 0 {
				_, _ = fmt.Fprintf(out, "No local backups found on %s.\n", host.Name)
				return nil
			}
			rows := make([][]string, 0, len(entries))
			for _, e := range entries {
				rows = append(rows, []string{e.Path, fmt.Sprintf("%.1f KB", float64(e.Bytes)/1024.0)})
			}
			printTable(out, []string{"BACKUP_FILE", "SIZE"}, rows)
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newDBRestoreCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		hostFlag string
		createDB bool
		clean    bool
		yes      bool
	)
	cmd := &cobra.Command{
		Use:   "restore <db_name> <backup_file_or_s3_path>",
		Short: "Restore a PostgreSQL database from a local dump or s3://... path",
		Args:  requireExactArgs(2, "un db restore myapp_stg 20261223-020000/myapp_stg.dump --create --clean -y"),
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := resolveDBHostFromCmd(rootOpts, hostFlag)
			if err != nil {
				return err
			}
			dbName, err := db.ValidateIdent(args[0], "database name")
			if err != nil {
				return err
			}
			source := args[1]
			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Restore database %q on %s from %q?", dbName, host.Name, source))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}
			var outStr string
			if err := runWithProgress(cmd, false, fmt.Sprintf("Restoring %q on %s", dbName, host.Name), func() error {
				var rErr error
				outStr, rErr = db.RunRestore(cmd.Context(), newDBRunner(host.SSH), host, dbName, source, createDB, clean)
				return rErr
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprint(mustOut(cmd), outStr)
			return nil
		},
	}
	cmd.Flags().StringVar(&hostFlag, "host", "", "Target DB host name")
	cmd.Flags().BoolVar(&createDB, "create", false, "Create target database if missing")
	cmd.Flags().BoolVar(&clean, "clean", false, "Drop existing objects before restoring")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip interactive confirmation")
	return cmd
}

func confirmPrompt(cmd *cobra.Command, message string) (bool, error) {
	fi, err := os.Stdin.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		return false, fmt.Errorf("non-interactive mode requires `-y` / `--yes` or `--dry-run`")
	}
	_, _ = fmt.Fprintf(mustOut(cmd), "%s [y/N] ", message)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && len(line) == 0 {
		return false, nil
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}
