// Package loop closes the circuit between `buzzsaw unstick` and the merge
// queue. Unstick hands PRs it fixes or classifies as ready to the queue's admit
// step; the queue hands ejected PRs back to unstick for classification, a
// recommended action and, once fixed, re-admission. It is deterministic Go: no
// agent decides anything. It only reads by default, writes only allowlisted
// actions behind a kill switch, and carries guards so a PR can never ping-pong
// between the two forever.
package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
	"github.com/hivecommons/buzzsaw/internal/mergeq/review"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// SchemaVersion is bumped on breaking changes to Report.
const SchemaVersion = "1"

// Environment knobs.
const (
	MaxReadmitsEnv = "BUZZSAW_LOOP_MAX_READMITS"
	CooldownEnv    = "BUZZSAW_LOOP_COOLDOWN"
	StateEnv       = "BUZZSAW_LOOP_STATE" // state file path
	KillFileEnv    = "BUZZSAW_LOOP_KILL_FILE"
	DisableEnv     = "BUZZSAW_LOOP_DISABLE"
)

const (
	defaultMaxReadmits = 2
	defaultCooldown    = 30 * time.Minute
	// NeedsAuthorLabel marks an ejected PR whose failure only its author can fix.
	NeedsAuthorLabel = "buzzsaw/needs-author"
	// ParkedLabel marks a PR the loop guard stopped re-admitting.
	ParkedLabel   = "buzzsaw/loop-parked"
	commentMarker = "<!-- buzzsaw-loop -->"
)

// Directions a PR can be routed.
const (
	DirToQueue   = "to-queue"   // unstick hands the PR to the queue admit step
	DirToUnstick = "to-unstick" // the queue ejected the PR and unstick takes it back
	DirInQueue   = "in-queue"   // already admitted, the queue owns it
	DirUnstick   = "unstick"    // not queued; unstick keeps working on it
)

// Actions the loop can take.
const (
	ActAdmit        = "admit"
	ActReadmit      = "readmit"
	ActRerunFailed  = unstick.ActRerunFailed
	ActUpdateBranch = unstick.ActUpdateBranch
	ActComment      = "comment" // comment the diagnosis and label needs-author
	ActPark         = "park"    // stop re-admitting, label parked, comment once
	ActObserve      = "observe" // record an ejection, no write to the forge
	ActWait         = "wait"
	ActSkip         = "skip"
)

// DefaultAllow is the apply allowlist. Merging is deliberately absent: only
// the queue lands PRs.
var DefaultAllow = []string{ActAdmit, ActReadmit, ActRerunFailed, ActUpdateBranch, ActComment, ActPark}

// Report.ReviewGate values.
const (
	ReviewGateNone  = "none"
	ReviewGateOK    = "ok"
	ReviewGateError = "error"
)

// ErrKilled means the kill switch is engaged.
var ErrKilled = errors.New("loop: kill switch engaged, no action taken")

// Killed reports whether any kill switch is on: the loop's own
// BUZZSAW_LOOP_DISABLE or BUZZSAW_LOOP_KILL_FILE, or unstick's.
func Killed() bool {
	return envknob.KillSwitch(DisableEnv, KillFileEnv) || unstick.Killed()
}

// Host is what the loop needs from a git host: everything unstick needs plus
// label writes, which carry queue admission and the loop's own markers.
type Host interface {
	unstick.Forge
	AddLabel(ctx context.Context, number int, label string) error
	RemoveLabel(ctx context.Context, number int, label string) error
}

// Config is one run's settings.
type Config struct {
	Repo  string
	Base  string
	Rules *unstick.Rules
	// Unstick carries pacing, budget and cache settings for the classifier.
	Unstick unstick.Config
	Labels  policy.Labels
	// MaxReadmits caps re-admissions per PR; at the cap the PR is parked.
	MaxReadmits int
	// Cooldown is the minimum time between an ejection (or an admission) and
	// the next re-admission of the same PR.
	Cooldown time.Duration
	// Allow lists the actions apply may execute; empty means DefaultAllow.
	Allow []string
	Now   func() time.Time
	// Log receives one line per apply side effect that fails without undoing
	// the primary action; nil means stderr through the process's leveled
	// operational logger, matching the queue's logger.
	Log func(format string, args ...any)
	// Review, when set, tells the loop which heads have reviews done or in
	// flight, so it does not push a branch update that would supersede them.
	// A read failure fails open, as without a gate, but is recorded in the
	// report as ReviewGate "error" with the cause in ReviewGateError.
	Review review.Gate
}

