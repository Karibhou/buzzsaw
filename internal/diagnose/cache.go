package diagnose

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Cache economics defaults. GitHub includes 10 GB of Actions cache per
// repository and evicts least recently used entries beyond it; paid cache
// storage above the cap is billed per GB-month.
const (
	DefaultCacheCapGB      = 10.0
	DefaultCacheOverageUSD = 0.07 // USD per GB-month above the included cap
	DefaultCacheEntries    = 1000
	bytesPerGB             = 1024 * 1024 * 1024
	topCacheKeys           = 10
	topCacheFamilies       = 5
	cacheElevatedPct       = 0.8 // share of cap where eviction becomes likely
	cacheThrashPct         = 0.9 // share of cap where the cap rule fires
	orasPressurePct        = 0.5 // share of cap where the ORAS rule fires
	minDuplicateGB         = 0.5 // reclaimable GB before a family is reported
	orasMinGB              = 1.0 // single cache size that makes a family an ORAS candidate
	cacheReuseMinAge       = 24 * time.Hour
	hoursPerDay            = 24
)

// Eviction risk levels, measured from active size against the included cap.
const (
	EvictionRiskNone     = "none"
	EvictionRiskElevated = "elevated"
	EvictionRiskHigh     = "high"
)

// CacheKey is one stored cache, largest first in CacheReport.TopKeys.
type CacheKey struct {
	Key    string  `json:"key"`
	Ref    string  `json:"ref"`
	SizeGB float64 `json:"size_gb"`
	// Reused is measured: the cache was restored after it was saved.
	Reused bool `json:"reused"`
	// AgeDays is the time since the cache was last restored.
	AgeDays float64 `json:"last_access_age_days"`
}

// CacheFamily groups caches whose keys differ only by digests or versions.
type CacheFamily struct {
	Family    string  `json:"family"`
	Count     int     `json:"count"`
	Refs      int     `json:"refs"`
	TotalGB   float64 `json:"total_gb"`
	LargestGB float64 `json:"largest_gb"`
	// DuplicateGB is the size of every copy except the largest.
	DuplicateGB float64 `json:"duplicate_gb"`
	Reused      int     `json:"reused"`
	// ORASCandidate marks a big family with measured reuse that fits an OCI
	// registry (GHCR via ORAS) better than the capped Actions cache.
	ORASCandidate bool `json:"oras_candidate"`
}

// CacheReport is the Actions cache economics section of a Diagnosis. Sizes
// and counts are measured; the cost line is an estimate from list price.
type CacheReport struct {
	Label              string           `json:"label"`
	ActiveGB           float64          `json:"active_gb"`
	ActiveCount        int              `json:"active_count"`
	IncludedCapGB      float64          `json:"included_cap_gb"`
	CapPct             float64          `json:"cap_pct"`
	OverageGB          float64          `json:"overage_gb"`
	EstOverageUSDMonth recommend.Saving `json:"est_overage_usd_per_month"`
	EvictionRisk       string           `json:"eviction_risk"`
	EntriesAnalysed    int              `json:"entries_analysed"`
	TopKeys            []CacheKey       `json:"top_keys"`
	DuplicateFamilies  []CacheFamily    `json:"duplicate_families"`
	// Note explains a partial or missing report, for example a token without
	// actions:read.
	Note string `json:"note,omitempty"`
}

var (
	hexDigest   = regexp.MustCompile(`[0-9a-fA-F]{8,}`)
	versionTok  = regexp.MustCompile(`\bv?\d+(\.\d+)+\b`)
	longNumbers = regexp.MustCompile(`\d{6,}`)
)

// CacheFamilyOf strips digests, versions and long numbers from a cache key so
// keys that differ only by hashFiles() or a run number group together.
func CacheFamilyOf(key string) string {
	f := hexDigest.ReplaceAllString(key, "*")
	f = versionTok.ReplaceAllString(f, "*")
	f = longNumbers.ReplaceAllString(f, "*")
	return strings.TrimSpace(f)
}

