// Exercises for the host-mock surface: the state a mock server exposes to an
// adapter's tests, plus the model's error branches that the conformance
// suite's happy paths never hit.
package fake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

func newHost() (*Forge, *time.Time) {
	now := time.Unix(0, 0)
	f := New("main", func() time.Time { return now }, time.Minute)
	return f, &now
}

func TestPRStatesAndQueueFlags(t *testing.T) {
	f, _ := newHost()
	f.AddPR(1, "main", map[string]string{"a": "1"}, 0)
	f.AddPR(2, "main", map[string]string{"b": "1"}, 5)
	f.Enqueue(1)
	f.Enqueue(2)
	f.SetHold(2, true)
	f.MarkFailed(2)
	f.SetQueued(2, false)
	st := f.PRStates("main")
	if len(st) != 2 {
		t.Fatalf("PRStates = %+v, want both PRs", st)
	}
	by := map[int]PRState{}
	for _, s := range st {
		by[s.Number] = s
	}
	if !by[1].Queued || by[1].Failed || by[1].Hold {
		t.Fatalf("PR 1 state = %+v, want queued and clean", by[1])
	}
	if by[2].Queued || !by[2].Failed || !by[2].Hold || by[2].Priority != 5 {
		t.Fatalf("PR 2 state = %+v, want failed, held and priority 5", by[2])
	}
}

func TestRefAndMergeHelpers(t *testing.T) {
	f, _ := newHost()
	tip, _ := f.BaseTip(context.Background(), "main")
	if _, ok := f.RefSHA("nope"); ok {
		t.Fatal("RefSHA found a ref that was never created")
	}
	if !f.CreateRef("buzzsaw/queue/x", tip) {
		t.Fatal("CreateRef refused a fresh name on a known commit")
	}
	if f.CreateRef("buzzsaw/queue/x", tip) {
		t.Fatal("CreateRef allowed a second ref of the same name")
	}
	if f.CreateRef("other", "unknown-sha") {
		t.Fatal("CreateRef allowed an unknown commit")
	}
	head1 := f.AddPR(1, "main", map[string]string{"a": "1"}, 0)
	head2 := f.AddPR(2, "main", map[string]string{"a": "2"}, 0)
	if !f.CanMerge("buzzsaw/queue/x", head1) {
		t.Fatal("CanMerge refused a clean merge")
	}
	merged, ok := f.MergeInto("buzzsaw/queue/x", head1)
	if !ok || merged == tip {
		t.Fatalf("MergeInto = %q, %v; want a new merge commit", merged, ok)
	}
	if f.CanMerge("buzzsaw/queue/x", head2) {
		t.Fatal("CanMerge accepted a change that conflicts with the merged one")
	}
	if _, ok := f.MergeInto("buzzsaw/queue/x", head2); ok {
		t.Fatal("MergeInto accepted a conflicting head")
	}
}

func TestStatusOfAndContains(t *testing.T) {
	f, now := newHost()
	f.AddPR(1, "main", map[string]string{"a": "1"}, 0)
	f.Enqueue(1)
	prs, _ := f.ListQueued(context.Background(), "main")
	tip, _ := f.BaseTip(context.Background(), "main")
	built, err := f.CreateTempRef(context.Background(), "buzzsaw/queue/s", tip, prs)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.StatusOf(built).State; got != forge.Pending {
		t.Fatalf("StatusOf before the delay = %v, want pending", got)
	}
	*now = now.Add(2 * time.Minute)
	if got := f.StatusOf(built).State; got != forge.Success {
		t.Fatalf("StatusOf after the delay = %v, want success", got)
	}
	if !f.Contains(built, built) {
		t.Fatal("Contains must treat a commit as its own ancestor")
	}
	if f.Contains(tip, "unknown") {
		t.Fatal("Contains accepted an unknown commit")
	}
}

