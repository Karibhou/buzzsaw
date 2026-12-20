package loop_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/loop"
)

func TestStateSaveLoadRoundTrip(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := loop.NewState()
	st.PRs[7] = &loop.PRState{Readmits: 2, AdmitAt: at, EjectHead: "h1", Touched: "rerun-failed", Commented: "real-failure@h1", Parked: true}
	st.Ledger = append(st.Ledger, loop.LedgerEntry{PR: 7, Action: "rerun-failed", Head: "h1", At: at})

	path := filepath.Join(t.TempDir(), "nested", "state.json")
	if err := st.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("state file mode = %o, want 600", got)
	}
	got, err := loop.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	p := got.PRs[7]
	if p == nil || p.Readmits != 2 || !p.AdmitAt.Equal(at) || p.EjectHead != "h1" || p.Touched != "rerun-failed" || p.Commented != "real-failure@h1" || !p.Parked {
		t.Errorf("PR state did not round-trip: %+v", p)
	}
	if len(got.Ledger) != 1 || got.Ledger[0].PR != 7 || got.Ledger[0].Action != "rerun-failed" || !got.Ledger[0].At.Equal(at) {
		t.Errorf("ledger did not round-trip: %+v", got.Ledger)
	}
}

func TestLoadStateMissingFileIsEmpty(t *testing.T) {
	st, err := loop.LoadState(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.PRs == nil || len(st.PRs) != 0 || len(st.Ledger) != 0 {
		t.Errorf("missing file should give an empty usable state, got %+v", st)
	}
}

func TestLoadStateNullPRsGetsMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"prs":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := loop.LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.PRs == nil {
		t.Fatal("PRs map must be non-nil so callers can write to it")
	}
	st.PRs[1] = &loop.PRState{}
}

func TestLoadStateErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loop.LoadState(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("corrupt state should error naming the file, got %v", err)
	}
	// A directory exists but cannot be read as a file: not ErrNotExist.
	if _, err := loop.LoadState(dir); err == nil {
		t.Error("reading a directory should be an error, not an empty state")
	}
}

func TestStateCloneIsIndependent(t *testing.T) {
	st := loop.NewState()
	st.PRs[1] = &loop.PRState{Readmits: 1}
	st.Ledger = append(st.Ledger, loop.LedgerEntry{PR: 1, Action: "update-branch"})

	c := st.Clone()
	c.PRs[1].Readmits = 9
	c.PRs[2] = &loop.PRState{}
	c.Ledger[0].Action = "changed"
	c.Ledger = append(c.Ledger, loop.LedgerEntry{PR: 2})

	if st.PRs[1].Readmits != 1 || len(st.PRs) != 1 {
		t.Errorf("mutating the clone changed the original PRs: %+v", st.PRs)
	}
	if len(st.Ledger) != 1 || st.Ledger[0].Action != "update-branch" {
		t.Errorf("mutating the clone changed the original ledger: %+v", st.Ledger)
	}
}

func TestDefaultStatePath(t *testing.T) {
	t.Setenv(loop.StateEnv, "")
	if got, want := loop.DefaultStatePath("/var/lib/bz", "org/repo"), filepath.Join("/var/lib/bz", "loop-org-repo.json"); got != want {
		t.Errorf("DefaultStatePath = %q, want %q", got, want)
	}
	t.Setenv(loop.StateEnv, "/custom/state.json")
	if got := loop.DefaultStatePath("/var/lib/bz", "org/repo"); got != "/custom/state.json" {
		t.Errorf("env override ignored, got %q", got)
	}
}
