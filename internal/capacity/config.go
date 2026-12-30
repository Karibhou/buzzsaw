// Package capacity measures runner queue wait, detects a runner capacity
// shortfall and reports it to hive as one deduplicated issue. Buzzsaw only
// observes and files; it never remediates and holds no cloud credentials.
package capacity

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Defaults for every tunable.
const (
	DefaultWaitThreshold   = 5 * time.Minute
	DefaultSustainFor      = 15 * time.Minute
	DefaultRecoverBelow    = 2 * time.Minute
	DefaultRecoverFor      = 30 * time.Minute
	DefaultCriticalWait    = 15 * time.Minute
	DefaultRecentWindow    = 30 * time.Minute
	DefaultCommentEvery    = time.Hour
	DefaultQueuedThreshold = 100
	DefaultCriticalQueued  = 400
	DefaultMinSamples      = 5
	DefaultJobBudget       = 60
	DefaultIssueRepo       = "hivecommons/hive"
	DefaultAssignee        = "clubanderson"
	DefaultLabel           = "bug"
	// DefaultMaxBodyChars stays well under GitHub's 65536 character limit.
	DefaultMaxBodyChars = 60000
	// DefaultFileIssues is false: dry run unless filing is enabled.
	DefaultFileIssues = false

	stateSubdir = "capacity"
)

// Environment variable names.
const (
	EnvFileIssues      = "BUZZSAW_CAPACITY_FILE_ISSUES"
	EnvDisabled        = "BUZZSAW_CAPACITY_DISABLED"
	EnvIssueRepo       = "BUZZSAW_CAPACITY_ISSUE_REPO"
	EnvToken           = "BUZZSAW_CAPACITY_TOKEN"
	EnvAssignee        = "BUZZSAW_CAPACITY_ASSIGNEE"
	EnvWaitThreshold   = "BUZZSAW_CAPACITY_WAIT_P90"
	EnvSustainFor      = "BUZZSAW_CAPACITY_SUSTAIN"
	EnvRecoverBelow    = "BUZZSAW_CAPACITY_RECOVER_P90"
	EnvRecoverFor      = "BUZZSAW_CAPACITY_RECOVER_FOR"
	EnvCriticalWait    = "BUZZSAW_CAPACITY_CRITICAL_P90"
	EnvRecentWindow    = "BUZZSAW_CAPACITY_RECENT_WINDOW"
	EnvCommentEvery    = "BUZZSAW_CAPACITY_COMMENT_EVERY"
	EnvQueuedThreshold = "BUZZSAW_CAPACITY_QUEUED"
	EnvCriticalQueued  = "BUZZSAW_CAPACITY_CRITICAL_QUEUED"
	EnvMinSamples      = "BUZZSAW_CAPACITY_MIN_SAMPLES"
	EnvJobBudget       = "BUZZSAW_CAPACITY_JOB_BUDGET"
)

// Config holds the detector and filer settings.
type Config struct {
	Disabled bool
	// FileIssues enables writes to the issue repo. Off means dry run: the
	// detector runs and the panel reports, but no issue is created or changed.
	FileIssues bool
	IssueRepo  string
	Assignee   string
	Label      string
	// WaitThreshold is the recent queue wait p90 above which a breach is counted.
	WaitThreshold time.Duration
	// SustainFor is how long a breach must hold before it is a shortfall.
	SustainFor time.Duration
	// RecoverBelow and RecoverFor close the shortfall: p90 below RecoverBelow for RecoverFor.
	RecoverBelow time.Duration
	RecoverFor   time.Duration
	// CriticalWait and CriticalQueued raise the severity to critical.
	CriticalWait   time.Duration
	CriticalQueued int
	// RecentWindow is the span of recent starts (plus everything still queued)
	// behind the trigger p90.
	RecentWindow time.Duration
	// QueuedThreshold triggers a breach when this many checks are queued and
	// the running count has not grown since the breach began.
	QueuedThreshold int
	CommentEvery    time.Duration
	MinSamples      int
	JobBudget       int
	MaxBodyChars    int
}

