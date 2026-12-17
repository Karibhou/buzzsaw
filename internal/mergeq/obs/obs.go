// Package obs records what a merge queue does as JSON lines and summarises it.
// Recorder decorates any forge.Forge, so the same log and report serve a live
// queue, a shadow queue and the fake forge.
package obs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// Event names.
const (
	EvAdmit    = "admit"    // a PR was first seen admitted
	EvBuild    = "build"    // a temporary commit was created (one CI build)
	EvConflict = "conflict" // a member could not be merged onto the batch
	EvResult   = "result"   // first non-pending CI verdict of a build
	EvLand     = "land"     // base fast-forwarded to a build
	EvEject    = "eject"    // a PR was removed from the queue
	EvCancel   = "cancel"   // a build was deleted before it reported
	EvMoved    = "moved"    // fast-forward refused, base moved
	EvStats    = "stats"    // periodic counters
)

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

// Recorder wraps a forge and logs every queue-relevant call.
type Recorder struct {
	forge.Forge
	Variant string
	Now     func() time.Time

	mu     sync.Mutex
	enc    *json.Encoder
	seen   map[int]bool
	builds map[string]*build // by sha
	byRef  map[string]string // ref name to sha
}

// NewRecorder logs to w. Writers shared by several recorders must be safe for
// concurrent use; each Encode is one Write call.
func NewRecorder(f forge.Forge, w io.Writer, variant string) *Recorder {
	return &Recorder{Forge: f, Variant: variant, Now: time.Now, enc: json.NewEncoder(w),
		seen: map[int]bool{}, builds: map[string]*build{}, byRef: map[string]string{}}
}

// Log writes a free-form event such as a stats line.
func (r *Recorder) Log(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emit(e)
}

func (r *Recorder) emit(e Event) {
	e.T = r.Now().UTC()
	e.Variant = r.Variant
	_ = r.enc.Encode(e)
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
		r.builds[sha] = &build{prs: nums}
		r.byRef[name] = sha
		r.emit(Event{Ev: EvBuild, PRs: nums, SHA: sha, Ref: name})
	}
	return sha, err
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

func (r *Recorder) DeleteRef(ctx context.Context, name string) error {
	err := r.Forge.DeleteRef(ctx, name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if sha, ok := r.byRef[name]; ok {
		delete(r.byRef, name)
		if b := r.builds[sha]; b != nil && !b.landed && !b.reported {
			r.emit(Event{Ev: EvCancel, PRs: b.prs, SHA: sha, Ref: name})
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

var _ forge.Forge = (*Recorder)(nil)
