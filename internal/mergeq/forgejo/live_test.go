package forgejo_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgejo"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
)

// Live tier: runs the conformance suite against a real Forgejo or Gitea. It is
// skipped unless BUZZSAW_LIVE_FORGE_URL (API root, e.g. http://localhost:3000/api/v1),
// BUZZSAW_LIVE_FORGE_USER and BUZZSAW_LIVE_FORGE_TOKEN are set. The CI job
// "forge-live" starts the containers and exports them. Every case gets a fresh
// repository owned by the user, so cases cannot interfere.
const (
	liveURLEnv    = "BUZZSAW_LIVE_FORGE_URL"
	liveUserEnv   = "BUZZSAW_LIVE_FORGE_USER"
	liveTokenEnv  = "BUZZSAW_LIVE_FORGE_TOKEN"
	liveKindEnv   = "BUZZSAW_LIVE_FORGE_KIND"
	liveBase      = "main"
	liveLabelHue  = "#0e8a16"
	liveBranchCap = 100
	liveTempPfx   = "buzzsaw/queue/"
)

type liveHost struct {
	t       *testing.T
	api     string
	repo    string
	token   string
	failing map[string]bool // files the suite marked as failing, to answer FinishCI
	files   map[int]map[string]string
	labels  map[string]int64
}

func (h *liveHost) call(method, path string, in, out any) int {
	h.t.Helper()
	full := h.api + "/repos/" + h.repo + path
	return forgetest.LiveCall(h.t, method, full, "Authorization", "token "+h.token, in, out)
}

func (h *liveHost) ensureLabel(name string) int64 {
	if id, ok := h.labels[name]; ok {
		return id
	}
	var l struct {
		ID int64 `json:"id"`
	}
	h.call("POST", "/labels", map[string]string{"name": name, "color": liveLabelHue}, &l)
	h.labels[name] = l.ID
	return l.ID
}

func newLiveRepo(t *testing.T, api, user, token string) *liveHost {
	name := fmt.Sprintf("conf-%d", time.Now().UnixNano())
	forgetest.LiveCall(t, "POST", api+"/user/repos", "Authorization", "token "+token,
		map[string]any{"name": name, "auto_init": true, "default_branch": liveBase}, nil)
	h := &liveHost{t: t, api: api, repo: user + "/" + name, token: token,
		failing: map[string]bool{}, files: map[int]map[string]string{}, labels: map[string]int64{}}
	h.call("PATCH", "", map[string]any{"has_pull_requests": true, "allow_merge_commits": true,
		"allow_fast_forward_only_merge": true}, nil)
	return h
}

func (h *liveHost) commitFiles(branch string, files map[string]string) {
	var ops []map[string]string
	for p, c := range files {
		ops = append(ops, map[string]string{"operation": "create", "path": p,
			"content": base64.StdEncoding.EncodeToString([]byte(c))})
	}
	h.call("POST", "/contents", map[string]any{"branch": branch, "message": "change " + branch, "files": ops}, nil)
}

func (h *liveHost) addQueuedPR(n int, files map[string]string) string {
	branch := fmt.Sprintf("pr-%d", n)
	h.call("POST", "/branches", map[string]string{"new_branch_name": branch, "old_branch_name": liveBase}, nil)
	h.commitFiles(branch, files)
	var pr struct {
		Number int `json:"number"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	h.call("POST", "/pulls", map[string]any{"head": branch, "base": liveBase, "title": fmt.Sprintf("change %d", n)}, &pr)
	// A fresh repo numbers PRs from 1 and the suite does too; fail loudly otherwise.
	if pr.Number != n {
		h.t.Fatalf("PR number %d != requested %d", pr.Number, n)
	}
	h.call("POST", fmt.Sprintf("/issues/%d/labels", n), map[string][]int64{"labels": {h.ensureLabel("queue")}}, nil)
	h.files[n] = files
	for p, c := range files {
		if c == fake.FailMarker {
			h.failing[p] = true
		}
	}
	return pr.Head.SHA
}

func (h *liveHost) finishCI() {
	var bs []struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	h.call("GET", fmt.Sprintf("/branches?limit=%d", liveBranchCap), nil, &bs)
	for _, b := range bs {
		if !strings.HasPrefix(b.Name, liveTempPfx) {
			continue
		}
		state := "success"
		for p := range h.failing {
			if h.call("GET", "/contents/"+url.PathEscape(p)+"?ref="+b.Commit.ID, nil, nil) == http.StatusOK {
				state = "failure"
			}
		}
		h.call("POST", "/statuses/"+b.Commit.ID, map[string]string{"state": state, "context": "ci"}, nil)
	}
}

func (h *liveHost) merged(n int) bool {
	for p, want := range h.files[n] {
		var c struct {
			Content string `json:"content"`
		}
		if h.call("GET", "/contents/"+url.PathEscape(p)+"?ref="+liveBase, nil, &c) != http.StatusOK {
			return false
		}
		got, _ := base64.StdEncoding.DecodeString(strings.ReplaceAll(c.Content, "\n", ""))
		if string(got) != want {
			return false
		}
	}
	return true
}

func (h *liveHost) setHold(n int, hold bool) {
	id := h.ensureLabel("hold")
	if hold {
		h.call("POST", fmt.Sprintf("/issues/%d/labels", n), map[string][]int64{"labels": {id}}, nil)
		return
	}
	h.call("DELETE", fmt.Sprintf("/issues/%d/labels/%d", n, id), nil, nil)
}

func TestLiveForgejoGiteaConforms(t *testing.T) {
	api, user, token := os.Getenv(liveURLEnv), os.Getenv(liveUserEnv), os.Getenv(liveTokenEnv)
	if api == "" || user == "" || token == "" {
		t.Skipf("set %s, %s and %s to run against a live host", liveURLEnv, liveUserEnv, liveTokenEnv)
	}
	kind := os.Getenv(liveKindEnv)
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		h := newLiveRepo(t, api, user, token)
		return forgetest.Harness{
			Forge: forgejo.New(forgejo.Config{Kind: kind, BaseURL: api, Token: token, Repo: h.repo}),
			Base:  liveBase, AddQueuedPR: h.addQueuedPR, SetHold: h.setHold,
			ExternalPush: func(files map[string]string) { h.commitFiles(liveBase, files) },
			FinishCI:     h.finishCI, Merged: h.merged,
		}
	})
}
