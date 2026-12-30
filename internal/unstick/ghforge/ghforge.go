// Package ghforge implements unstick.Forge on the GitHub REST API, reusing the
// merge queue adapter's auth, dry-run guard and rate-limit handling.
package ghforge

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

const (
	perPage       = 100
	maxPRPages    = 10
	maxFilePages  = 3
	maxCheckPages = 5
	maxOutput     = 2000
)

// Forge is the GitHub adapter for unstick.
type Forge struct {
	g *github.Forge
}

// New wraps a queue adapter. Build that adapter with DryRun set for read-only use.
func New(g *github.Forge) *Forge { return &Forge{g: g} }

// Open builds an adapter with a token from GH_TOKEN or `gh auth token` for
// the host of apiURL (a GitHub Enterprise base URL; the default is
// github.com). A readOnly adapter refuses every write at the transport, so a
// bug in the classifier or planner cannot change anything.
func Open(repo, apiURL string, readOnly bool) (*Forge, error) {
	tok, err := ghactions.TokenForURL(apiURL)
	if err != nil {
		return nil, err
	}
	return New(github.New(github.Config{BaseURL: apiURL, Token: tok, Repo: repo, DryRun: readOnly})), nil
}

var _ unstick.Forge = (*Forge)(nil)
var _ unstick.RateReporter = (*Forge)(nil)

func (f *Forge) Kind() string { return "github" }

// RateRemaining reports the requests left according to the latest response.
func (f *Forge) RateRemaining() (int, bool) { return f.g.RateRemaining() }

func (f *Forge) BaseTip(ctx context.Context, base string) (string, error) {
	return f.g.BaseTip(ctx, base)
}

type prJSON struct {
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	HTMLURL        string    `json:"html_url"`
	Draft          bool      `json:"draft"`
	UpdatedAt      time.Time `json:"updated_at"`
	MergeableState string    `json:"mergeable_state"`
	User           struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

func (p prJSON) pr() unstick.PR {
	out := unstick.PR{Number: p.Number, Title: p.Title, URL: p.HTMLURL, Author: p.User.Login, HeadSHA: p.Head.SHA,
		Bot: p.User.Type == "Bot" || strings.HasSuffix(p.User.Login, "[bot]"), Draft: p.Draft,
		Updated: p.UpdatedAt, MergeableState: p.MergeableState}
	out.Fork = p.Head.Repo == nil || p.Head.Repo.FullName != p.Base.Repo.FullName
	for _, l := range p.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	return out
}

func (f *Forge) get(ctx context.Context, path string, out any) error {
	_, err := f.g.Request(ctx, http.MethodGet, path, nil, out)
	return err
}

func (f *Forge) ListOpenPRs(ctx context.Context, base string) ([]unstick.PR, error) {
	var out []unstick.PR
	for page := 1; page <= maxPRPages; page++ {
		var prs []prJSON
		path := fmt.Sprintf("/pulls?state=open&base=%s&per_page=%d&page=%d", url.QueryEscape(base), perPage, page)
		if err := f.get(ctx, path, &prs); err != nil {
			return nil, err
		}
		for _, p := range prs {
			out = append(out, p.pr())
		}
		if len(prs) < perPage {
			break
		}
	}
	return out, nil
}

// PRDetail reads one PR including its mergeable_state. GitHub computes that
// lazily, so an "unknown" answer is retried once.
func (f *Forge) PRDetail(ctx context.Context, number int) (unstick.PR, error) {
	var p prJSON
	for try := 0; try < 2; try++ {
		if err := f.get(ctx, fmt.Sprintf("/pulls/%d", number), &p); err != nil {
			return unstick.PR{}, err
		}
		if p.MergeableState != "unknown" && p.MergeableState != "" {
			break
		}
	}
	return p.pr(), nil
}

var runIDRe = regexp.MustCompile(`/actions/runs/(\d+)`)

type checkRunsJSON struct {
	CheckRuns []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
		Output     struct {
			Title   string `json:"title"`
			Summary string `json:"summary"`
		} `json:"output"`
	} `json:"check_runs"`
}

