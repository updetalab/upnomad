// Package nomad provides filtered job inspection, allocation/task resolution,
// log streaming, and container exec helpers over the HashiCorp Nomad API.
package nomad

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
)

// FilterOptions scopes `un ls` and `un ps` by metadata labels or name prefix.
type FilterOptions struct {
	Project string
	Prefix  string
	Tags    []string
}

// LogsOptions configures `un logs`.
type LogsOptions struct {
	Task   string
	Alloc  string
	Stderr bool
	Follow bool
	Lines  int
}

// JobInspectView aggregates job specification, deployment status, and allocations for `un inspect`.
type JobInspectView struct {
	Job         *api.Job                `json:"job"`
	Deployment  *api.Deployment         `json:"deployment,omitempty"`
	Allocations []*api.AllocationListStub `json:"allocations"`
	Endpoints   []string                `json:"endpoints,omitempty"`
}

// MergeFilter combines CLI filter flags with defaults from the active context (CLI wins).
func MergeFilter(spec *config.ContextSpec, project, prefix string, tags []string) FilterOptions {
	out := FilterOptions{
		Project: strings.TrimSpace(project),
		Prefix:  strings.TrimSpace(prefix),
		Tags:    cleanTags(tags),
	}
	if spec != nil {
		if out.Project == "" {
			out.Project = strings.TrimSpace(spec.Project)
		}
		if out.Prefix == "" {
			out.Prefix = strings.TrimSpace(spec.Prefix)
		}
		if len(out.Tags) == 0 && len(spec.Tags) > 0 {
			out.Tags = cleanTags(spec.Tags)
		}
	}
	return out
}

func cleanTags(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range in {
		for _, part := range strings.Split(raw, ",") {
			t := strings.TrimSpace(part)
			if t == "" || seen[strings.ToLower(t)] {
				continue
			}
			seen[strings.ToLower(t)] = true
			out = append(out, t)
		}
	}
	return out
}

// ListJobsFiltered lists Nomad jobs applying project, prefix, and tag filters.
func ListJobsFiltered(client *api.Client, f FilterOptions) ([]*api.JobListStub, map[string]*api.Job, error) {
	q := &api.QueryOptions{Params: map[string]string{"meta": "true"}}
	jobs, _, err := client.Jobs().List(q)
	if err != nil {
		return nil, nil, fmt.Errorf("list jobs: %w", err)
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })

	var matched []*api.JobListStub
	details := map[string]*api.Job{}
	for _, j := range jobs {
		if f.Prefix != "" && !strings.HasPrefix(j.ID, f.Prefix) && !strings.HasPrefix(j.Name, f.Prefix) {
			continue
		}
		var full *api.Job
		if f.Project != "" || len(f.Tags) > 0 {
			if f.Project != "" && j.Meta["project"] != "" && !strings.EqualFold(j.Meta["project"], f.Project) {
				continue
			}
			needInfo := len(f.Tags) > 0 || (f.Project != "" && j.Meta["project"] == "")
			if needInfo {
				if info, _, infoErr := client.Jobs().Info(j.ID, nil); infoErr == nil && info != nil {
					full = info
					details[j.ID] = info
				}
			}
		}
		if !JobMatchesFilter(j, full, f) {
			continue
		}
		matched = append(matched, j)
	}
	return matched, details, nil
}

// JobMatchesFilter reports whether a job stub (and optional full Job) satisfies f.
func JobMatchesFilter(stub *api.JobListStub, full *api.Job, f FilterOptions) bool {
	if stub == nil {
		return false
	}
	if f.Prefix != "" && !strings.HasPrefix(stub.ID, f.Prefix) && !strings.HasPrefix(stub.Name, f.Prefix) {
		return false
	}
	if f.Project != "" {
		proj := stub.Meta["project"]
		if proj == "" && full != nil {
			proj = full.Meta["project"]
		}
		if !strings.EqualFold(strings.TrimSpace(proj), f.Project) {
			return false
		}
	}
	if len(f.Tags) > 0 {
		jobTags := CollectJobTags(stub, full)
		for _, want := range f.Tags {
			if !jobTags[strings.ToLower(want)] {
				return false
			}
		}
	}
	return true
}

