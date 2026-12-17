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
)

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
	// Ledger is append-only: one entry per applied rerun-failed or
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
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	st := NewState()
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("loop: state file %s: %w", path, err)
	}
	if st.PRs == nil {
		st.PRs = map[int]*PRState{}
	}
	return st, nil
}

// Save writes the state atomically.
func (s *State) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), stateDirMode); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, stateFileMode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
