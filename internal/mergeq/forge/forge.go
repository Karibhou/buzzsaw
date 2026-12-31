// Package forge is the narrow contract the merge queue needs from a git host.
// It deliberately uses no forge-specific concept (no merge_group, no
// pull_request_target): the queue builds temporary branches, reads CI status of
// a commit, and fast-forwards the base. Any host that can do those three things
// can host a queue, including GitHub Enterprise Server, Forgejo, Gitea, GitLab
// and a plain git remote.
//
// Alignment with Hive's src/pkg/forge: method names and semantics follow its
// Merger (merge), CommitStatusReader (CombinedStatus) and IssueWriter
// (comment, labels) so one adapter can implement both. The queue-only methods
// (CreateTempRef, FastForward, DeleteRef) are the proposed QueueForge
// extension upstream; see docs/design-merge-queue.md.
package forge

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// State is the aggregate CI state of one commit.
type State int

const (
	Pending State = iota
	Success
	Failure
)

func (s State) String() string {
	switch s {
	case Success:
		return "success"
	case Failure:
		return "failure"
	default:
		return "pending"
	}
}

// Status is CI's verdict for a temporary ref.
type Status struct {
	State  State
	Detail string
}

// PR is one admitted change request. HeadSHA is the exact commit admitted; the
// queue tests that commit, never a moving branch name.
type PR struct {
	Number     int
	HeadSHA    string
	Priority   int
	Hold       bool
	EnqueuedAt time.Time
	// Files lists the paths the PR changes. Optional: nil means unknown, and a
	// path router then sends the PR to its fallback lane.
	Files []string
}

// ErrBaseMoved means the base branch was not a fast-forward ancestor of the
// commit being landed (someone else pushed). The queue rebuilds.
var ErrBaseMoved = errors.New("forge: base moved")

// RefusedLanding decides what a landing the host refused means. A host refuses
// for reasons other than a moved base (branch protection, required approvals),
// and often with the same answer, so only ancestry tells them apart:
// the tip of base is read again after the refusal, and isAncestor reports
// whether it is still an ancestor of the commit being landed. If it is not, the
// result is ErrBaseMoved; otherwise the refusal is returned as an error, so the
// queue keeps the green batch and reports the failure instead of rebuilding.
func RefusedLanding(ctx context.Context, f Forge, base string, refusal error, isAncestor func(tip string) (bool, error)) error {
	tip, err := f.BaseTip(ctx, base)
	ok := false
	if err == nil {
		ok, err = isAncestor(tip)
	}
	switch {
	case err != nil:
		return fmt.Errorf("forge: landing refused (%w) and the base could not be checked: %w", refusal, err)
	case !ok:
		return ErrBaseMoved
	}
	return fmt.Errorf("forge: landing refused although the base has not moved: %w", refusal)
}

// ConflictError reports the PR whose head could not be merged onto the batch.
type ConflictError struct{ PR int }

func (e *ConflictError) Error() string { return fmt.Sprintf("forge: merge conflict for PR #%d", e.PR) }

// Forge is implemented once per host.
type Forge interface {
	Kind() string
	// ListQueued returns open PRs admitted to the queue for base, in no
	// particular order. Admission is a label (or equivalent) set by a human,
	// bot or Hive; the queue never decides policy.
	ListQueued(ctx context.Context, base string) ([]PR, error)
	BaseTip(ctx context.Context, base string) (string, error)
	// CreateTempRef creates branch name at parent, then merges each member head
	// in order. It returns the resulting tip. On a conflict it deletes the
	// branch and returns *ConflictError.
	CreateTempRef(ctx context.Context, name, parent string, members []PR) (string, error)
	// RefStatus aggregates every required CI signal for sha. A commit with no
	// signal yet is Pending.
	RefStatus(ctx context.Context, name, sha string) (Status, error)
	// FastForward moves base to sha without force. ErrBaseMoved if not a
	// fast-forward, and only then: any other refusal is a different error.
	FastForward(ctx context.Context, base, sha string) error
	DeleteRef(ctx context.Context, name string) error
	Comment(ctx context.Context, number int, body string) error
	// Dequeue removes admission and marks the PR failed so it is not re-admitted
	// until a human re-queues it.
	Dequeue(ctx context.Context, number int, reason string) error
}

// Notifier is optional: a forge with webhooks can wake the queue early. The
// queue still polls, so a lost event costs latency, never correctness.
type Notifier interface {
	Wake() <-chan struct{}
}

// RefLister is optional: a forge that can list branches lets the queue delete
// temporary branches left by a crashed run on start.
type RefLister interface {
	// ListRefs returns branch names that start with prefix.
	ListRefs(ctx context.Context, prefix string) ([]string, error)
}

