package app

import (
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ci"
)

func TestParseTime(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    time.Time
		wantErr bool
	}{
		{"rfc3339", "2026-03-04T05:06:07Z", time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), false},
		{"rfc3339 offset", "2026-03-04T05:06:07+02:00", time.Date(2026, 3, 4, 3, 6, 7, 0, time.UTC), false},
		{"date only", "2026-03-04", time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC), false},
		{"empty", "", time.Time{}, true},
		{"garbage", "yesterday", time.Time{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseTime(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if !strings.Contains(err.Error(), tt.in) {
					t.Errorf("error %q does not name the input", err)
				}
				return
			}
			if !got.Equal(tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSourceWindow(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		src       Source
		wantSince time.Time
		wantUntil time.Time
		wantErr   string
	}{
		{"defaults", Source{}, now.Add(-DefaultWindow), now, ""},
		{"since only", Source{Since: "2026-06-01"}, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), now, ""},
		{"until only shifts default since", Source{Until: "2026-06-05"},
			time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC).Add(-DefaultWindow), time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC), ""},
		{"both", Source{Since: "2026-06-01", Until: "2026-06-02"},
			time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC), ""},
		{"bad until", Source{Until: "nope"}, time.Time{}, time.Time{}, "invalid time"},
		{"bad since", Source{Since: "nope"}, time.Time{}, time.Time{}, "invalid time"},
		{"since equals until", Source{Since: "2026-06-01", Until: "2026-06-01"}, time.Time{}, time.Time{}, "must be before"},
		{"since after until", Source{Since: "2026-06-03", Until: "2026-06-01"}, time.Time{}, time.Time{}, "must be before"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			since, until, err := tt.src.Window(now)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !since.Equal(tt.wantSince) || !until.Equal(tt.wantUntil) {
				t.Errorf("got [%v, %v], want [%v, %v]", since, until, tt.wantSince, tt.wantUntil)
			}
		})
	}
}

func TestEnvInt(t *testing.T) {
	const name = "BUZZSAW_TEST_ENV_INT"
	tests := []struct {
		name string
		val  string
		set  bool
		want int
	}{
		{"unset", "", false, 7},
		{"empty", "", true, 7},
		{"valid", "42", true, 42},
		{"zero is allowed", "0", true, 0},
		{"negative falls back", "-3", true, 7},
		{"not a number", "abc", true, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(name, tt.val)
			}
			if got := envInt(name, 7); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestSameSHA(t *testing.T) {
	const full = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", full, full, true},
		{"abbreviated matches full", full[:7], full, true},
		{"full matches abbreviated", full, full[:12], true},
		{"too short is never a match", full[:6], full, false},
		{"both too short", "abc", "abc", false},
		{"different", full, "fedcba9876543210", false},
		{"empty", "", full, false},
	}
	for _, tt := range tests {
		if got := sameSHA(tt.a, tt.b); got != tt.want {
			t.Errorf("%s: sameSHA(%q, %q) = %v, want %v", tt.name, tt.a, tt.b, got, tt.want)
		}
	}
}

func TestIsGreen(t *testing.T) {
	for c, want := range map[string]bool{
		ci.ConclusionSuccess: true,
		"neutral":            true,
		ci.ConclusionSkipped: true,
		"failure":            false,
		"cancelled":          false,
		"":                   false,
	} {
		if got := isGreen(c); got != want {
			t.Errorf("isGreen(%q) = %v, want %v", c, got, want)
		}
	}
}

func TestExcluded(t *testing.T) {
	tests := []struct {
		name string
		env  string
		set  bool
		in   string
		want bool
	}{
		{"default matches review", "", false, "Hive Review", true},
		{"default ignores build", "", false, "build-test-lint", false},
		{"empty env uses default", "", true, "code-REVIEW", true},
		{"custom list", "lint, codecov", true, "Codecov Upload", true},
		{"custom list replaces default", "lint", true, "Hive Review", false},
		{"blank entries never match everything", " , ,", true, "anything", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(ReviewExcludeEnv, tt.env)
			}
			if got := excluded(tt.in); got != tt.want {
				t.Errorf("excluded(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestPRHeads(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	runs := []ci.Run{
		{HeadSHA: "bbbbbbb", CreatedAt: t0.Add(2 * time.Hour), PRs: []ci.PRRef{{Number: 5}}},
		{HeadSHA: "aaaaaaa", CreatedAt: t0.Add(30 * time.Minute), PRs: []ci.PRRef{{Number: 5}}},
		// a later run of the same head must not move its push time
		{HeadSHA: "aaaaaaa", CreatedAt: t0.Add(time.Hour), PRs: []ci.PRRef{{Number: 5}}},
		// an earlier rerun of a head moves its push time back
		{HeadSHA: "bbbbbbb", CreatedAt: t0.Add(time.Hour + time.Minute), PRs: []ci.PRRef{{Number: 5}}},
		// other PRs and PR-less runs are ignored
		{HeadSHA: "ccccccc", CreatedAt: t0, PRs: []ci.PRRef{{Number: 9}}},
		{HeadSHA: "ddddddd", CreatedAt: t0},
	}
	got := prHeads(runs, 5)
	if len(got) != 2 {
		t.Fatalf("got %d heads, want 2: %+v", len(got), got)
	}
	if got[0].SHA != "aaaaaaa" || !got[0].PushedAt.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("first head = %+v", got[0])
	}
	if got[1].SHA != "bbbbbbb" || !got[1].PushedAt.Equal(t0.Add(time.Hour+time.Minute)) {
		t.Errorf("second head = %+v", got[1])
	}
	if n := len(prHeads(runs, 404)); n != 0 {
		t.Errorf("unknown PR returned %d heads", n)
	}
}