// CollectJobTags gathers lowercase tags from job meta and service blocks.
func CollectJobTags(stub *api.JobListStub, full *api.Job) map[string]bool {
	out := map[string]bool{}
	addCSV := func(csv string) {
		for _, p := range strings.Split(csv, ",") {
			if t := strings.ToLower(strings.TrimSpace(p)); t != "" {
				out[t] = true
			}
		}
	}
	if stub != nil {
		addCSV(stub.Meta["tags"])
	}
	if full != nil {
		addCSV(full.Meta["tags"])
		for _, tg := range full.TaskGroups {
			if tg == nil {
				continue
			}
			for _, svc := range tg.Services {
				if svc != nil {
					for _, t := range svc.Tags {
						out[strings.ToLower(strings.TrimSpace(t))] = true
					}
				}
			}
			for _, task := range tg.Tasks {
				if task == nil {
					continue
				}
				for _, svc := range task.Services {
					if svc != nil {
						for _, t := range svc.Tags {
							out[strings.ToLower(strings.TrimSpace(t))] = true
						}
					}
				}
			}
		}
	}
	return out
}

// ListAllocationsFiltered lists allocations optionally scoped to jobID and/or filter options.
func ListAllocationsFiltered(client *api.Client, jobID string, includeAll bool, f FilterOptions) ([]*api.AllocationListStub, error) {
	var allocs []*api.AllocationListStub
	if strings.TrimSpace(jobID) != "" {
		res, _, err := client.Jobs().Allocations(jobID, includeAll, nil)
		if err != nil {
			return nil, fmt.Errorf("list allocations for %q: %w", jobID, err)
		}
		allocs = res
	} else {
		var allowedJobs map[string]bool
		if f.Project != "" || f.Prefix != "" || len(f.Tags) > 0 {
			jobs, _, err := ListJobsFiltered(client, f)
			if err != nil {
				return nil, err
			}
			allowedJobs = make(map[string]bool, len(jobs))
			for _, j := range jobs {
				allowedJobs[j.ID] = true
			}
		}
		res, _, err := client.Allocations().List(nil)
		if err != nil {
			return nil, fmt.Errorf("list allocations: %w", err)
		}
		for _, a := range res {
			if a == nil {
				continue
			}
			if allowedJobs != nil && !allowedJobs[a.JobID] {
				continue
			}
			if !includeAll && a.ClientStatus != "running" && a.ClientStatus != "pending" {
				continue
			}
			allocs = append(allocs, a)
		}
	}

	sort.Slice(allocs, func(i, j int) bool {
		if allocs[i].CreateTime != allocs[j].CreateTime {
			return allocs[i].CreateTime > allocs[j].CreateTime
		}
		return allocs[i].ID < allocs[j].ID
	})
	return allocs, nil
}

// InspectJob loads full job definition, latest deployment, and allocations for a job ID.
func InspectJob(client *api.Client, jobID string) (*JobInspectView, error) {
	job, _, err := client.Jobs().Info(jobID, nil)
	if err != nil {
		return nil, fmt.Errorf("inspect job %q: %w", jobID, err)
	}
	allocs, _, err := client.Jobs().Allocations(jobID, true, nil)
	if err != nil {
		return nil, fmt.Errorf("list allocations for %q: %w", jobID, err)
	}
	sort.Slice(allocs, func(i, j int) bool { return allocs[i].CreateTime > allocs[j].CreateTime })
	dep, _, _ := client.Jobs().LatestDeployment(jobID, nil)
	return &JobInspectView{
		Job:         job,
		Deployment:  dep,
		Allocations: allocs,
		Endpoints:   ExtractEndpoints(job),
	}, nil
}

