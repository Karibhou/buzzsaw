package citrigger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

const (
	defaultGitLabAPI = "https://gitlab.com/api/v4"
	gitlabTimeout    = 15 * time.Second
)

// GitLab creates a pipeline on the temporary ref through the pipelines API. Use
// it when the project's CI does not start on branch pushes (for example rules
// restricted to merge request events). The pipeline receives the variables
// BUZZSAW_SHA, BUZZSAW_BASE and BUZZSAW_PRS (comma separated).
type GitLab struct {
	Project string // group/project
	Token   string
	BaseURL string // defaults to https://gitlab.com/api/v4
	Client  *http.Client
}

func (g GitLab) Trigger(ctx context.Context, t Target) error {
	if g.Project == "" {
		return errors.New("citrigger: GitLab needs Project")
	}
	base := g.BaseURL
	if base == "" {
		base = defaultGitLabAPI
	}
	prs := make([]string, len(t.PRs))
	for i, n := range t.PRs {
		prs[i] = fmt.Sprint(n)
	}
	type variable struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	body := map[string]any{"ref": t.Ref, "variables": []variable{
		{"BUZZSAW_SHA", t.SHA}, {"BUZZSAW_BASE", t.Base}, {"BUZZSAW_PRS", strings.Join(prs, ",")},
	}}
	c := g.Client
	if c == nil {
		c = &http.Client{Timeout: gitlabTimeout}
	}
	api := restclient.Client{BaseURL: strings.TrimRight(base, "/") + "/projects/" + url.PathEscape(g.Project),
		HeaderName: "PRIVATE-TOKEN", HeaderVal: g.Token, HTTP: c}
	if _, err := api.Do(ctx, http.MethodPost, "/pipeline", body, nil); err != nil {
		if code := restclient.Status(err); code != 0 {
			// The response body is dropped so a host that echoes credentials cannot leak them into logs.
			return fmt.Errorf("citrigger: gitlab pipeline create returned HTTP %d", code)
		}
		return fmt.Errorf("citrigger: gitlab pipeline create: %w", err)
	}
	return nil
}
