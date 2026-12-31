package obs

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// failTrigger declines every CI dispatch, the way a dead EventListener or a
// refused workflow_dispatch does.
type failTrigger struct{ err error }

func (ft failTrigger) Trigger(context.Context, citrigger.Target) error { return ft.err }

// The build event means a build whose CI dispatch started, not a ref that
// was created: while the trigger is broken, every tick creates a ref, fails
// the dispatch and deletes the ref again, so a build line per created ref
// would read as build progress exactly then, inflating the report's Builds
// column while builds_total stays flat and the stats line's builds=N
// disagrees with the trail.
func TestBuildEventWaitsForTheDispatch(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := fake.New("main", clock, 10*time.Minute)
	var buf bytes.Buffer
	rec := NewRecorder(f, &buf, "v")
	rec.Now = clock
	errTrigger := errors.New("workflow_dispatch: 422")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1,
		MaxWait: time.Minute, Now: clock, Trigger: failTrigger{errTrigger}})
	f.AddPR(1, "main", map[string]string{"f1": "x"}, 0)
	f.Enqueue(1)
	const ticks = 3
	for i := 0; i < ticks; i++ {
		if err := q.Tick(context.Background()); !errors.Is(err, errTrigger) {
			t.Fatalf("tick %d error %v, want the trigger error", i+1, err)
		}
		now = now.Add(30 * time.Second)
	}
	evs, _, err := Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	var builds, cancels int
	for _, e := range evs {
		switch e.Ev {
		case EvBuild:
			builds++
		case EvCancel:
			cancels++
			if !strings.Contains(e.Detail, "dispatch failed") || !strings.Contains(e.Detail, errTrigger.Error()) {
				t.Fatalf("cancel detail %q, want the dispatch failure and its error named", e.Detail)
			}
		}
	}
	if builds != 0 {
		t.Fatalf("%d build events, want none while the trigger is broken", builds)
	}
	if cancels != ticks {
		t.Fatalf("%d cancel events, want one per attempted dispatch", cancels)
	}
	if s := Summarize(evs, "v", 100); s.Builds != 0 {
		t.Fatalf("report counts %d builds, want 0", s.Builds)
	}
}

// A teardown's cancel event names its cause, so a trail read after the pod
// is gone tells an invalidation from a dispatch failure without joining the
// stderr tick log, which does not survive the pod.
func TestCancelEventNamesItsCause(t *testing.T) {
	tests := []struct {
		name string
		move func(f *fake.Forge)
		want string
	}{
		{"base moved", func(f *fake.Forge) {
			f.ExternalPush("main", map[string]string{"ext": "1"})
		}, "base moved"},
		{"members changed", func(f *fake.Forge) {
			f.Push(1, map[string]string{"f1": "y"})
		}, "members changed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			f := fake.New("main", clock, 10*time.Minute)
			var buf bytes.Buffer
			rec := NewRecorder(f, &buf, "v")
			rec.Now = clock
			q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, MaxWait: time.Minute, Now: clock})
			f.AddPR(1, "main", map[string]string{"f1": "x"}, 0)
			f.Enqueue(1)
			if err := q.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			now = now.Add(30 * time.Second)
			tc.move(f)
			if err := q.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			evs, _, err := Read(&buf)
			if err != nil {
				t.Fatal(err)
			}
			var builds, cancels int
			for _, e := range evs {
				switch e.Ev {
				case EvBuild:
					builds++
				case EvCancel:
					cancels++
					if e.Detail != tc.want {
						t.Fatalf("cancel detail %q, want %q", e.Detail, tc.want)
					}
				}
			}
			// One build before the move, one rebuild after the teardown.
			if builds != 2 {
				t.Fatalf("%d build events, want 2", builds)
			}
			if cancels != 1 {
				t.Fatalf("%d cancel events, want 1", cancels)
			}
		})
	}
}

// The recorder registers a temp ref without writing a build event, writes it
// on BuildDispatched, and folds a multi-line cause onto one line the way the
// gate and round causes are folded.
func TestRecorderDispatchAndCauseEvents(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := fake.New("main", clock, 10*time.Minute)
	var buf bytes.Buffer
	rec := NewRecorder(f, &buf, "v")
	rec.Now = clock
	ctx := context.Background()
	head := f.AddPR(1, "main", map[string]string{"f1": "x"}, 0)
	tip, err := f.BaseTip(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	const ref = "buzzsaw/queue/t1"
	sha, err := rec.CreateTempRef(ctx, ref, tip, []forge.PR{{Number: 1, HeadSHA: head}})
	if err != nil {
		t.Fatal(err)
	}
	evs, _, err := Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("ref creation alone wrote %+v, want no event", evs)
	}
	rec.BuildDispatched(ref, sha)
	rec.BuildDispatched("unknown-ref", "unknown-sha") // must be ignored, nothing is registered
	if err := rec.DeleteRefCause(ctx, ref, "dispatch failed: line one\nline two\n\nline three"); err != nil {
		t.Fatal(err)
	}
	evs, _, err = Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("events %+v, want a build and a cancel", evs)
	}
	b, c := evs[0], evs[1]
	if b.Ev != EvBuild || b.SHA != sha || b.Ref != ref || len(b.PRs) != 1 || b.PRs[0] != 1 {
		t.Fatalf("build event = %+v, want PR 1 on %s at %s", b, ref, sha)
	}
	if c.Ev != EvCancel || c.Detail != "dispatch failed: line one line two line three" {
		t.Fatalf("cancel event = %+v, want the folded cause", c)
	}
}
