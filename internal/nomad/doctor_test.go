package nomad

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/pki"
)

func TestInspectClusterCertsAndDoctorChecks(t *testing.T) {
	dir := t.TempDir()
	pkiDir := filepath.Join(dir, "pki")
	caPEM, caKey, err := pki.GenerateCA("upnomad-ca", 365)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pki.SavePair(pkiDir, "ca", caPEM, caKey); err != nil {
		t.Fatal(err)
	}
	srvPEM, srvKey, err := pki.IssueLeaf(caPEM, caKey, pki.LeafSpec{
		CommonName: "server.global.nomad",
		ValidDays:  10, // inside 30-day warn window
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pki.SavePair(pkiDir, "server", srvPEM, srvKey); err != nil {
		t.Fatal(err)
	}

	// Also add a worker cert with invalid PEM to confirm fail detection.
	wDir := filepath.Join(pkiDir, "workers", "worker-01")
	if err := os.MkdirAll(wDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wDir, "client.pem"), []byte("bad-pem"), 0o600); err != nil {
		t.Fatal(err)
	}

	checks := InspectClusterCerts(pkiDir, 30)
	if len(checks) != 3 {
		t.Fatalf("expected 3 cert checks (ca, server, worker), got %d", len(checks))
	}
	statusByName := map[string]string{}
	for _, c := range checks {
		statusByName[c.Name] = c.Status
	}
	if statusByName["ca.pem"] != "pass" || statusByName["server.pem"] != "warn" || statusByName["workers/worker-01/client.pem"] != "fail" {
		t.Fatalf("unexpected cert check statuses: %+v", statusByName)
	}

	// Fix worker cert and verify RunDoctorChecks against mock Nomad server.
	cliPEM, cliKey, err := pki.IssueLeaf(caPEM, caKey, pki.LeafSpec{CommonName: "client.global.nomad", ValidDays: 90})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pki.SavePair(wDir, "client", cliPEM, cliKey); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status/leader", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode("100.110.126.112:4647")
	})
	mux.HandleFunc("/v1/agent/members", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.ServerMembers{
			Members: []*api.AgentMember{{Name: "master-01", Status: "alive"}},
		})
	})
	mux.HandleFunc("/v1/operator/raft/configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.RaftConfiguration{
			Servers: []*api.RaftServer{{ID: "srv-1", Voter: true}},
		})
	})
	mux.HandleFunc("/v1/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]*api.NodeListStub{
			{ID: "node-11112222", Name: "worker-01", Address: "100.107.61.39", Status: "ready"},
		})
	})
	mux.HandleFunc("/v1/client/stats", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.HostStats{
			Memory:    &api.HostMemoryStats{Total: 1000, Used: 400},
			DiskStats: []*api.HostDiskStats{{Mountpoint: "/", UsedPercent: 35.5}},
			Uptime:    3600,
		})
	})
	mux.HandleFunc("/v1/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]*api.JobListStub{})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := newTestNomadClient(t, srv.URL)

	rep, err := RunDoctorChecks(client, "lab", pkiDir, 30)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Healthy || rep.Quorum == nil || rep.Quorum.RaftVoters != 1 || len(rep.Nodes) != 1 || rep.Nodes[0].Status != "pass" {
		t.Fatalf("expected healthy doctor report, got %+v", rep)
	}
}

func TestMergeCaddyfileBlock(t *testing.T) {
	existing := `{
    email ops@example.com
}

static.example.com {
    respond "ok" 200
}
`
	first := MergeCaddyfileBlock(existing, "api.example.com {\n    reverse_proxy 100.1.2.3:8080\n}\n")
	if !strings.Contains(first, `static.example.com`) || !strings.Contains(first, caddyManagedBegin) || !strings.Contains(first, `api.example.com`) {
		t.Fatalf("unexpected initial Caddyfile merge:\n%s", first)
	}

	updated := MergeCaddyfileBlock(first, "v2.example.com {\n    reverse_proxy 100.1.2.4:9090\n}\n")
	if strings.Contains(updated, "api.example.com") || !strings.Contains(updated, "v2.example.com") || !strings.Contains(updated, "static.example.com") {
		t.Fatalf("expected managed block replacement preserving static sites:\n%s", updated)
	}
	if strings.Count(updated, caddyManagedBegin) != 1 {
		t.Fatalf("expected exactly 1 managed begin marker:\n%s", updated)
	}
}
