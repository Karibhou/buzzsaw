package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// kubeconfigBody is a minimal kubeconfig NewAdapter can resolve.
const kubeconfigBody = `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot, namespace: tekton}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`

// kubeconfigAt is a minimal kubeconfig whose cluster points at server.
func kubeconfigAt(t *testing.T, server string) string {
	t.Helper()
	body := strings.Replace(kubeconfigBody, "https://ci.example:6443", server, 1)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if werr := os.WriteFile(path, []byte(body), 0o600); werr != nil {
		t.Fatalf("write %s: %v", path, werr)
	}
	return path
}

// TestNewAdapterBackend table-tests backend selection: the default and the
// explicit GitHub Actions path, the Tekton path with its kubeconfig, and
// the error for anything else.
func TestNewAdapterBackend(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	kc := kubeconfigAt(t, "https://ci.example:6443")
	tests := []struct {
		name    string
		backend string
		want    string
		wantErr string
	}{
		{"default", "", "github-actions", ""},
		{"github-actions", "github-actions", "github-actions", ""},
		{"tekton", "tekton", "tekton", ""},
		{"unknown", "jenkins", "", "unsupported backend"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Source{Repo: "o/r", Backend: tt.backend, Kubeconfig: kc, NoCache: true}
			ad, err := s.NewAdapter()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ad.Name() != tt.want || ad.Repo() != "o/r" {
				t.Fatalf("adapter %s on %q, want %s", ad.Name(), ad.Repo(), tt.want)
			}
		})
	}
}

// TestNewAdapterTektonKubeconfigError pins that a broken kubeconfig path
// surfaces at construction, before any run is fetched.
func TestNewAdapterTektonKubeconfigError(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	s := Source{Repo: "o/r", Backend: "tekton", Kubeconfig: "/nonexistent/kubeconfig", NoCache: true}
	_, err := s.NewAdapter()
	if err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("err = %v, want a kubeconfig error", err)
	}
}

// forgeServer serves one merged pull request, the PR state a non-GitHub PR
// source reads, and counts the reads so tests can pin that the delegate (and
// not the GitHub adapter) served them.
func forgeServer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	reads := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/o/r/pulls/7" {
			t.Errorf("unexpected forge request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads.Add(1)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, reads
}

// noGitHubToken removes every way ghactions.Token can succeed, so a path
// that still needs a GitHub token fails loudly instead of quietly finding
// one: GH_TOKEN is emptied and gh's stored credentials are isolated.
func noGitHubToken(t *testing.T) {
	t.Helper()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
}

// TestNewAdapterTektonPRSource table-tests the PR source seam: a forgejo or
// gitea source serves PR state with no GitHub token anywhere, the github
// default still needs one, the github-actions backend ignores the selection,
// and an unknown name is rejected with the supported ones listed.
func TestNewAdapterTektonPRSource(t *testing.T) {
	noGitHubToken(t)
	t.Setenv("BUZZSAW_FORGE_URL", "")
	kc := kubeconfigAt(t, "https://ci.example:6443")
	forge, _ := forgeServer(t, `{"state":"closed","merged":true}`)
	tests := []struct {
		name       string
		backend    string
		prSource   string
		forgeURL   string
		ghToken    string
		callPR     bool // read PR 7 through the adapter (forge-backed rows only)
		wantMerged bool
		wantErr    string
	}{
		{"forgejo", "tekton", "forgejo", forge.URL + "/api/v1", "", true, true, ""},
		{"gitea", "tekton", "gitea", forge.URL + "/api/v1", "", true, true, ""},
		{"forgejo without url", "tekton", "forgejo", "", "", false, false, "API base URL"},
		{"unknown pr source", "tekton", "gitlab", forge.URL + "/api/v1", "", false, false, "unsupported PR source"},
		{"github default needs a token", "tekton", "", "", "", false, false, "no GitHub token"},
		{"github-actions ignores pr source", "github-actions", "forgejo", "", "gh-token", false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GH_TOKEN", tt.ghToken)
			s := Source{Repo: "o/r", Backend: tt.backend, PRSource: tt.prSource, ForgeURL: tt.forgeURL,
				Kubeconfig: kc, NoCache: true}
			ad, err := s.NewAdapter()
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			case !tt.callPR:
				// The GitHub-backed rows would read api.github.com; the
				// seam, not the network, is what they test.
			default:
				pr, rerr := ad.PullRequest(context.Background(), 7)
				if rerr != nil {
					t.Fatal(rerr)
				}
				if pr.Merged != tt.wantMerged {
					t.Fatalf("PR 7 merged = %v, want %v", pr.Merged, tt.wantMerged)
				}
			}
		})
	}
}

