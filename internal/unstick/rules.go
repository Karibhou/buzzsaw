package unstick

import (
	"bytes"
	"embed"
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Classes.
const (
	ClassMergeReady  = "merge-ready"
	ClassPending     = "pending"
	ClassInfraStale  = "infra-stale"
	ClassOwnTrivial  = "own-trivial"
	ClassRealFailure = "real-failure"
	ClassConflict    = "conflict"
	ClassNeedsHuman  = "needs-human"
	ClassBaseBroken  = "base-broken"
	ClassStaleBranch = "stale-branch"
	ClassUnknown     = "unknown"
)

// Recommended actions.
const (
	ActUpdateBranch = "update-branch"
	ActRerunFailed  = "rerun-failed"
	ActFixTitle     = "fix-title"
	ActComment      = "comment"
	ActMerge        = "merge"
	ActSkip         = "skip"
)

var validClasses = map[string]bool{
	ClassMergeReady: true, ClassPending: true, ClassInfraStale: true, ClassOwnTrivial: true, ClassRealFailure: true,
	ClassConflict: true, ClassNeedsHuman: true, ClassBaseBroken: true, ClassStaleBranch: true, ClassUnknown: true,
}

var validActions = map[string]bool{
	ActUpdateBranch: true, ActRerunFailed: true, ActFixTitle: true, ActComment: true, ActMerge: true, ActSkip: true,
}

// Base-branch comparison conditions for a check rule.
const (
	BaseAny   = "any"
	BaseGreen = "green" // the same check passes on the base tip: the cause is fixed there
	BaseRed   = "red"
)

const (
	defaultConfidence = 0.8
	defaultMethod     = "squash"
	defaultMinChecks  = 1
	defaultMinFailing = 1
)

//go:embed profiles/*.yaml
var profiles embed.FS

// Rules is the whole tunable surface. Nothing else in the package knows about
// any particular repository, org or forge.
type Rules struct {
	Version int    `yaml:"version"`
	Name    string `yaml:"name"`
	// IgnoreChecks are regexes for checks that never block (tide, DCO,
	// mobile-shots): they are neither classified nor required to be green.
	IgnoreChecks []string   `yaml:"ignore_checks"`
	Merge        MergeRules `yaml:"merge"`
	Apply        ApplyRules `yaml:"apply"`
	// Ownership names the governor that owns red and merge management when
	// it is not buzzsaw. With a governor set, the report is the product and
	// --apply refuses until the operator acknowledges that governor by name.
	Ownership OwnershipRules `yaml:"ownership"`
	// PRRules run first, in order; the first match wins.
	PRRules []PRRule `yaml:"pr_rules"`
	// CheckRules run per failing check, in order; the first match wins.
	CheckRules []CheckRule `yaml:"check_rules"`
	// DefaultFailure classifies a failing check no rule matched.
	DefaultFailure Outcome `yaml:"default_failure"`

	ignore []*regexp.Regexp
}

// MergeRules says when a green PR may be recommended for merge.
type MergeRules struct {
	Method string `yaml:"method"`
	// States are the mergeable_state values that allow a merge. Anything else
	// on an otherwise green PR needs a human.
	States    []string `yaml:"states"`
	MinChecks int      `yaml:"min_checks"`
}

// ApplyRules bound what the executor may ever do.
type ApplyRules struct {
	AllowedActions []string `yaml:"allowed_actions"`
}

// OwnershipRules say who owns the actions the report recommends.
type OwnershipRules struct {
	// Governor is the external system (for example hive) that owns red and
	// merge management for repositories using this profile. Empty means
	// buzzsaw owns them and --apply needs no acknowledgement.
	Governor string `yaml:"governor"`
}

// External reports whether an external governor owns the recommended actions.
func (o OwnershipRules) External() bool { return o.Governor != "" }

// Acknowledged reports whether ack names the governor, so --apply may run.
func (o OwnershipRules) Acknowledged(ack string) bool { return !o.External() || ack == o.Governor }

// Outcome is a class, an action and a reason template.
type Outcome struct {
	Class      string  `yaml:"class"`
	Action     string  `yaml:"action"`
	Reason     string  `yaml:"reason"`
	Confidence float64 `yaml:"confidence"`
	Proposal   string  `yaml:"proposal"`
}

// PRRule matches facts about the PR itself.
type PRRule struct {
	ID    string `yaml:"id"`
	Match struct {
		Fork           *bool    `yaml:"fork"`
		Bot            *bool    `yaml:"bot"`
		Draft          *bool    `yaml:"draft"`
		LabelsAny      []string `yaml:"labels_any"`
		AuthorRegex    string   `yaml:"author_regex"`
		MergeableState []string `yaml:"mergeable_state"`
		// FilesAny are globs on changed files. They cost one API call, so
		// they are only evaluated for PRs that are otherwise merge-ready.
		FilesAny []string `yaml:"files_any"`
	} `yaml:"match"`
	Outcome `yaml:",inline"`

	author *regexp.Regexp
}

// CheckRule matches one failing check.
type CheckRule struct {
	ID         string `yaml:"id"`
	CheckRegex string `yaml:"check_regex"`
	// OutputRegex matches the CI-reported title and summary of the check.
	OutputRegex string `yaml:"output_regex"`
	// Base requires the same check to be green or red on the base tip.
	Base string `yaml:"base"`
	// MinFailingPRs requires this check to fail on at least this many open PRs
	// at once, a cheap corroboration that the cause is not the PR.
	MinFailingPRs int `yaml:"min_failing_prs"`
	Outcome       `yaml:",inline"`

	check, output *regexp.Regexp
}

// LoadProfile returns an embedded profile ("default", "hive").
func LoadProfile(name string) (*Rules, error) {
	if strings.ContainsAny(name, `/\.`) || name == "" {
		return nil, fmt.Errorf("unstick: invalid profile name %q", name)
	}
	b, err := profiles.ReadFile("profiles/" + name + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("unstick: unknown profile %q (have %s)", name, strings.Join(ProfileNames(), ", "))
	}
	return ParseRules(b)
}

// Resolve loads a rules file when path is set, else the named profile
// (default when empty).
func Resolve(profile, path string) (*Rules, error) {
	if path != "" {
		return LoadRulesFile(path)
	}
	if profile == "" {
		profile = "default"
	}
	return LoadProfile(profile)
}

// ProfileNames lists embedded profiles.
func ProfileNames() []string {
	ents, _ := profiles.ReadDir("profiles")
	var out []string
	for _, e := range ents {
		out = append(out, strings.TrimSuffix(e.Name(), ".yaml"))
	}
	return out
}

// LoadRulesFile reads a rules file from disk.
func LoadRulesFile(path string) (*Rules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRules(b)
}

// ParseRules parses and validates YAML rules. Unknown keys are errors, so a
// typo cannot silently disable a rule.
func ParseRules(b []byte) (*Rules, error) {
	var r Rules
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("unstick: rules: %w", err)
	}
	if err := r.compile(); err != nil {
		return nil, fmt.Errorf("unstick: rules: %w", err)
	}
	return &r, nil
}

