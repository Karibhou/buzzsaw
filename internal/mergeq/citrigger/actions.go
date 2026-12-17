package citrigger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	defaultGitHubAPI    = "https://api.github.com"
	githubAPIVersion    = "2022-11-28"
	dispatchTimeout     = 15 * time.Second
	maxDispatchInputLen = 65535
)

// GitHubActions starts a workflow_dispatch run on the temporary ref. Use it
// when the workflow cannot rely on push triggers (for example pushes made with
// GITHUB_TOKEN do not start workflows). The workflow must declare
// workflow_dispatch with optional string inputs sha, base and prs.
type GitHubActions struct {
	Owner    string
	Repo     string
	Workflow string // file name or numeric workflow ID
	Token    string
	BaseURL  string // defaults to https://api.github.com
	Client   *http.Client
}

func (g GitHubActions) Trigger(ctx context.Context, t Target) error {
	if g.Owner == "" || g.Repo == "" || g.Workflow == "" {
		return errors.New("citrigger: GitHubActions needs Owner, Repo and Workflow")
	}
	prs, err := json.Marshal(t.PRs)
	if err != nil {
		return err
	}
	if len(prs) > maxDispatchInputLen {
		return errors.New("citrigger: PR list too large for a workflow input")
	}
	body, err := json.Marshal(map[string]any{
		"ref":    t.Ref,
		"inputs": map[string]string{"sha": t.SHA, "base": t.Base, "prs": string(prs)},
	})
	if err != nil {
		return err
	}
	base := g.BaseURL
	if base == "" {
		base = defaultGitHubAPI
	}
	u := fmt.Sprintf("%s/repos/%s/%s/actions/workflows/%s/dispatches", base,
		url.PathEscape(g.Owner), url.PathEscape(g.Repo), url.PathEscape(g.Workflow))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	c := g.Client
	if c == nil {
		c = &http.Client{Timeout: dispatchTimeout}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("citrigger: workflow dispatch returned %s", resp.Status)
	}
	return nil
}

// ErrNotImplemented marks a Trigger that is documented but not built yet.
var ErrNotImplemented = errors.New("citrigger: not implemented")

// Tekton is a placeholder for a native Tekton integration. Until it exists,
// point Webhook at a Tekton EventListener, or rely on Pipelines as Code, which
// starts on push to the temporary branch (use Noop).
type Tekton struct{}

func (Tekton) Trigger(context.Context, Target) error { return ErrNotImplemented }
