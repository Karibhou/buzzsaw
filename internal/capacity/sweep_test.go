package capacity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweep(t *testing.T) {
	const retention = 24 * time.Hour
	now := time.Date(2026, 12, 31, 14, 20, 0, 0, time.UTC)
	dir := t.TempDir()
	held := filepath.Join(dir, "o__held.json")
	open := `{"active":true,"issue":{"repo":"o/r","number":1}}`
	tests := []struct {
		name string
		body string
		age  time.Duration
		kept bool
	}{
		{"o__expired.json", "{}", retention + time.Hour, false},
		{".capacity-123", "", retention + time.Hour, false},
		{"o__corrupt.json", "{", retention + time.Hour, false},
		{"o__active_dry_run.json", `{"active":true}`, retention + time.Hour, false},
		{"o__open_issue.json", open, retention + time.Hour, true},
		{"o__held.json", "{}", retention + time.Hour, true},
		{"notes.txt", "", retention + time.Hour, true},
		{"o__recent.json", "{}", retention - time.Hour, true},
	}
	for _, tt := range tests {
		path := filepath.Join(dir, tt.name)
		if err := os.WriteFile(path, []byte(tt.body), statePerm); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-tt.age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := Sweep(dir, now, retention, map[string]bool{held: true}); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, e := range left {
		remaining[e.Name()] = true
	}
	for _, tt := range tests {
		if remaining[tt.name] != tt.kept {
			t.Errorf("%s: kept = %v, want %v", tt.name, remaining[tt.name], tt.kept)
		}
	}
	if err := Sweep(filepath.Join(dir, "missing"), now, retention, nil); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}

func TestStateRetentionFromEnv(t *testing.T) {
	tests := []struct {
		val  string
		want time.Duration
	}{
		{"", DefaultStateRetention},
		{"48h", 48 * time.Hour},
		{"10m", DefaultStateRetention},
		{"soon", DefaultStateRetention},
	}
	for _, tt := range tests {
		t.Setenv(EnvStateRetention, tt.val)
		if got := StateRetentionFromEnv(); got != tt.want {
			t.Errorf("%q: got %v, want %v", tt.val, got, tt.want)
		}
	}
}

func TestStateDirHoldsStatePath(t *testing.T) {
	if got := filepath.Dir(StatePath("/c", "o/r")); got != StateDir("/c") {
		t.Errorf("StatePath dir %s, StateDir %s", got, StateDir("/c"))
	}
}