func (o *Outcome) validate(where string) error {
	if !validClasses[o.Class] {
		return fmt.Errorf("%s: unknown class %q", where, o.Class)
	}
	if !validActions[o.Action] {
		return fmt.Errorf("%s: unknown action %q", where, o.Action)
	}
	if o.Confidence == 0 {
		o.Confidence = defaultConfidence
	}
	if o.Confidence < 0 || o.Confidence > 1 {
		return fmt.Errorf("%s: confidence %v outside 0..1", where, o.Confidence)
	}
	return nil
}

func compileRe(where, expr string) (*regexp.Regexp, error) {
	if expr == "" {
		return nil, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	return re, nil
}

func (r *Rules) compile() error {
	if r.Version != 1 {
		return fmt.Errorf("version must be 1, got %d", r.Version)
	}
	for _, e := range r.IgnoreChecks {
		re, err := compileRe("ignore_checks", e)
		if err != nil {
			return err
		}
		r.ignore = append(r.ignore, re)
	}
	if r.Merge.Method == "" {
		r.Merge.Method = defaultMethod
	}
	if r.Merge.MinChecks == 0 {
		r.Merge.MinChecks = defaultMinChecks
	}
	if len(r.Merge.States) == 0 {
		r.Merge.States = []string{"clean", "unstable", "has_hooks"}
	}
	for _, a := range r.Apply.AllowedActions {
		if !validActions[a] {
			return fmt.Errorf("apply.allowed_actions: unknown action %q", a)
		}
	}
	for i := range r.PRRules {
		p := &r.PRRules[i]
		where := fmt.Sprintf("pr_rules[%d] %s", i, p.ID)
		if err := p.validate(where); err != nil {
			return err
		}
		var err error
		if p.author, err = compileRe(where, p.Match.AuthorRegex); err != nil {
			return err
		}
	}
	for i := range r.CheckRules {
		c := &r.CheckRules[i]
		where := fmt.Sprintf("check_rules[%d] %s", i, c.ID)
		if err := c.validate(where); err != nil {
			return err
		}
		switch c.Base {
		case "":
			c.Base = BaseAny
		case BaseAny, BaseGreen, BaseRed:
		default:
			return fmt.Errorf("%s: base must be any, green or red", where)
		}
		if c.MinFailingPRs == 0 {
			c.MinFailingPRs = defaultMinFailing
		}
		var err error
		if c.check, err = compileRe(where, c.CheckRegex); err != nil {
			return err
		}
		if c.output, err = compileRe(where, c.OutputRegex); err != nil {
			return err
		}
	}
	if r.DefaultFailure.Class == "" {
		r.DefaultFailure = Outcome{Class: ClassRealFailure, Action: ActSkip,
			Reason: "check %s failed and matches no known infrastructure or trivial signature"}
	}
	return r.DefaultFailure.validate("default_failure")
}

func (r *Rules) ignored(name string) bool {
	for _, re := range r.ignore {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (r *Rules) mergeStateOK(s string) bool { return contains(r.Merge.States, s) }

// Allowed reports whether the executor may perform action.
func (r *Rules) Allowed(action string) bool { return contains(r.Apply.AllowedActions, action) }
