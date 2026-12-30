// Package history keeps a bounded hourly time series of the panel stats so a
// dashboard can draw sparklines. It persists to one JSON file (written
// atomically next to the other Buzzsaw cache files), so it survives restarts
// when the cache directory does.
package history

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/oplog"
)

const (
	// RetentionEnv sets how long history is kept, as a Go duration.
	RetentionEnv     = "BUZZSAW_HISTORY_RETENTION"
	DefaultRetention = 7 * 24 * time.Hour
	// MaxBucketsEnv caps the number of hourly buckets whatever the retention.
	MaxBucketsEnv     = "BUZZSAW_HISTORY_MAX_BUCKETS"
	DefaultMaxBuckets = 24 * 30
	// BucketSeconds is the bucket width.
	BucketSeconds = 3600
	bucket        = time.Hour
	// maxThrottleSamples caps the stored pool throttle samples.
	maxThrottleSamples = 20000
	// MaxSampleGap bounds how long one throttle sample is assumed to hold.
	MaxSampleGap = 30 * time.Minute
	fileVersion  = 1
	filePerm     = 0o644
	dirPerm      = 0o755
	storeExt     = ".json"
	tmpPrefix    = ".history-"
)

// Stat keys, in panel order.
const (
	MergesPerHr   = "merges_per_hr"
	MinutesPerPR  = "minutes_per_merged_pr"
	HeadsPerPR    = "heads_per_merged_pr"
	QueueP50      = "queue_seconds_p50"
	QueueP90      = "queue_seconds_p90"
	QueuedChecks  = "queued_checks"
	ReviewWaitP50 = "review_wait_minutes_p50"
	InReviewP50   = "in_review_minutes_p50"
	ThrottledPct  = "throttled_share"
)

// Meta describes one stat: its unit and which direction is an improvement.
type Meta struct {
	Key    string
	Unit   string
	Better string // "up" or "down"
}

// Stats lists every tracked stat.
var Stats = []Meta{
	{MergesPerHr, "per_hr", "up"},
	{MinutesPerPR, "min", "down"},
	{HeadsPerPR, "heads", "down"},
	{QueueP50, "s", "down"},
	{QueueP90, "s", "down"},
	{QueuedChecks, "checks", "down"},
	{ReviewWaitP50, "min", "down"},
	{InReviewP50, "min", "down"},
	{ThrottledPct, "ratio", "down"},
}

// Series is one stat over the bucket grid. Values has the same length as
// Timestamps; a missing bucket is null, never zero.
type Series struct {
	Unit       string      `json:"unit"`
	Better     string      `json:"better"`
	Timestamps []time.Time `json:"timestamps"`
	Values     []*float64  `json:"values"`
}

// View is the panel `history` document.
type View struct {
	BucketSeconds   int               `json:"bucket_seconds"`
	RetentionHours  float64           `json:"retention_hours"`
	BackfilledUntil *time.Time        `json:"backfilled_until,omitempty"`
	Stats           map[string]Series `json:"stats"`
}

type point struct {
	T          time.Time          `json:"t"`
	V          map[string]float64 `json:"v"`
	Backfilled bool               `json:"backfilled,omitempty"`
}

type sample struct {
	T  time.Time `json:"t"`
	On bool      `json:"on"`
}

type file struct {
	Version         int        `json:"version"`
	Buckets         []point    `json:"buckets"`
	Throttle        []sample   `json:"throttle"`
	BackfilledUntil *time.Time `json:"backfilled_until,omitempty"`
}

// Store is a bounded, persisted series. A Store with an empty path keeps
// history in memory only.
type Store struct {
	mu         sync.Mutex
	path       string
	retention  time.Duration
	maxBuckets int
	f          file
}

// RetentionFromEnv reads BUZZSAW_HISTORY_RETENTION, defaulting to 7 days. A
// value below one bucket cannot hold any data and keeps the default.
func RetentionFromEnv() time.Duration {
	return envknob.DurationAtLeast(RetentionEnv, DefaultRetention, bucket)
}

// MaxBucketsFromEnv reads BUZZSAW_HISTORY_MAX_BUCKETS, defaulting to 720.
func MaxBucketsFromEnv() int {
	return envknob.PositiveInt(MaxBucketsEnv, DefaultMaxBuckets)
}

// discardLogf reports store files Open had to discard, so silent data loss
// stays visible; tests may redirect it.
var discardLogf = oplog.Errorf

// Open loads the store at path (empty path: memory only). An unreadable file
// starts an empty series rather than failing the panel, and discarding a file
// that held data is logged once (Open runs once per store per process), so a
// corrupt file after a crash cannot delete the retained trend with no signal.
func Open(path string, retention time.Duration, maxBuckets int) *Store {
	s := &Store{path: path, retention: retention, maxBuckets: maxBuckets, f: file{Version: fileVersion}}
	if path == "" {
		return s
	}
	b, err := os.ReadFile(path)
	var f file
	switch {
	case errors.Is(err, os.ErrNotExist):
		// A missing file is a fresh deploy, not data loss.
	case err != nil:
		discardLogf("history: store %s cannot be read (%v); starting empty, the retained trend is lost", path, err)
	case json.Unmarshal(b, &f) != nil:
		if len(b) > 0 {
			discardLogf("history: store %s is corrupt (%d bytes); starting empty, the retained trend is lost", path, len(b))
		}
	case f.Version != fileVersion:
		if len(f.Buckets) > 0 || len(f.Throttle) > 0 {
			discardLogf("history: store %s has version %d, want %d; starting empty, the retained trend is lost", path, f.Version, fileVersion)
		}
	default:
		s.f = f
	}
	return s
}

