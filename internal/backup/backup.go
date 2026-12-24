// Package backup captures and restores encrypted Nomad Raft snapshots,
// mTLS PKI state, CLI configs, and optional persistent host volumes.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
	"github.com/updetalab/upnomad/internal/sshx"
)

const (
	encMagic         = "UNBAK1"
	pbkdf2Iterations = 100000
)

// BundleManifest records metadata and inventory stored inside each backup bundle.
type BundleManifest struct {
	Version     string    `json:"version"`
	CreatedAt   time.Time `json:"created_at"`
	Context     string    `json:"context"`
	Encrypted   bool      `json:"encrypted"`
	HasRaft     bool      `json:"has_raft"`
	RaftBytes   int64     `json:"raft_bytes,omitempty"`
	ConfigFiles []string  `json:"config_files,omitempty"`
	PKIFiles    []string  `json:"pki_files,omitempty"`
	Volumes     []string  `json:"volumes,omitempty"`
}

// CreateOptions configures `un backup`.
type CreateOptions struct {
	OutPath        string
	Passphrase     string
	IncludeVolumes bool
	VolumesDir     string
	Remote         string
	DryRun         bool
}

// CreateResult summarizes a produced backup archive.
type CreateResult struct {
	OutPath  string         `json:"out_path"`
	Size     int64          `json:"size_bytes"`
	Remote   string         `json:"remote,omitempty"`
	Manifest BundleManifest `json:"manifest"`
}

// RestoreOptions configures `un restore`.
type RestoreOptions struct {
	BundlePath  string
	Passphrase  string
	SkipRaft    bool
	SkipConfig  bool
	SkipVolumes bool
	DryRun      bool
}

// RestoreResult summarizes an inspected or restored backup bundle.
type RestoreResult struct {
	Manifest        BundleManifest `json:"manifest"`
	RestoredRaft    bool           `json:"restored_raft"`
	RestoredConfigs int            `json:"restored_configs"`
	RestoredPKI     int            `json:"restored_pki"`
	RestoredVolumes []string       `json:"restored_volumes,omitempty"`
}

type archiveEntry struct {
	name string
	data []byte
	mode int64
}

