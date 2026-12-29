package gitlab_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
)

// Live tier: runs the conformance suite and the GitLab CI trigger against a
// real GitLab. Skipped unless BUZZSAW_LIVE_GITLAB_URL (API root, for example
// http://localhost:8929/api/v4) and BUZZSAW_LIVE_GITLAB_TOKEN (an api scope
// token) are set. The workflow live.yml starts a GitLab CE container and
// exports both. Every case gets a fresh project, so cases cannot interfere.
const (
	liveURLEnv     = "BUZZSAW_LIVE_GITLAB_URL"
	liveTokenEnv   = "BUZZSAW_LIVE_GITLAB_TOKEN"
	liveBase       = "main"
	liveBranchCap  = 100
	liveTempPrefix = "buzzsaw/queue/"
	pipelineWait   = 2 * time.Minute
	pipelinePoll   = 2 * time.Second
	branchWait     = 30 * time.Second
	branchPoll     = 250 * time.Millisecond
	liveCIFile     = ".gitlab-ci.yml"
	liveCIBody     = "job:\n  script: [\"echo $BUZZSAW_SHA\"]\n"
)

type liveGL struct {
	t       *testing.T
	api     string
	token   string
	project string // numeric id, as a string
	path    string // group/project for the adapter
	files   map[int]map[string]string
	failing map[string]bool
}

func liveCall(t *testing.T, method, full, token string, in, out any) int {
	t.Helper()
	return forgetest.LiveCall(t, method, full, "PRIVATE-TOKEN", token, in, out)
}

func (g *liveGL) call(method, path string, in, out any) int {
	g.t.Helper()
	return liveCall(g.t, method, g.api+"/projects/"+g.project+path, g.token, in, out)
}

func newLiveProject(t *testing.T, api, token string, withCI bool) *liveGL {
	name := fmt.Sprintf("conf-%d", time.Now().UnixNano())
	var p struct {
		ID   int    `json:"id"`
		Path string `json:"path_with_namespace"`
	}
	liveCall(t, "POST", api+"/projects", token, map[string]any{
		"name": name, "initialize_with_readme": true, "default_branch": liveBase,
		"merge_method": "ff", "only_allow_merge_if_pipeline_succeeds": false,
		"visibility": "private",
	}, &p)
	g := &liveGL{t: t, api: api, token: token, project: fmt.Sprint(p.ID), path: p.Path,
		files: map[int]map[string]string{}, failing: map[string]bool{}}
	if withCI {
		g.commit(liveBase, map[string]string{liveCIFile: liveCIBody})
	}
	return g
}

func (g *liveGL) commit(branch string, files map[string]string) {
	var actions []map[string]string
	for p, c := range files {
		actions = append(actions, map[string]string{"action": "create", "file_path": p, "content": c})
	}
	g.call("POST", "/repository/commits", map[string]any{"branch": branch, "commit_message": "change " + branch, "actions": actions}, nil)
}

// createBranch creates a branch at the base and waits, bounded, until GitLab
// serves it. A write straight after the create can fail with HTTP 400 "You can
// only create or edit files when you are on a branch" while GitLab has not yet
// registered the new branch name. A wait is logged so a slow GitLab is visible.
func (g *liveGL) createBranch(branch string) {
	g.t.Helper()
	g.call("POST", "/repository/branches", map[string]string{"branch": branch, "ref": liveBase}, nil)
	start := time.Now()
	deadline := start.Add(branchWait)
	for {
		if g.call("GET", "/repository/branches/"+url.PathEscape(branch), nil, nil) == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("branch %s not visible %s after it was created", branch, branchWait)
		}
		time.Sleep(branchPoll)
	}
	if waited := time.Since(start); waited >= branchPoll {
		g.t.Logf("branch %s became visible after %s", branch, waited.Round(time.Millisecond))
	}
}

func (g *liveGL) addQueuedPR(n int, files map[string]string) string {
	branch := fmt.Sprintf("mr-%d", n)
	g.createBranch(branch)
	g.commit(branch, files)
	var mr struct {
		IID int    `json:"iid"`
		SHA string `json:"sha"`
	}
	g.call("POST", "/merge_requests", map[string]any{"source_branch": branch, "target_branch": liveBase,
		"title": fmt.Sprintf("change %d", n), "labels": "queue"}, &mr)
	// A fresh project numbers merge requests from 1 and the suite does too.
	if mr.IID != n {
		g.t.Fatalf("MR iid %d != requested %d", mr.IID, n)
	}
	g.files[n] = files
	for p, c := range files {
		if c == fake.FailMarker {
			g.failing[p] = true
		}
	}
	return mr.SHA
}

