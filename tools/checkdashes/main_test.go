package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		files     map[string]string
		untracked map[string]string
		remove    string
		want      string
	}{
		{name: "hyphens pass", files: map[string]string{"a.md": "well-known -- fine\n"}},
		{name: "em dash", files: map[string]string{"a.md": "ok\none \u2014 two\n"}, want: "a.md:2: one \u2014 two\n"},
		{name: "en dash", files: map[string]string{"docs/b.go": "// 1\u20132\n"}, want: "docs/b.go:1: // 1\u20132\n"},
		{
			name:  "every line is reported",
			files: map[string]string{"a.md": "x \u2014\ny\nz \u2013\n"},
			want:  "a.md:1: x \u2014\na.md:3: z \u2013\n",
		},
		{name: "binary file is skipped", files: map[string]string{"a.bin": "\x00\u2014\n"}},
		{name: "untracked file is checked", untracked: map[string]string{"new.md": "\u2014\n"}, want: "new.md:1: \u2014\n"},
		{
			name:      "ignored file is skipped",
			files:     map[string]string{".gitignore": "out/\n"},
			untracked: map[string]string{"out/a.md": "\u2014\n"},
		},
		{name: "deleted file is skipped", files: map[string]string{"a.md": "\u2014\n"}, remove: "a.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git(t, dir, "init", "-q")
			writeFiles(t, dir, tc.files)
			git(t, dir, "add", "-A")
			writeFiles(t, dir, tc.untracked)
			if tc.remove != "" {
				if err := os.Remove(filepath.Join(dir, tc.remove)); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err := run(dir, &out)
			if (err != nil) != (tc.want != "") {
				t.Errorf("run error = %v, want failure %v", err, tc.want != "")
			}
			if out.String() != tc.want {
				t.Errorf("output = %q, want %q", out.String(), tc.want)
			}
		})
	}
}

// A listing failure must fail the check rather than pass it with no files.
func TestRunFailsOutsideWorkTree(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	err := run(dir, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "list files") {
		t.Fatalf("run error = %v, want a list files failure", err)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
