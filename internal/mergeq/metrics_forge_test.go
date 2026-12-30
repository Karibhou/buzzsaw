package mergeq_test

import (
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// exposition renders one lane's snapshot the way a scrape would, so metric
// tests assert on the exposition text itself.
func exposition(f forge.Forge, c *clock) string {
	q := mergeq.New(f, mergeq.Config{Base: base, Now: c.now})
	var sb strings.Builder
	q.Snapshot().WritePrometheus(&sb, "lane-3")
	return sb.String()
}

type retryingForge struct {
	*fake.Forge
	st forge.RetryStats
}

func (r retryingForge) RetryStats() forge.RetryStats { return r.st }

func TestAdapterRetryCountersAreExposedOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := retryingForge{fake.New(base, c.now, ciDelay), forge.RetryStats{NotFoundRetries: 7, NotFoundExhausted: 2, CleanupErrors: 5}}
	out := exposition(f, c)
	for _, want := range []string{"buzzsaw_queue_forge_not_found_retries_total 7\n", "buzzsaw_queue_forge_not_found_exhausted_total 2\n",
		"buzzsaw_queue_forge_cleanup_errors_total 5\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

type ratedForge struct {
	*fake.Forge
	budget forge.RateBudget
	known  bool
}

// knownBudgetForge reports 4223 calls left, resetting ten minutes from now.
func knownBudgetForge(c *clock) ratedForge {
	return ratedForge{Forge: fake.New(base, c.now, ciDelay), known: true,
		budget: forge.RateBudget{Remaining: 4223, Reset: time.Now().Add(10 * time.Minute)}}
}

func (r ratedForge) RateBudget() (forge.RateBudget, bool) { return r.budget, r.known }

// The budget belongs to the shared token, so its series carry no lane label.
func TestAdapterRateBudgetIsExposedLabelFree(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	f := knownBudgetForge(c)
	out := exposition(f, c)
	if !strings.Contains(out, "buzzsaw_queue_forge_rate_remaining 4223\n") {
		t.Fatalf("missing label-free remaining gauge in\n%s", out)
	}
	re := regexp.MustCompile(`(?m)^buzzsaw_queue_forge_rate_reset_seconds ([0-9.]+)$`)
	m := re.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("missing label-free reset gauge in\n%s", out)
	}
	secs, err := strconv.ParseFloat(m[1], 64)
	if err != nil || secs <= 0 || secs > 600 {
		t.Fatalf("reset gauge = %q (%v), want seconds until the reset, at most 600", m[1], err)
	}
}

// The series are omitted until a response has carried the budget headers, so
// an absent series means "never observed", not "budget spent".
func TestAdapterRateBudgetOmittedUntilKnown(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	cases := []struct {
		name string
		f    forge.Forge
	}{
		{name: "forge reports no budget", f: fake.New(base, c.now, ciDelay)},
		{name: "no response has carried the headers yet", f: ratedForge{Forge: fake.New(base, c.now, ciDelay)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if out := exposition(tc.f, c); strings.Contains(out, "forge_rate_") {
				t.Fatalf("rate series must stay omitted:\n%s", out)
			}
		})
	}
}

// recorderExposition renders a snapshot the way every production wiring does:
// the adapter wrapped in the event recorder before the queue sees it.
func recorderExposition(f forge.Forge, c *clock) string {
	q := mergeq.New(obs.NewRecorder(f, io.Discard, "live"), mergeq.Config{Base: base, Now: c.now})
	var sb strings.Builder
	q.Snapshot().WritePrometheus(&sb, "")
	return sb.String()
}

// Every production wiring wraps the adapter in the event recorder, so the
// optional interfaces must survive the decoration: the probes in Snapshot
// used to stop at the recorder, and none of the adapter's retry or rate
// readings ever reached a scrape.
func TestAdapterReadingsSurviveTheRecorder(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	cases := []struct {
		name   string
		f      forge.Forge
		want   []string
		absent []string
	}{
		{name: "retry counters reach the scrape",
			f: retryingForge{fake.New(base, c.now, ciDelay), forge.RetryStats{NotFoundRetries: 7, NotFoundExhausted: 2, CleanupErrors: 5}},
			want: []string{"buzzsaw_queue_forge_not_found_retries_total 7\n",
				"buzzsaw_queue_forge_not_found_exhausted_total 2\n",
				"buzzsaw_queue_forge_cleanup_errors_total 5\n"}},
		{name: "rate budget reaches the scrape",
			f:    knownBudgetForge(c),
			want: []string{"buzzsaw_queue_forge_rate_remaining 4223\n"}},
		{name: "wrapped budget stays omitted until known",
			f:      ratedForge{Forge: fake.New(base, c.now, ciDelay)},
			absent: []string{"forge_rate_"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := recorderExposition(tc.f, c)
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in\n%s", want, out)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(out, absent) {
					t.Errorf("%q must stay omitted:\n%s", absent, out)
				}
			}
		})
	}
}
