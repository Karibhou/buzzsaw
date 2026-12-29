// Package tekton implements ci.Adapter on Tekton PipelineRun and TaskRun
// custom resources, read from the Kubernetes API of the cluster that runs
// the pipelines. Those resources carry run state only, so the PR half of
// the contract (merged state, changed files) is delegated to the forge
// that hosts the repository; see PRSource.
package tekton

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/panics"
)

// Listing behavior constants: the default page ceiling for a run list and
// how many TaskRun lists are fetched at once.
const (
	defaultPages = 50
	fetchWorkers = 8
)

// Labels and params the adapter reads. The buzzsaw Tekton trigger sets the
// params (docs/ci-triggers.md: sha, ref, base, prs, repo); Pipelines as
// Code labels the PipelineRun it starts. Both are best effort: a run that
// carries neither leaves the field it feeds empty.
const (
	paramSHA   = "sha"
	paramBase  = "base"
	paramPRs   = "prs"
	paramRepo  = "repo"
	paramRef   = "ref"
	labelSHA   = "pipelinesascode.tekton.dev/sha"
	labelTitle = "pipelinesascode.tekton.dev/sha-title"
	labelEvent = "pipelinesascode.tekton.dev/event-type"
	labelBase  = "pipelinesascode.tekton.dev/target-branch"
	labelRepo  = "pipelinesascode.tekton.dev/repository-url"
	// Tekton's own labels: the pipeline a run executed and, on a TaskRun,
	// the owning PipelineRun and pipeline task.
	labelPipeline     = "tekton.dev/pipeline"
	labelPipelineRun  = "tekton.dev/pipelineRun"
	labelPipelineTask = "tekton.dev/pipelineTask"
	// refsHeadsPrefix and queueRefPrefix recognize a buzzsaw queue batch
	// branch, which reads as a merge group.
	refsHeadsPrefix = "refs/heads/"
	queueRefPrefix  = "buzzsaw/queue/"
	// succeededCondition is the Tekton condition type both PipelineRuns and
	// TaskRuns report their verdict in.
	succeededCondition = "Succeeded"
)

// prNumberLabels are the label keys that may carry the PR number of a
// Pipelines as Code run.
var prNumberLabels = []string{"pipelinesascode.tekton.dev/pull-request", "pipelinesascode.tekton.dev/original-pr-number"}

const (
	// statusCompleted is the native TaskRun state once it finished.
	statusCompleted = "completed"
)

// PRSource serves the PR half of the ci.Adapter contract: merged state and
// changed files. Tekton custom resources do not carry them, so the adapter
// delegates these two calls to the forge that hosts the repository (the
// GitHub adapter, wired by internal/app).
type PRSource interface {
	PullRequest(ctx context.Context, number int) (ci.PullRequest, error)
	PullRequestFiles(ctx context.Context, number int) ([]string, error)
}

// Options configure New.
type Options struct {
	// Kubeconfig is the kubeconfig path; empty uses KUBECONFIG, then
	// ~/.kube/config, then the in-cluster service account config.
	Kubeconfig string
	// Namespace lists PipelineRuns in this namespace; empty uses the
	// kubeconfig context's namespace, else "default".
	Namespace string
	// Server, Token and HTTP override the kubeconfig-derived connection,
	// so tests can point the adapter at a fake API server.
	Server string
	Token  string
	HTTP   *http.Client
	// PRs serves PullRequest and PullRequestFiles; without it those calls
	// fail with an error naming what is missing.
	PRs PRSource
}

// Adapter reads Tekton pipeline history for one repository.
type Adapter struct {
	repo string
	ns   string
	cl   *client
	prs  PRSource
}

// New builds the adapter for repo ("owner/name") with a read-only client
// for the cluster's Tekton API.
func New(repo string, o Options) (*Adapter, error) {
	server, token, httpCl, ns := o.Server, o.Token, o.HTTP, o.Namespace
	if server == "" {
		cfg, err := loadRestConfig(o.Kubeconfig, o.Namespace)
		if err != nil {
			return nil, err
		}
		server, token, ns = cfg.server, cfg.token, cfg.namespace
		if httpCl == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.TLSClientConfig = cfg.tls
			httpCl = &http.Client{Timeout: requestTimeout, Transport: tr}
		}
	}
	if httpCl == nil {
		httpCl = &http.Client{Timeout: requestTimeout}
	}
	if ns == "" {
		ns = defaultNamespace
	}
	return &Adapter{repo: repo, ns: ns, cl: &client{server: server, token: token, http: httpCl}, prs: o.PRs}, nil
}

// Name implements ci.Adapter.
func (a *Adapter) Name() string { return "tekton" }

