package capacity

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestEnvBool(t *testing.T) {
	cases := []struct {
		value string
		def   bool
		want  bool
	}{
		{"true", false, true},
		{"1", false, true},
		{"YES", false, true},
		{" On ", false, true},
		{"false", true, false},
		{"0", true, false},
		{"no", true, false},
		{"OFF", true, false},
		{"", true, true},
		{"", false, false},
		{"maybe", true, true},
		{"maybe", false, false},
	}
	for _, tc := range cases {
		t.Setenv("BUZZSAW_TEST_BOOL", tc.value)
		if got := envBool("BUZZSAW_TEST_BOOL", tc.def); got != tc.want {
			t.Errorf("envBool(%q, %v) = %v, want %v", tc.value, tc.def, got, tc.want)
		}
	}
}

func TestEnvStrTrimsAndFallsBack(t *testing.T) {
	t.Setenv("BUZZSAW_TEST_STR", "   ")
	if got := envStr("BUZZSAW_TEST_STR", "def"); got != "def" {
		t.Errorf("blank value = %q, want default", got)
	}
	t.Setenv("BUZZSAW_TEST_STR", "  val  ")
	if got := envStr("BUZZSAW_TEST_STR", "def"); got != "val" {
		t.Errorf("padded value = %q, want %q", got, "val")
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

func TestRejectedEnv(t *testing.T) {
	if got := RejectedEnv(); len(got) != 0 {
		t.Fatalf("RejectedEnv() with empty environment = %v, want none", got)
	}
	t.Setenv(EnvWaitThreshold, "5 min")
	t.Setenv(EnvMinSamples, "five")
	t.Setenv(EnvDisabled, "flase")
	t.Setenv(EnvJobBudget, "0")
	t.Setenv(EnvFileIssues, "on")
	t.Setenv(EnvSustainFor, "20m")
	got := RejectedEnv()
	if len(got) != 4 {
		t.Fatalf("RejectedEnv() = %v, want 4 lines", got)
	}
	for _, want := range []string{EnvWaitThreshold + `="5 min"`, EnvMinSamples + `="five"`, EnvDisabled + `="flase"`, EnvJobBudget + `="0"`} {
		found := false
		for _, l := range got {
			if strings.Contains(l, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no line mentions %s in %v", want, got)
		}
	}
}