func (c *Config) fill() {
	if c.Base == "" {
		c.Base = "main"
	}
	if c.MaxReadmits <= 0 {
		c.MaxReadmits = envknob.PositiveInt(MaxReadmitsEnv, defaultMaxReadmits)
	}
	if c.Cooldown <= 0 {
		c.Cooldown = envknob.PositiveDuration(CooldownEnv, defaultCooldown)
	}
	if len(c.Allow) == 0 {
		c.Allow = DefaultAllow
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
	if c.Log == nil {
		c.Log = oplog.Errorf
	}
	c.Labels = c.Labels.WithDefaults()
	c.Unstick.Repo, c.Unstick.Base, c.Unstick.Rules = c.Repo, c.Base, c.Rules
	if c.Unstick.Now == nil {
		c.Unstick.Now = c.Now
	}
}

func (c *Config) allowed(action string) bool { return slices.Contains(c.Allow, action) }

// Route is the loop's decision for one open PR.
type Route struct {
	PR        int    `json:"pr"`
	Title     string `json:"title"`
	Direction string `json:"direction"`
	Class     string `json:"class"`
	Action    string `json:"action"`
	// Source says why the PR is going where it is: ready, fixed, green-alone,
	// infra, or the failure class.
	Source   string `json:"source,omitempty"`
	Reason   string `json:"reason"`
	HeadSHA  string `json:"head_sha,omitempty"`
	Readmits int    `json:"readmits"`
	// NotBefore is when a cooling PR may next be acted on.
	NotBefore *time.Time `json:"not_before,omitempty"`
	Parked    bool       `json:"parked,omitempty"`
	// Review is the review state of the head (ready, pending, throttled); empty without a review gate.
	Review string `json:"review,omitempty"`
}

// Guards report the loop guard settings and which PRs they currently hold.
type Guards struct {
	MaxReadmits     int   `json:"max_readmits"`
	CooldownSeconds int   `json:"cooldown_seconds"`
	Parked          []int `json:"parked"`
	Cooling         []int `json:"cooling"`
}

// Summary counts the routes. ToQueue and ToUnstick are the two directions.
type Summary struct {
	Open       int            `json:"open"`
	InQueue    int            `json:"in_queue"`
	Ejected    int            `json:"ejected"`
	ToQueue    int            `json:"to_queue"`
	ToUnstick  int            `json:"to_unstick"`
	Admit      int            `json:"admit"`
	Readmit    int            `json:"readmit"`
	Unstick    int            `json:"unstick_actions"`
	Comment    int            `json:"comment"`
	Parked     int            `json:"parked"`
	Waiting    int            `json:"waiting"`
	Directions map[string]int `json:"directions"`
	Actions    map[string]int `json:"actions"`
}

// Report is the GET /v1/loop document and the CLI output.
type Report struct {
	SchemaVersion string                `json:"schema_version"`
	Repo          string                `json:"repo"`
	Base          unstick.BaseRef       `json:"base"`
	Profile       string                `json:"profile"`
	Forge         string                `json:"forge"`
	Mode          string                `json:"mode"`
	Killed        bool                  `json:"killed"`
	GeneratedAt   time.Time             `json:"generated_at"`
	Ledger        []LedgerEntry         `json:"ledger"`
	Routes        []Route               `json:"routes"`
	Plan          unstick.Plan          `json:"plan"`
	Guards        Guards                `json:"guards"`
	Summary       Summary               `json:"summary"`
	Budget        unstick.Budget        `json:"budget"`
	Applied       []unstick.ApplyResult `json:"applied,omitempty"`
	// ReviewGate is "none" without a gate, "ok" when it was read, and "error"
	// when it was configured but unreadable (the loop then failed open).
	ReviewGate      string `json:"review_gate"`
	ReviewGateError string `json:"review_gate_error,omitempty"`

	// Unread and UnreadCause are unstick.Report's, for the watch log and
	// metrics; each route's reason already states the cause.
	Unread      int    `json:"-"`
	UnreadCause string `json:"-"`

	recs map[int]unstick.Recommendation
}

// listMemo remembers the open PR list so the loop and the classifier share one
// call, and the loop can read the labels the classifier does not return.
type listMemo struct {
	unstick.Forge
	prs []unstick.PR
}

func (m *listMemo) ListOpenPRs(ctx context.Context, base string) ([]unstick.PR, error) {
	if m.prs != nil {
		return m.prs, nil
	}
	prs, err := m.Forge.ListOpenPRs(ctx, base)
	m.prs = prs
	return prs, err
}

// RateRemaining passes the wrapped forge's rate information through.
func (m *listMemo) RateRemaining() (int, bool) {
	if rr, ok := m.Forge.(unstick.RateReporter); ok {
		return rr.RateRemaining()
	}
	return 0, false
}

// Collect reads the repository and decides one route per open PR. It only
// reads. st is the persisted guard state; it is updated in memory with what
// was observed (new ejections), and saved only by Apply.
func Collect(ctx context.Context, h Host, cfg Config, st *State) (Report, error) {
	cfg.fill()
	if cfg.Rules == nil {
		return Report{}, errors.New("loop: no rules")
	}
	memo := &listMemo{Forge: h}
	ur, err := unstick.Collect(ctx, memo, cfg.Unstick)
	rep := Report{SchemaVersion: SchemaVersion, Repo: cfg.Repo, Base: ur.Base, Profile: ur.Profile, Forge: ur.Forge,
		Mode: unstick.ModeDryRun, Killed: Killed(), GeneratedAt: ur.GeneratedAt, Budget: ur.Budget,
		Unread: ur.Unread, UnreadCause: ur.UnreadCause,
		Ledger: append([]LedgerEntry{}, st.Ledger...), Routes: []Route{}, recs: map[int]unstick.Recommendation{}}
	if err != nil {
		return rep, err
	}
	labels := map[int][]string{}
	open := map[int]bool{}
	for _, p := range memo.prs {
		labels[p.Number] = p.Labels
		open[p.Number] = true
	}
	// The report copied the ledger above, so pruning here bounds what is
	// saved without changing this round's report.
	st.Prune(open, cfg.Now())
	d := decider{cfg: cfg, st: st, now: cfg.Now()}
	rep.ReviewGate = ReviewGateNone
	if cfg.Review != nil {
		if r, rerr := cfg.Review.Report(ctx); rerr == nil {
			d.review = &r
			rep.ReviewGate = ReviewGateOK
		} else {
			rep.ReviewGate, rep.ReviewGateError = ReviewGateError, rerr.Error()
		}
	}
	for _, r := range ur.Recommendations {
		rep.recs[r.PR] = r
		rep.Routes = append(rep.Routes, d.route(r, labels[r.PR]))
	}
	sort.Slice(rep.Routes, func(i, j int) bool { return rep.Routes[i].PR < rep.Routes[j].PR })
	rep.Plan = buildPlan(rep.Routes, ur.Plan)
	rep.Guards = d.guards(rep.Routes)
	rep.Summary = summarize(rep.Routes)
	return rep, nil
}

type decider struct {
	cfg Config
	st  *State
	now time.Time
	// review is the review gate read for this run, nil when unavailable.
	review *review.Report
}

func (d *decider) route(rec unstick.Recommendation, labels []string) Route {
	ps := d.st.pr(rec.PR)
	rt := Route{PR: rec.PR, Title: rec.Title, Class: rec.Class, HeadSHA: rec.Evidence.HeadSHA, Readmits: ps.Readmits,
		Direction: DirUnstick, Action: ActSkip, Reason: rec.Reason}
	failed := slices.Contains(labels, d.cfg.Labels.Failed)
	queued := !failed && slices.Contains(labels, d.cfg.Labels.Queue)
	// A human removing the parked label is the only way out of parking.
	if ps.Parked && !slices.Contains(labels, ParkedLabel) {
		ps.Parked, ps.Readmits, rt.Readmits = false, 0, 0
	}
	if !failed {
		ps.EjectHead = ""
	}
	rt.Parked = slices.Contains(labels, ParkedLabel) || ps.Parked
	if failed {
		rt.Direction = DirToUnstick
	}
	if d.review != nil {
		rt.Review = d.review.Status(rec.PR, rec.Evidence.HeadSHA).State.String()
	}
	switch {
	case queued:
		rt.Direction, rt.Reason = DirInQueue, "admitted, the queue owns it"
	case rec.Class == unstick.ClassNeedsHuman:
		rt.Reason = "held for a human: " + rec.Reason
	case rt.Parked:
		rt.Reason = "parked by the loop guard, remove the " + ParkedLabel + " label to release it"
	case failed:
		d.ejected(&rt, rec, ps)
	default:
		d.open(&rt, rec, ps)
	}
	return rt
}

// open routes a PR that is not in the queue.
func (d *decider) open(rt *Route, rec unstick.Recommendation, ps *PRState) {
	switch rec.Class {
	case unstick.ClassMergeReady:
		rt.Direction, rt.Action, rt.Source = DirToQueue, ActAdmit, "ready"
		if ps.Touched != "" {
			rt.Source = "fixed"
		}
		rt.Reason = "green at the current head, hand it to the queue admit step"
	case unstick.ClassInfraStale, unstick.ClassStaleBranch:
		d.touch(rt, rec, ps)
	}
}

// ejected routes a PR the queue removed (it carries the failed label).
func (d *decider) ejected(rt *Route, rec unstick.Recommendation, ps *PRState) {
	head := rec.Evidence.HeadSHA
	if ps.EjectHead == "" {
		rt.Action, rt.Source = ActObserve, "new-ejection"
		rt.Reason = "ejection first seen, recording the head and starting the cool-down"
		ps.EjectHead, ps.EjectAt = head, d.now
		return
	}
	switch rec.Class {
	case unstick.ClassMergeReady:
		d.readmit(rt, ps, head)
	case unstick.ClassInfraStale, unstick.ClassStaleBranch:
		d.touch(rt, rec, ps)
	case unstick.ClassPending, unstick.ClassUnknown, unstick.ClassBaseBroken:
		rt.Action, rt.Source = ActWait, rec.Class
		rt.Reason = "waiting: " + rec.Reason
	default:
		rt.Source = rec.Class
		if ps.Commented == rec.Class+"@"+head {
			rt.Action, rt.Reason = ActWait, "diagnosis already posted at this head, waiting for the author: "+rec.Reason
			return
		}
		rt.Action, rt.Reason = ActComment, rec.Reason
	}
}

// readmit applies the loop guards to a PR that is green again after ejection.
func (d *decider) readmit(rt *Route, ps *PRState, head string) {
	rt.Source = "green-alone"
	if head != ps.EjectHead || ps.Touched != "" {
		rt.Source = "fixed"
	}
	if ps.Readmits >= d.cfg.MaxReadmits {
		rt.Action, rt.Parked = ActPark, true
		rt.Reason = fmt.Sprintf("re-admitted %d times already (max %d), parking it for a human", ps.Readmits, d.cfg.MaxReadmits)
		return
	}
	// A new head after the first ejection is the author's fix and needs no
	// cool-down. Everything else waits, so a flaky PR cannot bounce quickly.
	if head == ps.EjectHead || ps.Readmits > 0 {
		ref := ps.EjectAt
		if ps.AdmitAt.After(ref) {
			ref = ps.AdmitAt
		}
		if until := ref.Add(d.cfg.Cooldown); d.now.Before(until) {
			rt.Action, rt.NotBefore = ActWait, &until
			rt.Reason = "cooling down before re-admission, not before " + until.Format(time.RFC3339)
			return
		}
	}
	rt.Action = ActReadmit
	rt.Reason = "green at the current head after an ejection (" + rt.Source + "), re-admit"
}

// touch plans the cheap unstick action for an unlockable PR, once per head
// and cool-down so a persistent failure is not retried in a tight loop.
func (d *decider) touch(rt *Route, rec unstick.Recommendation, ps *PRState) {
	rt.Source = "infra"
	act := rec.RecommendedAction
	if act != ActRerunFailed && act != ActUpdateBranch {
		rt.Action, rt.Reason = ActWait, "no executable action: "+rec.Reason
		return
	}
	if ps.TouchedHead == rec.Evidence.HeadSHA && ps.Touched == act && d.now.Before(ps.TouchedAt.Add(d.cfg.Cooldown)) {
		until := ps.TouchedAt.Add(d.cfg.Cooldown)
		rt.Action, rt.NotBefore = ActWait, &until
		rt.Reason = act + " already done at this head, waiting for CI before trying again"
		return
	}
	if act == ActUpdateBranch && d.review != nil {
		// The queue merges heads onto its own base, so a branch update is not
		// needed to land. It would supersede the review of the current head.
		if e := d.review.Status(rec.PR, rec.Evidence.HeadSHA); e.State == review.Ready || !e.WaitingSince.IsZero() {
			rt.Action = ActWait
			rt.Reason = "branch update held: it would supersede the review of the current head (" + e.State.String() + ")"
			return
		}
	}
	rt.Action, rt.Reason = act, rec.Reason
}

func (d *decider) guards(routes []Route) Guards {
	g := Guards{MaxReadmits: d.cfg.MaxReadmits, CooldownSeconds: int(d.cfg.Cooldown.Seconds()), Parked: []int{}, Cooling: []int{}}
	for _, r := range routes {
		if r.Parked {
			g.Parked = append(g.Parked, r.PR)
		}
		if r.NotBefore != nil {
			g.Cooling = append(g.Cooling, r.PR)
		}
	}
	return g
}

// actionOrder paces re-admissions first (they are already green), then new
// admissions, then the unstick actions that unlock more PRs, then comments.
// Observing writes nothing to the forge, so it never uses pacing.
var actionOrder = []string{ActReadmit, ActAdmit, ActRerunFailed, ActUpdateBranch, ActComment, ActPark}

// buildPlan chunks the executable routes into the same pacing as unstick.
func buildPlan(routes []Route, pace unstick.Plan) unstick.Plan {
	max := pace.MaxPerInterval
	p := unstick.Plan{MaxPerInterval: max, IntervalSeconds: pace.IntervalSeconds, Steps: []unstick.Step{}}
	var all []unstick.PlanAction
	for _, act := range actionOrder {
		for _, r := range routes {
			if r.Action == act {
				all = append(all, unstick.PlanAction{PR: r.PR, Action: act})
			}
		}
	}
	for i := 0; i < len(all); i += max {
		end := i + max
		if end > len(all) {
			end = len(all)
		}
		idx := i / max
		p.Steps = append(p.Steps, unstick.Step{Index: idx, OffsetSeconds: idx * p.IntervalSeconds, Actions: all[i:end]})
	}
	return p
}

func summarize(routes []Route) Summary {
	s := Summary{Open: len(routes), Directions: map[string]int{}, Actions: map[string]int{}}
	for _, r := range routes {
		s.Directions[r.Direction]++
		s.Actions[r.Action]++
		switch r.Direction {
		case DirInQueue:
			s.InQueue++
		case DirToUnstick:
			s.Ejected++
			s.ToUnstick++
		}
		switch r.Action {
		case ActAdmit:
			s.Admit++
			s.ToQueue++
		case ActReadmit:
			s.Readmit++
			s.ToQueue++
		case ActRerunFailed, ActUpdateBranch:
			s.Unstick++
		case ActComment:
			s.Comment++
		case ActPark:
			s.Parked++
		case ActWait:
			s.Waiting++
		}
	}
	return s
}