// RetryStats are cumulative counts an adapter reports through the forge-wide
// metric families: host responses it retried, and rollback deletes that
// failed.
type RetryStats struct {
	NotFoundRetries   int64 // retries after a refused host answer: a 404 on a scratch pull request (Forgejo, Gitea) or a refused merge (GitLab)
	NotFoundExhausted int64 // refusal retry budgets spent: a 404 still returned after the last retry (Forgejo, Gitea) or a mergeability poll budget spent (GitLab)
	Unnumbered        int64 // pull request creations answered 2xx without a pull request number
	Reused            int64 // scratch pull requests found already open and merged instead of recreated
	CleanupErrors     int64 // temp ref deletes that failed while rolling back a failed batch build; the ref stays on the host
}

// RetryReporter is optional: an adapter that retries host responses reports
// how often, shared by every lane that uses it.
type RetryReporter interface {
	RetryStats() RetryStats
}

// RateBudget is the request budget a host advertised on its latest response.
type RateBudget struct {
	Remaining int       // requests left before the window resets
	Reset     time.Time // when the window resets; the zero time when unknown
}

// RateReporter is optional: an adapter that spends a shared request budget
// reports how much is left and when it resets. Known is false until a
// response has carried the budget headers, so a caller can tell "never
// observed" from "budget spent".
type RateReporter interface {
	RateBudget() (RateBudget, bool)
}

// Logf writes one adapter diagnostic through log when it is set, so adapters
// share the nil check instead of each carrying a copy of it.
func Logf(log func(format string, args ...any), format string, args ...any) {
	if log != nil {
		log(format, args...)
	}
}

// CleanupDelete deletes a temporary ref whose batch build is being rolled back
// after a failure. The failure itself still decides the caller's outcome, so a
// delete that also fails is not returned: it is counted through count and
// logged as one line naming the ref, so a branch that would otherwise leak
// silently stays visible in metrics and in the log until an operator or a
// later run's orphan cleanup removes it.
func CleanupDelete(ctx context.Context, f Forge, name string, count *atomic.Int64, log func(format string, args ...any)) {
	if err := f.DeleteRef(ctx, name); err != nil {
		count.Add(1)
		Logf(log, "%s: deleting temp ref %s after a failed batch build also failed: %v; the ref stays on the host", f.Kind(), name, err)
	}
}

// BuildDispatchReporter is optional: a forge decoration that records when
// the CI dispatch for a temporary commit started. The queue reports the
// dispatch only once the trigger call has succeeded, so the decoration
// writes its build record then rather than at ref creation: a dispatch that
// fails tears the ref down and rebuilds it, and a record per created ref
// would read as build progress exactly when the trigger is broken, the way
// builds_total refuses to count those batches.
type BuildDispatchReporter interface {
	BuildDispatched(name, sha string)
}

// CauseDeleter is optional: a forge decoration that accepts why a temporary
// ref is deleted and records the cause on the teardown, so an audit trail
// separates a failed CI dispatch from an invalidation. The cause is
// decoration state, not host state, so DeleteRef keeps its signature and
// host adapters keep ignoring it.
type CauseDeleter interface {
	DeleteRefCause(ctx context.Context, name, cause string) error
}

// BuildStarted tells f that the CI dispatch for the temporary ref name
// started a build, when f records dispatches. A forge without the optional
// interface is told nothing, exactly as before.
func BuildStarted(f Forge, name, sha string) {
	if r, ok := f.(BuildDispatchReporter); ok {
		r.BuildDispatched(name, sha)
	}
}

// DeleteCause deletes the temporary ref name and tells f why, when f records
// causes, so the teardown names its cause in the audit trail. A forge
// without the optional interface is deleted through DeleteRef unchanged.
func DeleteCause(ctx context.Context, f Forge, name, cause string) error {
	if d, ok := f.(CauseDeleter); ok {
		return d.DeleteRefCause(ctx, name, cause)
	}
	return f.DeleteRef(ctx, name)
}

// EventErrorReporter is optional: a forge decorator that keeps an event log
// reports how many of its event writes failed, so the exposition can carry
// the audit trail's health next to the tick counters.
type EventErrorReporter interface {
	EventLogErrors() uint64
}

// EventStatsReporter is optional: a forge decorator that keeps an event log
// reports how many events and bytes it has written, so the exposition can
// carry the audit trail's growth rate next to its error count.
type EventStatsReporter interface {
	EventLogWrites() uint64
	EventLogBytes() uint64
}

// FileLister is optional: a forge that can list the files a PR changes lets
// path and CODEOWNERS routers place PRs in lanes.
type FileLister interface {
	// ListFiles returns the paths changed by PR number.
	ListFiles(ctx context.Context, number int) ([]string, error)
}
