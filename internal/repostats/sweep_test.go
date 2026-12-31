package repostats

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeStored writes one store file under dir, aged from the fixture clock.
func writeStored(t *testing.T, dir, name string, age time.Duration) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("{}"), filePerm); err != nil {
		t.Fatal(err)
	}
	at := base.Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestSweep(t *testing.T) {
	const window = 24 * time.Hour
	dir := t.TempDir()
	held := filepath.Join(dir, "held.json")
	tests := []struct {
		name string
		age  time.Duration
		kept bool
	}{
		{"owner__repo.json", window + 2*time.Hour, false},
		{".repostats-123", window + 2*time.Hour, false},
		{"held.json", window + 2*time.Hour, true},
		{"notes.txt", window + 2*time.Hour, true},
		{"recent.json", window - time.Hour, true},
		// Exactly at the cut: still inside, removal is strict.
		{"edge.json", window, true},
	}
	for _, tt := range tests {
		writeStored(t, dir, tt.name, tt.age)
	}
	if err := Sweep(dir, base, window, map[string]bool{held: true}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		_, err := os.Stat(filepath.Join(dir, tt.name))
		switch {
		case tt.kept && err != nil:
			t.Errorf("%s was swept: %v", tt.name, err)
		case !tt.kept && err == nil:
			t.Errorf("%s was kept, want it swept", tt.name)
		}
	}
	if err := Sweep(filepath.Join(dir, "missing"), base, window, nil); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}