// ExtractEndpoints extracts domain/host hints from service tags (e.g. `host=app.example.com`).
func ExtractEndpoints(job *api.Job) []string {
	if job == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	scanServices := func(svcs []*api.Service) {
		for _, svc := range svcs {
			if svc == nil {
				continue
			}
			for _, tag := range svc.Tags {
				for _, prefix := range []string{"host=", "domain="} {
					if strings.HasPrefix(strings.ToLower(tag), prefix) {
						val := strings.TrimSpace(tag[len(prefix):])
						if val != "" && !seen[val] {
							seen[val] = true
							out = append(out, val)
						}
					}
				}
			}
		}
	}
	for _, tg := range job.TaskGroups {
		if tg == nil {
			continue
		}
		scanServices(tg.Services)
		for _, task := range tg.Tasks {
			if task != nil {
				scanServices(task.Services)
			}
		}
	}
	return out
}

// ResolveAllocation picks a target allocation for a job name or explicit alloc ID/prefix.
func ResolveAllocation(client *api.Client, jobID, allocOverride string, preferRunning bool) (*api.Allocation, error) {
	if prefix := strings.TrimSpace(allocOverride); prefix != "" {
		return lookupAllocByPrefix(client, jobID, prefix)
	}
	allocs, _, err := client.Jobs().Allocations(jobID, !preferRunning, nil)
	if err != nil {
		return nil, fmt.Errorf("query allocations for %q: %w", jobID, err)
	}
	if len(allocs) == 0 && preferRunning {
		return nil, fmt.Errorf("no allocations found for job %q", jobID)
	}
	if len(allocs) == 0 {
		return nil, fmt.Errorf("no allocations found for job %q", jobID)
	}
	sort.Slice(allocs, func(i, j int) bool {
		iRun := allocs[i].ClientStatus == "running"
		jRun := allocs[j].ClientStatus == "running"
		if iRun != jRun {
			return iRun
		}
		return allocs[i].CreateIndex > allocs[j].CreateIndex
	})
	chosen := allocs[0]
	if preferRunning && chosen.ClientStatus != "running" {
		return nil, fmt.Errorf("job %q has no running allocation (latest %s is %s)", jobID, shortAllocID(chosen.ID), chosen.ClientStatus)
	}
	full, _, err := client.Allocations().Info(chosen.ID, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch allocation %s: %w", shortAllocID(chosen.ID), err)
	}
	return full, nil
}

