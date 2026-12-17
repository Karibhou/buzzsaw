// Package unstick classifies why open pull requests are not merging and
// recommends the next action for each. It is deterministic: rules are data
// (YAML), no agent or LLM decides anything. Reading is the default; the
// executor is a separate, allowlisted, opt-in step.
package unstick

import (
	"context"
	"errors"
	"time"
)

// Normalised check conclusions.
const (
	CheckSuccess = "success" // success, neutral or skipped
	CheckFailure = "failure" // failure, timed out, cancelled, action required
	CheckPending = "pending"
	CheckMissing = "missing" // only used for base comparisons
)

// PR is one open change request, in forge-neutral terms.
type PR struct {
	Number  int       `json:"number"`
	Title   string    `json:"title"`
	URL     string    `json:"url,omitempty"`
	Author  string    `json:"author"`
	HeadSHA string    `json:"head_sha"`
	Bot     bool      `json:"bot,omitempty"`
	Fork    bool      `json:"fork,omitempty"`
	Draft   bool      `json:"draft,omitempty"`
	Labels  []string  `json:"labels,omitempty"`
	Updated time.Time `json:"updated_at"`
	// MergeableState is clean, unstable, behind, dirty, blocked, draft or
	// unknown. The list call does not know it; PRDetail fills it.
	MergeableState string `json:"mergeable_state,omitempty"`
}

// Check is one CI signal on a commit (a check run or a commit status).
type Check struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	// Output is the title and summary the CI system reported, used for
	// matching infrastructure failure signatures.
	Output string `json:"output,omitempty"`
	// RunID identifies the workflow run, when the forge has one, so
	// failed jobs can be re-run.
	RunID int64 `json:"run_id,omitempty"`
}

// Forge is what unstick needs from a git host. The GitHub adapter is first;
// any host that can list PRs, read CI signals and merge can implement it.
type Forge interface {
	Kind() string
	BaseTip(ctx context.Context, base string) (string, error)
	ListOpenPRs(ctx context.Context, base string) ([]PR, error)
	PRDetail(ctx context.Context, number int) (PR, error)
	Checks(ctx context.Context, sha string) ([]Check, error)
	Files(ctx context.Context, number int) ([]string, error)
	// Writes. An adapter built read-only must refuse all of them.
	UpdateBranch(ctx context.Context, number int, expectedHead string) error
	RerunFailed(ctx context.Context, runID int64) error
	Merge(ctx context.Context, number int, expectedHead, method string) error
	Comment(ctx context.Context, number int, body string) error
}

// RateReporter is optional: a forge that knows its remaining request budget
// lets the engine stop before the limit is spent.
type RateReporter interface {
	RateRemaining() (int, bool)
}

// ErrBudget means the per-run API call budget is spent.
var ErrBudget = errors.New("unstick: API call budget exhausted")

// ErrRateFloor means the forge's remaining request budget is at the floor.
var ErrRateFloor = errors.New("unstick: API rate-limit floor reached")