func TestListFilesAgainstFirstParent(t *testing.T) {
	f, _ := newHost()
	f.AddPR(1, "main", map[string]string{"a": "1", "b": "keep"}, 0)
	files, err := f.ListFiles(context.Background(), 1)
	if err != nil || len(files) != 2 {
		t.Fatalf("ListFiles = %v, %v; want both changed paths", files, err)
	}
	// A push adds a path; the new head lists only that change against its parent.
	f.Push(1, map[string]string{"c": "1"})
	files, err = f.ListFiles(context.Background(), 1)
	if err != nil || len(files) != 1 || files[0] != "c" {
		t.Fatalf("ListFiles after push = %v, %v; want only the new path", files, err)
	}
	if _, err := f.ListFiles(context.Background(), 99); err == nil {
		t.Fatal("ListFiles on a missing PR must fail")
	}
}

func TestModelErrorBranches(t *testing.T) {
	f, _ := newHost()
	tip, _ := f.BaseTip(context.Background(), "main")
	if _, err := f.BaseTip(context.Background(), "no-such-branch"); err == nil {
		t.Fatal("BaseTip on a missing branch must fail")
	}
	if _, err := f.CreateTempRef(context.Background(), "t", "unknown", nil); err == nil {
		t.Fatal("CreateTempRef on an unknown parent must fail")
	}
	if _, err := f.CreateTempRef(context.Background(), "main", tip, nil); err == nil {
		t.Fatal("CreateTempRef over an existing ref must fail")
	}
	unknown := []forge.PR{{Number: 1, HeadSHA: "not-a-commit"}}
	if _, err := f.CreateTempRef(context.Background(), "t2", tip, unknown); err == nil {
		t.Fatal("CreateTempRef with an unknown member head must fail")
	}
	if _, err := f.RefStatus(context.Background(), "main", "not-the-tip"); err == nil {
		t.Fatal("RefStatus with a mismatched sha must fail")
	}
	if err := f.FastForward(context.Background(), "main", tip); err != nil {
		t.Fatalf("fast-forward to the current tip must succeed: %v", err)
	}
}

func TestCommentFailureAndObservation(t *testing.T) {
	f, _ := newHost()
	f.AddPR(1, "main", map[string]string{"a": "1"}, 0)
	if err := f.Comment(context.Background(), 1, "hello"); err != nil {
		t.Fatal(err)
	}
	if got := f.Comments(1); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("Comments = %v", got)
	}
	sentinel := errors.New("cannot post")
	f.CommentErr = sentinel
	if err := f.Comment(context.Background(), 1, "again"); !errors.Is(err, sentinel) {
		t.Fatalf("Comment error = %v, want the sentinel", err)
	}
	if got := f.Comments(1); len(got) != 1 {
		t.Fatalf("a failed comment was recorded: %v", got)
	}
	f.CommentErr = nil
	if err := f.Dequeue(context.Background(), 1, "reason"); err != nil {
		t.Fatal(err)
	}
	if !f.Failed(1) {
		t.Fatal("Dequeue must mark the PR failed")
	}
	if got := f.Comments(1); len(got) != 2 {
		t.Fatalf("Comments after dequeue = %v", got)
	}
}

func TestObservationHelpers(t *testing.T) {
	f, _ := newHost()
	f.AddPR(1, "main", map[string]string{"a": "1"}, 0)
	if len(f.Refs()) != 1 {
		t.Fatalf("Refs = %v, want only main", f.Refs())
	}
	if got := f.BaseFiles("main"); len(got) != 0 {
		t.Fatalf("BaseFiles = %v, want the empty root commit", got)
	}
	f.Enqueue(1)
	prs, _ := f.ListQueued(context.Background(), "main")
	tip, _ := f.BaseTip(context.Background(), "main")
	merged, err := f.CreateTempRef(context.Background(), "buzzsaw/queue/t", tip, prs)
	if err != nil {
		t.Fatal(err)
	}
	if f.Builds() != 1 {
		t.Fatalf("Builds = %d, want the temp commit counted once", f.Builds())
	}
	if err := f.FastForward(context.Background(), "main", merged); err != nil {
		t.Fatal(err)
	}
	spine := f.BaseSpine("main")
	if len(spine) != 2 || spine[0] != merged || spine[1] != tip {
		t.Fatalf("BaseSpine = %v, want the merge then the root on the first-parent line", spine)
	}
	if !f.Merged(1, "main") {
		t.Fatal("Merged must see the PR head contained in base")
	}
	if !f.MergedSet("main")[1] {
		t.Fatalf("MergedSet = %v, want PR 1", f.MergedSet("main"))
	}
}
