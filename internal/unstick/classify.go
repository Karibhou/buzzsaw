package unstick

import (
	"path"
	"strings"
)

// CheckEvidence is one check that mattered and how it compares with the base.
type CheckEvidence struct {
	Name           string `json:"name"`
	Conclusion     string `json:"conclusion"`
	BaseConclusion string `json:"base_conclusion"`
	// FailingOnPRs is how many open PRs this check fails on right now.
	FailingOnPRs int    `json:"failing_on_prs,omitempty"`
	Rule         string `json:"rule,omitempty"`
}

// BaseRef is the base-branch commit the comparison used.
type BaseRef struct {
	Branch string `json:"branch"`
	SHA    string `json:"sha"`
}

// Evidence is why the class was chosen.
type Evidence struct {
	Checks         []CheckEvidence `json:"checks,omitempty"`
	Base           BaseRef         `json:"base"`
	HeadSHA        string          `json:"head_sha,omitempty"`
	MergeableState string          `json:"mergeable_state,omitempty"`
	Rule           string          `json:"rule,omitempty"`
	// FailureMix is set when failing checks fall in more than one class, so a
	// reader can tell the infrastructure share of a red PR from its real share.
	FailureMix map[string][]string `json:"failure_mix,omitempty"`
	Proposal   string              `json:"proposal,omitempty"`
	Notes      []string            `json:"notes,omitempty"`
}

// Recommendation is the contract: one per open PR.
type Recommendation struct {
	PR                int     `json:"pr"`
	Title             string  `json:"title"`
	Class             string  `json:"class"`
	Reason            string  `json:"reason"`
	RecommendedAction string  `json:"recommended_action"`
	Confidence        float64 `json:"confidence"`
	// Owner names the governor that owns the recommended action when it is
	// not buzzsaw; empty means buzzsaw may apply it itself.
	Owner    string   `json:"owner,omitempty"`
	Evidence Evidence `json:"evidence"`
}

// Input is everything Classify needs. It does no I/O of its own.
type Input struct {
	PR     PR
	Checks []Check
	Base   BaseRef
	// BaseChecks maps check name to conclusion on the base tip.
	BaseChecks map[string]string
	// FailingPRs maps check name to the number of open PRs it fails on.
	FailingPRs map[string]int
	// Files is called at most once, and only for otherwise merge-ready PRs.
	Files func() ([]string, error)
}

const missingBaseFactor = 0.6

var classPriority = map[string]int{ClassRealFailure: 4, ClassBaseBroken: 3, ClassOwnTrivial: 2, ClassInfraStale: 1}

func (r *Rules) rec(in Input, o Outcome, rule, name string) Recommendation {
	reason := strings.ReplaceAll(o.Reason, "%s", name)
	return Recommendation{PR: in.PR.Number, Title: in.PR.Title, Class: o.Class, Reason: reason,
		RecommendedAction: o.Action, Confidence: o.Confidence,
		Evidence: Evidence{Base: in.Base, HeadSHA: in.PR.HeadSHA, MergeableState: in.PR.MergeableState, Rule: rule, Proposal: o.Proposal}}
}

// MatchPR runs the PR rules that need no extra API call. A rule that needs the
// mergeable state is skipped until it is known; a files rule is never run here.
func (r *Rules) MatchPR(in Input) (Recommendation, bool) {
	for i := range r.PRRules {
		p := &r.PRRules[i]
		if len(p.Match.FilesAny) > 0 {
			continue
		}
		if len(p.Match.MergeableState) > 0 && in.PR.MergeableState == "" {
			continue
		}
		if p.matches(in.PR) {
			return r.rec(in, p.Outcome, p.ID, ""), true
		}
	}
	return Recommendation{}, false
}

func (p *PRRule) matches(pr PR) bool {
	m := p.Match
	if m.Fork != nil && *m.Fork != pr.Fork {
		return false
	}
	if m.Bot != nil && *m.Bot != pr.Bot {
		return false
	}
	if m.Draft != nil && *m.Draft != pr.Draft {
		return false
	}
	if len(m.LabelsAny) > 0 && !anyIn(m.LabelsAny, pr.Labels) {
		return false
	}
	if p.author != nil && !p.author.MatchString(pr.Author) {
		return false
	}
	if len(m.MergeableState) > 0 && !anyIn(m.MergeableState, []string{pr.MergeableState}) {
		return false
	}
	return true
}

func anyIn(want, have []string) bool {
	for _, w := range want {
		for _, h := range have {
			if strings.EqualFold(w, h) {
				return true
			}
		}
	}
	return false
}

func (c *CheckRule) matches(ck Check, base string, failing int) (ok, baseMissing bool) {
	if c.check != nil && !c.check.MatchString(ck.Name) {
		return false, false
	}
	if c.output != nil && !c.output.MatchString(ck.Output) {
		return false, false
	}
	if failing < c.MinFailingPRs {
		return false, false
	}
	switch c.Base {
	case BaseGreen:
		if base == CheckMissing {
			return true, true
		}
		return base == CheckSuccess, false
	case BaseRed:
		return base == CheckFailure, false
	}
	return true, false
}

func (in Input) baseOf(name string) string {
	if c, ok := in.BaseChecks[name]; ok {
		return c
	}
	return CheckMissing
}

type failure struct {
	out  Outcome
	ev   CheckEvidence
	rule string
	name string
}

