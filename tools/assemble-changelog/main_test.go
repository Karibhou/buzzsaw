package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyFragments(t *testing.T, from, to string) {
	t.Helper()
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		body, err := os.ReadFile(filepath.Join(from, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(to, entry.Name()), string(body))
	}
}

func TestAssembleGolden(t *testing.T) {
	dir := t.TempDir()
	copyFragments(t, filepath.Join("testdata", "fragments"), filepath.Join(dir, fragmentDir))
	if err := assemble(dir, "v0.5.0", ""); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "docs", "release-notes-v0.5.md"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "notes.golden.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("assembled notes:\n%s\nwant:\n%s", got, want)
	}
	left, err := fragmentNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("fragments not consumed: %s", strings.Join(left, ", "))
	}
}

func TestAssembleVersionNames(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    string
	}{
		{"v0.5.0", "docs/release-notes-v0.5.md"},
		{"v0.5", "docs/release-notes-v0.5.md"},
		{"v1.20.3", "docs/release-notes-v1.20.3.md"},
		{"v1.20.0", "docs/release-notes-v1.20.md"},
	} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
		if err := assemble(dir, tc.version, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(tc.want))); err != nil {
			t.Errorf("version %s: %v", tc.version, err)
		}
	}
}

func TestNotesPathFor(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    string
	}{
		{"v0.5", "docs/release-notes-v0.5.md"},
		{"v0.5.0", "docs/release-notes-v0.5.md"},
		{"v0.5.1", "docs/release-notes-v0.5.1.md"},
		{"v1.20.3", "docs/release-notes-v1.20.3.md"},
	} {
		got, err := notesPathFor(tc.version)
		if err != nil {
			t.Errorf("notesPathFor(%q): %v", tc.version, err)
			continue
		}
		if got != tc.want {
			t.Errorf("notesPathFor(%q) = %q, want %q", tc.version, got, tc.want)
		}
	}
	if _, err := notesPathFor("v5"); err == nil {
		t.Error(`notesPathFor("v5") succeeded, want error`)
	}
}

func TestReleaseFor(t *testing.T) {
	for _, tc := range []struct {
		path    string
		want    string
		wantErr bool
	}{
		{path: "docs/release-notes-v0.5.md", want: "v0.5.0"},
		{path: "docs/release-notes-v0.5.1.md", want: "v0.5.1"},
		{path: "release-notes-v1.20.3.md", want: "v1.20.3"},
		{path: "docs/release-notes-v0.5.0.md", wantErr: true},
		{path: "docs/release-notes-v5.md", wantErr: true},
		{path: "docs/release.md", wantErr: true},
		{path: "docs/release-notes-v0.5.md.bak", wantErr: true},
	} {
		got, err := releaseFor(tc.path)
		if tc.wantErr {
			if err == nil {
				t.Errorf("releaseFor(%q) = %q, want error", tc.path, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("releaseFor(%q): %v", tc.path, err)
			continue
		}
		if got != tc.want {
			t.Errorf("releaseFor(%q) = %q, want %q", tc.path, got, tc.want)
		}
		if back, err := notesPathFor(got); err != nil || filepath.Base(back) != filepath.Base(tc.path) {
			t.Errorf("notesPathFor(releaseFor(%q)) = %q, %v; want the same file back", tc.path, back, err)
		}
	}
}

func TestAssemblePatchReleaseGetsOwnNotesFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "docs", "release-notes-v0.5.md"), "v0.5.0 notes")
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
	if err := assemble(dir, "v0.5.1", ""); err != nil {
		t.Fatalf("assemble v0.5.1 beside the v0.5 notes: %v", err)
	}
	patch, err := os.ReadFile(filepath.Join(dir, "docs", "release-notes-v0.5.1.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patch), "one fix") {
		t.Errorf("patch notes = %q, want the fragment text", patch)
	}
	minor, err := os.ReadFile(filepath.Join(dir, "docs", "release-notes-v0.5.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(minor) != "v0.5.0 notes" {
		t.Errorf("v0.5 notes = %q, want them untouched", minor)
	}
}

func TestAssembleRejectsBadVersions(t *testing.T) {
	for _, version := range []string{"", "0.5.0", "v5", "v0.5.0.1", "vx.y.z"} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
		if err := assemble(dir, version, ""); err == nil {
			t.Errorf("version %q: assemble succeeded, want error", version)
		}
	}
}

func TestAssembleRefusesExistingNotes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
	writeFile(t, filepath.Join(dir, "docs", "release-notes-v0.5.md"), "existing notes")
	err := assemble(dir, "v0.5.0", "")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v, want already exists", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fragmentDir, "fixed-one.md")); err != nil {
		t.Errorf("fragment removed despite refusal: %v", err)
	}
}

