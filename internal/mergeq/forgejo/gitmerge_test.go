package forgejo_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgejo"
)

const (
	gitTestBatch = "buzzsaw/queue/t-1"
	pr1, pr2     = 1, 2
	prConflictA  = 3
	prConflictB  = 4
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	args = append([]string{"-C", dir}, args...)
	if strings.HasSuffix(dir, ".git") {
		args = append([]string{"--git-dir=" + dir}, args[2:]...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitRemote builds a bare remote with main and one branch per name, each a
// single commit on top of main that writes the given file content.
func gitRemote(t *testing.T) (remote string, tips map[string]string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	runGit(t, root, "init", "-q", "-b", "main", work)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "base\n")
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-q", "-m", "base")
	tips = map[string]string{"main": runGit(t, work, "rev-parse", "HEAD")}
	for _, b := range []struct{ name, file, body string }{
		{"p1", "f1.txt", "1\n"}, {"p2", "f2.txt", "2\n"}, {"p3", "a.txt", "x\n"}, {"p4", "a.txt", "y\n"},
	} {
		runGit(t, work, "checkout", "-q", "-b", b.name, "main")
		write(b.file, b.body)
		runGit(t, work, "add", "-A")
		runGit(t, work, "commit", "-q", "-m", b.name)
		tips[b.name] = runGit(t, work, "rev-parse", "HEAD")
	}
	remote = filepath.Join(root, "remote.git")
	runGit(t, root, "clone", "-q", "--bare", work, remote)
	runGit(t, remote, "config", "uploadpack.allowAnySHA1InWant", "true")
	return remote, tips
}

func TestGitMergeBuildsBatchWithoutPullRequests(t *testing.T) {
	tests := []struct {
		name     string
		parent   string
		members  []string
		wantPR   int // conflicting member, 0 for none
		wantFile map[string]bool
		pushed   bool
	}{
		{name: "two clean members", parent: "main", members: []string{"p1", "p2"}, wantFile: map[string]bool{"f1.txt": true, "f2.txt": true}, pushed: true},
		{name: "conflict names the second member", parent: "main", members: []string{"p3", "p4"}, wantPR: prConflictB},
		{name: "contained member is skipped", parent: "p1", members: []string{"p1", "p2"}, wantFile: map[string]bool{"f1.txt": true, "f2.txt": true}, pushed: true},
	}
	numbers := map[string]int{"p1": pr1, "p2": pr2, "p3": prConflictA, "p4": prConflictB}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			remote, tips := gitRemote(t)
			e := newEnv(t, "forgejo")
			fj := forgejo.New(forgejo.Config{BaseURL: e.srv.URL + "/api/v1", Repo: "o/r", GitMerge: true,
				GitDir: filepath.Join(t.TempDir(), "scratch.git"), GitRemote: remote, RetryPause: time.Millisecond})
			var members []forge.PR
			for _, m := range tc.members {
				members = append(members, forge.PR{Number: numbers[m], HeadSHA: tips[m]})
			}
			sha, err := fj.CreateTempRef(context.Background(), gitTestBatch, tips[tc.parent], members)
			if tc.wantPR != 0 {
				var ce *forge.ConflictError
				if !errors.As(err, &ce) || ce.PR != tc.wantPR {
					t.Fatalf("err = %v, want conflict on #%d", err, tc.wantPR)
				}
				if out, err := exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "-q", "refs/heads/"+gitTestBatch).CombinedOutput(); err == nil {
					t.Fatalf("conflicted batch was pushed: %s", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := runGit(t, remote, "rev-parse", "refs/heads/"+gitTestBatch); got != sha {
				t.Fatalf("pushed tip %s, returned %s", got, sha)
			}
			for f, want := range tc.wantFile {
				if _, err := exec.Command("git", "--git-dir", remote, "cat-file", "-e", sha+":"+f).CombinedOutput(); (err == nil) != want {
					t.Fatalf("file %s present = %v, want %v", f, err == nil, want)
				}
			}
			if got := runGit(t, remote, "rev-list", "--count", "--merges", tips["main"]+".."+sha); got != "1" && tc.parent == "p1" || got != "2" && tc.parent == "main" {
				t.Fatalf("merge commits = %s", got)
			}
			if e.m.merges != 0 || len(e.f.Refs()) > 1 {
				t.Fatalf("host API used: merges=%d refs=%v", e.m.merges, e.f.Refs())
			}
		})
	}
}

func TestGitMergeFallsBackToPullRequestsWhenGitFails(t *testing.T) {
	e := newEnv(t, "forgejo")
	h := harness(e)
	h.AddQueuedPR(1, map[string]string{"a": "1"})
	fj := forgejo.New(forgejo.Config{BaseURL: e.srv.URL + "/api/v1", Repo: "o/r", GitMerge: true,
		GitDir: filepath.Join(t.TempDir(), "scratch.git"), GitRemote: filepath.Join(t.TempDir(), "missing.git"), RetryPause: time.Millisecond})
	prs, _ := fj.ListQueued(context.Background(), "main")
	tip, _ := fj.BaseTip(context.Background(), "main")
	if _, err := fj.CreateTempRef(context.Background(), gitTestBatch, tip, prs); err != nil {
		t.Fatal(err)
	}
	if e.m.merges == 0 {
		t.Fatal("expected the pull request path after the git failure")
	}
}