// cacheReport reads cache state when the adapter can provide it. A failure to
// read is reported in the Note, not returned: cache economics must not hide
// the rest of the diagnosis when a token lacks actions:read.
func cacheReport(ctx context.Context, ad ci.Adapter, opts Options, now time.Time) *CacheReport {
	cs, ok := ad.(ci.CacheSource)
	if !ok {
		return nil
	}
	usage, err := cs.CacheUsage(ctx)
	if err != nil {
		return &CacheReport{Label: recommend.LabelMeasured, IncludedCapGB: opts.CacheCapGB, Note: "cache usage unavailable: " + err.Error(), TopKeys: []CacheKey{}, DuplicateFamilies: []CacheFamily{}}
	}
	entries, err := cs.ListCaches(ctx, opts.CacheEntries)
	rep := buildCacheReport(usage, entries, opts, now)
	if err != nil {
		rep.Note = "cache list unavailable: " + err.Error()
	}
	return rep
}

func buildCacheReport(usage ci.CacheUsage, entries []ci.CacheEntry, opts Options, now time.Time) *CacheReport {
	activeGB := float64(usage.ActiveBytes) / bytesPerGB
	rep := &CacheReport{Label: recommend.LabelMeasured, ActiveGB: round(activeGB), ActiveCount: usage.ActiveCount, IncludedCapGB: opts.CacheCapGB, EntriesAnalysed: len(entries), TopKeys: []CacheKey{}, DuplicateFamilies: []CacheFamily{}}
	if opts.CacheCapGB > 0 {
		rep.CapPct = stats.Round(activeGB/opts.CacheCapGB, 4)
	}
	rep.OverageGB = round(max(0, activeGB-opts.CacheCapGB))
	rep.EstOverageUSDMonth = recommend.Saving{Value: round(rep.OverageGB * opts.CacheOverageUSD), Label: recommend.LabelEstimate, Basis: fmt.Sprintf("GB above the included %.0f GB cap times the %.2f USD per GB-month list price; only billed when paid cache storage is enabled, otherwise the overage is evicted.", opts.CacheCapGB, opts.CacheOverageUSD)}
	switch {
	case rep.CapPct >= 1:
		rep.EvictionRisk = EvictionRiskHigh
	case rep.CapPct >= cacheElevatedPct:
		rep.EvictionRisk = EvictionRiskElevated
	default:
		rep.EvictionRisk = EvictionRiskNone
	}
	sorted := slices.Clone(entries)
	slices.SortStableFunc(sorted, func(a, b ci.CacheEntry) int {
		return cmp.Or(cmp.Compare(b.SizeBytes, a.SizeBytes), strings.Compare(a.Key, b.Key))
	})
	for i, e := range sorted {
		if i >= topCacheKeys {
			break
		}
		rep.TopKeys = append(rep.TopKeys, CacheKey{Key: e.Key, Ref: e.Ref, SizeGB: round(gb(e)), Reused: reused(e), AgeDays: round(now.Sub(e.LastAccessedAt).Hours() / hoursPerDay)})
	}
	rep.DuplicateFamilies = cacheFamilies(sorted)
	return rep
}

func gb(e ci.CacheEntry) float64 { return float64(e.SizeBytes) / bytesPerGB }

// reused is the measured hit evidence the API offers: a cache restored at
// least a day after it was saved was hit by a later run, not only by the run
// that created it.
func reused(e ci.CacheEntry) bool {
	return e.LastAccessedAt.Sub(e.CreatedAt) >= cacheReuseMinAge
}

// cacheFamilies groups entries by family and returns those with at least two
// copies, largest duplicate footprint first.
func cacheFamilies(entries []ci.CacheEntry) []CacheFamily {
	type acc struct {
		fam  CacheFamily
		refs map[string]bool
	}
	groups := map[string]*acc{}
	for _, e := range entries {
		f := CacheFamilyOf(e.Key)
		g := groups[f]
		if g == nil {
			g = &acc{fam: CacheFamily{Family: f}, refs: map[string]bool{}}
			groups[f] = g
		}
		size := gb(e)
		g.fam.Count++
		g.fam.TotalGB += size
		g.fam.LargestGB = max(g.fam.LargestGB, size)
		g.refs[e.Ref] = true
		if reused(e) {
			g.fam.Reused++
		}
	}
	out := []CacheFamily{}
	for _, g := range groups {
		f := g.fam
		f.Refs = len(g.refs)
		f.DuplicateGB = f.TotalGB - f.LargestGB
		f.ORASCandidate = f.LargestGB >= orasMinGB && f.Reused > 0
		f.TotalGB, f.LargestGB, f.DuplicateGB = round(f.TotalGB), round(f.LargestGB), round(f.DuplicateGB)
		if f.Count < 2 && !f.ORASCandidate {
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].DuplicateGB != out[j].DuplicateGB {
			return out[i].DuplicateGB > out[j].DuplicateGB
		}
		return out[i].Family < out[j].Family
	})
	return out
}