func (g *liveGL) fileAt(path, ref string) (string, bool) {
	var raw []byte
	if g.call("GET", "/repository/files/"+url.PathEscape(path)+"/raw?ref="+url.QueryEscape(ref), nil, &raw) != http.StatusOK {
		return "", false
	}
	return string(raw), true
}

func (g *liveGL) finishCI() {
	var bs []struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	g.call("GET", fmt.Sprintf("/repository/branches?search=%s&per_page=%d", url.QueryEscape("^"+liveTempPrefix), liveBranchCap), nil, &bs)
	for _, b := range bs {
		state := "success"
		for p := range g.failing {
			if _, ok := g.fileAt(p, b.Commit.ID); ok {
				state = "failed"
			}
		}
		g.call("POST", fmt.Sprintf("/statuses/%s?state=%s&name=ci", b.Commit.ID, state), nil, nil)
		g.awaitPipeline(b.Commit.ID)
	}
}

// awaitPipeline waits for GitLab to fold the posted commit status into the
// pipeline status asynchronously, so FinishCI returns only once CI is final.
func (g *liveGL) awaitPipeline(sha string) {
	deadline := time.Now().Add(pipelineWait)
	for time.Now().Before(deadline) {
		var ps []struct{ Status string }
		g.call("GET", "/pipelines?sha="+sha, nil, &ps)
		if len(ps) > 0 && (ps[0].Status == "success" || ps[0].Status == "failed") {
			return
		}
		time.Sleep(pipelinePoll)
	}
	g.t.Fatalf("pipeline for %s never became final", sha)
}

func (g *liveGL) merged(n int) bool {
	for p, want := range g.files[n] {
		if got, ok := g.fileAt(p, liveBase); !ok || got != want {
			return false
		}
	}
	return true
}

func (g *liveGL) setHold(n int, hold bool) {
	key := "add_labels"
	if !hold {
		key = "remove_labels"
	}
	g.call("PUT", fmt.Sprintf("/merge_requests/%d", n), map[string]string{key: "hold"}, nil)
}

func liveEnv(t *testing.T) (api, token string) {
	api, token = os.Getenv(liveURLEnv), os.Getenv(liveTokenEnv)
	if api == "" || token == "" {
		t.Skipf("set %s and %s to run against a live GitLab", liveURLEnv, liveTokenEnv)
	}
	return api, token
}

func TestLiveGitLabConforms(t *testing.T) {
	api, token := liveEnv(t)
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		g := newLiveProject(t, api, token, false)
		return forgetest.Harness{
			Forge: gitlab.New(gitlab.Config{BaseURL: api, Token: token, Repo: g.path, Log: t.Logf}),
			Base:  liveBase, AddQueuedPR: g.addQueuedPR, SetHold: g.setHold,
			ExternalPush: func(files map[string]string) { g.commit(liveBase, files) },
			FinishCI:     g.finishCI, Merged: g.merged,
		}
	})
}

// TestLiveGitLabTriggerCreatesPipeline proves the pipelines-API trigger
// against a real GitLab: a pipeline appears on the temporary ref carrying the
// BUZZSAW_* variables. No runner is needed; creation is what is verified.
func TestLiveGitLabTriggerCreatesPipeline(t *testing.T) {
	api, token := liveEnv(t)
	g := newLiveProject(t, api, token, true)
	const ref, sha, prs = liveTempPrefix + "trig", "0123456789abcdef", "7,8"
	g.createBranch(ref)
	err := citrigger.GitLab{Project: g.path, Token: token, BaseURL: api}.Trigger(context.Background(),
		citrigger.Target{Ref: ref, SHA: sha, Base: liveBase, PRs: []int{7, 8}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(pipelineWait)
	for {
		var ps []struct {
			ID     int    `json:"id"`
			Source string `json:"source"`
		}
		g.call("GET", "/pipelines?ref="+url.QueryEscape(ref), nil, &ps)
		for _, p := range ps {
			var vars []struct{ Key, Value string }
			g.call("GET", fmt.Sprintf("/pipelines/%d/variables", p.ID), nil, &vars)
			got := map[string]string{}
			for _, v := range vars {
				got[strings.ToUpper(v.Key)] = v.Value
			}
			if got["BUZZSAW_SHA"] == sha && got["BUZZSAW_BASE"] == liveBase && got["BUZZSAW_PRS"] == prs {
				t.Logf("pipeline %d created on %s with the BUZZSAW_* variables (measured)", p.ID, ref)
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pipeline with the expected variables on %s; saw %d", ref, len(ps))
		}
		time.Sleep(pipelinePoll)
	}
}