func TestAssembleRejectsUnknownCategory(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
	writeFile(t, filepath.Join(dir, fragmentDir, "renamed-one.md"), "wrong prefix")
	err := assemble(dir, "v0.5.0", "")
	if err == nil || !strings.Contains(err.Error(), "renamed-one.md") {
		t.Fatalf("err = %v, want renamed-one.md named", err)
	}
}

func TestAssembleFailsWithoutFragments(t *testing.T) {
	dir := t.TempDir()
	if err := assemble(dir, "v0.5.0", ""); err == nil {
		t.Fatal("assemble with no fragments succeeded, want error")
	}
}

func TestAssembleOutKeepsFragments(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-one.md"), "one fix")
	out := filepath.Join(dir, "body.md")
	if err := assemble(dir, "v0.5.0", out); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "one fix") {
		t.Fatalf("notes body = %q, want the fragment text", body)
	}
	if _, err := os.Stat(filepath.Join(dir, fragmentDir, "fixed-one.md")); err != nil {
		t.Errorf("fragment consumed despite -o: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "docs", "release-notes-v0.5.md")); err == nil {
		t.Errorf("docs notes file written despite -o")
	}
}

func TestCheckPassesOnHealthyFragments(t *testing.T) {
	dir := t.TempDir()
	copyFragments(t, filepath.Join("testdata", "fragments"), filepath.Join(dir, fragmentDir))
	// The temp dir is not a git repository, so the drift check inside
	// skips and only the naming and content gates run.
	if err := checkFragments(dir); err != nil {
		t.Fatal(err)
	}
}

func TestCheckFailsOnBadName(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "added-good.md"), "good")
	writeFile(t, filepath.Join(dir, fragmentDir, "badname.md"), "no category")
	err := checkFragments(dir)
	if err == nil || !strings.Contains(err.Error(), "badname.md") {
		t.Fatalf("err = %v, want badname.md named", err)
	}
}

func TestCheckFailsOnEmptyFragment(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-empty.md"), "  \n")
	err := checkFragments(dir)
	if err == nil || !strings.Contains(err.Error(), "fixed-empty.md") {
		t.Fatalf("err = %v, want fixed-empty.md named", err)
	}
}

func TestCheckDriftFailsOnSurvivingFragment(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-old.md"), "survived a release")
	gitRun(t, dir, "init")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "fragments")
	gitRun(t, dir, "tag", "v0.4.0")
	// fixed-new.md lands after the tag, so it is absent from the v0.4.0
	// tree and only fixed-old.md counts as drift.
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-new.md"), "added after the tag")
	err := checkDrift(dir, []string{"fixed-new.md", "fixed-old.md"})
	if err == nil || !strings.Contains(err.Error(), "fixed-old.md") {
		t.Fatalf("err = %v, want fixed-old.md named", err)
	}
	if err := os.Remove(filepath.Join(dir, fragmentDir, "fixed-old.md")); err != nil {
		t.Fatal(err)
	}
	if err := checkDrift(dir, []string{"fixed-new.md"}); err != nil {
		t.Fatalf("err = %v, want nil after consuming the old fragment", err)
	}
}

func TestCheckDriftIgnoresTagBeingBuilt(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	commit := func(msg string) {
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", msg)
	}
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-old.md"), "consumed by v0.4.0")
	gitRun(t, dir, "init")
	commit("old fragment")
	gitRun(t, dir, "tag", "v0.4.0")
	if err := os.Remove(filepath.Join(dir, fragmentDir, "fixed-old.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-new.md"), "lands in v0.5.0")
	commit("consume old, add new")
	// v0.5.0 is cut before its notes PR, so its fragment is still in the
	// tree. Outside a build of that tag, the fragment is drift.
	gitRun(t, dir, "tag", "v0.5.0")
	t.Setenv("GITHUB_REF_TYPE", "branch")
	t.Setenv("GITHUB_REF_NAME", "v0.5.0")
	err := checkDrift(dir, []string{"fixed-new.md"})
	if err == nil || !strings.Contains(err.Error(), "v0.5.0") {
		t.Fatalf("err = %v, want fixed-new.md reported against v0.5.0", err)
	}
	// CI building the v0.5.0 tag compares against v0.4.0 instead.
	t.Setenv("GITHUB_REF_TYPE", "tag")
	if err := checkDrift(dir, []string{"fixed-new.md"}); err != nil {
		t.Fatalf("err = %v, want nil while building the tag itself", err)
	}
	// A fragment that also survived v0.4.0 is still drift during that build.
	writeFile(t, filepath.Join(dir, fragmentDir, "fixed-old.md"), "survived v0.4.0")
	err = checkDrift(dir, []string{"fixed-new.md", "fixed-old.md"})
	if err == nil || !strings.Contains(err.Error(), "fixed-old.md") || strings.Contains(err.Error(), "fixed-new.md") {
		t.Fatalf("err = %v, want only fixed-old.md reported against v0.4.0", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", "-C", dir)
	cmd.Args = append(cmd.Args, args...)
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out.String())
	}
}