// cacheRules emits recommendations only from measured cache sizes and reuse.
func (a *analysis) cacheRules() []recommend.Recommendation {
	c := a.cache
	if c == nil || c.EntriesAnalysed == 0 {
		return nil
	}
	var out []recommend.Recommendation
	out = append(out, a.cacheCapThrash()...)
	out = append(out, a.cacheDuplicateKeys()...)
	out = append(out, a.cacheORASCandidates()...)
	return out
}

func (a *analysis) cacheBase(rule, title string, t recommend.Target) recommend.Recommendation {
	r := a.base(rule, title, t)
	r.EstMinutesSaved = recommend.Saving{Value: 0, Label: recommend.LabelEstimate, Basis: "Rebuild minutes after a cache miss are not visible through the cache API, so no minute saving is claimed; the measured saving is cache GB, see metrics."}
	r.SafetyCheck.Replay = notApplicable("Cache layout change; no history replay applies. Verified after merge by re-reading cache usage.")
	return r
}

func (a *analysis) cacheCapThrash() []recommend.Recommendation {
	c := a.cache
	if c.CapPct < cacheThrashPct {
		return nil
	}
	dupGB, dupFamilies := 0.0, 0
	for _, f := range c.DuplicateFamilies {
		if f.DuplicateGB > 0 {
			dupGB += f.DuplicateGB
			dupFamilies++
		}
	}
	r := a.cacheBase(recommend.RuleCacheCapThrash, fmt.Sprintf("Actions cache at %.0f%% of the included %.0f GB cap", c.CapPct*100, c.IncludedCapGB), recommend.Target{})
	r.Evidence = recommend.Evidence{
		Summary: fmt.Sprintf("The repository holds %.1f GB in %d caches against an included cap of %.0f GB (eviction risk %s). Above the cap GitHub silently evicts the least recently used caches, so jobs rebuild what they expected to restore and the minutes land on the job, not on the cache. %.1f GB sits in duplicate copies of %d key families.", c.ActiveGB, c.ActiveCount, c.IncludedCapGB, c.EvictionRisk, dupGB, dupFamilies),
		Metrics: []recommend.Metric{metric("active cache", c.ActiveGB, "GB"), metric("share of included cap", c.CapPct*100, "%"), metric("caches", float64(c.ActiveCount), "caches"), metric("duplicate GB across key families", dupGB, "GB"), metric("overage above cap", c.OverageGB, "GB"), metric("est paid overage per month", c.EstOverageUSDMonth.Value, "USD")},
	}
	r.ProposedChange.Kind = "trim_cache"
	r.ProposedChange.Description = "Save caches only from the default branch and restore them on PRs with restore-keys, drop per-PR save steps, and move the biggest stable artifacts out of the Actions cache (see the ORAS candidates)."
	r.Outcome = fmt.Sprintf("Active cache falls below %.0f%% of the cap so least recently used eviction stops and cache hits are reliable.", cacheElevatedPct*100)
	r.AcceptanceCriteria = []string{fmt.Sprintf("Active cache stays below %.0f%% of the included cap for a week.", cacheElevatedPct*100), "Jobs that restore a cache report a hit on the default branch and on PRs."}
	r.SafetyCheck.Description = "Removing a cache can only cost a rebuild, never a wrong result; confirm no job treats a cache miss as a failure."
	r.Rollback = "Restore the removed save steps; caches repopulate on the next run."
	r.Size = recommend.SizeM
	return []recommend.Recommendation{r}
}

