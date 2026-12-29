package panel

import (
	"fmt"
	"io"

	"github.com/hivecommons/buzzsaw/internal/reviewtime"
)

// MetricsWriter writes one Prometheus text exposition for one or more panels.
// The text format allows exactly one HELP and one TYPE line per metric
// family, so a multi-panel exposition must share header state: the writer
// emits each family's header with the first sample of that family, whichever
// panel it comes from, and never again.
type MetricsWriter struct {
	w    io.Writer
	seen map[string]bool
}

// NewMetricsWriter returns a MetricsWriter writing to w.
func NewMetricsWriter(w io.Writer) *MetricsWriter {
	return &MetricsWriter{w: w, seen: map[string]bool{}}
}

// WritePanel appends p's samples to the exposition.
func (m *MetricsWriter) WritePanel(p Panel) {
	p.writeMetrics(m)
}

// gauge writes one sample, with the family header on the family's first
// sample. labels, when not empty, starts with a comma.
func (m *MetricsWriter) gauge(repo, name, help, labels string, v float64) {
	if !m.seen[name] {
		m.seen[name] = true
		fmt.Fprintf(m.w, "# HELP buzzsaw_%s %s\n# TYPE buzzsaw_%s gauge\n", name, help, name)
	}
	fmt.Fprintf(m.w, "buzzsaw_%s{repo=%q%s} %g\n", name, repo, labels, v)
}

// WriteMetrics writes the panel as Prometheus text. Review series appear only
// when review time is known; nothing is written as 0 for unknown data. The
// pace gauges appear only when the panel carries a pace line (Build always
// sets one), so a rule can compare the rate against the site's own target
// with no hardcoded constant. The capacity state gauge appears when the
// detector is enabled and reports unknown as a real value, not as missing
// data. To write more than one panel into a single exposition use
// NewMetricsWriter, which shares the family headers; one WriteMetrics call
// per panel duplicates them and produces an exposition the Prometheus
// parser rejects.
func (p Panel) WriteMetrics(w io.Writer) {
	p.writeMetrics(NewMetricsWriter(w))
}

func (p Panel) writeMetrics(m *MetricsWriter) {
	gauge := func(name, help, labels string, v float64) { m.gauge(p.Repo, name, help, labels, v) }
	gauge("panel_merges_per_hr", "Merged PRs per hour in the window.", "", p.MergesPerHr)
	if p.Pace.AvgPerHr > 0 {
		gauge("panel_pace_avg_per_hr", "Pace line, average merges per hour for the site profile (the pace object's avg_per_hr).", "", p.Pace.AvgPerHr)
		gauge("panel_pace_peak_per_hr", "Pace line, peak merges per hour for the site profile (the pace object's peak_per_hr).", "", p.Pace.PeakPerHr)
	}
	if p.QueueSeconds != nil {
		gauge("panel_runner_queue_seconds", "Runner queue wait (job created to started), p50 and p90.", `,quantile="0.5"`, p.QueueSeconds.P50)
		gauge("panel_runner_queue_seconds", "Runner queue wait (job created to started), p50 and p90.", `,quantile="0.9"`, p.QueueSeconds.P90)
	}
	if c := p.Capacity; c != nil {
		gauge("capacity_state", "Runner capacity detector state (0 ok, 1 watching, 2 shortfall, 3 unknown).", "", capacityStateValue(c.State))
	}
	r := p.ReviewTime
	if r == nil {
		return
	}
	for _, d := range []struct {
		name string
		d    reviewtime.Dist
	}{{"review_wait_minutes", r.WaitMinutes}, {"review_throttled_minutes", r.ThrottledMinutes}, {"in_review_minutes", r.InReviewMinutes}} {
		if d.d.N == 0 {
			continue
		}
		gauge(d.name, "Reviewer time per head in minutes ("+r.Label+").", `,quantile="0.5"`, d.d.P50)
		gauge(d.name, "Reviewer time per head in minutes ("+r.Label+").", `,quantile="0.9"`, d.d.P90)
	}
	if r.ThrottledShare != nil {
		gauge("review_throttled_share", "Throttled share of review wait (0 to 1).", "", *r.ThrottledShare)
	}
}
