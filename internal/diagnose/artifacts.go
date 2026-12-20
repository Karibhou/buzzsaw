package diagnose

import (
	"cmp"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Artifact storage thresholds and prices.
const (
	// DefaultRetentionDays is the retention above which the artifact rule fires.
	DefaultRetentionDays = 7
	// DefaultArtifactAllow is the default allowlist: release artifacts are kept
	// on purpose and never flagged.
	DefaultArtifactAllow = "*release*"
	// bytesPerGB uses the decimal GB GitHub bills storage in.
	bytesPerGB = 1_000_000_000
	// artifactUSDPerGBDay is the GitHub Actions storage list price.
	artifactUSDPerGBDay = 0.008
	daysPerMonth        = 30
	hoursPerDay         = 24
	// minArtifactGB and minArtifactCount bound how small a sink the rule flags.
	minArtifactGB    = 1.0
	minArtifactCount = 1000
	unknownWorkflow  = "(unknown workflow)"
)

// Artifact sink kinds.
const (
	ArtifactKindWorkflow = "workflow"
	ArtifactKindName     = "name"
)

var (
	shaInName = regexp.MustCompile(`[0-9a-f]{7,40}`)
	numInName = regexp.MustCompile(`\d+`)
)

// ArtifactPattern collapses SHAs and numbers in an artifact name so uploads
// from different runs or matrix legs group together ("build-123" and
// "build-124" become "build-N").
func ArtifactPattern(name string) string {
	n := shaInName.ReplaceAllString(name, "<sha>")
	n = numInName.ReplaceAllString(n, "N")
	if n == "" {
		return name
	}
	return n
}

// ParseAllow splits a comma separated allowlist into glob patterns. An empty
// string yields an empty, non-nil list, which disables the default allowlist.
func ParseAllow(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ToLower(p))
		}
	}
	return out
}

// ArtifactSink is artifact storage grouped by workflow or by name pattern.
type ArtifactSink struct {
	Name             string  `json:"name"`
	Kind             string  `json:"kind"` // workflow | name
	Count            int     `json:"count"`
	GB               float64 `json:"gb"`
	RetentionDaysP50 float64 `json:"retention_days_p50"`
	RetentionDaysMax float64 `json:"retention_days_max"`
	// Allowlisted is set when every artifact in the group matches the allowlist.
	Allowlisted bool `json:"allowlisted"`
}

// RetentionBucket counts artifacts uploaded with one retention window.
type RetentionBucket struct {
	Days  int     `json:"days"`
	Count int     `json:"count"`
	GB    float64 `json:"gb"`
}

// ArtifactReport is the artifact storage section of a diagnosis. Counts and
// sizes are measured from the artifact list; costs are estimates. When the
// source hit its listing ceiling before the start of the window, Truncated is
// set, every number is a lower bound and Label is estimate.
type ArtifactReport struct {
	Label              string            `json:"label"` // measured | estimate
	Truncated          bool              `json:"truncated"`
	Count              int               `json:"count"`
	GB                 float64           `json:"gb"`
	Expired            int               `json:"expired"`
	RetentionDays      []RetentionBucket `json:"retention_days"`
	UploadsPerHead     float64           `json:"uploads_per_head"`
	UploadsPerMergedPR recommend.Saving  `json:"uploads_per_merged_pr"`
	EstMonthlyCostUSD  recommend.Saving  `json:"est_monthly_cost_usd"`
	ByWorkflow         []ArtifactSink    `json:"by_workflow"`
	ByName             []ArtifactSink    `json:"by_name"`
}

func gb(bytes int64) float64 { return float64(bytes) / bytesPerGB }

func workflowOf(a ci.Artifact) string {
	if a.Workflow == "" {
		return unknownWorkflow
	}
	return a.Workflow
}

// allowlisted reports whether the artifact's workflow or name matches a pattern.
func allowlisted(a ci.Artifact, patterns []string) bool {
	for _, p := range patterns {
		for _, s := range []string{strings.ToLower(a.Workflow), strings.ToLower(a.Name)} {
			if ok, _ := path.Match(p, s); ok {
				return true
			}
		}
	}
	return false
}

