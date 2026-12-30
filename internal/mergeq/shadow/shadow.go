// Package shadow runs the merge queue against a live repository without
// writing to it. A Source reads admitted PRs (read-only), and each Forge is a
// virtual host over that source: temporary refs are hashes, CI is a timer, and
// fast-forwards move a private base tip. The queue core is unchanged, so what
// it decides is what it would have decided live.
//
// Model limits, all stated in the report: CI wall time is a parameter, a
// virtual build is red only for PRs selected by FailRate, and merge conflicts
// between members are not detected.
package shadow

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
)

// Reader is the read-only host surface the shadow needs.
type Reader interface {
	forge.Forge
	PRInfo(ctx context.Context, number int) (github.PRInfo, error)
	HeadGreen(ctx context.Context, sha string, names []string) (bool, error)
}

// Source shares one cached read-only view among any number of variants.
type Source struct {
	in  Reader
	ttl time.Duration
	// HeadChecks, when set, replaces the all-checks gate on PR heads with
	// these named checks.
	HeadChecks []string
	now        func() time.Time

	mu      sync.Mutex
	cands   []forge.PR
	candsAt time.Time
	green   map[string]bool
	final   map[int]github.PRInfo // merged or closed PRs never change again
	tip     string
}

// NewSource caches live reads for ttl.
func NewSource(in Reader, ttl time.Duration) *Source {
	return &Source{in: in, ttl: ttl, now: time.Now, green: map[string]bool{}, final: map[int]github.PRInfo{}}
}

// Candidates returns admitted PRs whose head CI is green.
func (s *Source) Candidates(ctx context.Context, base string) ([]forge.PR, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cands != nil && s.now().Sub(s.candsAt) < s.ttl {
		return s.cands, nil
	}
	prs, err := s.in.ListQueued(ctx, base)
	if err != nil {
		return nil, err
	}
	out := []forge.PR{}
	for _, p := range prs {
		if !s.green[p.HeadSHA] {
			isGreen := false
			if len(s.HeadChecks) > 0 {
				g, err := s.in.HeadGreen(ctx, p.HeadSHA, s.HeadChecks)
				if err != nil {
					return nil, err
				}
				isGreen = g
			} else {
				st, err := s.in.RefStatus(ctx, "", p.HeadSHA)
				if err != nil {
					return nil, err
				}
				isGreen = st.State == forge.Success
			}
			if !isGreen {
				continue
			}
			s.green[p.HeadSHA] = true
		}
		out = append(out, p)
	}
	s.cands, s.candsAt = out, s.now()
	return out, nil
}

// Info returns the state of a PR no longer among the candidates.
func (s *Source) Info(ctx context.Context, n int) (github.PRInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i, ok := s.final[n]; ok {
		return i, nil
	}
	i, err := s.in.PRInfo(ctx, n)
	if err != nil {
		return i, err
	}
	if i.State == "closed" {
		s.final[n] = i
	}
	return i, nil
}

// Tip returns the live base tip once; variants then keep their own.
func (s *Source) Tip(ctx context.Context, base string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tip == "" {
		t, err := s.in.BaseTip(ctx, base)
		if err != nil {
			return "", err
		}
		s.tip = t
	}
	return s.tip, nil
}

type vref struct {
	parent  string
	created time.Time
	members []int
	bad     []int
}

// Config tunes one virtual host.
type Config struct {
	CIWall   time.Duration // time a virtual build takes
	FailRate float64       // share of PRs that turn any build containing them red
	Now      func() time.Time
}

// Forge is one virtual host. It implements forge.Forge and never writes.
type Forge struct {
	src *Source
	cfg Config

	mu      sync.Mutex
	tip     string
	refs    map[string]*vref // by sha
	sticky  map[int]forge.PR
	landed  map[int]bool
	ejected map[int]bool
}

// New returns a virtual host over src.
func New(src *Source, cfg Config) *Forge {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Forge{src: src, cfg: cfg, refs: map[string]*vref{}, sticky: map[int]forge.PR{},
		landed: map[int]bool{}, ejected: map[int]bool{}}
}

