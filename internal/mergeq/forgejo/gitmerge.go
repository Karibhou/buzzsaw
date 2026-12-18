package forgejo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

const (
	gitBin       = "git"
	gitIdentity  = "buzzsaw"
	gitEmail     = "buzzsaw@localhost"
	gitConflict  = 1 // git merge-tree exit status for a conflicted merge
	gitScratchDi = "buzzsaw-gitmerge-"
	apiPathMark  = "/api/"
)

// cloneURL is the remote used for git fetch and push: GitRemote, else the
// repository URL derived from the API root.
func (f *Forge) cloneURL() string {
	if f.c.GitRemote != "" {
		return f.c.GitRemote
	}
	host, _, _ := strings.Cut(f.c.BaseURL, apiPathMark)
	return strings.TrimRight(host, "/") + "/" + f.c.Repo + ".git"
}

// gitRepo returns the shared bare repository used as an object store,
// creating it on first use.
func (f *Forge) gitRepo(ctx context.Context) (string, error) {
	f.gitMu.Lock()
	defer f.gitMu.Unlock()
	if f.gitDir != "" {
		return f.gitDir, nil
	}
	dir := f.c.GitDir
	if dir == "" {
		d, err := os.MkdirTemp("", gitScratchDi)
		if err != nil {
			return "", err
		}
		dir = d
	}
	for _, args := range [][]string{{"init", "--bare", "-q", dir}, {"--git-dir=" + dir, "config", "gc.auto", "0"}} {
		if _, _, err := f.git(ctx, "", args...); err != nil {
			return "", err
		}
	}
	f.gitDir = dir
	return dir, nil
}

// git runs one git command and returns stdout and the exit status. The token
// travels in the environment, not in the arguments.
func (f *Forge) git(ctx context.Context, dir string, args ...string) (string, int, error) {
	if dir != "" {
		args = append([]string{"--git-dir=" + dir}, args...)
	}
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+gitIdentity, "GIT_AUTHOR_EMAIL="+gitEmail,
		"GIT_COMMITTER_NAME="+gitIdentity, "GIT_COMMITTER_EMAIL="+gitEmail)
	if f.c.Token != "" {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: token "+f.c.Token)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), ee.ExitCode(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), 0, err
}

// gitTempRef builds the batch tip locally and pushes it as branch name: no
// scratch branch or pull request is created per member. Each member is merged
// with a real merge commit, as the host's "merge" style does. A conflict
// returns *forge.ConflictError and pushes nothing.
func (f *Forge) gitTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	dir, err := f.gitRepo(ctx)
	if err != nil {
		return "", err
	}
	fetch := []string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", f.cloneURL(), parent}
	for _, m := range members {
		fetch = append(fetch, m.HeadSHA)
	}
	if _, _, err := f.git(ctx, dir, fetch...); err != nil {
		return "", err
	}
	tip := parent
	for _, m := range members {
		if _, code, _ := f.git(ctx, dir, "merge-base", "--is-ancestor", m.HeadSHA, tip); code == 0 {
			continue // already contained: the host answers 422 "nothing to merge"
		}
		out, code, err := f.git(ctx, dir, "merge-tree", "--write-tree", "--no-messages", tip, m.HeadSHA)
		if code == gitConflict {
			return "", &forge.ConflictError{PR: m.Number}
		}
		if err != nil {
			return "", err
		}
		tree, _, _ := strings.Cut(out, "\n")
		out, _, err = f.git(ctx, dir, "commit-tree", tree, "-p", tip, "-p", m.HeadSHA, "-m", fmt.Sprintf("Merge #%d into queue batch", m.Number))
		if err != nil {
			return "", err
		}
		tip = strings.TrimSpace(out)
	}
	if _, _, err := f.git(ctx, dir, "push", "-q", f.cloneURL(), tip+":refs/heads/"+name); err != nil {
		return "", err
	}
	return tip, nil
}