// TestNewAdapterTektonForgejoNeedsNoGitHubToken pins the seam itself: with
// no GitHub token available at all, the tekton backend with a forgejo PR
// source still builds and answers PR state from the forge.
func TestNewAdapterTektonForgejoNeedsNoGitHubToken(t *testing.T) {
	noGitHubToken(t)
	t.Setenv("BUZZSAW_FORGE_URL", "")
	t.Setenv("FORGEJO_TOKEN", "forge-token")
	forge, reads := forgeServer(t, `{"state":"closed","merged":true}`)
	s := Source{Repo: "o/r", Backend: "tekton", PRSource: "forgejo", ForgeURL: forge.URL + "/api/v1",
		Kubeconfig: kubeconfigAt(t, "https://ci.example:6443"), NoCache: true}
	ad, err := s.NewAdapter()
	if err != nil {
		t.Fatal(err)
	}
	pr, err := ad.PullRequest(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !pr.Merged {
		t.Fatal("PR 7 not merged, want the forge's state")
	}
	if reads.Load() != 1 {
		t.Fatalf("forge saw %d reads, want 1", reads.Load())
	}
}

// TestNewAdapterTektonForgeTokenEnv pins the token resolution: --token-env
// wins, then the forge's default variable.
func TestNewAdapterTektonForgeTokenEnv(t *testing.T) {
	noGitHubToken(t)
	t.Setenv("BUZZSAW_FORGE_URL", "")
	t.Setenv("FORGEJO_TOKEN", "forge-token")
	var mu sync.Mutex
	auth := ""
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		fmt.Fprint(w, `{"state":"closed","merged":true}`)
	}))
	defer forge.Close()
	build := func(s Source) string {
		t.Helper()
		s.Repo, s.Backend, s.PRSource, s.ForgeURL = "o/r", "tekton", "forgejo", forge.URL+"/api/v1"
		s.Kubeconfig, s.NoCache = kubeconfigAt(t, "https://ci.example:6443"), true
		ad, err := s.NewAdapter()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ad.PullRequest(context.Background(), 7); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return auth
	}
	if got := build(Source{}); got != "token forge-token" {
		t.Errorf("Authorization = %q, want the FORGEJO_TOKEN default", got)
	}
	if got := build(Source{TokenEnv: "OTHER_TOKEN"}); got != "" {
		t.Errorf("Authorization = %q, want no header for an unset OTHER_TOKEN", got)
	}
	t.Setenv("OTHER_TOKEN", "other")
	if got := build(Source{TokenEnv: "OTHER_TOKEN"}); got != "token other" {
		t.Errorf("Authorization = %q, want the OTHER_TOKEN value", got)
	}
}