// Empty reports that no bucket has been recorded or backfilled yet.
func (s *Store) Empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.f.Buckets) == 0
}

// Record stores the current stat values in the hourly bucket of now. Stats
// missing from values stay missing (null), they are not written as zero.
func (s *Store) Record(now time.Time, values map[string]float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := now.UTC().Truncate(bucket)
	i := s.index(t)
	if i < 0 {
		s.f.Buckets = append(s.f.Buckets, point{T: t, V: map[string]float64{}})
		i = len(s.f.Buckets) - 1
	}
	p := &s.f.Buckets[i]
	p.Backfilled = false
	for k, v := range values {
		p.V[k] = v
	}
	s.trim(now)
	return s.save()
}

// Backfill fills buckets that have no data yet; it never overwrites a recorded
// bucket. until marks the end of the backfilled span.
func (s *Store) Backfill(now time.Time, buckets map[time.Time]map[string]float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last time.Time
	for t, v := range buckets {
		t = t.UTC().Truncate(bucket)
		if len(v) == 0 || s.index(t) >= 0 {
			continue
		}
		s.f.Buckets = append(s.f.Buckets, point{T: t, V: v, Backfilled: true})
		if t.After(last) {
			last = t
		}
	}
	if !last.IsZero() {
		s.f.BackfilledUntil = &last
	}
	s.trim(now)
	return s.save()
}

// AddThrottleSample records whether the reviewer pool was throttled at now.
func (s *Store) AddThrottleSample(now time.Time, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.Throttle = append(s.f.Throttle, sample{T: now.UTC(), On: on})
	s.trim(now)
	return s.save()
}

// ThrottleSpans returns the throttled spans inside [from, to] reconstructed
// from samples (each holds until the next sample, at most MaxSampleGap).
// known is false when sampling had not started by from, so the split is
// unknown rather than zero.
func (s *Store) ThrottleSpans(from, to time.Time) (spans [][2]time.Time, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.f.Throttle
	if len(ss) == 0 || ss[0].T.After(from) {
		return nil, false
	}
	for i, x := range ss {
		if !x.On {
			continue
		}
		end := x.T.Add(MaxSampleGap)
		if i+1 < len(ss) && ss[i+1].T.Before(end) {
			end = ss[i+1].T
		}
		if x.T.Before(to) && end.After(from) {
			spans = append(spans, [2]time.Time{x.T, end})
		}
	}
	return spans, true
}

func (s *Store) index(t time.Time) int {
	for i, p := range s.f.Buckets {
		if p.T.Equal(t) {
			return i
		}
	}
	return -1
}

// trim drops data past retention and enforces the bucket cap, newest kept.
func (s *Store) trim(now time.Time) {
	cut := now.UTC().Add(-s.retention)
	b := s.f.Buckets[:0]
	for _, p := range s.f.Buckets {
		if !p.T.Before(cut.Truncate(bucket)) {
			b = append(b, p)
		}
	}
	sort.Slice(b, func(i, j int) bool { return b[i].T.Before(b[j].T) })
	if len(b) > s.maxBuckets {
		b = b[len(b)-s.maxBuckets:]
	}
	s.f.Buckets = b
	th := s.f.Throttle[:0]
	for _, x := range s.f.Throttle {
		if !x.T.Before(cut) {
			th = append(th, x)
		}
	}
	if len(th) > maxThrottleSamples {
		th = th[len(th)-maxThrottleSamples:]
	}
	s.f.Throttle = th
}

func (s *Store) save() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), dirPerm); err != nil {
		return err
	}
	b, err := json.Marshal(s.f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), tmpPrefix+"*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), filePerm); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// Sweep removes the store files in dir (and temporary files a crashed save
// left behind) that were last written before the retention window. A store
// never holds a point newer than its last write, so everything in such a file
// has already expired and no retained trend is lost. Paths in held belong to
// open stores and are kept. A missing dir is not an error.
func Sweep(dir string, now time.Time, retention time.Duration, held map[string]bool) error {
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The same bucket-aligned cut trim uses.
	cut := now.UTC().Add(-retention).Truncate(bucket)
	var errs []error
	for _, e := range ents {
		path := filepath.Join(dir, e.Name())
		ours := filepath.Ext(path) == storeExt || strings.HasPrefix(e.Name(), tmpPrefix)
		if !ours || !e.Type().IsRegular() || held[path] {
			continue
		}
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cut) {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// View renders the series on the hourly grid ending at the bucket of now.
// Buckets without data are null.
func (s *Store) View(now time.Time) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := now.UTC().Truncate(bucket)
	n := min(int(s.retention/bucket), s.maxBuckets)
	v := View{BucketSeconds: BucketSeconds, RetentionHours: s.retention.Hours(), BackfilledUntil: s.f.BackfilledUntil, Stats: map[string]Series{}}
	byT := map[time.Time]point{}
	for _, p := range s.f.Buckets {
		byT[p.T] = p
	}
	for _, m := range Stats {
		sr := Series{Unit: m.Unit, Better: m.Better, Timestamps: []time.Time{}, Values: []*float64{}}
		for i := n - 1; i >= 0; i-- {
			t := end.Add(-time.Duration(i) * bucket)
			sr.Timestamps = append(sr.Timestamps, t)
			if x, ok := byT[t].V[m.Key]; ok {
				x := x
				sr.Values = append(sr.Values, &x)
			} else {
				sr.Values = append(sr.Values, nil)
			}
		}
		v.Stats[m.Key] = sr
	}
	return v
}