func lookupAllocByPrefix(client *api.Client, jobID, prefix string) (*api.Allocation, error) {
	if len(prefix) >= 32 {
		full, _, err := client.Allocations().Info(prefix, nil)
		if err != nil {
			return nil, fmt.Errorf("lookup allocation %q: %w", prefix, err)
		}
		return full, nil
	}
	var list []*api.AllocationListStub
	var err error
	if strings.TrimSpace(jobID) != "" {
		list, _, err = client.Jobs().Allocations(jobID, true, nil)
	} else {
		list, _, err = client.Allocations().List(nil)
	}
	if err != nil {
		return nil, err
	}
	var matches []*api.AllocationListStub
	for _, a := range list {
		if strings.HasPrefix(a.ID, prefix) {
			matches = append(matches, a)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("allocation %q not found", prefix)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("allocation prefix %q is ambiguous (%d matches)", prefix, len(matches))
	}
	full, _, err := client.Allocations().Info(matches[0].ID, nil)
	if err != nil {
		return nil, fmt.Errorf("fetch allocation %s: %w", shortAllocID(matches[0].ID), err)
	}
	return full, nil
}

// ResolveTask chooses a task within alloc, or returns an error listing choices if ambiguous.
func ResolveTask(alloc *api.Allocation, requested string) (string, error) {
	if alloc == nil {
		return "", fmt.Errorf("allocation is nil")
	}
	var tasks []string
	seen := map[string]bool{}
	for name := range alloc.TaskStates {
		if !seen[name] {
			seen[name] = true
			tasks = append(tasks, name)
		}
	}
	if len(tasks) == 0 && alloc.Job != nil {
		for _, tg := range alloc.Job.TaskGroups {
			if tg != nil && tg.Name != nil && *tg.Name == alloc.TaskGroup {
				for _, t := range tg.Tasks {
					if t != nil && !seen[t.Name] {
						seen[t.Name] = true
						tasks = append(tasks, t.Name)
					}
				}
			}
		}
	}
	sort.Strings(tasks)

	req := strings.TrimSpace(requested)
	if req != "" {
		if len(tasks) > 0 && !seen[req] {
			return "", fmt.Errorf("task %q not found in allocation %s (available: %s)", req, shortAllocID(alloc.ID), strings.Join(tasks, ", "))
		}
		return req, nil
	}
	if len(tasks) == 0 {
		return "", fmt.Errorf("no tasks found in allocation %s", shortAllocID(alloc.ID))
	}
	if len(tasks) == 1 {
		return tasks[0], nil
	}

	// Prefer the sole running task (often prestart tasks have already exited).
	var running []string
	for _, name := range tasks {
		if st := alloc.TaskStates[name]; st != nil && st.State == "running" {
			running = append(running, name)
		}
	}
	if len(running) == 1 {
		return running[0], nil
	}
	return "", fmt.Errorf("multiple tasks in allocation %s (%s); pass `--task <name>`", shortAllocID(alloc.ID), strings.Join(tasks, ", "))
}

// StreamLogs reads or follows stdout/stderr logs for a task in alloc.
func StreamLogs(ctx context.Context, client *api.Client, alloc *api.Allocation, opts LogsOptions, out io.Writer) error {
	task, err := ResolveTask(alloc, opts.Task)
	if err != nil {
		return err
	}
	logType := "stdout"
	if opts.Stderr {
		logType = "stderr"
	}
	origin := "end"
	offset := int64(65536)
	if opts.Follow && opts.Lines <= 0 {
		offset = 4096
	}

	cancelCh := make(chan struct{})
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			close(cancelCh)
		case <-done:
		}
	}()

	frames, errs := client.AllocFS().Logs(alloc, opts.Follow, task, logType, origin, offset, cancelCh, nil)
	if !opts.Follow && opts.Lines > 0 {
		var buf bytes.Buffer
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					_, wErr := out.Write(TailLines(buf.Bytes(), opts.Lines))
					return wErr
				}
				if f != nil && len(f.Data) > 0 {
					buf.Write(f.Data)
				}
			case lErr, ok := <-errs:
				if ok && lErr != nil {
					return lErr
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return nil
			}
			if f != nil && len(f.Data) > 0 {
				if _, wErr := out.Write(f.Data); wErr != nil {
					return wErr
				}
			}
		case lErr, ok := <-errs:
			if ok && lErr != nil {
				return lErr
			}
		case <-ctx.Done():
			return nil
		}
	}
}

// ExecTask executes cmdArgs inside the target allocation task container and returns the exit code.
func ExecTask(ctx context.Context, client *api.Client, alloc *api.Allocation, taskOverride string, tty bool, cmdArgs []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	task, err := ResolveTask(alloc, taskOverride)
	if err != nil {
		return 1, err
	}
	return client.Allocations().Exec(ctx, alloc, task, tty, cmdArgs, stdin, stdout, stderr, nil, nil)
}

// TailLines returns the trailing n newline-delimited lines of data.
func TailLines(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return data
	}
	trimmed := bytes.TrimRight(data, "\n")
	lines := bytes.Split(trimmed, []byte("\n"))
	if len(lines) <= n {
		return data
	}
	joined := bytes.Join(lines[len(lines)-n:], []byte("\n"))
	if bytes.HasSuffix(data, []byte("\n")) {
		joined = append(joined, '\n')
	}
	return joined
}

// FormatAge formats a Unix nanosecond timestamp into a compact relative age string.
func FormatAge(unixNano int64) string {
	if unixNano <= 0 {
		return "-"
	}
	d := time.Since(time.Unix(0, unixNano))
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func shortAllocID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
