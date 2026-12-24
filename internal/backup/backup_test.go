package backup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
)

func TestEncryptedBackupAndRestoreRoundTrip(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", cfgDir)

	clusterDir := filepath.Join(cfgDir, "clusters", "lab")
	pkiDir := filepath.Join(clusterDir, "pki")
	if err := os.MkdirAll(pkiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "contexts.yaml"), []byte("current: lab\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkiDir, "ca.pem"), []byte("DUMMY-CA-PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clusterDir, "token"), []byte("tok-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var restoredRaftBytes []byte
	snapPayload := []byte("RAFT-SNAPSHOT-BYTES")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/operator/snapshot" {
			switch r.Method {
			case http.MethodGet:
				sum := sha256.Sum256(snapPayload)
				w.Header().Set("Digest", "sha-256="+base64.StdEncoding.EncodeToString(sum[:]))
				_, _ = w.Write(snapPayload)
			case http.MethodPost, http.MethodPut:
				buf := make([]byte, 64)
				n, _ := r.Body.Read(buf)
				restoredRaftBytes = buf[:n]
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := api.DefaultConfig()
	cfg.Address = srv.URL
	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	bundlePath := filepath.Join(t.TempDir(), "cluster.tar.gz.enc")
	spec := &config.ContextSpec{Name: "lab", ClusterDir: clusterDir}

	res, err := CreateBackup(context.Background(), client, spec, CreateOptions{
		OutPath:    bundlePath,
		Passphrase: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Manifest.Encrypted || !res.Manifest.HasRaft || len(res.Manifest.PKIFiles) != 2 || len(res.Manifest.ConfigFiles) != 1 {
		t.Fatalf("unexpected backup manifest: %+v", res.Manifest)
	}

	// Wrong passphrase fails cleanly.
	if _, err := RestoreBackup(context.Background(), nil, RestoreOptions{
		BundlePath: bundlePath,
		Passphrase: "wrong-password",
		DryRun:     true,
	}); err == nil || !strings.Contains(err.Error(), "decryption failed") {
		t.Fatalf("expected decryption error with wrong passphrase, got: %v", err)
	}

	// Wipe local config and restore into fresh dir.
	newCfgDir := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", newCfgDir)

	restored, err := RestoreBackup(context.Background(), client, RestoreOptions{
		BundlePath: bundlePath,
		Passphrase: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !restored.RestoredRaft || string(restoredRaftBytes) != "RAFT-SNAPSHOT-BYTES" {
		t.Fatalf("expected Raft snapshot restore, got %+v bytes=%q", restored, string(restoredRaftBytes))
	}
	if restored.RestoredConfigs != 1 || restored.RestoredPKI != 2 {
		t.Fatalf("unexpected restored file counts: %+v", restored)
	}
	if _, err := os.Stat(filepath.Join(newCfgDir, "clusters", "lab", "pki", "ca.pem")); err != nil {
		t.Fatalf("expected restored ca.pem: %v", err)
	}
}
