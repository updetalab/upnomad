package nomad

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func newMockNomadServer(t *testing.T) *httptest.Server {
	t.Helper()

	now := time.Now().Add(-5 * time.Minute).UnixNano()
	jobs := []*api.JobListStub{
		{
			ID:     "updeta-api",
			Name:   "updeta-api",
			Type:   "service",
			Status: "running",
			Meta:   map[string]string{"project": "updeta", "tags": "api,public"},
		},
		{
			ID:     "updeta-worker",
			Name:   "updeta-worker",
			Type:   "service",
			Status: "running",
			Meta:   map[string]string{"project": "updeta", "tags": "queue"},
		},
		{
			ID:     "halal-web",
			Name:   "halal-web",
			Type:   "service",
			Status: "running",
			Meta:   map[string]string{"project": "halalsyst"},
		},
	}

	fullJobs := map[string]*api.Job{
		"updeta-api": {
			ID:          strPtr("updeta-api"),
			Name:        strPtr("updeta-api"),
			Type:        strPtr("service"),
			Status:      strPtr("running"),
			Namespace:   strPtr("default"),
			Datacenters: []string{"lab"},
			Meta:        map[string]string{"project": "updeta", "tags": "api,public"},
			TaskGroups: []*api.TaskGroup{
				{
					Name:  strPtr("web"),
					Count: intPtr(2),
					Services: []*api.Service{
						{Name: "updeta-api", Tags: []string{"host=api.updeta.id", "api"}},
					},
					Tasks: []*api.Task{
						{
							Name:      "api",
							Config:    map[string]interface{}{"image": "ghcr.io/updetalab/api:v1"},
							Resources: &api.Resources{CPU: intPtr(500), MemoryMB: intPtr(256)},
						},
					},
				},
			},
		},
		"updeta-worker": {
			ID:          strPtr("updeta-worker"),
			Name:        strPtr("updeta-worker"),
			Type:        strPtr("service"),
			Status:      strPtr("running"),
			Namespace:   strPtr("default"),
			Datacenters: []string{"lab"},
			Meta:        map[string]string{"project": "updeta"},
			TaskGroups: []*api.TaskGroup{
				{
					Name:  strPtr("bg"),
					Count: intPtr(1),
					Tasks: []*api.Task{
						{Name: "worker"},
					},
				},
			},
		},
		"halal-web": {
			ID:     strPtr("halal-web"),
			Name:   strPtr("halal-web"),
			Type:   strPtr("service"),
			Status: strPtr("running"),
			Meta:   map[string]string{"project": "halalsyst"},
			TaskGroups: []*api.TaskGroup{
				{
					Name:  strPtr("web"),
					Count: intPtr(1),
					Services: []*api.Service{
						{Name: "halal-web", Tags: []string{"domain=halalsyst.com", "web"}},
					},
					Tasks: []*api.Task{
						{Name: "web"},
					},
				},
			},
		},
	}

	allocStubs := []*api.AllocationListStub{
		{
			ID:           "alloc-1111-aaaa",
			JobID:        "updeta-api",
			TaskGroup:    "web",
			NodeID:       "node-1",
			NodeName:     "worker-dua",
			ClientStatus: "running",
			CreateIndex:  20,
			CreateTime:   now,
			TaskStates: map[string]*api.TaskState{
				"api": {State: "running", Restarts: 1},
			},
		},
		{
			ID:           "alloc-2222-bbbb",
			JobID:        "updeta-api",
			TaskGroup:    "web",
			NodeID:       "node-1",
			NodeName:     "worker-dua",
			ClientStatus: "complete",
			CreateIndex:  10,
			CreateTime:   now - int64(time.Hour),
			TaskStates: map[string]*api.TaskState{
				"api": {State: "dead", Restarts: 0},
			},
		},
		{
			ID:           "alloc-3333-cccc",
			JobID:        "halal-web",
			TaskGroup:    "web",
			NodeID:       "node-1",
			NodeName:     "worker-dua",
			ClientStatus: "running",
			CreateIndex:  15,
			CreateTime:   now,
			TaskStates: map[string]*api.TaskState{
				"init": {State: "dead", Restarts: 0},
				"web":  {State: "running", Restarts: 0},
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jobs)
	})
	mux.HandleFunc("/v1/allocations", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(allocStubs)
	})
	mux.HandleFunc("/v1/job/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/job/")
		parts := strings.Split(rest, "/")
		jobID := parts[0]
		if len(parts) == 1 {
			if j, ok := fullJobs[jobID]; ok {
				_ = json.NewEncoder(w).Encode(j)
				return
			}
			http.NotFound(w, r)
			return
		}
		switch parts[1] {
		case "allocations":
			var out []*api.AllocationListStub
			for _, a := range allocStubs {
				if a.JobID == jobID {
					out = append(out, a)
				}
			}
			_ = json.NewEncoder(w).Encode(out)
		case "deployment":
			_ = json.NewEncoder(w).Encode(&api.Deployment{
				ID:     "dep-99998888",
				JobID:  jobID,
				Status: "successful",
			})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/v1/allocation/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/v1/allocation/")
		for _, a := range allocStubs {
			if a.ID == id {
				_ = json.NewEncoder(w).Encode(&api.Allocation{
					ID:           a.ID,
					JobID:        a.JobID,
					TaskGroup:    a.TaskGroup,
					NodeID:       a.NodeID,
					NodeName:     a.NodeName,
					ClientStatus: a.ClientStatus,
					TaskStates:   a.TaskStates,
					Job:          fullJobs[a.JobID],
				})
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/v1/client/fs/logs/", func(w http.ResponseWriter, r *http.Request) {
		task := r.URL.Query().Get("task")
		logType := r.URL.Query().Get("type")
		msg := "line1:" + task + ":" + logType + "\nline2\nline3\nline4\n"
		_ = json.NewEncoder(w).Encode(api.StreamFrame{
			Offset: int64(len(msg)),
			Data:   []byte(msg),
			File:   task + "." + logType + ".0",
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newTestNomadClient(t *testing.T, addr string) *api.Client {
	t.Helper()
	cfg := api.DefaultConfig()
	cfg.Address = addr
	c, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMergeFilterAndJobListing(t *testing.T) {
	spec := &config.ContextSpec{
		Project: "updeta",
		Prefix:  "updeta-",
		Tags:    []string{"api"},
	}

	merged := MergeFilter(spec, "", "", nil)
	if merged.Project != "updeta" || merged.Prefix != "updeta-" || len(merged.Tags) != 1 || merged.Tags[0] != "api" {
		t.Fatalf("unexpected merged filter: %+v", merged)
	}

	override := MergeFilter(spec, "halalsyst", "halal-", []string{"web,public", "web"})
	if override.Project != "halalsyst" || override.Prefix != "halal-" || len(override.Tags) != 2 {
		t.Fatalf("unexpected overridden filter: %+v", override)
	}

	srv := newMockNomadServer(t)
	client := newTestNomadClient(t, srv.URL)

	jobs, _, err := ListJobsFiltered(client, FilterOptions{Project: "updeta", Tags: []string{"public"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "updeta-api" {
		t.Fatalf("expected only updeta-api, got %+v", jobs)
	}

	byServiceTag, _, err := ListJobsFiltered(client, FilterOptions{Tags: []string{"web"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(byServiceTag) != 1 || byServiceTag[0].ID != "halal-web" {
		t.Fatalf("expected halal-web by service tag, got %+v", byServiceTag)
	}
}

func TestListAllocationsInspectResolveAndStreamLogs(t *testing.T) {
	srv := newMockNomadServer(t)
	client := newTestNomadClient(t, srv.URL)

	runningOnly, err := ListAllocationsFiltered(client, "", false, FilterOptions{Project: "updeta"})
	if err != nil {
		t.Fatal(err)
	}
	if len(runningOnly) != 1 || runningOnly[0].ID != "alloc-1111-aaaa" {
		t.Fatalf("expected 1 running updeta alloc, got %+v", runningOnly)
	}

	allJobAllocs, err := ListAllocationsFiltered(client, "updeta-api", true, FilterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(allJobAllocs) != 2 {
		t.Fatalf("expected 2 total updeta-api allocs, got %d", len(allJobAllocs))
	}

	view, err := InspectJob(client, "updeta-api")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Endpoints) != 1 || view.Endpoints[0] != "api.updeta.id" {
		t.Fatalf("expected host=api.updeta.id endpoint, got %v", view.Endpoints)
	}
	if view.Deployment == nil || view.Deployment.Status != "successful" {
		t.Fatalf("expected successful deployment, got %+v", view.Deployment)
	}

	// ResolveAllocation by prefix & ResolveTask preferring sole running task over dead init task.
	alloc, err := ResolveAllocation(client, "halal-web", "alloc-3333", true)
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := ResolveTask(alloc, "")
	if err != nil || taskName != "web" {
		t.Fatalf("expected sole running task 'web', got %q err=%v", taskName, err)
	}
	if _, err := ResolveTask(alloc, "missing"); err == nil {
		t.Fatalf("expected error for missing task")
	}

	var logBuf bytes.Buffer
	if err := StreamLogs(context.Background(), client, alloc, LogsOptions{Lines: 2, Stderr: true}, &logBuf); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(logBuf.String()) != "line3\nline4" {
		t.Fatalf("expected trailing 2 lines, got %q", logBuf.String())
	}
}

func TestTailLinesAndFormatAge(t *testing.T) {
	in := []byte("a\nb\nc\nd\n")
	if got := string(TailLines(in, 2)); got != "c\nd\n" {
		t.Fatalf("expected 'c\\nd\\n', got %q", got)
	}
	if FormatAge(0) != "-" {
		t.Fatalf("expected '-' for zero timestamp")
	}
	if age := FormatAge(time.Now().Add(-3 * time.Minute).UnixNano()); !strings.HasSuffix(age, "m") {
		t.Fatalf("expected minute suffix, got %q", age)
	}
}