// Classify is the whole decision for one PR, given facts already fetched.
func (r *Rules) Classify(in Input) Recommendation {
	if rec, ok := r.MatchPR(in); ok {
		return rec
	}
	var fails []failure
	var evs []CheckEvidence
	passing, pending := 0, 0
	for _, ck := range in.Checks {
		if r.ignored(ck.Name) {
			continue
		}
		switch ck.Conclusion {
		case CheckSuccess:
			passing++
		case CheckPending:
			pending++
		case CheckFailure:
			fails = append(fails, r.matchFailure(in, ck))
		}
	}
	for _, f := range fails {
		evs = append(evs, f.ev)
	}
	if len(fails) > 0 {
		return r.failureRec(in, fails, evs)
	}
	if pending > 0 {
		rec := r.rec(in, Outcome{Class: ClassPending, Action: ActSkip, Confidence: 0.9,
			Reason: "CI is still running"}, "pending", "")
		return rec
	}
	if passing < r.Merge.MinChecks {
		return r.rec(in, Outcome{Class: ClassPending, Action: ActSkip, Confidence: 0.6,
			Reason: "fewer checks reported than the minimum, CI may not have started"}, "min-checks", "")
	}
	return r.readyRec(in)
}

func (r *Rules) matchFailure(in Input, ck Check) failure {
	base := in.baseOf(ck.Name)
	n := in.FailingPRs[ck.Name]
	ev := CheckEvidence{Name: ck.Name, Conclusion: ck.Conclusion, BaseConclusion: base, FailingOnPRs: n}
	for i := range r.CheckRules {
		c := &r.CheckRules[i]
		ok, baseMissing := c.matches(ck, base, n)
		if !ok {
			continue
		}
		out := c.Outcome
		if baseMissing {
			out.Confidence *= missingBaseFactor
		}
		ev.Rule = c.ID
		return failure{out: out, ev: ev, rule: c.ID, name: ck.Name}
	}
	ev.Rule = "default_failure"
	return failure{out: r.DefaultFailure, ev: ev, rule: "default_failure", name: ck.Name}
}

func (r *Rules) failureRec(in Input, fails []failure, evs []CheckEvidence) Recommendation {
	best := fails[0]
	for _, f := range fails[1:] {
		if classPriority[f.out.Class] > classPriority[best.out.Class] {
			best = f
		}
	}
	rec := r.rec(in, best.out, best.rule, best.name)
	rec.Evidence.Checks = evs
	if best.out.Class == ClassInfraStale {
		if in.PR.MergeableState == "behind" && best.out.Action == ActRerunFailed {
			rec.RecommendedAction = ActUpdateBranch
			rec.Evidence.Notes = append(rec.Evidence.Notes, "branch is behind the base, which carries the fix: update it instead of re-running old code")
		}
		if in.BaseChecks[best.name] == "" {
			rec.Evidence.Notes = append(rec.Evidence.Notes, "base has no result for this check, so the stale diagnosis is inconclusive")
		}
	}
	if len(fails) > 1 {
		rec.Evidence.Notes = append(rec.Evidence.Notes, "other failing checks exist: fix the most severe class first")
		if mix := failureMix(fails); len(mix) > 1 {
			rec.Evidence.FailureMix = mix
		}
	}
	return rec
}

// failureMix groups failing check names by class.
func failureMix(fails []failure) map[string][]string {
	mix := map[string][]string{}
	for _, f := range fails {
		mix[f.out.Class] = append(mix[f.out.Class], f.name)
	}
	return mix
}

func (r *Rules) readyRec(in Input) Recommendation {
	if in.PR.MergeableState == "behind" && !r.mergeStateOK("behind") {
		return r.rec(in, Outcome{Class: ClassStaleBranch, Action: ActUpdateBranch, Confidence: 0.85,
			Reason: "checks are green but the branch is behind the base"}, "behind", "")
	}
	if in.PR.MergeableState != "" && !r.mergeStateOK(in.PR.MergeableState) {
		rec := r.rec(in, Outcome{Class: ClassNeedsHuman, Action: ActSkip, Confidence: 0.8,
			Reason: "checks are green but mergeable_state is " + in.PR.MergeableState}, "merge-state", "")
		return rec
	}
	if hit, ok := r.matchFiles(in); ok {
		return hit
	}
	return r.rec(in, Outcome{Class: ClassMergeReady, Action: ActMerge, Confidence: 0.95,
		Reason: "all required checks are green"}, "green", "")
}

func (r *Rules) matchFiles(in Input) (Recommendation, bool) {
	var files []string
	var loaded bool
	for i := range r.PRRules {
		p := &r.PRRules[i]
		if len(p.Match.FilesAny) == 0 || !p.matches(in.PR) {
			continue
		}
		if !loaded {
			loaded = true
			if in.Files == nil {
				return Recommendation{}, false
			}
			var err error
			if files, err = in.Files(); err != nil {
				rec := r.rec(in, Outcome{Class: ClassUnknown, Action: ActSkip, Confidence: 0.5,
					Reason: "could not list changed files: " + err.Error()}, p.ID, "")
				return rec, true
			}
		}
		for _, f := range files {
			if globAny(p.Match.FilesAny, f) {
				rec := r.rec(in, p.Outcome, p.ID, "")
				rec.Evidence.Notes = append(rec.Evidence.Notes, "matched file "+f)
				return rec, true
			}
		}
	}
	return Recommendation{}, false
}

// globAny matches a path against globs; a leading **/ matches any depth.
func globAny(globs []string, file string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(strings.TrimPrefix(g, "**/"), path.Base(file)); ok && strings.HasPrefix(g, "**/") {
			return true
		}
		if ok, _ := path.Match(g, file); ok {
			return true
		}
		if ok, _ := path.Match(g, path.Base(file)); ok && !strings.Contains(g, "/") {
			return true
		}
	}
	return false
}
