package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/nomad/api"
	"github.com/spf13/cobra"
	"github.com/updetalab/upnomad/internal/backup"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/nomad"
	"github.com/updetalab/upnomad/internal/tunnel"
)

func newDoctorCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		certWarnDays int
		jsonFlag     bool
	)
	cmd := &cobra.Command{
		Use:     "doctor",
		Short:   "Audit mTLS certs, server quorum, node resource headroom, and ingress health",
		Example: `  un doctor`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, ctxName, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			pkiDir := ""
			if spec != nil && spec.ClusterDir != "" {
				pkiDir = filepath.Join(spec.ClusterDir, "pki")
			}
			report, err := nomad.RunDoctorChecks(client, ctxName, pkiDir, certWarnDays)
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if jsonFlag {
				if pErr := printJSON(out, report); pErr != nil {
					return pErr
				}
				if !report.Healthy {
					return fmt.Errorf("doctor detected %d issue(s)", len(report.Errors))
				}
				return nil
			}

			_, _ = fmt.Fprintf(out, "UpNomad Doctor Report (context=%s)\n\n", valueOrDash(report.Context))

			if report.Quorum != nil {
				_, _ = fmt.Fprintf(out, "Quorum: [%s] %s\n", strings.ToUpper(report.Quorum.Status), report.Quorum.Detail)
			}

			if len(report.Certs) > 0 {
				_, _ = fmt.Fprintln(out, "\nmTLS Certificates:")
				rows := make([][]string, 0, len(report.Certs))
				for _, c := range report.Certs {
					rows = append(rows, []string{strings.ToUpper(c.Status), c.Name, valueOrDash(c.Subject), c.Detail})
				}
				printTable(out, []string{"STATUS", "CERT", "SUBJECT", "DETAIL"}, rows)
			}

			_, _ = fmt.Fprintln(out, "\nNodes:")
			if len(report.Nodes) == 0 {
				_, _ = fmt.Fprintln(out, "  (no worker nodes joined)")
			} else {
				rows := make([][]string, 0, len(report.Nodes))
				for _, n := range report.Nodes {
					rows = append(rows, []string{strings.ToUpper(n.Status), n.Name, n.Address, n.Detail})
				}
				printTable(out, []string{"STATUS", "NODE", "ADDRESS", "DETAIL"}, rows)
			}

			if len(report.Ingress) > 0 {
				_, _ = fmt.Fprintln(out, "\nIngress Routes:")
				rows := make([][]string, 0, len(report.Ingress))
				for _, r := range report.Ingress {
					st := "PASS"
					if r.Status != "running" || r.Upstream == "" {
						st = "FAIL"
					}
					rows = append(rows, []string{st, r.Domain, r.JobID, valueOrDash(r.Upstream), r.Status})
				}
				printTable(out, []string{"STATUS", "DOMAIN", "JOB", "UPSTREAM", "ALLOC_STATUS"}, rows)
			}

			if !report.Healthy {
				_, _ = fmt.Fprintf(out, "\nDoctor found %d issue(s):\n", len(report.Errors))
				for _, e := range report.Errors {
					_, _ = fmt.Fprintf(out, "  - %s\n", e)
				}
				return fmt.Errorf("cluster health check reported %d failure(s)", len(report.Errors))
			}
			_, _ = fmt.Fprintln(out, "\nAll cluster checks passed.")
			return nil
		},
	}
	cmd.Flags().IntVar(&certWarnDays, "cert-warn-days", 30, "Warn when mTLS certificates expire within this many days")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newBackupCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		outPath        string
		passphrase     string
		passphraseEnv  string
		includeVolumes bool
		volumesDir     string
		remote         string
		dryRun         bool
		jsonFlag       bool
	)
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Backup Nomad Raft snapshot, mTLS PKI, configs, and optional host volumes",
		Example: `  un backup
  un backup --out cluster.tar.gz.enc --passphrase-env UN_BACKUP_PASSPHRASE --include-volumes
  un backup --remote s3:my-bucket/upnomad`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pass := resolvePassphrase(passphrase, passphraseEnv)

			spec, _, sess, client, err := openNomadSession(cmd, rootOpts)
			if err != nil {
				return err
			}
			defer sess.Close()

			res, err := backup.CreateBackup(cmd.Context(), client, spec, backup.CreateOptions{
				OutPath:        outPath,
				Passphrase:     pass,
				IncludeVolumes: includeVolumes,
				VolumesDir:     volumesDir,
				Remote:         remote,
				DryRun:         dryRun,
			})
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			if jsonFlag {
				return printJSON(out, res)
			}
			if dryRun {
				_, _ = fmt.Fprintf(out, "Dry-run backup plan -> %s (encrypted=%t)\n", res.OutPath, res.Manifest.Encrypted)
			} else {
				_, _ = fmt.Fprintf(out, "Backup saved: %s (%d bytes, encrypted=%t)\n", res.OutPath, res.Size, res.Manifest.Encrypted)
			}
			_, _ = fmt.Fprintf(out, "  Context : %s\n", res.Manifest.Context)
			_, _ = fmt.Fprintf(out, "  Raft    : %t (%d bytes)\n", res.Manifest.HasRaft, res.Manifest.RaftBytes)
			_, _ = fmt.Fprintf(out, "  Configs : %d file(s)\n", len(res.Manifest.ConfigFiles))
			_, _ = fmt.Fprintf(out, "  PKI     : %d file(s)\n", len(res.Manifest.PKIFiles))
			if len(res.Manifest.Volumes) > 0 {
				_, _ = fmt.Fprintf(out, "  Volumes : %s\n", strings.Join(res.Manifest.Volumes, ", "))
			}
			if res.Remote != "" {
				_, _ = fmt.Fprintf(out, "  Remote  : %s\n", res.Remote)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "Output bundle path (defaults to upnomad-backup-<ctx>-<ts>.tar.gz[.enc])")
	cmd.Flags().StringVar(&passphrase, "passphrase", "", "Encrypt bundle with AES-256-GCM passphrase")
	cmd.Flags().StringVar(&passphraseEnv, "passphrase-env", "UN_BACKUP_PASSPHRASE", "Env var containing backup passphrase")
	cmd.Flags().BoolVar(&includeVolumes, "include-volumes", false, "Archive /opt/nomad/data/volumes from worker nodes via SSH")
	cmd.Flags().StringVar(&volumesDir, "volumes-dir", "/opt/nomad/data/volumes", "Remote Nomad host volumes path")
	cmd.Flags().StringVar(&remote, "remote", "", "Optional rclone remote destination (e.g. s3:bucket/upnomad)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Compute backup contents without writing archive")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "Output JSON")
	return cmd
}

