package capacity

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Status states.
const (
	StateOK        = "ok"
	StateWatching  = "watching"
	StateShortfall = "shortfall"
	StateUnknown   = "unknown"
)

// Status is the panel `capacity` document.
type Status struct {
	State    string `json:"state"`
	Severity string `json:"severity,omitempty"`
	Summary  string `json:"summary"`
	// DryRun is true when filing is off: detection runs, nothing is written.
	DryRun           bool       `json:"dry_run"`
	IssueNumber      *int       `json:"issue_number,omitempty"`
	IssueURL         string     `json:"issue_url,omitempty"`
	Since            *time.Time `json:"since,omitempty"`
	RecentP90Seconds *float64   `json:"recent_queue_p90_seconds"`
	QueuedChecks     *int       `json:"queued_checks"`
	RunningChecks    *int       `json:"running_checks"`
	LastAction       string     `json:"last_action,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	Evidence         *Evidence  `json:"evidence,omitempty"`
}

// Evidence is the worst per-check and per-pool detail shown with a status.
type Evidence struct {
	Checks []CheckStat `json:"checks"`
	Pools  []PoolStat  `json:"pools"`
	PRs    []int       `json:"affected_prs"`
}

// Manager runs the detector on each observation and files through the forge.
// It is safe for concurrent use.
type Manager struct {
	Cfg Config
	// Repo is the CI repository being watched (OWNER/REPO).
	Repo string
	// Forge writes the issue; nil means filing is unavailable (no token).
	Forge IssueForge
	// StatePath persists State; empty keeps it in memory only.
	StatePath string
	// Log receives one line per capacity action and per failure, prefixed
	// with the watched repo; nil logs nothing.
	Log func(format string, args ...any)
	// LogWarn receives degraded-but-serving lines (detector state that
	// cannot be loaded); LogErr receives failures (a failed forge write,
	// filing without a token, state that cannot be saved). Each falls back
	// to Log when nil, so a caller that sets only Log keeps every line.
	LogWarn func(format string, args ...any)
	LogErr  func(format string, args ...any)

	mu     sync.Mutex
	loaded bool
	state  State

	// filingErrors counts failed issue-filing attempts, read lock-free by
	// the /metrics exposition.
	filingErrors atomic.Uint64
}

// FilingErrors returns how many issue-filing attempts have failed since the
// manager was created (forge errors, or filing enabled without a token).
func (m *Manager) FilingErrors() uint64 { return m.filingErrors.Load() }

// Logf writes one capacity log line through Log, prefixed with the watched
// repo, so an operator sees actions and failures without reading the panel
// JSON. It drops the line when Log is nil.
func (m *Manager) Logf(format string, args ...any) {
	if m.Log != nil {
		m.Log(m.Repo+": "+format, args...)
	}
}

// Warnf is Logf at the degraded level: it uses LogWarn, else Log.
func (m *Manager) Warnf(format string, args ...any) {
	m.logVia(m.LogWarn, format, args...)
}

// Errorf is Logf at the failure level: it uses LogErr, else Log.
func (m *Manager) Errorf(format string, args ...any) {
	m.logVia(m.LogErr, format, args...)
}

func (m *Manager) logVia(f func(string, ...any), format string, args ...any) {
	if f == nil {
		f = m.Log
	}
	if f != nil {
		f(m.Repo+": "+format, args...)
	}
}

// Tick feeds one observation and performs any resulting action.
func (m *Manager) Tick(ctx context.Context, o Observation, now time.Time) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.loaded {
		if m.StatePath != "" {
			if st, err := LoadState(m.StatePath); err == nil {
				m.state = st
			} else {
				m.Warnf("capacity state not loaded, starting empty: %v", err)
			}
		}
		m.loaded = true
	}
	d := Step(&m.state, o, m.Cfg, now)
	if d.Action != ActionNone {
		m.act(ctx, d, o, now)
	}
	if m.StatePath != "" {
		if err := SaveState(m.StatePath, m.state); err != nil {
			m.state.LastError = "state not saved: " + err.Error()
			m.Errorf("capacity state not saved: %v", err)
		}
	}
	return m.status(o)
}

func (m *Manager) act(ctx context.Context, d Decision, o Observation, now time.Time) {
	st := &m.state
	st.LastError = ""
	if !m.Cfg.FileIssues {
		st.LastAction = fmt.Sprintf("dry run: would %s issue in %s (%s)", d.Action, m.Cfg.IssueRepo, d.Reason)
		m.Logf("%s", st.LastAction)
		if d.Action == ActionRecover {
			m.clearActive()
		}
		return
	}
	if m.Forge == nil {
		m.filingErrors.Add(1)
		st.LastError = "filing is enabled but no token is available (set " + EnvToken + " or GH_TOKEN)"
		m.Errorf("%s", st.LastError)
		return
	}
	var err error
	switch d.Action {
	case ActionOpen:
		err = m.open(ctx, d, o, now)
	case ActionComment:
		if err = m.Forge.Comment(ctx, st.Issue.Repo, st.Issue.Number, CommentBody(m.Repo, o, m.Cfg, d.Severity)); err == nil {
			st.Issue.LastCommentAt = now
			st.LastAction = fmt.Sprintf("commented on %s#%d", st.Issue.Repo, st.Issue.Number)
		}
	case ActionRecover:
		err = m.recover(ctx, o)
	}
	if err != nil {
		m.filingErrors.Add(1)
		st.LastError = err.Error()
		m.Errorf("capacity %s failed: %v", d.Action, err)
	} else {
		m.Logf("%s", st.LastAction)
	}
}

func (m *Manager) open(ctx context.Context, d Decision, o Observation, now time.Time) error {
	st := &m.state
	ref, err := m.Forge.FindOpen(ctx, m.Cfg.IssueRepo, Marker(m.Repo))
	if err != nil {
		return err
	}
	if ref != nil {
		ref.OpenedAt, ref.LastCommentAt = now, now
		st.Issue = ref
		st.LastAction = fmt.Sprintf("adopted existing issue %s#%d", ref.Repo, ref.Number)
		return nil
	}
	created, err := m.Forge.Create(ctx, m.Cfg.IssueRepo, NewIssue{
		Title: Title(RecentP90(o)), Body: IssueBody(m.Repo, o, m.Cfg, d.Severity, now),
		Labels: []string{m.Cfg.Label}, Assignees: []string{m.Cfg.Assignee},
	})
	if err != nil {
		return err
	}
	created.OpenedAt, created.LastCommentAt = now, now
	st.Issue = &created
	st.LastAction = fmt.Sprintf("opened %s#%d", created.Repo, created.Number)
	return nil
}

func (m *Manager) recover(ctx context.Context, o Observation) error {
	st := &m.state
	ref := st.Issue
	if ref == nil {
		found, err := m.Forge.FindOpen(ctx, m.Cfg.IssueRepo, Marker(m.Repo))
		if err != nil {
			return err
		}
		ref = found
	}
	if ref != nil {
		if err := m.Forge.Comment(ctx, ref.Repo, ref.Number, RecoveryBody(m.Repo, o, m.Cfg)); err != nil {
			return err
		}
		if err := m.Forge.Close(ctx, ref.Repo, ref.Number); err != nil {
			return err
		}
		st.LastAction = fmt.Sprintf("recovered, closed %s#%d", ref.Repo, ref.Number)
	} else {
		st.LastAction = "recovered with no open issue"
	}
	m.clearActive()
	return nil
}

func (m *Manager) clearActive() {
	st := &m.state
	st.Active, st.Severity, st.Issue = false, SeverityNone, nil
	st.StartedAt, st.BreachSince, st.RecoverSince, st.RunningBaseline = time.Time{}, time.Time{}, time.Time{}, nil
}

func (m *Manager) status(o Observation) Status {
	st := m.state
	s := Status{DryRun: !m.Cfg.FileIssues, LastAction: st.LastAction, LastError: st.LastError}
	if o.Recent != nil {
		p := o.Recent.P90
		s.RecentP90Seconds = &p
	}
	if o.PendingKnown {
		q, r := o.Queued, o.Running
		s.QueuedChecks, s.RunningChecks = &q, &r
	}
	switch {
	case st.Active:
		s.State, s.Severity = StateShortfall, st.Severity
		since := st.StartedAt
		s.Since = &since
		s.Evidence = &Evidence{Checks: o.Checks[:min(len(o.Checks), topChecks)], Pools: o.Pools[:min(len(o.Pools), topPools)], PRs: o.PRs[:min(len(o.PRs), topPRs)]}
		switch {
		case st.Issue != nil:
			n := st.Issue.Number
			s.IssueNumber, s.IssueURL = &n, st.Issue.URL
			s.Summary = fmt.Sprintf("Runner capacity: shortfall detected, issue #%d", n)
		case s.DryRun:
			s.Summary = "Runner capacity: shortfall detected, issue not filed (dry run)"
		default:
			s.Summary = "Runner capacity: shortfall detected, issue not filed yet"
		}
	case !st.BreachSince.IsZero():
		s.State, s.Summary = StateWatching, "Runner capacity: queue wait elevated, watching"
	default:
		// The same gate Step declines on: too few recent samples to judge and
		// neither an idle queue nor one over the threshold, or the live queue
		// was not read at all. The cause reaches the summary so a degraded
		// data path is not reported as a healthy runner pool.
		if bad, cause := insufficientData(o, m.Cfg); bad {
			s.State = StateUnknown
			s.Summary = "Runner capacity: unknown (" + cause + ")"
		} else {
			s.State, s.Summary = StateOK, "Runner capacity: ok"
		}
	}
	return s
}
