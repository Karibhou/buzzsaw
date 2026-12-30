package citrigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghrest"
)

const (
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
	c := &ghrest.Client{
		BaseURL: g.BaseURL, Token: g.Token,
		// A dispatch is not idempotent: a retry after a lost response can
		// start two identical builds of the same ref, so one attempt only.
		MaxAttempts: 1,
	}
	if g.Client != nil {
		c.HTTP = g.Client
	} else {
		c.HTTP = &http.Client{Timeout: dispatchTimeout}
	}
	_, err = c.Do(ctx, http.MethodPost, fmt.Sprintf("repos/%s/%s/actions/workflows/%s/dispatches",
		url.PathEscape(g.Owner), url.PathEscape(g.Repo), url.PathEscape(g.Workflow)),
		map[string]any{
			"ref":    t.Ref,
			"inputs": map[string]string{"sha": t.SHA, "base": t.Base, "prs": string(prs)},
		}, nil)
	return err
}
