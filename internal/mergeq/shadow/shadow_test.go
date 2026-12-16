package shadow

import (
	"context"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
)

const (
	base   = "main"
	ciWall = 12 * time.Minute
	tick   = 30 * time.Second
)

// reader is a fake host whose PR heads are always green and whose PRs can
// "merge in reality" (vanish from the queue and report merged).
type reader struct {
	*fake.Forge
	gone map[int]bool
}

func (r *reader) ListQueued(ctx context.Context, b string) ([]forge.PR, error) {
	all, err := r.Forge.ListQueued(ctx, b)
	var out []forge.PR
	for _, p := range all {
		if !r.gone[p.Number] {
			out = append(out, p)
		}
	}
	return out, err
}

func (r *reader) RefStatus(context.Context, string, string) (forge.Status, error) {
	return forge.Status{State: forge.Success}, nil
}

func (r *reader) HeadGreen(context.Context, string, []string) (bool, error) { return true, nil }

func (r *reader) PRInfo(_ context.Context, n int) (github.PRInfo, error) {
	return github.PRInfo{Number: n, State: "closed", Merged: r.gone[n]}, nil
}

func drive(t *testing.T, q *mergeq.Queue, now *time.Time, d time.Duration) {
	t.Helper()
	for end := now.Add(d); now.Before(end); *now = now.Add(tick) {
		if err := q.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func setup(failRate float64, batch int) (*reader, *mergeq.Queue, *time.Time) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	f := fake.New(base, func() time.Time { return now }, ciWall)
	r := &reader{Forge: f, gone: map[int]bool{}}
	for i := 1; i <= 6; i++ {
		f.AddPR(i, base, map[string]string{string(rune('a' + i)): "x"}, 0)
		f.Enqueue(i)
	}
	src := NewSource(r, 0)
	sf := New(src, Config{CIWall: ciWall, FailRate: failRate, Now: func() time.Time { return now }})
	q := mergeq.New(sf, mergeq.Config{Base: base, BatchSize: batch, Depth: 2, MaxWait: time.Minute, Now: func() time.Time { return now }})
	return r, q, &now
}

func TestShadowLandsVirtuallyAndNeverWrites(t *testing.T) {
	r, q, now := setup(0, 3)
	tip, _ := r.BaseTip(context.Background(), base)
	// Reality merges PR 1 meanwhile; the virtual queue must still land it once.
	drive(t, q, now, tick)
	r.gone[1] = true
	drive(t, q, now, 40*time.Minute)
	if s := q.Stats(); s.Landed != 6 || s.BatchesBuilt != 2 {
		t.Fatalf("want 6 landed in 2 builds, got %+v", s)
	}
	if after, _ := r.BaseTip(context.Background(), base); after != tip {
		t.Fatal("shadow moved the real base")
	}
	if n := r.Builds(); n != 0 {
		t.Fatalf("shadow created %d real builds", n)
	}
}

func TestShadowInjectedFailureBisects(t *testing.T) {
	_, q, now := setup(1, 2)
	drive(t, q, now, 3*time.Hour)
	s := q.Stats()
	if s.Landed != 0 || s.Ejected != 6 || s.Bisects == 0 {
		t.Fatalf("every PR is red: want 0 landed, 6 ejected, bisects, got %+v", s)
	}
}
