package unstick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/oplog"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
)

// SchemaVersion is bumped on breaking changes to Report.
const SchemaVersion = "1"

// Environment knobs.
const (
	BatchEnv    = "BUZZSAW_UNSTICK_BATCH"    // max PR actions per interval
	IntervalEnv = "BUZZSAW_UNSTICK_INTERVAL" // pause between batches, a Go duration
	BudgetEnv   = "BUZZSAW_UNSTICK_BUDGET"   // max API calls per run
	TTLEnv      = "BUZZSAW_UNSTICK_TTL"      // serve result cache lifetime
	KillFileEnv = "BUZZSAW_UNSTICK_KILL_FILE"
	DisableEnv  = "BUZZSAW_UNSTICK_DISABLE"   // any non-empty value other than 0 or false
	OwnerAckEnv = "BUZZSAW_UNSTICK_ACK_OWNER" // governor name --apply acknowledges (default for --ack-owner)
)

const (
	defaultBatch    = 6
	defaultInterval = 9 * time.Minute
	defaultBudget   = 600
	defaultTTL      = 2 * time.Minute
	defaultFloor    = 100
	confDecimals    = 100.0
)

func envInt(name string, def int) int {
	return envPositive(name, def, "a positive integer", strconv.Atoi)
}

func envDur(name string, def time.Duration) time.Duration {
	return envPositive(name, def, "a positive Go duration such as 9m", time.ParseDuration)
}

// envPositive parses name with parse and keeps def when it is unset, empty,
// unparsable or not positive; a set but rejected value is warned about.
func envPositive[T int | time.Duration](name string, def T, want string, parse func(string) (T, error)) T {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	if v, err := parse(raw); err == nil && v > 0 {
		return v
	}
	warnRejected(name, raw, want, def)
	return def
}

// warned remembers the name and value pairs already reported, so a knob read
// on every round logs its rejected value once per process, not once per read.
var warned sync.Map

// warnRejected logs one warning naming the variable, the rejected value and
// the default kept, so an operator is not left believing a typo took effect.
func warnRejected(name, raw, want string, def any) {
	if _, dup := warned.LoadOrStore(name+"="+raw, true); dup {
		return
	}
	oplog.Warnf("ignoring %s=%q: want %s; keeping default %v", name, raw, want, def)
}

// EnvInt reads a positive integer from the environment, or returns def.
func EnvInt(name string, def int) int { return envInt(name, def) }

// EnvDur reads a positive duration from the environment, or returns def.
func EnvDur(name string, def time.Duration) time.Duration { return envDur(name, def) }

// ResolveInterval returns the pacing interval after defaults: a positive d
// stands, else IntervalEnv, else the built-in default. The watch loops size
// their /healthz probe window from the same resolved value their rounds wait.
func ResolveInterval(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return envDur(IntervalEnv, defaultInterval)
}

// TTL is the serve-side result cache lifetime.
func TTL() time.Duration { return envDur(TTLEnv, defaultTTL) }

// DefaultInterval is the pacing interval used when neither the interval flag
// nor IntervalEnv sets one, so callers can derive bounds from the interval a
// run actually paces at without repeating the default.
func DefaultInterval() time.Duration { return defaultInterval }

// Config is one run's settings. Zero values take the environment, then defaults.
type Config struct {
	Repo  string
	Base  string
	Rules *Rules
	// MaxPerInterval caps PR actions per pacing interval.
	MaxPerInterval int
	Interval       time.Duration
	// Budget caps API calls for one run, RateFloor stops when the forge reports
	// at most this many requests left. Both exist so a run cannot drain the
	// token other automation shares.
	Budget    int
	RateFloor int
	Cache     Cache
	Now       func() time.Time
	// OwnerAck names the governor the operator acknowledges owns red and
	// merge management; --apply refuses while a profile's ownership.governor
	// is set and not acknowledged. Empty takes BUZZSAW_UNSTICK_ACK_OWNER.
	OwnerAck string
}