// CreateBackup captures Raft snapshot, local config/PKI, and optional volumes into a bundle.
func CreateBackup(ctx context.Context, client *api.Client, spec *config.ContextSpec, opts CreateOptions) (*CreateResult, error) {
	ctxName := "default"
	if spec != nil && strings.TrimSpace(spec.Name) != "" {
		ctxName = spec.Name
	}

	outPath := strings.TrimSpace(opts.OutPath)
	if outPath == "" {
		ext := ".tar.gz"
		if strings.TrimSpace(opts.Passphrase) != "" {
			ext = ".tar.gz.enc"
		}
		outPath = fmt.Sprintf("upnomad-backup-%s-%s%s", ctxName, time.Now().UTC().Format("20060102-150405"), ext)
	}

	manifest := BundleManifest{
		Version:   "1",
		CreatedAt: time.Now().UTC(),
		Context:   ctxName,
		Encrypted: strings.TrimSpace(opts.Passphrase) != "",
	}

	var entries []archiveEntry

	// 1. Capture Nomad Raft snapshot.
	if client != nil {
		rc, err := client.Operator().Snapshot(nil)
		if err != nil {
			return nil, fmt.Errorf("capture nomad raft snapshot: %w", err)
		}
		raftData, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil {
			return nil, fmt.Errorf("read nomad raft snapshot: %w", rErr)
		}
		manifest.HasRaft = true
		manifest.RaftBytes = int64(len(raftData))
		entries = append(entries, archiveEntry{name: "raft.snap", data: raftData, mode: 0o600})
	}

	// 2. Collect ~/.config/un config files.
	if cfgDir, err := config.ConfigDir(); err == nil {
		for _, fname := range []string{"contexts.yaml", "vms.yaml", "db_hosts.yaml"} {
			p := filepath.Join(cfgDir, fname)
			if raw, rErr := os.ReadFile(p); rErr == nil {
				manifest.ConfigFiles = append(manifest.ConfigFiles, fname)
				entries = append(entries, archiveEntry{name: "config/" + fname, data: raw, mode: 0o600})
			}
		}
	}

	// 3. Collect cluster PKI & token.
	if spec != nil && strings.TrimSpace(spec.ClusterDir) != "" {
		base := spec.ClusterDir
		err := filepath.Walk(base, func(path string, info os.FileInfo, wErr error) error {
			if wErr != nil || info == nil || info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(base, path)
			if err != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			raw, rErr := os.ReadFile(path)
			if rErr != nil {
				return rErr
			}
			manifest.PKIFiles = append(manifest.PKIFiles, rel)
			entries = append(entries, archiveEntry{name: "cluster/" + rel, data: raw, mode: int64(info.Mode().Perm())})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk cluster PKI %s: %w", base, err)
		}
		sort.Strings(manifest.PKIFiles)
	}

	// 4. Optional host volume archives from worker VMs via SSH.
	if opts.IncludeVolumes {
		volDir := strings.TrimSpace(opts.VolumesDir)
		if volDir == "" {
			volDir = "/opt/nomad/data/volumes"
		}
		if vmStore, err := config.LoadVMStore(); err == nil && vmStore != nil {
			var names []string
			for n, vm := range vmStore.VMs {
				if vm != nil && (vm.HasRole("worker") || vm.HasRole("master")) && (vm.Context == "" || vm.Context == ctxName) {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			for _, vmName := range names {
				vm := vmStore.VMs[vmName]
				if opts.DryRun {
					manifest.Volumes = append(manifest.Volumes, vmName)
					continue
				}
				cmd := fmt.Sprintf("if sudo test -d %q; then sudo tar -czf - -C %q .; fi", volDir, volDir)
				tarBytes, sErr := (&sshx.CLI{Target: vm.SSH}).RunBytes(ctx, cmd)
				if sErr != nil {
					return nil, fmt.Errorf("backup host volumes on %s: %w", vmName, sErr)
				}
				if len(tarBytes) > 0 {
					manifest.Volumes = append(manifest.Volumes, vmName)
					entries = append(entries, archiveEntry{
						name: fmt.Sprintf("volumes/%s.tar.gz", vmName),
						data: tarBytes,
						mode: 0o600,
					})
				}
			}
		}
	}

	if opts.DryRun {
		return &CreateResult{
			OutPath:  outPath,
			Remote:   opts.Remote,
			Manifest: manifest,
		}, nil
	}

	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	entries = append([]archiveEntry{{name: "manifest.json", data: manifestJSON, mode: 0o600}}, entries...)

	tarGzBytes, err := encodeTarGz(entries)
	if err != nil {
		return nil, err
	}

	payload := tarGzBytes
	if pass := strings.TrimSpace(opts.Passphrase); pass != "" {
		payload, err = encryptAESGCM(tarGzBytes, pass)
		if err != nil {
			return nil, fmt.Errorf("encrypt bundle: %w", err)
		}
	}

	if dir := filepath.Dir(outPath); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(outPath, payload, 0o600); err != nil {
		return nil, fmt.Errorf("write backup bundle %s: %w", outPath, err)
	}

	if remote := strings.TrimSpace(opts.Remote); remote != "" {
		if _, err := exec.LookPath("rclone"); err != nil {
			return nil, fmt.Errorf("rclone binary not found in PATH for --remote upload")
		}
		if out, err := exec.CommandContext(ctx, "rclone", "copy", outPath, remote).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("rclone upload to %s failed: %w (%s)", remote, err, strings.TrimSpace(string(out)))
		}
	}

	return &CreateResult{
		OutPath:  outPath,
		Size:     int64(len(payload)),
		Remote:   strings.TrimSpace(opts.Remote),
		Manifest: manifest,
	}, nil
}

// RestoreBackup reads, optionally decrypts, and restores a bundle (or inspects it in DryRun mode).
func RestoreBackup(ctx context.Context, client *api.Client, opts RestoreOptions) (*RestoreResult, error) {
	raw, err := os.ReadFile(opts.BundlePath)
	if err != nil {
		return nil, fmt.Errorf("read backup bundle %s: %w", opts.BundlePath, err)
	}
	if bytes.HasPrefix(raw, []byte(encMagic)) {
		if strings.TrimSpace(opts.Passphrase) == "" {
			return nil, fmt.Errorf("backup bundle %s is encrypted: pass --passphrase or set UN_BACKUP_PASSPHRASE", opts.BundlePath)
		}
		raw, err = decryptAESGCM(raw, strings.TrimSpace(opts.Passphrase))
		if err != nil {
			return nil, fmt.Errorf("decrypt bundle: %w", err)
		}
	}

	entries, err := decodeTarGz(raw)
	if err != nil {
		return nil, fmt.Errorf("decode backup archive: %w", err)
	}

	res := &RestoreResult{}
	var raftBytes []byte
	var cfgFiles, pkiFiles, volFiles []archiveEntry
	for _, e := range entries {
		switch {
		case e.name == "manifest.json":
			if err := json.Unmarshal(e.data, &res.Manifest); err != nil {
				return nil, fmt.Errorf("parse bundle manifest: %w", err)
			}
		case e.name == "raft.snap":
			raftBytes = e.data
		case strings.HasPrefix(e.name, "config/"):
			cfgFiles = append(cfgFiles, e)
		case strings.HasPrefix(e.name, "cluster/"):
			pkiFiles = append(pkiFiles, e)
		case strings.HasPrefix(e.name, "volumes/"):
			volFiles = append(volFiles, e)
		}
	}

	if opts.DryRun {
		return res, nil
	}

	if !opts.SkipConfig {
		cfgDir, err := config.ConfigDir()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			return nil, err
		}
		for _, e := range cfgFiles {
			rel := strings.TrimPrefix(e.name, "config/")
			dst := filepath.Join(cfgDir, filepath.Clean(rel))
			if err := os.WriteFile(dst, e.data, 0o600); err != nil {
				return nil, fmt.Errorf("restore config %s: %w", dst, err)
			}
			res.RestoredConfigs++
		}
		if len(pkiFiles) > 0 && res.Manifest.Context != "" {
			clusterDir := filepath.Join(cfgDir, "clusters", res.Manifest.Context)
			for _, e := range pkiFiles {
				rel := strings.TrimPrefix(e.name, "cluster/")
				dst := filepath.Join(clusterDir, filepath.FromSlash(filepath.Clean(rel)))
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					return nil, err
				}
				mode := os.FileMode(0o600)
				if e.mode != 0 {
					mode = os.FileMode(e.mode)
				}
				if err := os.WriteFile(dst, e.data, mode); err != nil {
					return nil, fmt.Errorf("restore PKI file %s: %w", dst, err)
				}
				res.RestoredPKI++
			}
		}
	}

	if !opts.SkipRaft && len(raftBytes) > 0 {
		if client == nil {
			return nil, fmt.Errorf("Nomad client connection required to restore Raft snapshot (pass --skip-raft to restore configs only)")
		}
		if _, err := client.Operator().SnapshotRestore(bytes.NewReader(raftBytes), nil); err != nil {
			return nil, fmt.Errorf("restore nomad raft snapshot: %w", err)
		}
		res.RestoredRaft = true
	}

	if !opts.SkipVolumes && len(volFiles) > 0 {
		if vmStore, err := config.LoadVMStore(); err == nil && vmStore != nil {
			for _, vf := range volFiles {
				vmName := strings.TrimSuffix(strings.TrimPrefix(vf.name, "volumes/"), ".tar.gz")
				vm := vmStore.VMs[vmName]
				if vm == nil {
					continue
				}
				cmd := "sudo mkdir -p /opt/nomad/data/volumes && sudo tar -xzf - -C /opt/nomad/data/volumes"
				if _, sErr := (&sshx.CLI{Target: vm.SSH}).RunInput(ctx, bytes.NewReader(vf.data), cmd); sErr != nil {
					return nil, fmt.Errorf("restore volumes on %s: %w", vmName, sErr)
				}
				res.RestoredVolumes = append(res.RestoredVolumes, vmName)
			}
		}
	}

	return res, nil
}

