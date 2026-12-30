package capacity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Severity levels.
const (
	SeverityNone     = ""
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Actions the detector asks for.
const (
	ActionNone    = ""
	ActionOpen    = "open"
	ActionComment = "comment"
	ActionRecover = "recover"
)

const (
	stateVersion = 1
	statePerm    = 0o644
	stateDirPerm = 0o755
)

// IssueRef points at the filed issue.
type IssueRef struct {
	Repo          string    `json:"repo"`
	Number        int       `json:"number"`
	URL           string    `json:"url"`
	OpenedAt      time.Time `json:"opened_at"`
	LastCommentAt time.Time `json:"last_comment_at"`
}

// State is the persisted detector state. It survives restarts so a shortfall
// is not re-announced; the issue marker is the second line of dedupe.
type State struct {
	Version      int       `json:"version"`
	Active       bool      `json:"active"`
	Severity     string    `json:"severity,omitempty"`
	StartedAt    time.Time `json:"started_at,omitempty"`
	BreachSince  time.Time `json:"breach_since,omitempty"`
	RecoverSince time.Time `json:"recover_since,omitempty"`
	// RunningBaseline is the running count when the queued count first passed
	// the threshold; growth beyond it means capacity is arriving.
	RunningBaseline *int      `json:"running_baseline,omitempty"`
	Issue           *IssueRef `json:"issue,omitempty"`
	LastTick        time.Time `json:"last_tick,omitempty"`
	LastAction      string    `json:"last_action,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

// Decision is what one Step asks the manager to do.
type Decision struct {
	Action   string
	Severity string
	Reason   string
}

// insufficientData reports whether the detector declines to judge the
// observation, and why. Step returns the cause in its decision reason and
// Manager.status shares the same gate, so the panel never reports ok where
// the detector took no action. Not insufficient: enough recent samples, an
// idle queue (recovery needs no wait samples) and a queue at or over the
// queued threshold (the queue-stuck trigger needs none either).
func insufficientData(o Observation, cfg Config) (bool, string) {
	if o.Recent != nil && o.Recent.N >= cfg.MinSamples {
		return false, ""
	}
	if !o.PendingKnown {
		return true, "no queue samples and the live queue was not read"
	}
	if o.Queued == 0 || o.Queued >= cfg.QueuedThreshold {
		return false, ""
	}
	return true, "too few queue samples to judge"
}

// Step advances the state with one observation and returns the action wanted.
// It changes timers and Active only; the manager records the issue and comment
// times once the forge call has succeeded, so a failed write is retried.
func Step(st *State, o Observation, cfg Config, now time.Time) Decision {
	st.Version, st.LastTick = stateVersion, now
	if bad, cause := insufficientData(o, cfg); bad {
		st.BreachSince, st.RecoverSince = time.Time{}, time.Time{}
		if !o.PendingKnown {
			st.RunningBaseline = nil
		}
		return Decision{Reason: "insufficient data: " + cause}
	}
	waitKnown := o.Recent != nil && o.Recent.N >= cfg.MinSamples
	idle := o.PendingKnown && o.Queued == 0 && !waitKnown
	p90 := 0.0
	if waitKnown {
		p90 = o.Recent.P90
	}
	waitBreach := waitKnown && p90 > cfg.WaitThreshold.Seconds()
	queueBreach := queueStuck(st, o, cfg)
	breach := waitBreach || queueBreach
	critical := (waitKnown && p90 >= cfg.CriticalWait.Seconds()) || o.Queued >= cfg.CriticalQueued
	sev := SeverityWarning
	if critical {
		sev = SeverityCritical
	}
	recovered := !queueOverThreshold(o, cfg) && ((waitKnown && p90 < cfg.RecoverBelow.Seconds()) || idle)

	if !st.Active {
		if !breach {
			st.BreachSince = time.Time{}
			return Decision{Reason: "no shortfall"}
		}
		if st.BreachSince.IsZero() {
			st.BreachSince = now
		}
		if now.Sub(st.BreachSince) < cfg.SustainFor {
			return Decision{Reason: "breach not yet sustained"}
		}
		st.Active, st.StartedAt, st.Severity, st.RecoverSince = true, now, sev, time.Time{}
		return Decision{Action: ActionOpen, Severity: sev, Reason: "breach sustained"}
	}
	switch {
	case breach:
		st.RecoverSince, st.Severity = time.Time{}, sev
		if st.Issue == nil {
			return Decision{Action: ActionOpen, Severity: sev, Reason: "shortfall continues, no issue filed yet"}
		}
		if now.Sub(st.Issue.LastCommentAt) >= cfg.CommentEvery {
			return Decision{Action: ActionComment, Severity: sev, Reason: "shortfall continues"}
		}
	case recovered:
		if st.RecoverSince.IsZero() {
			st.RecoverSince = now
		}
		if now.Sub(st.RecoverSince) >= cfg.RecoverFor {
			return Decision{Action: ActionRecover, Severity: st.Severity, Reason: "recovered"}
		}
	default:
		st.RecoverSince = time.Time{}
	}
	return Decision{Severity: st.Severity, Reason: "shortfall active"}
}

func queueOverThreshold(o Observation, cfg Config) bool {
	return o.PendingKnown && o.Queued >= cfg.QueuedThreshold
}

// queueStuck is the second trigger: many checks queued while the running
// count has not grown since the queue first passed the threshold.
func queueStuck(st *State, o Observation, cfg Config) bool {
	if !queueOverThreshold(o, cfg) {
		st.RunningBaseline = nil
		return false
	}
	if st.RunningBaseline == nil || o.Running > *st.RunningBaseline {
		grew := st.RunningBaseline != nil
		r := o.Running
		st.RunningBaseline = &r
		return !grew
	}
	return true
}

// LoadState reads the state file; a missing file is an empty state.
func LoadState(path string) (State, error) {
	var st State
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

// SaveState writes the state file atomically through a temp file in the same directory.
func SaveState(path string, st State) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, stateDirPerm); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".capacity-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(st); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), statePerm); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