func (c *Config) fill() {
	if c.Base == "" {
		c.Base = "main"
	}
	if c.OwnerAck == "" {
		c.OwnerAck = os.Getenv(OwnerAckEnv)
	}
	if c.MaxPerInterval <= 0 {
		c.MaxPerInterval = envInt(BatchEnv, defaultBatch)
	}
	c.Interval = ResolveInterval(c.Interval)
	if c.Budget <= 0 {
		c.Budget = envInt(BudgetEnv, defaultBudget)
	}
	if c.RateFloor <= 0 {
		c.RateFloor = defaultFloor
	}
	if c.Cache == nil {
		c.Cache = NopCache{}
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
}

// Cache stores settled results: the CI signals of an all-green commit. It is
// the shared disk cache shape (internal/diskcache), so one cache directory
// serves every backend.
type Cache = diskcache.Cache

// NopCache disables caching.
type NopCache = diskcache.NopCache

// The checks cache key prefix and its /metrics label, registered with the
// disk cache so this package owns its own surface instead of the cache
// knowing the prefix.
func init() {
	diskcache.RegisterSurface("unstick/checks/", "unstick_checks")
}

// MemCache is a process-local cache, for serve.
type MemCache struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (c *MemCache) Load(key string, v any) bool {
	c.mu.Lock()
	b, ok := c.m[key]
	c.mu.Unlock()
	return ok && json.Unmarshal(b, v) == nil
}

func (c *MemCache) Save(key string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string][]byte{}
	}
	c.m[key] = b
	c.mu.Unlock()
}

// Budget reports how the run spent its API allowance.
type Budget struct {
	Max       int    `json:"max_calls"`
	Used      int    `json:"calls_used"`
	CacheHits int    `json:"cache_hits"`
	Stopped   string `json:"stopped,omitempty"`
	Remaining *int   `json:"rate_remaining,omitempty"`
}

// Summary counts the recommendations.
type Summary struct {
	Total   int            `json:"total"`
	Classes map[string]int `json:"classes"`
	Actions map[string]int `json:"actions"`
	// MergeReady PRs merge now. Unlockable PRs need one cheap action first.
	MergeReady int `json:"merge_ready"`
	Unlockable int `json:"unlockable"`
	// GovernorOwned counts actionable recommendations an external governor
	// owns; buzzsaw reports them and does not apply them unacknowledged.
	GovernorOwned int `json:"governor_owned"`
	// EstimatedMergesUnlocked is merge-ready plus the confidence-weighted
	// unlockable count. It is an estimate, not a measurement.
	EstimatedMergesUnlocked float64 `json:"estimated_merges_unlocked"`
	EstimateLabel           string  `json:"estimate_label"`
}

// Ownership says who owns the actions in the report.
type Ownership struct {
	// Governor is the external owner of red and merge management, empty
	// when buzzsaw owns them.
	Governor string `json:"governor,omitempty"`
	// ReportOnly is true when a governor is set and not acknowledged: the
	// report is the product and nothing is applied.
	ReportOnly bool `json:"report_only"`
	// Acknowledged is true when the run named the governor (--ack-owner).
	Acknowledged bool `json:"acknowledged,omitempty"`
}

// PlanAction is one paced action.
type PlanAction struct {
	PR     int    `json:"pr"`
	Action string `json:"action"`
}

// Step is one pacing interval's worth of actions.
type Step struct {
	Index         int          `json:"index"`
	OffsetSeconds int          `json:"offset_seconds"`
	Actions       []PlanAction `json:"actions"`
}

// Plan paces the actionable recommendations so CI is never overloaded and
// branches do not go stale faster than they can be re-tested.
type Plan struct {
	MaxPerInterval  int    `json:"max_per_interval"`
	IntervalSeconds int    `json:"interval_seconds"`
	Steps           []Step `json:"steps"`
}

// Report is the GET /v1/unstick document.
type Report struct {
	SchemaVersion   string           `json:"schema_version"`
	Repo            string           `json:"repo"`
	Base            BaseRef          `json:"base"`
	Profile         string           `json:"profile"`
	Forge           string           `json:"forge"`
	Mode            string           `json:"mode"`
	GeneratedAt     time.Time        `json:"generated_at"`
	Ownership       Ownership        `json:"ownership"`
	Recommendations []Recommendation `json:"recommendations"`
	Plan            Plan             `json:"plan"`
	Summary         Summary          `json:"summary"`
	Budget          Budget           `json:"budget"`
	Applied         []ApplyResult    `json:"applied,omitempty"`
	// Unread counts the PRs this run could not read in full (budget, rate
	// floor or a failed read) and UnreadCause is the first such error. They
	// feed the watch loops' log and metrics; the report already states each
	// PR's cause in its reason, so they are not part of the document.
	Unread      int    `json:"-"`
	UnreadCause string `json:"-"`
}

// unread records one PR the run could not read in full.
func (r *Report) unread(err error) {
	r.Unread++
	if r.UnreadCause == "" {
		r.UnreadCause = err.Error()
	}
}

// Mode values.
const (
	ModeDryRun = "dry-run"
	ModeApply  = "apply"
)

// metered counts API calls against the budget and the rate floor.
type metered struct {
	Forge
	cfg   *Config
	bud   *Budget
	cache Cache
}