// TestValidateBackend table-tests the serve-time check: unknown names and a
// non-GitHub PR source without its API base URL fail without touching the
// cluster, while the defaults and the github-actions backend pass.
func TestValidateBackend(t *testing.T) {
	t.Setenv("BUZZSAW_FORGE_URL", "")
	tests := []struct {
		name    string
		src     Source
		wantErr string
	}{
		{"default", Source{}, ""},
		{"github-actions", Source{Backend: "github-actions"}, ""},
		{"tekton github", Source{Backend: "tekton"}, ""},
		{"tekton forgejo with url", Source{Backend: "tekton", PRSource: "forgejo", ForgeURL: "https://host/api/v1"}, ""},
		{"tekton forgejo url from env", Source{Backend: "tekton", PRSource: "forgejo"}, ""},
		{"github-actions ignores pr source", Source{Backend: "github-actions", PRSource: "forgejo"}, ""},
		{"unknown backend", Source{Backend: "jenkins"}, "unsupported backend"},
		{"unknown pr source", Source{Backend: "tekton", PRSource: "gitlab"}, "unsupported PR source"},
		{"forgejo without url", Source{Backend: "tekton", PRSource: "forgejo"}, "API base URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "tekton forgejo url from env" {
				t.Setenv("BUZZSAW_FORGE_URL", "https://host/api/v1")
			}
			err := tt.src.ValidateBackend()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// TestGithubBacked pins which sources the panel's GitHub enrichment serves:
// everything but the tekton backend on a non-GitHub forge.
func TestGithubBacked(t *testing.T) {
	tests := []struct {
		name string
		src  Source
		want bool
	}{
		{"default", Source{}, true},
		{"github-actions", Source{Backend: "github-actions"}, true},
		{"tekton default", Source{Backend: "tekton"}, true},
		{"tekton github", Source{Backend: "tekton", PRSource: "github"}, true},
		{"tekton forgejo", Source{Backend: "tekton", PRSource: "forgejo"}, false},
		{"tekton gitea", Source{Backend: "tekton", PRSource: "gitea"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.src.githubBacked(); got != tt.want {
				t.Fatalf("githubBacked = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestMeasureTektonForgejo runs the measure pipeline end to end on the
// tekton backend with a forgejo PR source: runs and jobs come from the
// cluster, merged state from the forge, and no GitHub token exists.
func TestMeasureTektonForgejo(t *testing.T) {
	noGitHubToken(t)
	t.Setenv("BUZZSAW_FORGE_URL", "")
	forge, _ := forgeServer(t, `{"state":"closed","merged":true}`)
	cluster := fakeCluster(t)
	s := Source{Repo: "o/r", Backend: "tekton", PRSource: "forgejo", ForgeURL: forge.URL + "/api/v1",
		Kubeconfig: kubeconfigAt(t, cluster.URL), NoCache: true, Since: "2026-12-19", Until: "2026-12-21"}
	rep, err := Measure(context.Background(), s, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Backend != "tekton" || rep.Repo != "o/r" {
		t.Fatalf("report backend %s on %q, want tekton on o/r", rep.Backend, rep.Repo)
	}
	if rep.Merged.Count != 1 {
		t.Fatalf("merged PR count = %d, want 1 (PR 7, merged on the forge)", rep.Merged.Count)
	}
}

// fakeCluster serves the Tekton API of one PipelineRun with one TaskRun, the
// minimum the measure pipeline reads, through a path-to-body map.
func fakeCluster(t *testing.T) *httptest.Server {
	t.Helper()
	list := map[string]string{
		"/apis/tekton.dev/v1/namespaces/tekton/pipelineruns": `{"items":[` + pipelineRunFixture + `]}`,
		"/apis/tekton.dev/v1/namespaces/tekton/taskruns":     `{"items":[` + taskRunFixture + `]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, known := list[r.URL.Path]
		if !known {
			t.Errorf("unexpected cluster request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// pipelineRunFixture is one PipelineRun of repository o/r for PR 7, and
// taskRunFixture its one TaskRun.
const (
	pipelineRunFixture = `{"metadata":{"name":"pr-1","namespace":"tekton","creationTimestamp":"2026-12-20T10:00:00Z","labels":{}},
"spec":{"pipelineRef":{"name":"ci-pipeline"},"params":[{"name":"sha","value":"sha1"},{"name":"base","value":"main"},{"name":"prs","value":"7"},{"name":"repo","value":"o/r"}]},
"status":{"conditions":[{"type":"Succeeded","status":"True","reason":"Succeeded"}]}}`

	taskRunFixture = `{"metadata":{"name":"pr-1-build","namespace":"tekton","creationTimestamp":"2026-12-20T10:00:10Z","labels":{"tekton.dev/pipelineRun":"pr-1","tekton.dev/pipelineTask":"build"}},
"spec":{"taskRef":{"name":"build"}},
"status":{"startTime":"2026-12-20T10:00:40Z","completionTime":"2026-12-20T10:10:40Z","conditions":[{"type":"Succeeded","status":"True","reason":"Succeeded"}]}}`
)
