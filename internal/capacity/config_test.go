package capacity

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestFromEnvDefaults(t *testing.T) {
	if got, want := FromEnv(), Default(); got != want {
		t.Fatalf("FromEnv() with empty environment = %+v, want %+v", got, want)
	}
}

func TestFromEnvOverrides(t *testing.T) {
	t.Setenv(EnvDisabled, "yes")
	t.Setenv(EnvFileIssues, "on")
	t.Setenv(EnvIssueRepo, " org/repo ")
	t.Setenv(EnvAssignee, "someone")
	t.Setenv(EnvWaitThreshold, "7m")
	t.Setenv(EnvSustainFor, "20m")
	t.Setenv(EnvRecoverBelow, "90s")
	t.Setenv(EnvRecoverFor, "45m")
	t.Setenv(EnvCriticalWait, "30m")
	t.Setenv(EnvRecentWindow, "1h")
	t.Setenv(EnvCommentEvery, "2h")
	t.Setenv(EnvQueuedThreshold, "50")
	t.Setenv(EnvCriticalQueued, "200")
	t.Setenv(EnvMinSamples, "9")
	t.Setenv(EnvJobBudget, "12")

	c := FromEnv()
	want := Default()
	want.Disabled = true
	want.FileIssues = true
	want.IssueRepo = "org/repo"
	want.Assignee = "someone"
	want.WaitThreshold = 7 * time.Minute
	want.SustainFor = 20 * time.Minute
	want.RecoverBelow = 90 * time.Second
	want.RecoverFor = 45 * time.Minute
	want.CriticalWait = 30 * time.Minute
	want.RecentWindow = time.Hour
	want.CommentEvery = 2 * time.Hour
	want.QueuedThreshold = 50
	want.CriticalQueued = 200
	want.MinSamples = 9
	want.JobBudget = 12
	if c != want {
		t.Fatalf("FromEnv() = %+v, want %+v", c, want)
	}
}

func TestFromEnvKeepsDefaultOnBadValues(t *testing.T) {
	cases := []struct{ name, value string }{
		{"garbage", "not-a-number"},
		{"zero", "0"},
		{"negative", "-5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvWaitThreshold, tc.value)
			t.Setenv(EnvQueuedThreshold, tc.value)
			t.Setenv(EnvFileIssues, tc.value)
			c := FromEnv()
			if c.WaitThreshold != DefaultWaitThreshold {
				t.Errorf("WaitThreshold = %v, want default %v", c.WaitThreshold, DefaultWaitThreshold)
			}
			if c.QueuedThreshold != DefaultQueuedThreshold {
				t.Errorf("QueuedThreshold = %d, want default %d", c.QueuedThreshold, DefaultQueuedThreshold)
			}
			if c.FileIssues != DefaultFileIssues {
				t.Errorf("FileIssues = %v, want default %v", c.FileIssues, DefaultFileIssues)
			}
		})
	}
}

func TestStatePath(t *testing.T) {
	got := StatePath("/cache", "hivecommons/hive")
	want := filepath.Join("/cache", "capacity", "hivecommons__hive.json")
	if got != want {
		t.Fatalf("StatePath = %q, want %q", got, want)
	}
	got = StatePath("/cache", "ghe.example.com:8080/org/repo")
	want = filepath.Join("/cache", "capacity", "ghe.example.com_8080__org__repo.json")
	if got != want {
		t.Fatalf("StatePath with host:port = %q, want %q", got, want)
	}
}

// TestFromEnvWarnsOnRejectedValues pins that every rejected capacity value
// is warned about through envknob, once, naming the variable, the value and
// the default kept, while accepted and unset knobs stay silent.
func TestFromEnvWarnsOnRejectedValues(t *testing.T) {
	log, restore := testutil.CaptureLog()
	defer restore()
	t.Setenv(EnvWaitThreshold, "5 min")
	t.Setenv(EnvMinSamples, "five")
	t.Setenv(EnvDisabled, "flase")
	t.Setenv(EnvJobBudget, "0")
	t.Setenv(EnvFileIssues, "on")
	t.Setenv(EnvSustainFor, "20m")
	t.Setenv(EnvIssueRepo, "   ")
	c := FromEnv()
	want := Default()
	want.FileIssues, want.SustainFor = true, 20*time.Minute
	if c != want {
		t.Fatalf("FromEnv() = %+v, want %+v", c, want)
	}
	testutil.WantWarns(t, log, 4,
		EnvWaitThreshold, "5 min", "keeping default "+DefaultWaitThreshold.String(),
		EnvMinSamples, "five", "keeping default "+strconv.Itoa(DefaultMinSamples),
		EnvDisabled, "flase", "keeping default false",
		EnvJobBudget, "keeping default "+strconv.Itoa(DefaultJobBudget))
	FromEnv()
	testutil.WantWarns(t, log, 4)
}
