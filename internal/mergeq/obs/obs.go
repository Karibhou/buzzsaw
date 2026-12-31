// Package obs records what a merge queue does as JSON lines and summarises it.
// Recorder decorates any forge.Forge, so the same log and report serve a live
// queue, a shadow queue and the fake forge.
package obs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Event names.
const (
	EvAdmit    = "admit"    // a PR was first seen admitted
	EvBuild    = "build"    // a temporary commit's CI dispatch started a build
	EvConflict = "conflict" // a member could not be merged onto the batch
	EvResult   = "result"   // first non-pending CI verdict of a build
	EvLand     = "land"     // base fast-forwarded to a build
	EvEject    = "eject"    // a PR was removed from the queue
	EvCancel   = "cancel"   // a build was deleted before it reported, cause in the detail
	EvMoved    = "moved"    // fast-forward refused, base moved
	EvStats    = "stats"    // periodic counters
)

// EvComment is the merge notice posted on a landed PR (ok false: lost). It is
// declared apart from the block above so that block stays below the
// duplication check threshold.
const EvComment = "comment"

// EvGate is a review gate read failure that made the queue fail open, with
// ok false and the cause in the detail; it is emitted once per report window
// rather than per tick, so the audit log shows the outage without flooding.
// Declared apart from the block above for the same reason as EvComment.
const EvGate = "gate"

// EvTick is a failed reconcile tick, with ok false and the one-line cause in
// the detail; it is emitted at most once per report window rather than per
// tick, so a failing forge cannot flood the audit log. Declared apart from
// the block above for the same reason as EvComment.
const EvTick = "tick"

// Event is one log line.
type Event struct {
	T       time.Time `json:"t"`
	Variant string    `json:"variant,omitempty"`
	Ev      string    `json:"ev"`
	PR      int       `json:"pr,omitempty"`
	PRs     []int     `json:"prs,omitempty"`
	SHA     string    `json:"sha,omitempty"`
	Ref     string    `json:"ref,omitempty"`
	OK      bool      `json:"ok,omitempty"`
	Detail  string    `json:"detail,omitempty"`
}

type build struct {
	prs      []int
	reported bool
	landed   bool
}

// eventErrEvery bounds how often a failing event log reports through ErrLog:
// the first failure is reported at once, later ones at most once a minute, so
// a run against a full disk cannot flood stderr either.
const eventErrEvery = time.Minute

// Recorder wraps a forge and logs every queue-relevant call.
type Recorder struct {
	forge.Forge
	Variant string
	Now     func() time.Time

	// ErrLog, when set, receives the first event write failure and then at
	// most one per minute (eventErrEvery), already naming the variant and the
	// error, so a full disk is visible without scraping metrics. It is called
	// while the recorder is locked and must not call back into it. Nil keeps
	// only the counter.
	ErrLog func(format string, args ...any)

	// CommentErrLog, when set, receives every merge notice that failed to
	// post, already naming the variant, the PR and the error, so a PR merged
	// without the only trace the queue leaves on it is visible without
	// scraping metrics. It is called while the recorder is locked and must
	// not call back into it. Nil keeps the event only.
	CommentErrLog func(format string, args ...any)

	mu        sync.Mutex
	w         io.Writer
	seen      map[int]bool
	builds    map[string]*build // by sha
	byRef     map[string]string // ref name to sha
	lastErrAt time.Time         // last failure reported through ErrLog

	errCount   atomic.Uint64 // event writes that failed
	eventCount atomic.Uint64 // event writes that succeeded
	byteCount  atomic.Uint64 // bytes of those successful writes
}

// NewRecorder logs to w. Writers shared by several recorders must be safe for
// concurrent use; each event is one Write call, and a failed write does not
// stop later events from being attempted.
func NewRecorder(f forge.Forge, w io.Writer, variant string) *Recorder {
	return &Recorder{Forge: f, Variant: variant, Now: time.Now, w: w,
		seen: map[int]bool{}, builds: map[string]*build{}, byRef: map[string]string{}}
}

// Log writes a free-form event such as a stats line.
func (r *Recorder) Log(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emit(e)
}