// Default returns the default config (dry run).
func Default() Config {
	return Config{
		FileIssues: DefaultFileIssues, IssueRepo: DefaultIssueRepo, Assignee: DefaultAssignee, Label: DefaultLabel,
		WaitThreshold: DefaultWaitThreshold, SustainFor: DefaultSustainFor,
		RecoverBelow: DefaultRecoverBelow, RecoverFor: DefaultRecoverFor,
		CriticalWait: DefaultCriticalWait, CriticalQueued: DefaultCriticalQueued,
		RecentWindow: DefaultRecentWindow, QueuedThreshold: DefaultQueuedThreshold,
		CommentEvery: DefaultCommentEvery, MinSamples: DefaultMinSamples,
		JobBudget: DefaultJobBudget, MaxBodyChars: DefaultMaxBodyChars,
	}
}

// FromEnv overlays the environment on the defaults. Unparsable values keep the default.
func FromEnv() Config {
	c := Default()
	c.Disabled = envBool(EnvDisabled, false)
	c.FileIssues = envBool(EnvFileIssues, c.FileIssues)
	c.IssueRepo = envStr(EnvIssueRepo, c.IssueRepo)
	c.Assignee = envStr(EnvAssignee, c.Assignee)
	c.WaitThreshold = envDur(EnvWaitThreshold, c.WaitThreshold)
	c.SustainFor = envDur(EnvSustainFor, c.SustainFor)
	c.RecoverBelow = envDur(EnvRecoverBelow, c.RecoverBelow)
	c.RecoverFor = envDur(EnvRecoverFor, c.RecoverFor)
	c.CriticalWait = envDur(EnvCriticalWait, c.CriticalWait)
	c.RecentWindow = envDur(EnvRecentWindow, c.RecentWindow)
	c.CommentEvery = envDur(EnvCommentEvery, c.CommentEvery)
	c.QueuedThreshold = envInt(EnvQueuedThreshold, c.QueuedThreshold)
	c.CriticalQueued = envInt(EnvCriticalQueued, c.CriticalQueued)
	c.MinSamples = envInt(EnvMinSamples, c.MinSamples)
	c.JobBudget = envInt(EnvJobBudget, c.JobBudget)
	return c
}

// StatePath is where the detector state for repo is kept under cacheDir.
func StatePath(cacheDir, repo string) string {
	name := strings.NewReplacer("/", "__", ":", "_").Replace(repo)
	return filepath.Join(cacheDir, stateSubdir, name+".json")
}

func envStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}

// envPositive parses k and keeps the value only when parse succeeds and it is positive.
func envPositive[T int | time.Duration](k string, def T, parse func(string) (T, error)) T {
	if v, err := parse(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	return envPositive(k, def, time.ParseDuration)
}

func envInt(k string, def int) int { return envPositive(k, def, strconv.Atoi) }

// RejectedEnv describes every capacity variable that is set to a value
// FromEnv discards, one line each naming the variable, the rejected value and
// the default that stays in effect. An empty value counts as unset.
func RejectedEnv() []string {
	d := Default()
	var out []string
	bad := func(k, def string) {
		out = append(out, fmt.Sprintf("capacity: ignoring %s=%q (not a valid value); keeping default %s", k, os.Getenv(k), def))
	}
	for _, e := range []struct {
		k   string
		def bool
	}{{EnvDisabled, false}, {EnvFileIssues, d.FileIssues}} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(e.k)))
		switch v {
		case "", "true", "1", "yes", "on", "false", "0", "no", "off":
		default:
			bad(e.k, strconv.FormatBool(e.def))
		}
	}
	for _, e := range []struct {
		k   string
		def time.Duration
	}{
		{EnvWaitThreshold, d.WaitThreshold}, {EnvSustainFor, d.SustainFor},
		{EnvRecoverBelow, d.RecoverBelow}, {EnvRecoverFor, d.RecoverFor},
		{EnvCriticalWait, d.CriticalWait}, {EnvRecentWindow, d.RecentWindow},
		{EnvCommentEvery, d.CommentEvery},
	} {
		if v := os.Getenv(e.k); v != "" {
			if x, err := time.ParseDuration(v); err != nil || x <= 0 {
				bad(e.k, e.def.String())
			}
		}
	}
	for _, e := range []struct {
		k   string
		def int
	}{
		{EnvQueuedThreshold, d.QueuedThreshold}, {EnvCriticalQueued, d.CriticalQueued},
		{EnvMinSamples, d.MinSamples}, {EnvJobBudget, d.JobBudget},
	} {
		if v := os.Getenv(e.k); v != "" {
			if x, err := strconv.Atoi(v); err != nil || x <= 0 {
				bad(e.k, strconv.Itoa(e.def))
			}
		}
	}
	return out
}