func (m *metered) gate() error {
	if m.bud.Used >= m.bud.Max {
		m.bud.Stopped = "api call budget exhausted"
		return ErrBudget
	}
	if rr, ok := m.Forge.(RateReporter); ok {
		if n, known := rr.RateRemaining(); known {
			m.bud.Remaining = &n
			if n <= m.cfg.RateFloor {
				m.bud.Stopped = fmt.Sprintf("rate-limit floor reached (%d left)", n)
				return ErrRateFloor
			}
		}
	}
	m.bud.Used++
	return nil
}

// spend uses one unit of budget, then runs fn against the forge.
func spend[T any](m *metered, fn func(Forge) (T, error)) (T, error) {
	if err := m.gate(); err != nil {
		var zero T
		return zero, err
	}
	return fn(m.Forge)
}

// allGreen reports whether cs has at least one check and every one succeeded.
func allGreen(cs []Check) bool {
	for _, c := range cs {
		if c.Conclusion != CheckSuccess {
			return false
		}
	}
	return len(cs) > 0
}

// Checks reuses the result for a commit whose checks are all green. A failure
// is always read live: re-running failed jobs replaces it on the same SHA. The
// loaded entry is tested too, because earlier versions saved failures and a
// disk cache outlives an upgrade.
func (m *metered) Checks(ctx context.Context, sha string) ([]Check, error) {
	key := "unstick/checks/" + m.cfg.Repo + "/" + sha
	var cached []Check
	if m.cache.Load(key, &cached) && allGreen(cached) {
		m.bud.CacheHits++
		return cached, nil
	}
	cs, err := spend(m, func(f Forge) ([]Check, error) { return f.Checks(ctx, sha) })
	if err != nil {
		return nil, err
	}
	if allGreen(cs) {
		m.cache.Save(key, cs)
	}
	return cs, nil
}

// Collect reads the open PRs and classifies each. It only reads.
func Collect(ctx context.Context, f Forge, cfg Config) (Report, error) {
	cfg.fill()
	if cfg.Rules == nil {
		return Report{}, errors.New("unstick: no rules")
	}
	rep := Report{SchemaVersion: SchemaVersion, Repo: cfg.Repo, Profile: cfg.Rules.Name, Forge: f.Kind(),
		Mode: ModeDryRun, GeneratedAt: cfg.Now(), Budget: Budget{Max: cfg.Budget}, Ownership: cfg.ownership()}
	m := &metered{Forge: f, cfg: &cfg, bud: &rep.Budget, cache: cfg.Cache}
	sha, err := spend(m, func(f Forge) (string, error) { return f.BaseTip(ctx, cfg.Base) })
	if err != nil {
		return rep, err
	}
	rep.Base = BaseRef{Branch: cfg.Base, SHA: sha}
	prs, err := spend(m, func(f Forge) ([]PR, error) { return f.ListOpenPRs(ctx, cfg.Base) })
	if err != nil {
		return rep, err
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].Number < prs[j].Number })
	baseChecks := map[string]string{}
	if cs, err := m.Checks(ctx, sha); err == nil {
		for _, c := range cs {
			baseChecks[c.Name] = worse(baseChecks[c.Name], c.Conclusion)
		}
	} else if !isStop(err) {
		return rep, err
	}

	type item struct {
		in  Input
		rec *Recommendation
	}
	items := make([]*item, 0, len(prs))
	failing := map[string]int{}
	for _, pr := range prs {
		it := &item{in: Input{PR: pr, Base: rep.Base, BaseChecks: baseChecks}}
		items = append(items, it)
		if stopped := fetchPR(ctx, m, cfg.Rules, it.in.PR, &it.in, &it.rec); stopped != nil {
			it.rec = stoppedRec(it.in, stopped)
			rep.unread(stopped)
			continue
		}
		for _, name := range failingNames(cfg.Rules, it.in.Checks) {
			failing[name]++
		}
	}
	for _, it := range items {
		if it.rec == nil {
			it.in.FailingPRs = failing
			number := it.in.PR.Number
			it.in.Files = func() ([]string, error) {
				files, err := spend(m, func(f Forge) ([]string, error) { return f.Files(ctx, number) })
				if err != nil {
					rep.unread(err)
				}
				return files, err
			}
			r := cfg.Rules.Classify(it.in)
			it.rec = &r
		}
		rep.Recommendations = append(rep.Recommendations, finish(*it.rec))
	}
	cfg.Rules.Ownership.mark(rep.Recommendations)
	rep.Plan = BuildPlan(rep.Recommendations, cfg.MaxPerInterval, cfg.Interval)
	rep.Summary = Summarize(rep.Recommendations)
	return rep, nil
}