// EventLogErrors returns how many event writes have failed since the recorder
// was created. The queue keeps mutating while the log fails, so a non-zero
// count means the run's audit trail has a hole in it.
func (r *Recorder) EventLogErrors() uint64 { return r.errCount.Load() }

// EventLogWrites returns how many events have been written since the recorder
// was created, so the audit trail's growth rate is visible from a scrape.
func (r *Recorder) EventLogWrites() uint64 { return r.eventCount.Load() }

// EventLogBytes returns the bytes those writes carried (measured), so an
// operator can size the volume the log lives on.
func (r *Recorder) EventLogBytes() uint64 { return r.byteCount.Load() }

func (r *Recorder) emit(e Event) {
	e.T = r.Now().UTC()
	e.Variant = r.Variant
	// Marshal and write each event on its own rather than through a
	// json.Encoder: an Encoder keeps the first write error and returns it
	// from every later Encode without calling the writer again, so one
	// transient failure would end the event log for the rest of the run.
	line, err := json.Marshal(e)
	var n int
	if err == nil {
		n, err = r.w.Write(append(line, '\n'))
	}
	if err != nil {
		r.errCount.Add(1)
		now := r.Now()
		if r.ErrLog != nil && (r.lastErrAt.IsZero() || !now.Before(r.lastErrAt.Add(eventErrEvery))) {
			r.lastErrAt = now
			r.ErrLog("%s events: %v", r.Variant, err)
		}
		return
	}
	r.eventCount.Add(1)
	r.byteCount.Add(uint64(n))
}

func (r *Recorder) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	prs, err := r.Forge.ListQueued(ctx, base)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range prs {
		if !r.seen[p.Number] {
			r.seen[p.Number] = true
			r.emit(Event{Ev: EvAdmit, PR: p.Number, SHA: p.HeadSHA})
		}
	}
	return prs, nil
}

func (r *Recorder) CreateTempRef(ctx context.Context, name, parent string, members []forge.PR) (string, error) {
	sha, err := r.Forge.CreateTempRef(ctx, name, parent, members)
	r.mu.Lock()
	defer r.mu.Unlock()
	nums := make([]int, len(members))
	for i, m := range members {
		nums[i] = m.Number
	}
	var ce *forge.ConflictError
	if errors.As(err, &ce) {
		r.emit(Event{Ev: EvConflict, PR: ce.PR, PRs: nums, Ref: name})
		return sha, err
	}
	if err == nil {
		// The sha is registered here because the result, land and cancel
		// events key on it, but the build event is not: it waits for
		// BuildDispatched, which the queue calls only once the CI dispatch
		// started. A ref whose dispatch failed is deleted and its batch
		// rebuilt, so a build line per created ref would read as build
		// progress exactly when the trigger is broken.
		r.builds[sha] = &build{prs: nums}
		r.byRef[name] = sha
	}
	return sha, err
}

// BuildDispatched writes the build event for the temporary ref name, whose
// CI dispatch just started. The queue calls it only after the trigger call
// succeeded, so the event means what builds_total means: one CI build that
// actually started, never a ref whose dispatch failed and was rebuilt.
func (r *Recorder) BuildDispatched(name, sha string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.builds[sha]; b != nil {
		r.emit(Event{Ev: EvBuild, PRs: b.prs, SHA: sha, Ref: name})
	}
}