// Repo implements ci.Adapter.
func (a *Adapter) Repo() string { return a.repo }

// ListedEvents implements ci.EventScope: ListRuns lists runs that carry a
// pull request reference, whatever event started them: PR runs and buzzsaw
// queue batches.
func (a *Adapter) ListedEvents() []string { return []string{ci.EventPullRequest, ci.EventMergeGroup} }

// pipelineRun is the Tekton PipelineRun custom resource, as far as the
// adapter reads it.
type pipelineRun struct {
	Metadata struct {
		Name              string            `json:"name"`
		Namespace         string            `json:"namespace"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		Labels            map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		PipelineRef *struct {
			Name string `json:"name"`
		} `json:"pipelineRef"`
		Params []param `json:"params"`
	} `json:"spec"`
	Status struct {
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

// taskRun is the Tekton TaskRun custom resource, as far as the adapter
// reads it. Matrix instances of one pipeline task arrive as separate
// TaskRuns sharing the pipelineTask label.
type taskRun struct {
	Metadata struct {
		Name              string            `json:"name"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		Labels            map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		TaskRef *struct {
			Name string `json:"name"`
		} `json:"taskRef"`
	} `json:"spec"`
	Status struct {
		StartTime      *time.Time  `json:"startTime"`
		CompletionTime *time.Time  `json:"completionTime"`
		Conditions     []condition `json:"conditions"`
	} `json:"status"`
}

// condition is one entry of a resource's status.conditions.
type condition struct {
	Type   string `json:"type"`
	Status string `json:"status"` // "True", "False" or "Unknown"
	Reason string `json:"reason"`
}

// param is one spec param; Tekton values are strings, or arrays of strings
// for array params.
type param struct {
	Name  string          `json:"name"`
	Value json.RawMessage `json:"value"`
}

// stringVal decodes the param value: a plain string, or an array joined
// with commas.
func (p param) stringVal() string {
	var s string
	if json.Unmarshal(p.Value, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(p.Value, &list) == nil {
		return strings.Join(list, ",")
	}
	return ""
}

// paramValue reads one spec param of a PipelineRun.
func paramValue(pr pipelineRun, name string) string {
	for _, p := range pr.Spec.Params {
		if p.Name == name {
			return p.stringVal()
		}
	}
	return ""
}

// ListRuns implements ci.Adapter: completed runs that carry a pull request
// reference, one ci.Job per TaskRun.
func (a *Adapter) ListRuns(ctx context.Context, q ci.Query) ([]ci.Run, error) {
	pages := q.MaxPages
	if pages <= 0 {
		pages = defaultPages
	}
	all, err := list[pipelineRun](ctx, a.cl, a.ns, resourcePipelineRuns, pages, nil)
	if err != nil {
		return nil, err
	}
	kept := make([]pipelineRun, 0, len(all))
	for _, pr := range all {
		if a.selects(pr, q) {
			kept = append(kept, pr)
		}
	}
	out := make([]ci.Run, len(kept))
	errs := make([]error, len(kept))
	var wg sync.WaitGroup
	sem := make(chan struct{}, fetchWorkers)
	for i := range kept {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// A panic in this worker is not the caller's goroutine, so it
			// must not kill the process; it flows out as this slot's error.
			defer panics.Recover(&errs[i], "task runs for "+kept[i].Metadata.Name)
			trs, err := list[taskRun](ctx, a.cl, a.ns, resourceTaskRuns, defaultPages, url.Values{
				"labelSelector": {labelPipelineRun + "=" + kept[i].Metadata.Name},
			})
			if err != nil {
				errs[i] = err
				return
			}
			out[i] = toRun(kept[i], trs)
		}()
	}
	wg.Wait()
	if err := panics.First(nil, errs...); err != nil {
		return nil, err
	}
	numberAttempts(out)
	if q.Branch == "" {
		return out, nil
	}
	var filtered []ci.Run
	for _, r := range out {
		for _, pr := range r.PRs {
			if pr.BaseRef == q.Branch {
				filtered = append(filtered, r)
				break
			}
		}
	}
	return filtered, nil
}

// selects reports whether one PipelineRun belongs in a ListRuns answer: it
// must be terminal (its Succeeded condition is True or False), created
// inside the query window, attributed to this adapter's repository, and
// carry a pull request reference.
func (a *Adapter) selects(pr pipelineRun, q ci.Query) bool {
	if _, ok := conclusionFromConditions(pr.Status.Conditions); !ok {
		return false
	}
	if !q.Since.IsZero() && pr.Metadata.CreationTimestamp.Before(q.Since) {
		return false
	}
	if !q.Until.IsZero() && pr.Metadata.CreationTimestamp.After(q.Until) {
		return false
	}
	if !a.repoMatches(pr) {
		return false
	}
	return len(prRefs(pr)) > 0
}

