// Package repostats learns how long a change spends in each stage (checks,
// review wait, in review) per repository, from per-change samples the panel
// refresh already computes, and answers every repository in one document over
// a rolling window. Reading never calls the forge: the figures come from
// samples persisted next to the other Buzzsaw cache files, so they survive a
// restart, and both the in-memory store and its files are bounded (Record
// caps the samples, Sweep removes files whose data left the window).
package repostats

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/stats"
)

// Stage names. The list may grow; a reader ignores names it does not know.
const (
	StageChecks     = "checks"
	StageReviewWait = "review_wait"
	StageInReview   = "in_review"
)

const (
	// SchemaVersion versions the /v1/repo-stats document.
	SchemaVersion = "1"
	// WindowEnv sets the rolling window the figures cover, as a Go duration.
	WindowEnv     = "BUZZSAW_REPO_STATS_WINDOW"
	DefaultWindow = 7 * 24 * time.Hour
	// MinSamplesEnv sets the fewest samples a stage needs before its
	// durations are reported.
	MinSamplesEnv     = "BUZZSAW_REPO_STATS_MIN_SAMPLES"
	DefaultMinSamples = 5
	// MaxSamplesEnv caps the stored samples per repository.
	MaxSamplesEnv     = "BUZZSAW_REPO_STATS_MAX_SAMPLES"
	DefaultMaxSamples = 10000
	// LabelMeasured and LabelEstimate mark how the figures were taken, as
	// review time does today.
	LabelMeasured = "measured"
	LabelEstimate = "estimate"

	stageOrderLen = 3
	decimals      = 2
	fileVersion   = 1
	filePerm      = 0o644
	dirPerm       = 0o755
	fileExt       = ".json"
	tmpPrefix     = ".repostats-"
)

// WindowFromEnv reads BUZZSAW_REPO_STATS_WINDOW, defaulting to 7 days. A value
// below one hour cannot smooth a daily cycle and keeps the default.
func WindowFromEnv() time.Duration {
	return envknob.DurationAtLeast(WindowEnv, DefaultWindow, time.Hour)
}

// MinSamplesFromEnv reads BUZZSAW_REPO_STATS_MIN_SAMPLES, defaulting to 5.
func MinSamplesFromEnv() int {
	return envknob.PositiveInt(MinSamplesEnv, DefaultMinSamples)
}

// MaxSamplesFromEnv reads BUZZSAW_REPO_STATS_MAX_SAMPLES, defaulting to 10000
// samples per repository.
func MaxSamplesFromEnv() int {
	return envknob.PositiveInt(MaxSamplesEnv, DefaultMaxSamples)
}

// stageOrder fixes the order stages are reported in, so the answer is stable.
var stageOrder = [stageOrderLen]string{StageChecks, StageReviewWait, StageInReview}

// Sample is one change's time in one stage, in minutes. Key identifies the
// change (for example its PR number or head SHA), so a refresh that sees the
// same change again overwrites the sample instead of counting it twice; an
// open change that later closes is updated the same way. At is when the
// change's time in the stage ended, which the rolling window is measured
// against. Estimated marks a sample whose start came from a stand-in
// timestamp, as an estimated review clock.
type Sample struct {
	Key     string    `json:"key"`
	Stage   string    `json:"stage"`
	Minutes float64   `json:"minutes"`
	At      time.Time `json:"at"`
	// WaitMinutes and RunMinutes carry the checks stage wait/run split of the
	// change CI measurement; nil on stages without a split.
	WaitMinutes *float64 `json:"wait_minutes,omitempty"`
	RunMinutes  *float64 `json:"run_minutes,omitempty"`
	Estimated   bool     `json:"estimated,omitempty"`
}