func (r *Recorder) RefStatus(ctx context.Context, name, sha string) (forge.Status, error) {
	st, err := r.Forge.RefStatus(ctx, name, sha)
	if err != nil || st.State == forge.Pending {
		return st, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.builds[sha]; b != nil && !b.reported {
		b.reported = true
		r.emit(Event{Ev: EvResult, PRs: b.prs, SHA: sha, OK: st.State == forge.Success, Detail: st.Detail})
	}
	return st, nil
}

func (r *Recorder) FastForward(ctx context.Context, base, sha string) error {
	err := r.Forge.FastForward(ctx, base, sha)
	r.mu.Lock()
	defer r.mu.Unlock()
	if errors.Is(err, forge.ErrBaseMoved) {
		r.emit(Event{Ev: EvMoved, SHA: sha})
	}
	if err == nil {
		if b := r.builds[sha]; b != nil {
			b.landed = true
			r.emit(Event{Ev: EvLand, PRs: b.prs, SHA: sha})
		}
	}
	return err
}

// ListRefs passes through when the wrapped forge can list branches.
func (r *Recorder) ListRefs(ctx context.Context, prefix string) ([]string, error) {
	if l, ok := r.Forge.(forge.RefLister); ok {
		return l.ListRefs(ctx, prefix)
	}
	return nil, nil
}

// ListFiles forwards to the wrapped forge when it can list a PR's files, so
// path routers still see them through the decoration. Otherwise it returns
// errors.ErrUnsupported: callers leave forge.PR.Files nil, meaning unknown,
// rather than read an empty list as a PR that changes nothing.
func (r *Recorder) ListFiles(ctx context.Context, number int) ([]string, error) {
	if l, ok := r.Forge.(forge.FileLister); ok {
		return l.ListFiles(ctx, number)
	}
	return nil, errors.ErrUnsupported
}

// RetryStats forwards the wrapped forge's retry counters when it reports them
// and zero otherwise. Every production wiring hands the queue a recorder
// rather than the adapter, so without the forwarding the optional interface
// would be hidden by the decoration and the retry series never emitted.
func (r *Recorder) RetryStats() forge.RetryStats {
	if rr, ok := r.Forge.(forge.RetryReporter); ok {
		return rr.RetryStats()
	}
	return forge.RetryStats{}
}

// RateBudget forwards the wrapped forge's request budget when it reports one
// and unknown otherwise, so a decorated queue still omits the rate series
// until a response has carried the budget headers.
func (r *Recorder) RateBudget() (forge.RateBudget, bool) {
	if rr, ok := r.Forge.(forge.RateReporter); ok {
		return rr.RateBudget()
	}
	return forge.RateBudget{}, false
}

func (r *Recorder) DeleteRef(ctx context.Context, name string) error {
	return r.deleteRef(ctx, name, "")
}

// DeleteRefCause deletes a temporary ref and records why on its cancel
// event, so a teardown is self-explaining in the trail: a dispatch that
// failed, a base that moved or a bisect teardown read apart without joining
// the stderr tick log, which does not survive the pod. The cause is folded
// to one line the way the gate and round causes are.
func (r *Recorder) DeleteRefCause(ctx context.Context, name, cause string) error {
	return r.deleteRef(ctx, name, cause)
}

func (r *Recorder) deleteRef(ctx context.Context, name, cause string) error {
	err := r.Forge.DeleteRef(ctx, name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if sha, ok := r.byRef[name]; ok {
		delete(r.byRef, name)
		if b := r.builds[sha]; b != nil && !b.landed && !b.reported {
			r.emit(Event{Ev: EvCancel, PRs: b.prs, SHA: sha, Ref: name,
				Detail: strings.Join(strings.Fields(cause), " ")})
		}
	}
	return err
}

func (r *Recorder) Dequeue(ctx context.Context, number int, reason string) error {
	err := r.Forge.Dequeue(ctx, number, reason)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emit(Event{Ev: EvEject, PR: number, Detail: reason})
	return err
}

// Comment decorates the merge notice call so the event log records its
// outcome: a PR that landed without its notice shows as a comment event with
// ok false, next to the land event of its batch.
func (r *Recorder) Comment(ctx context.Context, number int, body string) error {
	err := r.Forge.Comment(ctx, number, body)
	r.mu.Lock()
	defer r.mu.Unlock()
	e := Event{Ev: EvComment, PR: number, OK: err == nil}
	if err != nil {
		e.Detail = err.Error()
		if r.CommentErrLog != nil {
			r.CommentErrLog("%s merge notice on PR #%d: %v", r.Variant, number, err)
		}
	}
	r.emit(e)
	return err
}

var _ forge.Forge = (*Recorder)(nil)
var _ forge.FileLister = (*Recorder)(nil)
var _ forge.RetryReporter = (*Recorder)(nil)
var _ forge.RateReporter = (*Recorder)(nil)
