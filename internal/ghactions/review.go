package ghactions

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

const (
	// ReviewAuthorsEnv lists the logins (comma separated) whose reviews and
	// comments count as reviewer perspectives.
	ReviewAuthorsEnv     = "BUZZSAW_REVIEW_AUTHORS"
	defaultReviewAuthors = "hivecommons-hive[bot]"
	// ReviewMarkerEnv is the substring that marks a hive review comment body.
	ReviewMarkerEnv     = "BUZZSAW_REVIEW_MARKER"
	defaultReviewMarker = "hive-review:"
	maxReviewPages      = 3
)

// shaInBody finds the head SHA a review comment carries (7 to 40 hex chars).
var shaInBody = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)

func reviewAuthors() map[string]bool {
	v := os.Getenv(ReviewAuthorsEnv)
	if v == "" {
		v = defaultReviewAuthors
	}
	out := map[string]bool{}
	for _, a := range strings.Split(v, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out[strings.ToLower(a)] = true
		}
	}
	return out
}

func reviewMarker() string {
	if v := os.Getenv(ReviewMarkerEnv); v != "" {
		return v
	}
	return defaultReviewMarker
}

// CheckRuns implements ci.ReviewSource with GET /commits/{sha}/check-runs
// (latest per name, so a re-run replaces the earlier result).
func (a *Adapter) CheckRuns(ctx context.Context, sha string) ([]ci.CheckRun, error) {
	var out []ci.CheckRun
	for page := 1; page <= maxJobPages; page++ {
		var d struct {
			CheckRuns []struct {
				Name        string     `json:"name"`
				Conclusion  string     `json:"conclusion"`
				CompletedAt *time.Time `json:"completed_at"`
			} `json:"check_runs"`
		}
		path := fmt.Sprintf("repos/%s/commits/%s/check-runs?filter=latest&per_page=%d&page=%d", a.repo, sha, perPage, page)
		if err := a.api.Get(ctx, path, &d); err != nil {
			return nil, err
		}
		for _, c := range d.CheckRuns {
			r := ci.CheckRun{Name: c.Name, Conclusion: c.Conclusion}
			if c.CompletedAt != nil {
				r.CompletedAt = *c.CompletedAt
			}
			out = append(out, r)
		}
		if len(d.CheckRuns) < perPage {
			break
		}
	}
	return out, nil
}

// ReviewEvents implements ci.ReviewSource from PR reviews (exact commit_id and
// submitted_at) and from hive review comments (head SHA in the body, created_at).
// GitHub exposes no start of review time, so every event is a ReviewDone.
func (a *Adapter) ReviewEvents(ctx context.Context, number int) ([]ci.ReviewEvent, error) {
	authors, marker := reviewAuthors(), reviewMarker()
	var out []ci.ReviewEvent
	for page := 1; page <= maxReviewPages; page++ {
		var rs []struct {
			User        struct{ Login string } `json:"user"`
			CommitID    string                 `json:"commit_id"`
			SubmittedAt *time.Time             `json:"submitted_at"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=%d&page=%d", a.repo, number, perPage, page), &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			if authors[strings.ToLower(r.User.Login)] && r.SubmittedAt != nil && r.CommitID != "" {
				out = append(out, ci.ReviewEvent{HeadSHA: r.CommitID, Kind: ci.ReviewDone, At: *r.SubmittedAt})
			}
		}
		if len(rs) < perPage {
			break
		}
	}
	for page := 1; page <= maxReviewPages; page++ {
		var cs []struct {
			User      struct{ Login string } `json:"user"`
			Body      string                 `json:"body"`
			CreatedAt time.Time              `json:"created_at"`
		}
		if err := a.api.Get(ctx, fmt.Sprintf("repos/%s/issues/%d/comments?per_page=%d&page=%d", a.repo, number, perPage, page), &cs); err != nil {
			return nil, err
		}
		for _, c := range cs {
			if !authors[strings.ToLower(c.User.Login)] {
				continue
			}
			i := strings.Index(c.Body, marker)
			if i < 0 {
				continue
			}
			if sha := shaInBody.FindString(c.Body[i:]); sha != "" {
				out = append(out, ci.ReviewEvent{HeadSHA: sha, Kind: ci.ReviewDone, At: c.CreatedAt})
			}
		}
		if len(cs) < perPage {
			break
		}
	}
	return out, nil
}

var _ ci.ReviewSource = (*Adapter)(nil)
