package panel

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

func TestWithScoreboard(t *testing.T) {
	until := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	p := Panel{Since: until.Add(-24 * time.Hour), Until: until, HeadsPerMergedPR: 2.5}
	mk := func(n int, ago, open time.Duration) ci.MergedPR {
		return ci.MergedPR{Number: n, MergedAt: until.Add(-ago), CreatedAt: until.Add(-ago - open)}
	}
	prs := []ci.MergedPR{mk(1, 10*time.Minute, time.Hour), mk(2, 20*time.Minute, 2*time.Hour), mk(3, 3*time.Hour, time.Hour), mk(4, 20*time.Hour, time.Hour)}
	p.WithScoreboard(prs, map[int]bool{1: true, 2: true, 9: true}, "src")
	sb := p.Scoreboard
	if p.MergedPRs != 4 || sb.MergesPerHr != 0.17 {
		t.Errorf("merged %d rate %v", p.MergedPRs, sb.MergesPerHr)
	}
	if sb.Last1hPerHr != 2 || sb.Last6hPerHr != 0.5 {
		t.Errorf("recent %v %v", sb.Last1hPerHr, sb.Last6hPerHr)
	}
	if sb.PeakHourMerges != 2 {
		t.Errorf("peak hour %d", sb.PeakHourMerges)
	}
	if sb.MergePaths == nil || sb.MergePaths.QueueAdmitted != 2 || sb.MergePaths.Direct != 2 {
		t.Errorf("paths %+v", sb.MergePaths)
	}
	if sb.GapToAvgPerHr != PaceAvgPerHr-sb.MergesPerHr || sb.PctOfAvgPace <= 0 {
		t.Errorf("gap %+v", sb)
	}
	if sb.Rescued.Count != nil || sb.Rescued.Reason == "" {
		t.Errorf("rescued %+v", sb.Rescued)
	}
	p.WithScoreboard(prs, nil, "src")
	if p.Scoreboard.MergePaths != nil {
		t.Error("unknown queue split must be null, not zero")
	}
}
