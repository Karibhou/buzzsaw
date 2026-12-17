package capacity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NewIssue is an issue to open.
type NewIssue struct {
	Title     string
	Body      string
	Labels    []string
	Assignees []string
}

// IssueForge is the forge-neutral write surface the capacity filer needs.
// Dedupe is by a marker in the issue body (see Marker), the same approach as
// recommend.Filer. Any host that can find, open, comment on and close an issue
// can implement it; GitHub and an in-memory fake are provided.
type IssueForge interface {
	// FindOpen returns the open issue whose body carries marker, or nil.
	FindOpen(ctx context.Context, repo, marker string) (*IssueRef, error)
	Create(ctx context.Context, repo string, in NewIssue) (IssueRef, error)
	Comment(ctx context.Context, repo string, number int, body string) error
	// Close closes the issue as resolved.
	Close(ctx context.Context, repo string, number int) error
}

// Fake is an in-memory IssueForge for tests.
type Fake struct {
	Issues  []*FakeIssue
	Err     error
	nextNum int
}

// FakeIssue is one issue held by Fake.
type FakeIssue struct {
	Number   int
	Title    string
	Body     string
	Labels   []string
	Assignee []string
	Open     bool
	Comments []string
}

// FindOpen implements IssueForge.
func (f *Fake) FindOpen(_ context.Context, repo, marker string) (*IssueRef, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	for _, i := range f.Issues {
		if i.Open && strings.Contains(i.Body, marker) {
			return &IssueRef{Repo: repo, Number: i.Number, URL: fakeURL(repo, i.Number)}, nil
		}
	}
	return nil, nil
}

// Create implements IssueForge.
func (f *Fake) Create(_ context.Context, repo string, in NewIssue) (IssueRef, error) {
	if f.Err != nil {
		return IssueRef{}, f.Err
	}
	f.nextNum++
	f.Issues = append(f.Issues, &FakeIssue{Number: f.nextNum, Title: in.Title, Body: in.Body, Labels: in.Labels, Assignee: in.Assignees, Open: true})
	return IssueRef{Repo: repo, Number: f.nextNum, URL: fakeURL(repo, f.nextNum)}, nil
}

// Comment implements IssueForge.
func (f *Fake) Comment(_ context.Context, _ string, number int, body string) error {
	if f.Err != nil {
		return f.Err
	}
	i := f.find(number)
	if i == nil {
		return fmt.Errorf("fake: no issue %d", number)
	}
	i.Comments = append(i.Comments, body)
	return nil
}

// Close implements IssueForge.
func (f *Fake) Close(_ context.Context, _ string, number int) error {
	if f.Err != nil {
		return f.Err
	}
	i := f.find(number)
	if i == nil {
		return fmt.Errorf("fake: no issue %d", number)
	}
	i.Open = false
	return nil
}

func (f *Fake) find(n int) *FakeIssue {
	for _, i := range f.Issues {
		if i.Number == n {
			return i
		}
	}
	return nil
}

func fakeURL(repo string, n int) string {
	return fmt.Sprintf("https://fake.invalid/%s/issues/%d", repo, n)
}

const (
	githubAPI       = "https://api.github.com"
	githubTimeout   = 30 * time.Second
	findPerPage     = 100
	findMaxPages    = 5
	rateStopBelow   = 10
	maxErrBodyChars = 300
)

// GitHub is the REST IssueForge. It needs a token that can write issues in
// the target repository.
type GitHub struct {
	BaseURL string
	Token   string
	Label   string
	HTTP    *http.Client
}

// NewGitHub builds a client for api.github.com.
func NewGitHub(token, label string) *GitHub {
	return &GitHub{BaseURL: githubAPI, Token: token, Label: label, HTTP: &http.Client{Timeout: githubTimeout}}
}

func (g *GitHub) do(ctx context.Context, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.BaseURL, "/")+"/"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "buzzsaw")
	req.Header.Set("Authorization", "Bearer "+g.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if rem, perr := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); perr == nil && rem < rateStopBelow && resp.StatusCode >= http.StatusBadRequest {
		return errors.New("github rate limit nearly exhausted; will retry on a later tick")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("github %s %s: %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), maxErrBodyChars)])))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

type ghIssue struct {
	Number      int             `json:"number"`
	URL         string          `json:"html_url"`
	Body        string          `json:"body"`
	PullRequest json.RawMessage `json:"pull_request"`
}

// FindOpen implements IssueForge.
func (g *GitHub) FindOpen(ctx context.Context, repo, marker string) (*IssueRef, error) {
	for page := 1; page <= findMaxPages; page++ {
		var is []ghIssue
		q := url.Values{"state": {"open"}, "labels": {g.Label}, "per_page": {fmt.Sprint(findPerPage)}, "page": {fmt.Sprint(page)}}
		if err := g.do(ctx, http.MethodGet, "repos/"+repo+"/issues?"+q.Encode(), nil, &is); err != nil {
			return nil, err
		}
		for _, i := range is {
			if i.PullRequest == nil && strings.Contains(i.Body, marker) {
				return &IssueRef{Repo: repo, Number: i.Number, URL: i.URL}, nil
			}
		}
		if len(is) < findPerPage {
			break
		}
	}
	return nil, nil
}

// Create implements IssueForge.
func (g *GitHub) Create(ctx context.Context, repo string, in NewIssue) (IssueRef, error) {
	var out ghIssue
	err := g.do(ctx, http.MethodPost, "repos/"+repo+"/issues", map[string]any{"title": in.Title, "body": in.Body, "labels": in.Labels, "assignees": in.Assignees}, &out)
	return IssueRef{Repo: repo, Number: out.Number, URL: out.URL}, err
}

// Comment implements IssueForge.
func (g *GitHub) Comment(ctx context.Context, repo string, number int, body string) error {
	return g.do(ctx, http.MethodPost, fmt.Sprintf("repos/%s/issues/%d/comments", repo, number), map[string]string{"body": body}, nil)
}

// Close implements IssueForge.
func (g *GitHub) Close(ctx context.Context, repo string, number int) error {
	return g.do(ctx, http.MethodPatch, fmt.Sprintf("repos/%s/issues/%d", repo, number), map[string]string{"state": "closed", "state_reason": "completed"}, nil)
}
