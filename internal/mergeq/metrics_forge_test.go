package mergeq_test

import (
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

type retryingForge struct {
	*fake.Forge
	st forge.RetryStats
}

func (r retryingForge) RetryStats() forge.RetryStats { return r.st }

func TestAdapterRetryCountersAreExposedOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := retryingForge{fake.New(base, c.now, ciDelay), forge.RetryStats{NotFoundRetries: 7, NotFoundExhausted: 2}}
	q := mergeq.New(f, mergeq.Config{Base: base, Now: c.now})
	var sb strings.Builder
	q.Snapshot().WritePrometheus(&sb, "lane-3")
	out := sb.String()
	for _, want := range []string{"buzzsaw_queue_forge_not_found_retries_total 7\n", "buzzsaw_queue_forge_not_found_exhausted_total 2\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}
