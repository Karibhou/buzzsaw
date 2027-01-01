package unstick

import (
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestResolveIntervalPrefersArgumentThenEnvThenDefault(t *testing.T) {
	t.Setenv(IntervalEnv, "")
	if got := ResolveInterval(time.Minute); got != time.Minute {
		t.Fatalf("explicit interval = %v, want 1m", got)
	}
	if got := ResolveInterval(0); got != DefaultInterval() {
		t.Fatalf("no interval and no env = %v, want default %v", got, DefaultInterval())
	}
	t.Setenv(IntervalEnv, "30s")
	if got := ResolveInterval(0); got != 30*time.Second {
		t.Fatalf("env interval = %v, want 30s", got)
	}
	if got := ResolveInterval(2 * time.Minute); got != 2*time.Minute {
		t.Fatalf("explicit interval must beat env, got %v", got)
	}
	t.Setenv(IntervalEnv, "bogus")
	if got := ResolveInterval(-time.Second); got != DefaultInterval() {
		t.Fatalf("invalid env and negative argument = %v, want default %v", got, DefaultInterval())
	}
}

func TestTTLReadsEnvOrDefault(t *testing.T) {
	t.Setenv(TTLEnv, "")
	if got := TTL(); got != defaultTTL {
		t.Fatalf("TTL() = %v, want %v", got, defaultTTL)
	}
	t.Setenv(TTLEnv, "10s")
	if got := TTL(); got != 10*time.Second {
		t.Fatalf("TTL() = %v, want 10s", got)
	}
}

func TestConfigFillReadsEnvKnobsAndWarnsOnce(t *testing.T) {
	log, restore := testutil.CaptureLog()
	defer restore()

	t.Setenv(BatchEnv, "1.0")
	t.Setenv(BudgetEnv, "0")
	t.Setenv(IntervalEnv, "2 hr")
	t.Setenv(OwnerAckEnv, "  hive  ")

	for range 2 {
		var cfg Config
		cfg.fill()
		if cfg.MaxPerInterval != defaultBatch {
			t.Fatalf("MaxPerInterval = %d, want %d", cfg.MaxPerInterval, defaultBatch)
		}
		if cfg.Budget != defaultBudget {
			t.Fatalf("Budget = %d, want %d", cfg.Budget, defaultBudget)
		}
		if cfg.Interval != defaultInterval {
			t.Fatalf("Interval = %v, want %v", cfg.Interval, defaultInterval)
		}
		if cfg.OwnerAck != "hive" {
			t.Fatalf("OwnerAck = %q, want %q", cfg.OwnerAck, "hive")
		}
	}

	testutil.WantWarns(t, log, 3, "ignoring invalid", "keeping default")
}
