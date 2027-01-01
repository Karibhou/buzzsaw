package loop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	stateVersion  = 1
	stateFileMode = 0o600
	stateDirMode  = 0o755

	// PRRetention is how long the state keeps a PR that is no longer open
	// before its guard entry is dropped.
	PRRetention = 30 * 24 * time.Hour
	// LedgerRetention is how long a ledger entry stays creditable. It is
	// longer than the scoreboard's merged-PR window, so ageing never costs a
	// credit; MaxLedger caps the count as a second bound.
	LedgerRetention = 90 * 24 * time.Hour
	MaxLedger       = 5000

	// corruptSuffix names a quarantined state file: path + corruptSuffix +
	// a UTC timestamp in corruptStampLayout.
	corruptSuffix      = ".corrupt-"
	corruptStampLayout = "20060102T150405.000000000Z"
)

// ErrStateCorrupt marks a state file that exists and was read but does not
// parse, such as the zero-length or partial file a host crash can leave. A
// supervised caller can quarantine it with QuarantineState and start empty;
// other callers report it.
var ErrStateCorrupt = errors.New("state file is corrupt")

// PRState is what the loop remembers about one PR between runs. It exists so
// the guards (max re-admits, cool-down, one comment per diagnosis) hold across
// runs and across restarts.
type PRState struct {
	// Readmits counts re-admissions after an ejection.
	Readmits int `json:"readmits"`
	// AdmitAt is when the loop last admitted or re-admitted the PR.
	AdmitAt time.Time `json:"admit_at,omitempty"`
	// EjectHead and EjectAt record the head and the time the loop first saw
	// the current ejection.
	EjectHead string    `json:"eject_head,omitempty"`
	EjectAt   time.Time `json:"eject_at,omitempty"`
	// Touched is the last unstick action the loop ran on the PR, with the
	// head and time, so it is not repeated while CI is still running.
	Touched     string    `json:"touched,omitempty"`
	TouchedHead string    `json:"touched_head,omitempty"`
	TouchedAt   time.Time `json:"touched_at,omitempty"`
	// Commented is "class@head" of the last diagnosis comment.
	Commented string `json:"commented,omitempty"`
	Parked    bool   `json:"parked,omitempty"`
}

// State is the persisted guard state for one repository.
type State struct {
	Version int              `json:"version"`
	PRs     map[int]*PRState `json:"prs"`
	// Ledger is append-only between prunes: one entry per applied rerun-failed or
	// update-branch, so later merges can be credited to unstick.
	Ledger []LedgerEntry `json:"ledger,omitempty"`
}

// LedgerEntry records one unstick action the loop applied to a PR.
type LedgerEntry struct {
	PR     int       `json:"pr"`
	Action string    `json:"action"`
	Head   string    `json:"head"`
	At     time.Time `json:"at"`
}

// NewState returns an empty state.
func NewState() *State { return &State{Version: stateVersion, PRs: map[int]*PRState{}} }

func (s *State) pr(n int) *PRState {
	if s.PRs == nil {
		s.PRs = map[int]*PRState{}
	}
	p, ok := s.PRs[n]
	if !ok {
		p = &PRState{}
		s.PRs[n] = p
	}
	return p
}

// Prune bounds the state. A PR entry is dropped once the PR is absent from
// open and its last recorded activity is older than PRRetention, so a PR that
// merges, or briefly drops out of the list, keeps its guards for the window.
// Ledger entries older than LedgerRetention are dropped, and only the newest
// MaxLedger are kept.
func (s *State) Prune(open map[int]bool, now time.Time) {
	for n, p := range s.PRs {
		if open[n] {
			continue
		}
		last := p.AdmitAt
		for _, t := range []time.Time{p.EjectAt, p.TouchedAt} {
			if t.After(last) {
				last = t
			}
		}
		if now.Sub(last) > PRRetention {
			delete(s.PRs, n)
		}
	}
	keep := s.Ledger[:0]
	for _, e := range s.Ledger {
		if now.Sub(e.At) <= LedgerRetention {
			keep = append(keep, e)
		}
	}
	if len(keep) > MaxLedger {
		keep = keep[len(keep)-MaxLedger:]
	}
	s.Ledger = keep
}

// Clone copies the state so a dry run can observe without changing it.
func (s *State) Clone() *State {
	out := NewState()
	out.Ledger = append(out.Ledger, s.Ledger...)
	for n, p := range s.PRs {
		c := *p
		out.PRs[n] = &c
	}
	return out
}

// DefaultStatePath is BUZZSAW_LOOP_STATE, or a per-repository file in dir.
func DefaultStatePath(dir, repo string) string {
	if p := os.Getenv(StateEnv); p != "" {
		return p
	}
	return filepath.Join(dir, "loop-"+strings.ReplaceAll(repo, "/", "-")+".json")
}

// LoadState reads path; a missing file is an empty state.
func LoadState(path string) (*State, error) {
	st, _, err := LoadStateFresh(path)
	return st, err
}

// LoadStateFresh reads path the way LoadState does, and also reports whether
// the file was missing, so a mutating caller can tell a first run (fresh, the
// file never existed) from a restart that lost the guards (fresh, but the run
// is a restart). A lost file resets every in-memory guard: re-admit budgets,
// comment and action dedupe, and the ledger.
func LoadStateFresh(path string) (*State, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), true, nil
	}
	if err != nil {
		return nil, false, err
	}
	st := NewState()
	if err := json.Unmarshal(b, st); err != nil {
		return nil, false, fmt.Errorf("loop: state file %s: %w: %w", path, ErrStateCorrupt, err)
	}
	if st.PRs == nil {
		st.PRs = map[int]*PRState{}
	}
	return st, false, nil
}

// QuarantineState moves the state file at path aside to
// path.corrupt-<UTC stamp>, so its content survives for diagnosis while the
// caller starts from an empty state, and returns the new name.
func QuarantineState(path string, now time.Time) (string, error) {
	dst := path + corruptSuffix + now.UTC().Format(corruptStampLayout)
	if err := os.Rename(path, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// Save writes the state atomically and durably: the temp file is synced
// before the rename and the directory after it, so a host crash leaves
// either the old file or the new one, not a zero-length or partial file at
// path.
func (s *State) Save(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, stateDirMode); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, b); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// writeSynced writes b to name and syncs it to storage before closing.
func writeSynced(name string, b []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, stateFileMode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir syncs dir so a rename inside it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}
