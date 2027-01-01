package loop_test

import (
	"errors"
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

func TestLoadStateFresh(t *testing.T) {
	dir := t.TempDir()
	// A saved state is not fresh and round-trips through the fresh-aware load.
	saved := loop.NewState()
	saved.PRs[7] = &loop.PRState{Readmits: 2}
	path := filepath.Join(dir, "state.json")
	if err := saved.Save(path); err != nil {
		t.Fatal(err)
	}
	st, fresh, err := loop.LoadStateFresh(path)
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		t.Error("an existing state file must not report fresh")
	}
	if st.PRs[7] == nil || st.PRs[7].Readmits != 2 {
		t.Errorf("existing state did not load, got %+v", st.PRs)
	}
	// A missing file is fresh and empty: the caller can warn that the guards
	// started empty rather than loaded.
	st, fresh, err = loop.LoadStateFresh(filepath.Join(dir, "absent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !fresh {
		t.Error("a missing state file must report fresh")
	}
	if st.PRs == nil || len(st.PRs)+len(st.Ledger) > 0 {
		t.Errorf("a fresh start should be an empty usable state, got %+v", st)
	}
	// An unreadable or corrupt file is an error either way, never fresh.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := loop.LoadStateFresh(bad); err == nil || fresh || !errors.Is(err, loop.ErrStateCorrupt) {
		t.Errorf("corrupt state should error as ErrStateCorrupt without fresh, got fresh=%t err=%v", fresh, err)
	}
	if _, fresh, err := loop.LoadStateFresh(dir); err == nil || fresh || errors.Is(err, loop.ErrStateCorrupt) {
		t.Errorf("reading a directory should error without fresh and not as corrupt, got fresh=%t err=%v", fresh, err)
	}
}

// TestLoadStateFreshCorruptInputs covers the files a host crash between the
// data write and the rename can leave: every one that does not parse is
// reported as ErrStateCorrupt, the error a supervised run quarantines.
func TestLoadStateFreshCorruptInputs(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"zero length", ""},
		{"partial", `{"version":1,"prs":{"41":{"readmits":2`},
		{"not json", "{not json"},
		{"wrong type", `{"version":"one"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := loop.LoadStateFresh(path); !errors.Is(err, loop.ErrStateCorrupt) {
				t.Errorf("err = %v, want ErrStateCorrupt", err)
			}
		})
	}
}

// TestQuarantineState moves a corrupt file aside under a stamped name that
// keeps its content, leaving the state path free for a fresh save.
func TestQuarantineState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	const body = `{"version":1,"prs":{"41"`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 4, 5, 6, 7, time.UTC)
	dst, err := loop.QuarantineState(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := path + ".corrupt-20270101T040506.000000007Z"; dst != want {
		t.Errorf("quarantined to %s, want %s", dst, want)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != body {
		t.Errorf("quarantined content = %q, %v; want the original", b, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state path still exists after quarantine: %v", err)
	}
	if _, err := loop.QuarantineState(path, now); err == nil {
		t.Error("quarantining a missing file should error")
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

func TestStatePrune(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	cases := []struct {
		name       string
		prs        map[int]*loop.PRState
		open       map[int]bool
		ledgerAges []time.Duration
		wantPRs    []int
		wantLedger int
	}{
		{
			name: "stale closed PR dropped, recent closed and open kept",
			prs: map[int]*loop.PRState{
				1: {AdmitAt: now.Add(-60 * day)},
				2: {AdmitAt: now.Add(-2 * day)},
				3: {AdmitAt: now.Add(-60 * day)},
				4: {AdmitAt: now.Add(-90 * day), TouchedAt: now.Add(-1 * day)},
			},
			open:    map[int]bool{3: true},
			wantPRs: []int{2, 3, 4},
		},
		{
			name:       "ledger ages out",
			ledgerAges: []time.Duration{200 * day, 10 * day, 91 * day, 1 * day},
			wantLedger: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := loop.NewState()
			for n, p := range tc.prs {
				st.PRs[n] = p
			}
			for i, a := range tc.ledgerAges {
				st.Ledger = append(st.Ledger, loop.LedgerEntry{PR: i, At: now.Add(-a)})
			}
			st.Prune(tc.open, now)
			if len(st.PRs) != len(tc.wantPRs) {
				t.Errorf("PRs = %d entries, want %v", len(st.PRs), tc.wantPRs)
			}
			for _, n := range tc.wantPRs {
				if st.PRs[n] == nil {
					t.Errorf("PR %d was pruned", n)
				}
			}
			if len(st.Ledger) != tc.wantLedger {
				t.Errorf("ledger = %d entries, want %d", len(st.Ledger), tc.wantLedger)
			}
		})
	}
}

func TestStatePruneCapsLedger(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := loop.NewState()
	for i := 0; i < loop.MaxLedger+10; i++ {
		st.Ledger = append(st.Ledger, loop.LedgerEntry{PR: i, At: now})
	}
	st.Prune(nil, now)
	if len(st.Ledger) != loop.MaxLedger || st.Ledger[0].PR != 10 {
		t.Errorf("ledger = %d entries starting at PR %d, want newest %d", len(st.Ledger), st.Ledger[0].PR, loop.MaxLedger)
	}
}