func newRestoreCmd(rootOpts *rootOptions) *cobra.Command {
	var (
		passphrase    string
		passphraseEnv string
		skipRaft      bool
		skipConfig    bool
		skipVolumes   bool
		dryRun        bool
		yes           bool
	)
	cmd := &cobra.Command{
		Use:     "restore <bundle>",
		Short:   "Restore a Nomad Raft snapshot, PKI/config, and host volumes from an un backup bundle",
		Example: `  un restore upnomad-backup-lab.tar.gz --dry-run
  un restore upnomad-backup-lab.tar.gz.enc --passphrase-env UN_BACKUP_PASSPHRASE -y`,
		Args: requireExactArg("un restore upnomad-backup-lab.tar.gz --dry-run"),
		RunE: func(cmd *cobra.Command, args []string) error {
			pass := resolvePassphrase(passphrase, passphraseEnv)
			bundlePath := args[0]

			if dryRun {
				res, err := backup.RestoreBackup(cmd.Context(), nil, backup.RestoreOptions{
					BundlePath: bundlePath,
					Passphrase: pass,
					DryRun:     true,
				})
				if err != nil {
					return err
				}
				out := mustOut(cmd)
				_, _ = fmt.Fprintf(out, "Backup Bundle Preview (%s):\n", bundlePath)
				_, _ = fmt.Fprintf(out, "  Context   : %s (created %s)\n", res.Manifest.Context, res.Manifest.CreatedAt.Format("2006-01-02 15:04:05 UTC"))
				_, _ = fmt.Fprintf(out, "  Raft Snap : %t (%d bytes)\n", res.Manifest.HasRaft, res.Manifest.RaftBytes)
				_, _ = fmt.Fprintf(out, "  Configs   : %v\n", res.Manifest.ConfigFiles)
				_, _ = fmt.Fprintf(out, "  PKI Files : %d\n", len(res.Manifest.PKIFiles))
				_, _ = fmt.Fprintf(out, "  Volumes   : %v\n", res.Manifest.Volumes)
				return nil
			}

			if !yes {
				ok, err := confirmPrompt(cmd, fmt.Sprintf("Restore cluster state and configs from %s? [y/N] ", bundlePath))
				if err != nil {
					return err
				}
				if !ok {
					_, _ = fmt.Fprintln(mustOut(cmd), "Cancelled.")
					return nil
				}
			}

			var client *api.Client
			var sess *tunnel.Session
			if !skipRaft {
				spec, _, err := config.ResolveActiveContext(rootOpts.contextName)
				if err != nil {
					return err
				}
				sess, err = tunnel.Open(cmd.Context(), spec)
				if err != nil {
					return err
				}
				defer sess.Close()
				client, err = tunnel.NewNomadClient(sess.Address, spec)
				if err != nil {
					return err
				}
			}

			res, err := backup.RestoreBackup(cmd.Context(), client, backup.RestoreOptions{
				BundlePath:  bundlePath,
				Passphrase:  pass,
				SkipRaft:    skipRaft,
				SkipConfig:  skipConfig,
				SkipVolumes: skipVolumes,
			})
			if err != nil {
				return err
			}

			out := mustOut(cmd)
			_, _ = fmt.Fprintf(out, "Restore completed from %s!\n", bundlePath)
			_, _ = fmt.Fprintf(out, "  Raft Snapshot : %t\n", res.RestoredRaft)
			_, _ = fmt.Fprintf(out, "  Config Files  : %d\n", res.RestoredConfigs)
			_, _ = fmt.Fprintf(out, "  PKI Files     : %d\n", res.RestoredPKI)
			if len(res.RestoredVolumes) > 0 {
				_, _ = fmt.Fprintf(out, "  Volumes       : %s\n", strings.Join(res.RestoredVolumes, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&passphrase, "passphrase", "", "Decryption passphrase for encrypted bundles")
	cmd.Flags().StringVar(&passphraseEnv, "passphrase-env", "UN_BACKUP_PASSPHRASE", "Env var holding decryption passphrase")
	cmd.Flags().BoolVar(&skipRaft, "skip-raft", false, "Skip Nomad Raft snapshot restoration")
	cmd.Flags().BoolVar(&skipConfig, "skip-config", false, "Skip local ~/.config/un config and PKI restoration")
	cmd.Flags().BoolVar(&skipVolumes, "skip-volumes", false, "Skip host volume restoration")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Inspect/decrypt bundle contents without restoring")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation prompt")
	return cmd
}

func resolvePassphrase(explicit, envName string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	if strings.TrimSpace(envName) != "" {
		return strings.TrimSpace(os.Getenv(envName))
	}
	return ""
}