// repoMatches reports whether the PipelineRun belongs to the adapter's
// repository: the repo param of the buzzsaw trigger, or the Pipelines as
// Code repository URL label. A run that names no repository cannot be
// attributed, so it is kept rather than dropped.
func (a *Adapter) repoMatches(pr pipelineRun) bool {
	for _, marker := range []string{paramValue(pr, paramRepo), pr.Metadata.Labels[labelRepo]} {
		if marker == "" {
			continue
		}
		return sameRepo(marker, a.repo)
	}
	return true
}

// sameRepo compares a repository marker (an OWNER/REPO string, or a URL
// ending in OWNER/REPO) with the adapter's OWNER/REPO.
func sameRepo(marker, repo string) bool {
	marker = strings.TrimSuffix(strings.TrimSpace(marker), ".git")
	return marker == repo || strings.HasSuffix(marker, "/"+repo)
}

// toRun maps one PipelineRun and its TaskRuns onto ci.Run.
func toRun(pr pipelineRun, trs []taskRun) ci.Run {
	refs := prRefs(pr)
	run := ci.Run{
		ID:          runID(pr.Metadata.Namespace, pr.Metadata.Name),
		Workflow:    workflowName(pr),
		HeadSHA:     headSHA(pr),
		CreatedAt:   pr.Metadata.CreationTimestamp,
		PRs:         refs,
		Event:       runEvent(pr, len(refs)),
		HeadMessage: strings.TrimSpace(pr.Metadata.Labels[labelTitle]),
		Jobs:        jobsFromTaskRuns(trs),
	}
	if c, ok := conclusionFromConditions(pr.Status.Conditions); ok {
		run.Conclusion = c
	}
	return run
}

// runID is the stable numeric identity of one PipelineRun: the FNV-1a hash
// of namespace and name, masked non-negative. Tekton has no numeric ids.
func runID(namespace, name string) int64 {
	const positiveMask = ^uint64(0) >> 1
	h := fnv.New64a()
	h.Write([]byte(namespace))
	h.Write([]byte("/"))
	h.Write([]byte(name))
	return int64(h.Sum64() & positiveMask)
}

// workflowName is the pipeline the run executed: the pipelineRef, else the
// tekton.dev/pipeline label, else the PipelineRun's own name.
func workflowName(pr pipelineRun) string {
	if pr.Spec.PipelineRef != nil && pr.Spec.PipelineRef.Name != "" {
		return pr.Spec.PipelineRef.Name
	}
	if n := pr.Metadata.Labels[labelPipeline]; n != "" {
		return n
	}
	return pr.Metadata.Name
}

// headSHA reads the head commit the run checked out: the sha param of the
// buzzsaw trigger, else the Pipelines as Code sha label.
func headSHA(pr pipelineRun) string {
	if s := paramValue(pr, paramSHA); s != "" {
		return s
	}
	return pr.Metadata.Labels[labelSHA]
}

// prRefs reads the pull request references a PipelineRun carries: the prs
// param of the buzzsaw trigger (a comma separated list), else the
// Pipelines as Code pull request labels. The base ref comes from the
// trigger's base param, else the Pipelines as Code target branch.
func prRefs(pr pipelineRun) []ci.PRRef {
	base := prBase(pr)
	var out []ci.PRRef
	for _, n := range parseNums(paramValue(pr, paramPRs)) {
		out = append(out, ci.PRRef{Number: n, BaseRef: base})
	}
	if len(out) > 0 {
		return out
	}
	for _, label := range prNumberLabels {
		if n, err := strconv.Atoi(strings.TrimSpace(pr.Metadata.Labels[label])); err == nil && n > 0 {
			return []ci.PRRef{{Number: n, BaseRef: base}}
		}
	}
	return nil
}

// prBase reads the base branch of the PRs a run carried.
func prBase(pr pipelineRun) string {
	if s := paramValue(pr, paramBase); s != "" {
		return s
	}
	return pr.Metadata.Labels[labelBase]
}