// Stage is one stage of one repository in the /v1/repo-stats document.
// P50Minutes and P90Minutes are omitted below the minimum sample count, and
// the stage says so with Samples and BelowMinimum: the count is the true
// count, never zero (a stage with no samples at all is left out, because a
// backend that cannot see a stage has nothing to report for it).
type Stage struct {
	Stage       string    `json:"stage"`
	P50Minutes  *float64  `json:"p50_minutes,omitempty"`
	P90Minutes  *float64  `json:"p90_minutes,omitempty"`
	WaitP50     *float64  `json:"wait_p50_minutes,omitempty"`
	WaitP90     *float64  `json:"wait_p90_minutes,omitempty"`
	RunP50      *float64  `json:"run_p50_minutes,omitempty"`
	RunP90      *float64  `json:"run_p90_minutes,omitempty"`
	Samples     int       `json:"samples"`
	Label       string    `json:"label"`
	BelowMin    bool      `json:"below_minimum,omitempty"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	AsOf        time.Time `json:"as_of"`
}

// RepoStats is one repository's entry: its name, its forge, its CI backend,
// when its figures were last worked out, the last refresh error if there was
// one, and its stages. A repository whose refresh fails keeps its last
// figures with their as_of and the error, so one failing repository does not
// hide the others.
type RepoStats struct {
	Repo    string    `json:"repo"`
	Forge   string    `json:"forge"`
	Backend string    `json:"backend"`
	AsOf    time.Time `json:"as_of"`
	Error   string    `json:"error,omitempty"`
	Stages  []Stage   `json:"stages"`
}

// Doc is the /v1/repo-stats document: every repository in one answer.
type Doc struct {
	SchemaVersion string      `json:"schema_version"`
	WindowHours   float64     `json:"window_hours"`
	MinSamples    int         `json:"min_samples"`
	Repos         []RepoStats `json:"repos"`
}

// file is the persisted store: the samples of one repository, deduplicated by
// key, sorted by (At, Key) so the file is stable between saves, and when they
// were last recorded from, so a restart keeps serving the true as_of.
type file struct {
	Version int       `json:"version"`
	Samples []Sample  `json:"samples"`
	AsOf    time.Time `json:"as_of"`
}

// Store holds the samples of one repository. A Store with an empty path keeps
// its samples in memory only.
type Store struct {
	mu         sync.Mutex
	path       string
	window     time.Duration
	maxSamples int
	byKey      map[string]Sample
	f          file
	asOf       time.Time
}

// discardLogf reports store files Open had to discard; tests may redirect it.
var discardLogf = oplog.Errorf

// Open loads the store at path (empty path: memory only). A file that cannot
// be read, parsed or trusted starts an empty store rather than failing the
// panel, and discarding one that held data is logged once, so a lost history
// of samples is visible rather than looking like a fresh deploy.
func Open(path string, window time.Duration, maxSamples int) *Store {
	s := &Store{path: path, window: window, maxSamples: maxSamples, byKey: map[string]Sample{}, f: file{Version: fileVersion}}
	if path == "" {
		return s
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// A missing file is a fresh deploy, not data loss.
			discardLogf("repo stats: store %s cannot be read (%v); starting empty, the learned durations are lost", path, err)
		}
		return s
	}
	var f file
	if uerr := json.Unmarshal(b, &f); uerr != nil {
		if len(b) > 0 {
			discardLogf("repo stats: store %s is corrupt (%d bytes); starting empty, the learned durations are lost", path, len(b))
		}
		return s
	}
	if f.Version != fileVersion {
		if len(f.Samples) > 0 {
			discardLogf("repo stats: store %s has version %d, want %d; starting empty, the learned durations are lost", path, f.Version, fileVersion)
		}
		return s
	}
	s.f = f
	s.asOf = f.AsOf
	for _, x := range f.Samples {
		s.byKey[x.Key] = x
	}
	return s
}

// Record merges samples into the store (a sample whose key is already present
// replaces it), drops samples that left the window and the oldest beyond the
// cap, stamps asOf and saves. It is called once per successful panel refresh,
// so asOf is when the figures were last worked out. A sample without a key
// fails the whole call before anything is merged, leaving the store and its
// file exactly as they were: a rejected call cannot leave the memory ahead of
// the file.
func (s *Store) Record(now time.Time, samples []Sample) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range samples {
		if x.Key == "" {
			return fmt.Errorf("repo stats: sample for stage %s has no key", x.Stage)
		}
	}
	s.asOf = now.UTC()
	s.f.AsOf = s.asOf
	for _, x := range samples {
		s.byKey[x.Key] = x
	}
	s.trim(now)
	return s.save()
}

// LastRecord returns when the store was last recorded from, or the zero time
// when it never was.
func (s *Store) LastRecord() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asOf
}

// trim rebuilds the sample list from the merged map, dropping samples that
// left the window and, beyond the cap, the oldest by (At, Key). It must be
// called with s.mu held.
func (s *Store) trim(now time.Time) {
	cut := now.UTC().Add(-s.window)
	kept := make([]Sample, 0, len(s.byKey))
	for _, x := range s.byKey {
		if !x.At.Before(cut) {
			kept = append(kept, x)
		}
	}
	sortSamples(kept)
	if len(kept) > s.maxSamples {
		kept = kept[len(kept)-s.maxSamples:]
	}
	s.f.Samples = kept
	s.byKey = map[string]Sample{}
	for _, x := range kept {
		s.byKey[x.Key] = x
	}
}

func sortSamples(xs []Sample) {
	slices.SortFunc(xs, func(a, b Sample) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
}

// save writes the store through a temporary file in the store's directory,
// so a crash never leaves a half written one behind; a Store with an empty
// path saves nothing. It must be called with s.mu held.
func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	sortSamples(s.f.Samples)
	b, err := json.Marshal(s.f)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	// One cleanup path for every failure: close (best effort, the file may
	// already be closed), remove, and hand the first error back.
	cleanup := func(cause error) error {
		tmp.Close()
		os.Remove(name)
		return cause
	}
	if _, err := tmp.Write(b); err != nil {
		return cleanup(err)
	}
	if err := tmp.Chmod(filePerm); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		return cleanup(err)
	}
	if err := os.Rename(name, s.path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// Stats aggregates the samples inside the rolling window ending at now into
// per-stage figures. A stage with no samples in the window is left out; one
// below minSamples reports its count and no durations. Stages appear in a
// fixed order; unknown stage names read from an older file sort after them.
func (s *Store) Stats(now time.Time, minSamples int) []Stage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if minSamples <= 0 {
		minSamples = DefaultMinSamples
	}
	end := now.UTC()
	start := end.Add(-s.window)
	byStage := map[string][]Sample{}
	for _, x := range s.byKey {
		if x.At.Before(start) {
			continue
		}
		byStage[x.Stage] = append(byStage[x.Stage], x)
	}
	names := make([]string, 0, len(byStage))
	for name := range byStage {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := stageRank(names[i]), stageRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	out := make([]Stage, 0, len(names))
	for _, name := range names {
		xs := byStage[name]
		st := Stage{Stage: name, Samples: len(xs), Label: LabelMeasured,
			WindowStart: start, WindowEnd: end, AsOf: s.asOf}
		for _, x := range xs {
			if x.Estimated {
				st.Label = LabelEstimate
				break
			}
		}
		if len(xs) < minSamples {
			st.BelowMin = true
			out = append(out, st)
			continue
		}
		mins := make([]float64, len(xs))
		for i, x := range xs {
			mins[i] = x.Minutes
		}
		st.P50Minutes, st.P90Minutes = stagePercentiles(mins)
		// Carry the checks wait/run split along where the samples have it.
		var wait, run []float64
		for _, x := range xs {
			if x.WaitMinutes != nil {
				wait = append(wait, *x.WaitMinutes)
			}
			if x.RunMinutes != nil {
				run = append(run, *x.RunMinutes)
			}
		}
		if len(wait) >= minSamples {
			st.WaitP50, st.WaitP90 = stagePercentiles(wait)
		}
		if len(run) >= minSamples {
			st.RunP50, st.RunP90 = stagePercentiles(run)
		}
		out = append(out, st)
	}
	return out
}

// Sweep removes the store files under dir that no live store holds and that
// have not been written for longer than the window, so files of repositories
// that stop being requested do not accumulate forever: a store untouched that
// long holds only samples outside the window, since every Record drops those.
// A missing directory is not an error, and neither is a file that vanishes
// mid sweep. See history.Sweep for the directly analogous history sweep.
func Sweep(dir string, now time.Time, window time.Duration, held map[string]bool) error {
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var errs []error
	for _, e := range ents {
		if err := sweepOne(dir, e, now, window, held); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sweepOne removes one directory entry when it is an unheld store file whose
// data has all left the window. Temporary files a crashed save left behind
// are swept the same way.
func sweepOne(dir string, e os.DirEntry, now time.Time, window time.Duration, held map[string]bool) error {
	name := e.Name()
	ours := strings.HasSuffix(name, fileExt) || strings.HasPrefix(name, tmpPrefix)
	if !ours || !e.Type().IsRegular() {
		return nil
	}
	path := filepath.Join(dir, name)
	if held[path] {
		return nil
	}
	info, err := e.Info()
	if err != nil || !info.ModTime().Before(now.UTC().Add(-window)) {
		return err
	}
	return os.Remove(path)
}

// stageRank keeps the documented stages first and in a fixed order; an
// unknown name ranks after them, sorted by name.
func stageRank(name string) int {
	for i, s := range stageOrder {
		if name == s {
			return i
		}
	}
	return stageOrderLen
}

func ptr(v float64) *float64 { return &v }

// stagePercentiles rounds the p50 and p90 of the sample minutes, for the stage
// durations and the checks wait/run split alike.
func stagePercentiles(xs []float64) (p50, p90 *float64) {
	return ptr(stats.Round(stats.Percentile(xs, 0.5), decimals)), ptr(stats.Round(stats.Percentile(xs, 0.9), decimals))
}
