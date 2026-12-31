package obs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Read parses a JSON-lines event log, skipping lines that are not events,
// and returns how many lines it skipped. The event log is the durable record
// of a mutating run: a torn trailing line (a run killed mid-write), a partially
// copied rotated file or rotated files joined by hand all parse as skips, and
// without the count the report built from them understates the run with no
// signal. The skipped count makes the hole visible at read time, the way
// Recorder.EventLogErrors makes it visible at write time.
func Read(r io.Reader) ([]Event, int, error) {
	var out []Event
	skipped := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		var e Event
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &e) == nil && e.Ev != "" {
			out = append(out, e)
			continue
		}
		skipped++
	}
	return out, skipped, sc.Err()
}

// Summary is the measured behaviour of one variant.
type Summary struct {
	Variant      string
	Hours        float64
	Admitted     int
	Merged       int
	Builds       int
	Cancelled    int
	Bisects      int // red builds with more than one member
	RedSingles   int
	Conflicts    int
	Ejected      int
	BaseMoved    int
	CommentLost  int // merge notices that failed to post on a landed PR
	GateErrors   int // review gate read failures that made the queue fail open (one per report window, not per tick)
	TickErrors   int // failed reconcile ticks (one per report window, not per tick)
	AvgBatch     float64
	BatchHist    map[int]int
	MergesPerHr  float64
	BuildsPerMrg float64
	ExtraMinPerM float64
	TTMp50       time.Duration // admit to land
	TTMp90       time.Duration
	LandTimes    map[int]time.Time
	AdmitTimes   map[int]time.Time
}

// Summarize folds events of one variant. ciMinutes is runner minutes of one
// full build; it turns builds per merge into extra CI minutes per merge.
func Summarize(events []Event, variant string, ciMinutes float64) Summary {
	s := Summary{Variant: variant, BatchHist: map[int]int{}, LandTimes: map[int]time.Time{}, AdmitTimes: map[int]time.Time{}}
	var first, last time.Time
	members := 0
	for _, e := range events {
		if e.Variant != variant || e.Ev == EvStats {
			continue
		}
		if first.IsZero() || e.T.Before(first) {
			first = e.T
		}
		if e.T.After(last) {
			last = e.T
		}
		switch e.Ev {
		case EvAdmit:
			s.Admitted++
			s.AdmitTimes[e.PR] = e.T
		case EvBuild:
			s.Builds++
			members += len(e.PRs)
			s.BatchHist[len(e.PRs)]++
		case EvCancel:
			s.Cancelled++
		case EvResult:
			if !e.OK {
				if len(e.PRs) > 1 {
					s.Bisects++
				} else {
					s.RedSingles++
				}
			}
		case EvConflict:
			s.Conflicts++
		case EvEject:
			s.Ejected++
		case EvMoved:
			s.BaseMoved++
		case EvComment:
			if !e.OK {
				s.CommentLost++
			}
		case EvGate:
			if !e.OK {
				s.GateErrors++
			}
		case EvTick:
			if !e.OK {
				s.TickErrors++
			}
		case EvLand:
			for _, p := range e.PRs {
				if _, dup := s.LandTimes[p]; !dup {
					s.LandTimes[p] = e.T
				}
			}
		}
	}
	s.Merged = len(s.LandTimes)
	if s.Builds > 0 {
		s.AvgBatch = float64(members) / float64(s.Builds)
	}
	s.Hours = last.Sub(first).Hours()
	if s.Hours > 0 {
		s.MergesPerHr = float64(s.Merged) / s.Hours
	}
	if s.Merged > 0 {
		s.BuildsPerMrg = float64(s.Builds) / float64(s.Merged)
		s.ExtraMinPerM = s.BuildsPerMrg * ciMinutes
	}
	var ttm []time.Duration
	for p, l := range s.LandTimes {
		if a, ok := s.AdmitTimes[p]; ok && !l.Before(a) {
			ttm = append(ttm, l.Sub(a))
		}
	}
	s.TTMp50, s.TTMp90 = Percentile(ttm, 50), Percentile(ttm, 90)
	return s
}

// Percentile is the nearest-rank percentile; zero for no samples.
// Rule: one-based rank ceil(n*p/100), so p50 of 4 samples is the 2nd value.
func Percentile(d []time.Duration, p int) time.Duration {
	if len(d) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), d...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	i := (len(c)*p + 99) / 100
	if i < 1 {
		i = 1
	}
	return c[i-1]
}

// Variants lists the variant names present, sorted.
func Variants(events []Event) []string {
	set := map[string]bool{}
	for _, e := range events {
		set[e.Variant] = true
	}
	var out []string
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Markdown renders summaries as a table.
func Markdown(sums []Summary) string {
	var b strings.Builder
	b.WriteString("| Variant | Hours | Admitted | Merged | Merges/hr | Builds | Avg batch | Builds/merge | Extra CI min/merge | Bisects | Red singles | Conflicts | Cancelled | Comments lost | Gate fail-open | Tick errors | TTM p50 | TTM p90 |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range sums {
		fmt.Fprintf(&b, "| %s | %.2f | %d | %d | %.1f | %d | %.2f | %.2f | %.1f | %d | %d | %d | %d | %d | %d | %d | %s | %s |\n",
			s.Variant, s.Hours, s.Admitted, s.Merged, s.MergesPerHr, s.Builds, s.AvgBatch, s.BuildsPerMrg,
			s.ExtraMinPerM, s.Bisects, s.RedSingles, s.Conflicts, s.Cancelled, s.CommentLost, s.GateErrors, s.TickErrors,
			s.TTMp50.Round(time.Second), s.TTMp90.Round(time.Second))
	}
	return b.String()
}
