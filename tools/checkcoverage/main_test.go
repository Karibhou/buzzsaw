package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// checkResult asserts one table-test row: either the wanted error, or the
// wanted value with no error. It exists once so the two table tests below
// do not duplicate the assertion block.
func checkResult(t *testing.T, what string, got, want float64, err error, wantErr string) {
	t.Helper()
	switch {
	case wantErr != "":
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%s error = %v, want %q", what, err, wantErr)
		}
	case err != nil:
		t.Fatalf("unexpected %s error: %v", what, err)
	case got != want:
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestTotalCoverage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile string
		want    float64
		wantErr string
	}{
		{
			name: "covered and uncovered blocks weigh by statement count",
			profile: "mode: atomic\n" +
				"pkg/a.go:10.2,12.1 3 5\n" +
				"pkg/a.go:14.2,16.1 1 0\n" +
				"pkg/b.go:1.1,2.1 2 1\n",
			want: 100 * 5.0 / 6.0,
		},
		{
			name:    "zero hit count block with zero statements",
			profile: "mode: set\npkg/a.go:10.2,10.10 0 0\n",
			wantErr: "holds no statements",
		},
		{
			name:    "profile without statements",
			profile: "mode: atomic\n",
			wantErr: "holds no statements",
		},
		{
			name:    "profile without a mode line",
			profile: "pkg/a.go:10.2,12.1 3 5\npkg/a.go:14.2,16.1 1 0\n",
			want:    75,
		},
		{
			name:    "malformed block line",
			profile: "mode: atomic\npkg/a.go:10.2,12.1 three five\n",
			wantErr: "unexpected coverage profile line",
		},
		{
			name:    "line with missing fields",
			profile: "mode: atomic\npkg/a.go:10.2,12.1\n",
			wantErr: "unexpected coverage profile line",
		},
		{
			name:    "missing profile file",
			profile: "",
			wantErr: "read coverage profile",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "coverage.out")
			if tc.profile != "" {
				write(t, path, tc.profile)
			}
			got, err := totalCoverage(path)
			checkResult(t, "totalCoverage", got, tc.want, err, tc.wantErr)
		})
	}
}

func TestReadFloor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "floor")
	for _, tc := range []struct {
		name    string
		floor   string
		want    float64
		wantErr string
	}{
		{name: "plain value", floor: "60.9\n", want: 60.9},
		{name: "comments and blank lines", floor: "# recorded from main\n\n60.9\n# raise it with coverage\n", want: 60.9},
		{name: "no value", floor: "# only comments\n", wantErr: "holds no coverage floor"},
		{name: "two values", floor: "60.9\n61.0\n", wantErr: "more than one floor value"},
		{name: "out of range", floor: "101\n", wantErr: "must be a percentage between 0 and 100"},
		{name: "not a number", floor: "high\n", wantErr: "must be a percentage between 0 and 100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, path, tc.floor)
			got, err := readFloor(path)
			checkResult(t, "readFloor", got, tc.want, err, tc.wantErr)
		})
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "coverage.out")
	floor := filepath.Join(dir, ".coverage-floor")
	write(t, profile, "mode: atomic\npkg/a.go:10.2,12.1 3 5\npkg/a.go:14.2,16.1 1 0\n")
	write(t, floor, "50\n")
	if err := run(profile, floor); err != nil {
		t.Fatalf("run above floor: %v", err)
	}
	write(t, floor, "90\n")
	err := run(profile, floor)
	if err == nil || !strings.Contains(err.Error(), "is below the 90.0% floor") {
		t.Fatalf("run below floor error = %v, want a below-floor failure", err)
	}
	if err := run(filepath.Join(dir, "missing.out"), floor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run with missing profile error = %v, want os.ErrNotExist", err)
	}
}