// Checks merges check runs and commit statuses into one list. Both listings
// are read to their end: a failure or a still-running check past the first
// page must stay visible to the unstick rules, so a read of page one alone
// could act on a partial picture (merge a red PR, or rerun a green one).
// Filling every page up to maxCheckPages is an error, not a truncated list,
// so the round reports it and retries instead of classifying on a partial
// read.
func (f *Forge) Checks(ctx context.Context, sha string) ([]unstick.Check, error) {
	var out []unstick.Check
	for page := 1; ; page++ {
		var cr checkRunsJSON
		if err := f.get(ctx, fmt.Sprintf("/commits/%s/check-runs?per_page=%d&page=%d", sha, perPage, page), &cr); err != nil {
			return nil, err
		}
		for _, c := range cr.CheckRuns {
			ck := unstick.Check{Name: c.Name, Conclusion: runConclusion(c.Status, c.Conclusion)}
			out2 := strings.TrimSpace(c.Output.Title + " " + c.Output.Summary)
			if len(out2) > maxOutput {
				out2 = out2[:maxOutput]
			}
			ck.Output = out2
			if m := runIDRe.FindStringSubmatch(c.DetailsURL); m != nil {
				ck.RunID, _ = strconv.ParseInt(m[1], 10, 64)
			}
			out = append(out, ck)
		}
		if len(cr.CheckRuns) < perPage {
			break
		}
		if page >= maxCheckPages {
			return nil, fmt.Errorf("github: check-run listing of %s filled all %d pages", sha, maxCheckPages)
		}
	}
	for page := 1; ; page++ {
		var cs struct {
			Statuses []struct {
				Context     string `json:"context"`
				State       string `json:"state"`
				Description string `json:"description"`
			} `json:"statuses"`
		}
		if err := f.get(ctx, fmt.Sprintf("/commits/%s/status?per_page=%d&page=%d", sha, perPage, page), &cs); err != nil {
			return nil, err
		}
		for _, s := range cs.Statuses {
			c := unstick.CheckPending
			switch s.State {
			case "success":
				c = unstick.CheckSuccess
			case "failure", "error":
				c = unstick.CheckFailure
			}
			out = append(out, unstick.Check{Name: s.Context, Conclusion: c, Output: s.Description})
		}
		if len(cs.Statuses) < perPage {
			break
		}
		if page >= maxCheckPages {
			return nil, fmt.Errorf("github: status listing of %s filled all %d pages", sha, maxCheckPages)
		}
	}
	return out, nil
}

func runConclusion(status, conclusion string) string {
	if status != "completed" {
		return unstick.CheckPending
	}
	switch conclusion {
	case "success", "neutral", "skipped":
		return unstick.CheckSuccess
	default:
		return unstick.CheckFailure
	}
}

func (f *Forge) Files(ctx context.Context, number int) ([]string, error) {
	var out []string
	for page := 1; page <= maxFilePages; page++ {
		var fs []struct {
			Filename string `json:"filename"`
		}
		if err := f.get(ctx, fmt.Sprintf("/pulls/%d/files?per_page=%d&page=%d", number, perPage, page), &fs); err != nil {
			return nil, err
		}
		for _, x := range fs {
			out = append(out, x.Filename)
		}
		if len(fs) < perPage {
			break
		}
	}
	return out, nil
}

func (f *Forge) UpdateBranch(ctx context.Context, number int, expectedHead string) error {
	_, err := f.g.Request(ctx, http.MethodPut, fmt.Sprintf("/pulls/%d/update-branch", number),
		map[string]string{"expected_head_sha": expectedHead}, nil)
	return err
}

func (f *Forge) RerunFailed(ctx context.Context, runID int64) error {
	_, err := f.g.Request(ctx, http.MethodPost, fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", runID), nil, nil)
	return err
}

// Merge lands the PR only if its head is still expectedHead.
func (f *Forge) Merge(ctx context.Context, number int, expectedHead, method string) error {
	_, err := f.g.Request(ctx, http.MethodPut, fmt.Sprintf("/pulls/%d/merge", number),
		map[string]string{"sha": expectedHead, "merge_method": method}, nil)
	return err
}

func (f *Forge) Comment(ctx context.Context, number int, body string) error {
	return f.g.Comment(ctx, number, body)
}

// AddLabel adds one label to a PR.
func (f *Forge) AddLabel(ctx context.Context, number int, label string) error {
	_, err := f.g.Request(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/labels", number),
		map[string][]string{"labels": {label}}, nil)
	return err
}

// RemoveLabel removes one label from a PR. A label that is already gone is not an error.
func (f *Forge) RemoveLabel(ctx context.Context, number int, label string) error {
	status, err := f.g.Request(ctx, http.MethodDelete, fmt.Sprintf("/issues/%d/labels/%s", number, url.PathEscape(label)), nil, nil)
	if err != nil && status == http.StatusNotFound {
		return nil
	}
	return err
}
