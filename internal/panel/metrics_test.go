package panel

import (
	"bytes"
	"strings"
	"testing"
)

// writeMetricsPanels returns two panels with review time so most families
// carry samples, the shape /metrics serves once two repos are cached.
func writeMetricsPanels() []Panel {
	return []Panel{
		{Repo: "org/one", MergesPerHr: 1, QueueSeconds: &Dist{P50: 2, P90: 4}, ReviewTime: ptrSummary(summary(5, 1, 8, f(0.1)))},
		{Repo: "org/two", MergesPerHr: 2, ReviewTime: ptrSummary(summary(6, 2, 9, f(0.2)))},
	}
}

func TestMetricsWriterOneHeaderPerFamily(t *testing.T) {
	var b bytes.Buffer
	mw := NewMetricsWriter(&b)
	for _, p := range writeMetricsPanels() {
		mw.WritePanel(p)
	}
	out := b.String()
	families := []string{"panel_merges_per_hr", "panel_runner_queue_seconds", "review_wait_minutes", "review_throttled_minutes", "in_review_minutes", "review_throttled_share"}
	for _, family := range families {
		if strings.Count(out, "# HELP buzzsaw_"+family+" ") != 1 || strings.Count(out, "# TYPE buzzsaw_"+family+" ") != 1 {
			t.Errorf("family %s header not written exactly once:\n%s", family, out)
		}
	}
	for _, want := range []string{
		`buzzsaw_panel_merges_per_hr{repo="org/one"} 1`,
		`buzzsaw_panel_merges_per_hr{repo="org/two"} 2`,
		`buzzsaw_panel_runner_queue_seconds{repo="org/one",quantile="0.5"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

// TestMetricsWriterMatchesPerPanelWriteMetrics pins the exposition of a
// single panel: sharing the writer must not change what one panel writes.
func TestMetricsWriterMatchesPerPanelWriteMetrics(t *testing.T) {
	for _, p := range writeMetricsPanels() {
		var single, shared bytes.Buffer
		p.WriteMetrics(&single)
		NewMetricsWriter(&shared).WritePanel(p)
		if single.String() != shared.String() {
			t.Errorf("shared writer changed the exposition of %s:\n%s\n%s", p.Repo, single.String(), shared.String())
		}
	}
}