// groupArtifacts aggregates artifacts by key, largest GB first, capped at topSinkCount.
func groupArtifacts(arts []ci.Artifact, kind string, key func(ci.Artifact) string, allow []string) []ArtifactSink {
	type acc struct {
		bytes int64
		count int
		days  []float64
		allow bool
	}
	groups := map[string]*acc{}
	for _, a := range arts {
		k := key(a)
		g := groups[k]
		if g == nil {
			g = &acc{allow: true}
			groups[k] = g
		}
		g.bytes += a.SizeBytes
		g.count++
		g.days = append(g.days, a.RetentionDays())
		g.allow = g.allow && allowlisted(a, allow)
	}
	out := make([]ArtifactSink, 0, len(groups))
	for k, g := range groups {
		out = append(out, ArtifactSink{Name: k, Kind: kind, Count: g.count, GB: round(gb(g.bytes)), RetentionDaysP50: round(stats.Median(g.days)), RetentionDaysMax: round(stats.Max(g.days)), Allowlisted: g.allow})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GB != out[j].GB {
			return out[i].GB > out[j].GB
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > topSinkCount {
		out = out[:topSinkCount]
	}
	return out
}

// windowDays is the length of the measured window, falling back to the span
// of the artifacts themselves and never below one day.
func windowDays(arts []ci.Artifact, rep measure.Report) float64 {
	lo, hi := rep.Since, rep.Until
	if lo.IsZero() || hi.IsZero() {
		for _, a := range arts {
			if lo.IsZero() || a.CreatedAt.Before(lo) {
				lo = a.CreatedAt
			}
			if hi.IsZero() || a.CreatedAt.After(hi) {
				hi = a.CreatedAt
			}
		}
	}
	return max(1, hi.Sub(lo).Hours()/hoursPerDay)
}

// artifactReport summarises the artifacts uploaded in the window. prRuns is
// the set of run IDs that belong to PR heads, for the uploads-per-head ratio.
func artifactReport(list ci.ArtifactList, prRuns map[int64]bool, rep measure.Report, opts Options) *ArtifactReport {
	arts := list.Artifacts
	r := &ArtifactReport{Label: recommend.LabelMeasured, Truncated: list.Truncated, Count: len(arts), RetentionDays: []RetentionBucket{}, ByWorkflow: []ArtifactSink{}, ByName: []ArtifactSink{}}
	if list.Truncated {
		r.Label = recommend.LabelEstimate
	}
	var bytes int64
	var gbDays float64
	prUploads := 0
	buckets := map[int]*RetentionBucket{}
	for _, a := range arts {
		bytes += a.SizeBytes
		gbDays += gb(a.SizeBytes) * a.RetentionDays()
		if a.Expired {
			r.Expired++
		}
		if prRuns[a.RunID] {
			prUploads++
		}
		d := int(math.Round(a.RetentionDays()))
		b := buckets[d]
		if b == nil {
			b = &RetentionBucket{Days: d}
			buckets[d] = b
		}
		b.Count++
		b.GB += gb(a.SizeBytes)
	}
	for _, b := range buckets {
		b.GB = round(b.GB)
		r.RetentionDays = append(r.RetentionDays, *b)
	}
	slices.SortFunc(r.RetentionDays, shortestRetentionFirst)
	r.GB = round(gb(bytes))
	if rep.Heads > 0 {
		r.UploadsPerHead = round(float64(prUploads) / float64(rep.Heads))
	}
	r.UploadsPerMergedPR = recommend.Saving{Value: round(r.UploadsPerHead * rep.Merged.HeadsPerPRMean), Label: recommend.LabelEstimate, Basis: "Artifacts uploaded by PR runs per head, times the mean heads per merged PR."}
	r.EstMonthlyCostUSD = recommend.Saving{Value: round(monthlyCostUSD(gbDays, windowDays(arts, rep))), Label: recommend.LabelEstimate, Basis: fmt.Sprintf("GB uploaded times retention days, spread over the window and a %d day month at the GitHub list price of $%.3f per GB per day; included storage is not subtracted.", daysPerMonth, artifactUSDPerGBDay)}
	if len(arts) > 0 {
		r.ByWorkflow = groupArtifacts(arts, ArtifactKindWorkflow, workflowOf, opts.ArtifactAllow)
		r.ByName = groupArtifacts(arts, ArtifactKindName, func(a ci.Artifact) string { return ArtifactPattern(a.Name) }, opts.ArtifactAllow)
	}
	return r
}

// shortestRetentionFirst orders retention buckets by ascending day count.
func shortestRetentionFirst(a, b RetentionBucket) int { return cmp.Compare(a.Days, b.Days) }

// monthlyCostUSD turns GB-days of storage accrued over a window into a monthly bill.
func monthlyCostUSD(gbDays, days float64) float64 {
	return gbDays / days * daysPerMonth * artifactUSDPerGBDay
}

// artifactRetention flags workflows whose non-allowlisted artifacts are kept
// longer than the retention threshold and add up to a real sink.
func (a *analysis) artifactRetention() []recommend.Recommendation {
	var kept []ci.Artifact
	for _, x := range a.arts {
		if !allowlisted(x, a.opts.ArtifactAllow) {
			kept = append(kept, x)
		}
	}
	days := windowDays(a.arts, a.rep)
	thresh := float64(a.opts.RetentionDays)
	var out []recommend.Recommendation
	for _, s := range groupArtifacts(kept, ArtifactKindWorkflow, workflowOf, nil) {
		if s.Count < a.opts.MinSamples || s.RetentionDaysP50 <= thresh || (s.GB < minArtifactGB && s.Count < minArtifactCount) {
			continue
		}
		var gbDays, cappedGBDays []float64
		for _, x := range kept {
			if workflowOf(x) == s.Name {
				gbDays = append(gbDays, gb(x.SizeBytes)*x.RetentionDays())
				cappedGBDays = append(cappedGBDays, gb(x.SizeBytes)*min(x.RetentionDays(), thresh))
			}
		}
		now := monthlyCostUSD(stats.Sum(gbDays), days)
		after := monthlyCostUSD(stats.Sum(cappedGBDays), days)
		t := recommend.Target{Workflow: s.Name}
		r := a.base(recommend.RuleArtifactRetention, fmt.Sprintf("Shorten artifact retention in %q", s.Name), t)
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("%q uploaded %d artifacts (%.2f GB) in the window with a median retention of %.0f days, above the %.0f day threshold. Artifacts are billed storage for every retained day and are rarely read after the run that produced them.", s.Name, s.Count, s.GB, s.RetentionDaysP50, thresh),
			Metrics: []recommend.Metric{metric("artifacts uploaded", float64(s.Count), "artifacts"), metric("artifact GB uploaded", s.GB, "GB"), metric("median retention", s.RetentionDaysP50, "days"), metric("max retention", s.RetentionDaysMax, "days"), metric("est monthly storage cost now (estimate)", now, "USD"), metric("est monthly storage cost at threshold (estimate)", after, "USD")},
		}
		r.ProposedChange.Kind = "artifact_retention"
		r.ProposedChange.Description = fmt.Sprintf("Set retention-days: %.0f on the upload-artifact steps of %q (or lower the repository default under Settings, Actions, Artifact and log retention), and keep an explicit longer retention only for release artifacts matching the allowlist (%s).", thresh, s.Name, strings.Join(a.opts.ArtifactAllow, ", "))
		r.Outcome = fmt.Sprintf("Storage for %q artifacts falls from about $%.2f to $%.2f per month (estimate) with no change to runner minutes.", s.Name, now, after)
		r.AcceptanceCriteria = []string{fmt.Sprintf("Median retention of new %q artifacts is at most %.0f days.", s.Name, thresh), "Release artifacts that must be kept longer match the allowlist and keep their retention."}
		r.EstMinutesSaved = recommend.Saving{Value: 0, Label: recommend.LabelEstimate, Basis: "Retention changes storage, not runner minutes; see the cost metrics."}
		r.SafetyCheck.Description = "Shorter retention deletes artifacts sooner; confirm nothing downstream (release publishing, debugging of old runs) reads them after the threshold."
		r.SafetyCheck.Replay = notApplicable("Storage policy change; no history replay applies. Verified after merge by re-measuring retention.")
		r.Rollback = "Restore the previous retention-days value; artifacts already expired are not recovered."
		r.Size = recommend.SizeS
		out = append(out, r)
	}
	return out
}
