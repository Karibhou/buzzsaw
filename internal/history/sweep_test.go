package history

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweep(t *testing.T) {
	const retention = 24 * time.Hour
	dir := t.TempDir()
	held := filepath.Join(dir, "held.json")
	tests := []struct {
		name string
		age  time.Duration
		kept bool
	}{
		{"expired.json", retention + 2*time.Hour, false},
		{".history-123", retention + 2*time.Hour, false},
		{"held.json", retention + 2*time.Hour, true},
		{"notes.txt", retention + 2*time.Hour, true},
		{"recent.json", retention - time.Hour, true},
		// Still inside the oldest bucket trim keeps (now is 14:20).
		{"edge.json", retention + 10*time.Minute, true},
	}
	for _, tt := range tests {
		path := filepath.Join(dir, tt.name)
		if err := os.WriteFile(path, []byte("{}"), filePerm); err != nil {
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
	for _, tt := range tests {
		if _, err := os.Stat(filepath.Join(dir, tt.name)); (err == nil) != tt.kept {
			t.Errorf("%s: kept = %v, want %v", tt.name, err == nil, tt.kept)
		}
	}
	if err := Sweep(filepath.Join(dir, "missing"), now, retention, nil); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}