// fetchPR gathers one PR's facts in the cheapest order: PR-only rules first,
// then the detail call, then CI signals. It returns a stop error only for
// budget or rate-floor exhaustion.
func fetchPR(ctx context.Context, m *metered, r *Rules, pr PR, in *Input, rec **Recommendation) error {
	if hit, ok := r.MatchPR(*in); ok {
		*rec = &hit
		return nil
	}
	d, err := spend(m, func(f Forge) (PR, error) { return f.PRDetail(ctx, pr.Number) })
	if err != nil {
		return err
	}
	d.Labels, d.Fork, d.Bot, d.Draft = pick(d.Labels, pr.Labels), d.Fork || pr.Fork, d.Bot || pr.Bot, d.Draft || pr.Draft
	if d.Author == "" {
		d.Author = pr.Author
	}
	in.PR = d
	if hit, ok := r.MatchPR(*in); ok {
		*rec = &hit
		return nil
	}
	cs, err := m.Checks(ctx, d.HeadSHA)
	if err != nil {
		return err
	}
	in.Checks = cs
	return nil
}

func pick(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func isStop(err error) bool { return errors.Is(err, ErrBudget) || errors.Is(err, ErrRateFloor) }

func stoppedRec(in Input, err error) *Recommendation {
	reason := "could not read this PR: " + err.Error()
	if isStop(err) {
		reason = "not examined: " + err.Error()
	}
	r := Recommendation{PR: in.PR.Number, Title: in.PR.Title, Class: ClassUnknown, Reason: reason,
		RecommendedAction: ActSkip, Confidence: 0, Evidence: Evidence{Base: in.Base, HeadSHA: in.PR.HeadSHA}}
	return &r
}

func finish(r Recommendation) Recommendation {
	r.Confidence = float64(int(r.Confidence*confDecimals+0.5)) / confDecimals
	return r
}

func failingNames(r *Rules, cs []Check) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range cs {
		if c.Conclusion == CheckFailure && !r.ignored(c.Name) && !seen[c.Name] {
			seen[c.Name] = true
			out = append(out, c.Name)
		}
	}
	return out
}

// worse merges duplicate check names: failure beats pending beats success.
func worse(a, b string) string {
	rank := map[string]int{"": 0, CheckSuccess: 1, CheckPending: 2, CheckFailure: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// actionOrder is the order in which actions are paced: land PRs first, then
// re-run, then update branches, so a merge never makes a just-updated branch stale.
var actionOrder = []string{ActMerge, ActRerunFailed, ActUpdateBranch}

// executable reports whether action is one the executor can run.
func executable(action string) bool { return contains(actionOrder, action) }

// mark stamps the governor on every executable recommendation so the report
// distinguishes what buzzsaw may apply from what the governor owns.
func (o OwnershipRules) mark(recs []Recommendation) {
	if !o.External() {
		return
	}
	for i := range recs {
		if executable(recs[i].RecommendedAction) {
			recs[i].Owner = o.Governor
		}
	}
}

// ownership is the report's view of cfg.Rules.Ownership and cfg.OwnerAck.
func (c Config) ownership() Ownership {
	o := c.Rules.Ownership
	ack := o.External() && o.Acknowledged(c.OwnerAck)
	return Ownership{Governor: o.Governor, ReportOnly: o.External() && !ack, Acknowledged: ack}
}

// BuildPlan chunks the executable actions into steps of at most max, one step
// per interval.
func BuildPlan(recs []Recommendation, max int, interval time.Duration) Plan {
	p := Plan{MaxPerInterval: max, IntervalSeconds: int(interval.Seconds()), Steps: []Step{}}
	var all []PlanAction
	for _, act := range actionOrder {
		for _, r := range recs {
			if r.RecommendedAction == act {
				all = append(all, PlanAction{PR: r.PR, Action: act})
			}
		}
	}
	for i := 0; i < len(all); i += max {
		end := i + max
		if end > len(all) {
			end = len(all)
		}
		idx := i / max
		p.Steps = append(p.Steps, Step{Index: idx, OffsetSeconds: idx * p.IntervalSeconds, Actions: all[i:end]})
	}
	return p
}

// Summarize counts classes and estimates the merges the actions unlock.
func Summarize(recs []Recommendation) Summary {
	s := Summary{Total: len(recs), Classes: map[string]int{}, Actions: map[string]int{}, EstimateLabel: "estimate"}
	var weighted float64
	for _, r := range recs {
		s.Classes[r.Class]++
		s.Actions[r.RecommendedAction]++
		if r.Owner != "" {
			s.GovernorOwned++
		}
		switch r.Class {
		case ClassMergeReady:
			s.MergeReady++
		case ClassInfraStale, ClassOwnTrivial, ClassStaleBranch:
			s.Unlockable++
			weighted += r.Confidence
		}
	}
	s.EstimatedMergesUnlocked = float64(int((float64(s.MergeReady)+weighted)*10+0.5)) / 10
	return s
}