func (f *Forge) Kind() string { return "shadow" }

// ListQueued keeps every admitted PR until the virtual queue lands or ejects
// it, even after the real repository merged it, so the two timelines compare.
func (f *Forge) ListQueued(ctx context.Context, base string) ([]forge.PR, error) {
	live, err := f.src.Candidates(ctx, base)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := map[int]bool{}
	for _, p := range live {
		cur[p.Number] = true
		if !f.landed[p.Number] && !f.ejected[p.Number] {
			f.sticky[p.Number] = p
		}
	}
	for n := range f.sticky {
		if cur[n] {
			continue
		}
		i, err := f.src.Info(ctx, n)
		if err != nil {
			return nil, err
		}
		if !i.Merged {
			delete(f.sticky, n)
		}
	}
	out := make([]forge.PR, 0, len(f.sticky))
	for _, p := range f.sticky {
		out = append(out, p)
	}
	return out, nil
}

func (f *Forge) BaseTip(ctx context.Context, base string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tip == "" {
		t, err := f.src.Tip(ctx, base)
		if err != nil {
			return "", err
		}
		f.tip = t
	}
	return f.tip, nil
}

func (f *Forge) fails(n int) bool {
	if f.cfg.FailRate <= 0 {
		return false
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "shadow-%d", n)
	const buckets = 10000
	return float64(h.Sum32()%buckets) < f.cfg.FailRate*buckets
}

func (f *Forge) CreateTempRef(_ context.Context, name, parent string, members []forge.PR) (string, error) {
	h := sha1.New()
	h.Write([]byte(name + parent))
	v := &vref{parent: parent, created: f.cfg.Now()}
	for _, m := range members {
		h.Write([]byte(m.HeadSHA))
		v.members = append(v.members, m.Number)
		if f.fails(m.Number) {
			v.bad = append(v.bad, m.Number)
		}
	}
	sha := hex.EncodeToString(h.Sum(nil))
	f.mu.Lock()
	f.refs[sha] = v
	f.mu.Unlock()
	return sha, nil
}

func (f *Forge) RefStatus(_ context.Context, _ string, sha string) (forge.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.refs[sha]
	if !ok || f.cfg.Now().Sub(v.created) < f.cfg.CIWall {
		return forge.Status{State: forge.Pending}, nil
	}
	if len(v.bad) > 0 {
		return forge.Status{State: forge.Failure, Detail: fmt.Sprintf("injected failure in %v", v.bad)}, nil
	}
	return forge.Status{State: forge.Success}, nil
}

func (f *Forge) FastForward(_ context.Context, _ string, sha string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.refs[sha]
	if !ok || v.parent != f.tip {
		return forge.ErrBaseMoved
	}
	f.tip = sha
	for _, n := range v.members {
		f.landed[n] = true
		delete(f.sticky, n)
	}
	return nil
}

func (f *Forge) DeleteRef(context.Context, string) error { return nil }

func (f *Forge) Comment(context.Context, int, string) error { return nil }

func (f *Forge) Dequeue(_ context.Context, n int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ejected[n] = true
	delete(f.sticky, n)
	return nil
}

// RateBudget and RetryStats forward the source forge's readings. A shadow run
// spends the same token and adapter the live queue does, and the queue probes
// these optional interfaces through whatever it holds, decorator included, so
// a virtual forge that hid them would drop the series from a shadow scrape.
// Unknown and zero when the source reports none.
func (f *Forge) RateBudget() (forge.RateBudget, bool) {
	if r, ok := f.src.in.(forge.RateReporter); ok {
		return r.RateBudget()
	}
	return forge.RateBudget{}, false
}

func (f *Forge) RetryStats() forge.RetryStats {
	if r, ok := f.src.in.(forge.RetryReporter); ok {
		return r.RetryStats()
	}
	return forge.RetryStats{}
}

var _ forge.Forge = (*Forge)(nil)
var _ forge.RateReporter = (*Forge)(nil)
var _ forge.RetryReporter = (*Forge)(nil)
