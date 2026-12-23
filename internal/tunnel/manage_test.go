package tunnel

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/updetalab/upnomad/internal/config"
)

func TestTunnelStoreAndPickLocalPort(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)

	// Occupy an ephemeral port to verify PickLocalPort rejects it explicitly and skips it automatically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busyPort := ln.Addr().(*net.TCPAddr).Port

	if _, err := PickLocalPort(busyPort, busyPort, nil); err == nil {
		t.Fatalf("expected busy explicit port to fail")
	}
	picked, err := PickLocalPort(busyPort, 0, nil)
	if err != nil || picked <= busyPort {
		t.Fatalf("expected PickLocalPort to skip %d, got %d (%v)", busyPort, picked, err)
	}

	st := &TunnelStore{
		Tunnels: map[string]*TunnelEntry{
			"db-stg": {
				Name:       "db-stg",
				Kind:       "db",
				Target:     "db-stg",
				SSHDest:    "ubuntu@217.217.46.171",
				LocalPort:  16433,
				RemotePort: 6432,
				PID:        999999, // guaranteed non-existent -> stale
				StartedAt:  time.Now().UTC(),
			},
		},
	}
	if err := SaveTunnelStore(st); err != nil {
		t.Fatalf("SaveTunnelStore: %v", err)
	}
	path, err := TunnelsFile()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "DO NOT EDIT") {
		t.Fatalf("expected DO NOT EDIT header in tunnels.yaml, got:\n%s", string(raw))
	}

	list, err := ListManaged()
	if err != nil || len(list) != 1 || list[0].Status != "stale" {
		t.Fatalf("expected 1 stale tunnel entry, got %+v (%v)", list, err)
	}

	removed, err := StopAllManaged(true)
	if err != nil || len(removed) != 1 || removed[0] != "db-stg" {
		t.Fatalf("expected StopAllManaged(staleOnly=true) to remove db-stg, got %v (%v)", removed, err)
	}
	after, err := ListManaged()
	if err != nil || len(after) != 0 {
		t.Fatalf("expected empty tunnel list after cleanup, got %+v (%v)", after, err)
	}
}

func TestOpenErrorMessagesWithoutMaster(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UN_CONFIG_DIR", tmp)
	t.Setenv("NOMAD_ADDR", "https://127.0.0.1:59999")

	// Empty context without SSH/Address (like fresh `un context create aot`).
	_, err := Open(t.Context(), &config.ContextSpec{Name: "aot"})
	if err == nil || !strings.Contains(err.Error(), `no Nomad Master node is configured for active context "aot"`) ||
		!strings.Contains(err.Error(), "un master init") {
		t.Fatalf("expected actionable no-master error for empty context, got: %v", err)
	}

	// `all` selected when no Nomad cluster exists yet.
	_, err = Open(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "no Nomad Master node configured yet") ||
		!strings.Contains(err.Error(), "un master init") {
		t.Fatalf("expected actionable no-master error for nil spec, got: %v", err)
	}
}
