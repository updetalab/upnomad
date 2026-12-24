package nomad

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"
)

func TestJobLifecycleAndCaddyHelpers(t *testing.T) {
	var (
		restartedAllocs []string
		revertedVer     uint64
		scaledCount     int
		stoppedPurge    bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/jobs/parse", func(w http.ResponseWriter, r *http.Request) {
		var req api.JobsParseRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Variables != "" && !strings.Contains(req.Variables, "image") {
			t.Fatalf("expected Variables payload, got %q", req.Variables)
		}
		_ = json.NewEncoder(w).Encode(&api.Job{
			ID:          strPtr("web-api"),
			Name:        strPtr("web-api"),
			Type:        strPtr("service"),
			Datacenters: []string{"lab"},
			TaskGroups: []*api.TaskGroup{
				{Name: strPtr("web-api"), Count: intPtr(2)},
			},
		})
	})
	mux.HandleFunc("/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			_ = json.NewEncoder(w).Encode(&api.JobRegisterResponse{EvalID: "eval-reg-1234"})
			return
		}
		_ = json.NewEncoder(w).Encode([]*api.JobListStub{{ID: "web-api"}})
	})
	mux.HandleFunc("/v1/job/web-api", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			stoppedPurge = r.URL.Query().Get("purge") == "true"
			_ = json.NewEncoder(w).Encode(map[string]string{"EvalID": "eval-stop-999"})
			return
		}
		_ = json.NewEncoder(w).Encode(&api.Job{
			ID:          strPtr("web-api"),
			Name:        strPtr("web-api"),
			Type:        strPtr("service"),
			Datacenters: []string{"lab"},
			TaskGroups: []*api.TaskGroup{
				{
					Name:  strPtr("web-api"),
					Count: intPtr(2),
					Services: []*api.Service{
						{
							Name:      "web-api",
							PortLabel: "http",
							Tags:      []string{"host=api.updeta.id"},
							Checks:    []api.ServiceCheck{{Path: "/healthz"}},
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/v1/job/web-api/plan", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.JobPlanResponse{
			JobModifyIndex: 42,
			Diff: &api.JobDiff{
				Type: "Edited",
				TaskGroups: []*api.TaskGroupDiff{
					{Name: "web-api", Type: "Edited", Updates: map[string]uint64{"Inplace Update": 2}},
				},
			},
		})
	})
	mux.HandleFunc("/v1/job/web-api/scale", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if c, ok := req["Count"].(float64); ok {
			scaledCount = int(c)
		}
		_ = json.NewEncoder(w).Encode(&api.JobRegisterResponse{EvalID: "eval-scale-555"})
	})
	mux.HandleFunc("/v1/job/web-api/versions", func(w http.ResponseWriter, _ *http.Request) {
		v1, v2 := uint64(1), uint64(2)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Versions": []*api.Job{
				{ID: strPtr("web-api"), Version: &v2},
				{ID: strPtr("web-api"), Version: &v1},
			},
		})
	})
	mux.HandleFunc("/v1/job/web-api/revert", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JobVersion uint64 `json:"JobVersion"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		revertedVer = req.JobVersion
		_ = json.NewEncoder(w).Encode(&api.JobRegisterResponse{EvalID: "eval-rev-777"})
	})
	mux.HandleFunc("/v1/job/web-api/allocations", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]*api.AllocationListStub{
			{ID: "alloc-aaa-1111", JobID: "web-api", NodeName: "worker-dua", ClientStatus: "running"},
		})
	})
	mux.HandleFunc("/v1/allocation/alloc-aaa-1111", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.Allocation{
			ID:           "alloc-aaa-1111",
			JobID:        "web-api",
			NodeName:     "worker-dua",
			ClientStatus: "running",
			AllocatedResources: &api.AllocatedResources{
				Shared: api.AllocatedSharedResources{
					Ports: []api.PortMapping{
						{Label: "http", HostIP: "100.107.61.39", Value: 24567},
					},
				},
			},
		})
	})
	mux.HandleFunc("/v1/client/allocation/alloc-aaa-1111/restart", func(w http.ResponseWriter, _ *http.Request) {
		restartedAllocs = append(restartedAllocs, "alloc-aaa-1111")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := newTestNomadClient(t, srv.URL)

	job, plan, err := PlanJobHCL(client, `job "web-api" {}`)
	if err != nil {
		t.Fatal(err)
	}
	summary := FormatPlanSummary(job, plan)
	if !strings.Contains(summary, "Inplace Update=2") {
		t.Fatalf("unexpected plan summary:\n%s", summary)
	}
	if reg, err := DeployJob(client, job, plan.JobModifyIndex); err != nil || reg.EvalID != "eval-reg-1234" {
		t.Fatalf("unexpected deploy result: %+v err=%v", reg, err)
	}

	group, sResp, err := ScaleJob(client, "web-api", "", 4)
	if err != nil || group != "web-api" || scaledCount != 4 || sResp.EvalID != "eval-scale-555" {
		t.Fatalf("unexpected scale result: group=%q count=%d resp=%+v err=%v", group, scaledCount, sResp, err)
	}

	restarted, err := RestartJob(client, "web-api", "", "")
	if err != nil || len(restarted) != 1 || len(restartedAllocs) != 1 {
		t.Fatalf("unexpected restart result: %v err=%v", restarted, err)
	}

	ver, rResp, err := RollbackJob(client, "web-api", nil)
	if err != nil || ver != 1 || revertedVer != 1 || rResp.EvalID != "eval-rev-777" {
		t.Fatalf("unexpected rollback result: ver=%d resp=%+v err=%v", ver, rResp, err)
	}

	routes, err := DiscoverIngressRoutes(client, "")
	if err != nil || len(routes) != 1 || routes[0].Upstream != "100.107.61.39:24567" {
		t.Fatalf("unexpected ingress routes: %+v err=%v", routes, err)
	}
	snippet := RenderCaddyfileSnippet(routes)
	for _, want := range []string{
		"api.updeta.id {",
		"reverse_proxy 100.107.61.39:24567 {",
		"health_uri /healthz",
	} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("snippet missing %q:\n%s", want, snippet)
		}
	}

	if evalID, err := StopJob(client, "web-api", true); err != nil || !stoppedPurge || evalID != "eval-stop-999" {
		t.Fatalf("unexpected stop result: eval=%q purge=%t err=%v", evalID, stoppedPurge, err)
	}
}

func TestUpsertJobSecretsAndWaitForDeployment(t *testing.T) {
	var (
		savedVarPath  string
		savedVarItems map[string]string
		depPolls      int
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/var/nomad/jobs/api", func(w http.ResponseWriter, r *http.Request) {
		var body api.Variable
		_ = json.NewDecoder(r.Body).Decode(&body)
		savedVarPath = body.Path
		savedVarItems = map[string]string(body.Items)
		_ = json.NewEncoder(w).Encode(&body)
	})
	mux.HandleFunc("/v1/evaluation/eval-123", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&api.Evaluation{
			ID:           "eval-123",
			Status:       "complete",
			DeploymentID: "dep-456",
		})
	})
	mux.HandleFunc("/v1/deployment/dep-456", func(w http.ResponseWriter, _ *http.Request) {
		depPolls++
		st := "running"
		if depPolls >= 2 {
			st = "successful"
		}
		_ = json.NewEncoder(w).Encode(&api.Deployment{
			ID:     "dep-456",
			Status: st,
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := newTestNomadClient(t, srv.URL)

	if err := UpsertJobSecrets(client, "nomad/jobs/api", map[string]string{"TOKEN": "s3cr3t"}); err != nil {
		t.Fatal(err)
	}
	if savedVarPath != "nomad/jobs/api" || savedVarItems["TOKEN"] != "s3cr3t" {
		t.Fatalf("unexpected saved Nomad Variable: path=%q items=%+v", savedVarPath, savedVarItems)
	}

	depID, err := WaitForDeployment(context.Background(), client, "eval-123", 10*time.Millisecond)
	if err != nil || depID != "dep-456" || depPolls < 2 {
		t.Fatalf("unexpected WaitForDeployment: dep=%q polls=%d err=%v", depID, depPolls, err)
	}
}
