package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// fakeGh fails like gh does outside a checkout when a call does not name the
// repository, and records the calls that do.
const fakeGh = `#!/bin/bash
case " $* " in
  *" --repo o/r "*) ;;
  *) echo "failed to run git: not a git repository" >&2; exit 1 ;;
esac
echo "$1 $2 $3" >> "$CALLS"
if [ "$2" = list ]; then printf '%s' "$EXISTING"; fi
`

// TestPinCheckFilesDrift runs the filing script of the pin-check workflow's
// file-drift job in an empty directory, as the job has no checkout. That job
// is skipped on pull requests, so no CI run would show it failing to file.
func TestPinCheckFilesDrift(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/pin-check.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["file-drift"].Steps
	if len(steps) != 1 || steps[0].Run == "" {
		t.Fatalf("pin-check.yml file-drift has %d steps, want one script", len(steps))
	}
	for _, c := range []struct{ name, existing, want string }{
		{"no open issue", "", "issue create --repo"},
		{"open issue", "42\n", "issue comment 42"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(fakeGh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", steps[0].Run)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"TMPDIR="+dir, "CALLS="+calls, "EXISTING="+c.existing,
				"GITHUB_REPOSITORY=o/r", "DRIFT=- image: pinned a, tag now at b\n")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the filing script failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), c.want) {
				t.Errorf("gh calls = %q, want %q", got, c.want)
			}
		})
	}
}