// parseNums splits a comma separated list of positive integers.
func parseNums(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(f)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// runEvent names the trigger: a buzzsaw queue batch branch reads as a
// merge group, else the Pipelines as Code event type passes through, else
// a run with a PR reference is a pull_request and anything else a push.
func runEvent(pr pipelineRun, refs int) string {
	for _, ref := range []string{paramValue(pr, paramRef), pr.Metadata.Labels[labelBase]} {
		if strings.HasPrefix(strings.TrimPrefix(ref, refsHeadsPrefix), queueRefPrefix) {
			return ci.EventMergeGroup
		}
	}
	if e := pr.Metadata.Labels[labelEvent]; e != "" {
		return e
	}
	if refs > 0 {
		return ci.EventPullRequest
	}
	return "push"
}

// jobsFromTaskRuns maps TaskRuns to jobs. Queue time is the TaskRun's
// creation-to-start wait, the ci.Job.QueueSeconds contract. Matrix
// instances share the pipelineTask label, so same-named tasks beyond the
// first get an ordinal suffix to keep job identities distinct.
func jobsFromTaskRuns(trs []taskRun) []ci.Job {
	jobs := make([]ci.Job, 0, len(trs))
	seen := map[string]int{}
	for _, tr := range trs {
		name := taskName(tr)
		seen[name]++
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s (%d)", name, n)
		}
		j := ci.Job{Name: name, CreatedAt: tr.Metadata.CreationTimestamp}
		switch {
		case tr.Status.CompletionTime != nil:
			j.Status, j.CompletedAt = statusCompleted, *tr.Status.CompletionTime
		case tr.Status.StartTime != nil:
			j.Status = ci.StatusInProgress
		default:
			j.Status = ci.StatusQueued
		}
		if tr.Status.StartTime != nil {
			j.StartedAt = *tr.Status.StartTime
		}
		if c, ok := conclusionFromConditions(tr.Status.Conditions); ok {
			j.Conclusion = c
		}
		jobs = append(jobs, j)
	}
	return jobs
}

// taskName is the job name: the pipelineTask label Tekton sets on TaskRuns
// a PipelineRun owns, else the taskRef, else the TaskRun's own name.
func taskName(tr taskRun) string {
	if n := tr.Metadata.Labels[labelPipelineTask]; n != "" {
		return n
	}
	if tr.Spec.TaskRef != nil && tr.Spec.TaskRef.Name != "" {
		return tr.Spec.TaskRef.Name
	}
	return tr.Metadata.Name
}

// conclusionFromConditions maps the Tekton Succeeded condition onto the
// shared ci conclusions. ok is false while the resource is not terminal:
// the condition is absent or its status is Unknown.
func conclusionFromConditions(conds []condition) (string, bool) {
	for _, c := range conds {
		if c.Type != succeededCondition {
			continue
		}
		switch c.Status {
		case "True":
			return ci.ConclusionSuccess, true
		case "False":
			return failedConclusion(c.Reason), true
		}
	}
	return "", false
}

// failedConclusion classifies one terminal failure by its reason: a
// cancellation, a timeout, or an ordinary failure.
func failedConclusion(reason string) string {
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "cancel"):
		return ci.ConclusionCancelled
	case strings.Contains(r, "timeout"), strings.Contains(r, "timedout"):
		return ci.ConclusionTimedOut
	}
	return ci.ConclusionFailure
}

// numberAttempts assigns attempt numbers: runs of the same head SHA and
// pipeline, ordered by creation, count 1, 2, ..., so a rerun of one SHA
// reads as a later attempt the way run_attempt does on GitHub. A first
// attempt outside the listed window is not visible to the listing, so the
// window's earliest run of a head always reads as attempt 1.
func numberAttempts(runs []ci.Run) {
	type key struct{ sha, workflow string }
	idx := make([]int, len(runs))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(x, y int) bool {
		a, b := runs[idx[x]], runs[idx[y]]
		if a.HeadSHA != b.HeadSHA {
			return a.HeadSHA < b.HeadSHA
		}
		if a.Workflow != b.Workflow {
			return a.Workflow < b.Workflow
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	seen := map[key]int{}
	for _, i := range idx {
		k := key{runs[i].HeadSHA, runs[i].Workflow}
		seen[k]++
		runs[i].Attempt = seen[k]
	}
}

// PullRequest implements ci.Adapter by delegating to the forge: Tekton
// custom resources do not carry PR merge state.
func (a *Adapter) PullRequest(ctx context.Context, number int) (ci.PullRequest, error) {
	if a.prs == nil {
		return ci.PullRequest{}, fmt.Errorf("tekton: pull request %d: PR state lives on the forge, not in Tekton, and no forge delegate is configured", number)
	}
	return a.prs.PullRequest(ctx, number)
}

// PullRequestFiles implements ci.Adapter by delegating to the forge.
func (a *Adapter) PullRequestFiles(ctx context.Context, number int) ([]string, error) {
	if a.prs == nil {
		return nil, fmt.Errorf("tekton: pull request %d: PR state lives on the forge, not in Tekton, and no forge delegate is configured", number)
	}
	return a.prs.PullRequestFiles(ctx, number)
}
