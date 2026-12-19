package unstick

import (
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// The weekly dry-run report separates what is merge-ready from what the
// governor owns, and labels counts measured and the unlock figure estimate.
func TestWriteMarkdownGolden(t *testing.T) {
	t.Setenv(OwnerAckEnv, "")
	f := newFixtureForge()
	add := f.add
	add(pr(10, "clean"), green())
	add(pr(11, "clean"), with(ok("test", "lint", "PR Type"), Check{Name: "Docker Build", Conclusion: CheckFailure, RunID: 5,
		Output: "toomanyrequests: You have reached your pull rate limit"}))
	add(pr(12, "dirty"), green())
	add(pr(13, "clean"), with(ok("build", "test"), Check{Name: "lint", Conclusion: CheckPending}))

	rep := collect(t, f, Config{Repo: "o/r", Base: "main", Rules: hive(t), Now: func() time.Time { return testutil.Epoch }})
	// Call counts are pinned by TestBudgetAndCache; fix them so the golden
	// only tracks the rendering.
	rep.Budget = Budget{Max: 600, Used: 9}
	var sb strings.Builder
	WriteMarkdown(&sb, rep)
	testutil.Golden(t, "report.golden.md", sb.String())

	for _, tc := range []struct {
		name string
		o    Ownership
		want string
	}{
		{"buzzsaw owns", Ownership{}, "buzzsaw owns the recommended actions"},
		{"governor acknowledged", Ownership{Governor: "hive", Acknowledged: true}, "acknowledged, --apply may run"},
		{"governor report-only", Ownership{Governor: "hive", ReportOnly: true}, "refuses without --ack-owner hive"},
	} {
		if got := ownershipLine(tc.o); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q lacks %q", tc.name, got, tc.want)
		}
	}
	if got := cell("a|b\nc"); got != "a\\|b c" {
		t.Errorf("cell = %q", got)
	}
}