func encodeTarGz(entries []archiveEntry) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	now := time.Now().UTC()

	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o600
		}
		hdr := &tar.Header{
			Name:    e.name,
			Mode:    mode,
			Size:    int64(len(e.data)),
			ModTime: now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeTarGz(raw []byte) ([]archiveEntry, error) {
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	tr := tar.NewReader(gr)
	var entries []archiveEntry
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		entries = append(entries, archiveEntry{
			name: hdr.Name,
			data: data,
			mode: hdr.Mode,
		})
	}
	return entries, nil
}

func encryptAESGCM(plaintext []byte, passphrase string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key := pbkdf2SHA256([]byte(passphrase), salt, pbkdf2Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, []byte(encMagic))
	out := make([]byte, 0, len(encMagic)+len(salt)+len(nonce)+len(ciphertext))
	out = append(out, []byte(encMagic)...)
	out = append(out, salt...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

func decryptAESGCM(blob []byte, passphrase string) ([]byte, error) {
	if len(blob) < len(encMagic)+16+12+16 || string(blob[:len(encMagic)]) != encMagic {
		return nil, fmt.Errorf("invalid encrypted bundle header")
	}
	off := len(encMagic)
	salt := blob[off : off+16]
	off += 16
	key := pbkdf2SHA256([]byte(passphrase), salt, pbkdf2Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if len(blob) < off+nonceSize {
		return nil, fmt.Errorf("truncated encrypted bundle")
	}
	nonce := blob[off : off+nonceSize]
	ciphertext := blob[off+nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, []byte(encMagic))
	if err != nil {
		return nil, fmt.Errorf("decryption failed (wrong passphrase or corrupted bundle)")
	}
	return plaintext, nil
}

// pbkdf2SHA256 derives a key per RFC 8018 using stdlib HMAC-SHA256.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := func(key, data []byte) []byte {
		h := hmac.New(sha256.New, key)
		h.Write(data)
		return h.Sum(nil)
	}
	numBlocks := (keyLen + sha256.Size - 1) / sha256.Size
	var dk []byte
	var blockBuf [4]byte
	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockBuf[:], uint32(block))
		u := prf(password, append(append([]byte{}, salt...), blockBuf[:]...))
		t := append([]byte{}, u...)
		for i := 2; i <= iter; i++ {
			u = prf(password, u)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}