func (a *analysis) cacheDuplicateKeys() []recommend.Recommendation {
	var out []recommend.Recommendation
	for _, f := range a.cache.DuplicateFamilies {
		if len(out) >= topCacheFamilies {
			break
		}
		if f.Count < 2 || f.DuplicateGB < minDuplicateGB {
			continue
		}
		r := a.cacheBase(recommend.RuleCacheDuplicateKeys, fmt.Sprintf("Deduplicate cache family %q (%d copies on %d refs)", f.Family, f.Count, f.Refs), recommend.Target{Job: f.Family})
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("%d caches share the key family %q across %d refs, %.1f GB in total of which %.1f GB is copies beyond the largest. Each PR branch that saves its own copy pushes older copies toward eviction.", f.Count, f.Family, f.Refs, f.TotalGB, f.DuplicateGB),
			Metrics: []recommend.Metric{metric("copies", float64(f.Count), "caches"), metric("refs", float64(f.Refs), "refs"), metric("total", f.TotalGB, "GB"), metric("duplicate", f.DuplicateGB, "GB"), metric("copies restored after save", float64(f.Reused), "caches")},
		}
		r.ProposedChange.Kind = "dedupe_cache_key"
		r.ProposedChange.Description = fmt.Sprintf("Save %q only on the default branch (or scope the key to the lockfile hash without the ref), and let PRs restore it through restore-keys instead of saving a copy per branch.", f.Family)
		r.Outcome = fmt.Sprintf("About %.1f GB of duplicate cache is freed and the family keeps one warm copy.", f.DuplicateGB)
		r.AcceptanceCriteria = []string{fmt.Sprintf("At most one active cache per lockfile hash exists for family %q.", f.Family), "PR runs report a cache hit from the default-branch copy."}
		r.SafetyCheck.Description = "Restoring a default-branch cache on a PR can only make the PR rebuild less; a stale restore is overwritten by the PR's own install step."
		r.Rollback = "Restore the per-branch save step."
		r.Size = recommend.SizeS
		out = append(out, r)
	}
	return out
}

func (a *analysis) cacheORASCandidates() []recommend.Recommendation {
	c := a.cache
	if c.CapPct < orasPressurePct {
		return nil
	}
	var out []recommend.Recommendation
	for _, f := range c.DuplicateFamilies {
		if !f.ORASCandidate {
			continue
		}
		r := a.cacheBase(recommend.RuleCacheORASCandidate, fmt.Sprintf("Move cache family %q (%.1f GB, reused) to GHCR via ORAS", f.Family, f.LargestGB), recommend.Target{Job: f.Family})
		r.Evidence = recommend.Evidence{
			Summary: fmt.Sprintf("The largest cache in family %q is %.1f GB, and %d of its %d copies was restored at least a day after being saved, so it is big and stable. Stored as an OCI artifact in GHCR it is not subject to the %.0f GB Actions cache cap or least recently used eviction.", f.Family, f.LargestGB, f.Reused, f.Count, c.IncludedCapGB),
			Metrics: []recommend.Metric{metric("largest copy", f.LargestGB, "GB"), metric("copies restored after save", float64(f.Reused), "caches"), metric("copies", float64(f.Count), "caches"), metric("repository share of included cap", c.CapPct*100, "%")},
		}
		r.ProposedChange.Kind = "oras_artifact"
		r.ProposedChange.Description = fmt.Sprintf("Publish %q as an OCI artifact to GHCR with oras push, keyed by the same lockfile hash, and pull it with oras pull at the start of the job; keep actions/cache only for small fast-changing caches.", f.Family)
		r.Outcome = fmt.Sprintf("About %.1f GB leaves the capped Actions cache and the artifact is served from the registry on every run.", f.TotalGB)
		r.AcceptanceCriteria = []string{fmt.Sprintf("Family %q no longer appears in the Actions cache list.", f.Family), "Jobs pull the artifact from GHCR and total job minutes do not rise."}
		r.SafetyCheck.Description = "The registry artifact must carry the same content hash as the cache it replaces; verify with a checksum step before deleting the cache save."
		r.Rollback = "Re-enable the actions/cache save step; the registry artifact can stay."
		r.Size = recommend.SizeM
		out = append(out, r)
	}
	return out
}
