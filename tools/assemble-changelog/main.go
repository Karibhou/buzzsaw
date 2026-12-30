// Command assemble-changelog folds changelog.d fragments into a
// docs/release-notes file, or checks fragment hygiene with -check.
//
// Assemble mode is the release cutter's step (docs/release.md):
//
//	go run ./tools/assemble-changelog -version v0.5.0
//
// Every fragment is grouped under its category heading in
// docs/release-notes-v0.5.md (major.minor, matching the existing notes
// files) and the consumed fragments are deleted. A patch release (vX.Y.Z
// with Z above 0) gets its own file, docs/release-notes-vX.Y.Z.md. With -o
// the notes go to that path instead and the fragments stay, which is how
// the ci workflow's release job builds a release body for a tag without committing to
// the repository.
//
// -release-for is the inverse of -notes-path: it prints the release tag a
// notes file belongs to (docs/release-notes-v0.5.md is v0.5.0,
// docs/release-notes-v0.5.1.md is v0.5.1), which is how the ci workflow
// finds the GitHub release to update when a notes PR merges after its tag.
//
// Check mode is the lint gate:
//
//	go run ./tools/assemble-changelog -check
//
// It fails when a fragment is misnamed or empty, or when a fragment that
// already existed at the latest v* tag is still present, which means a
// release was cut without consuming it.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const fragmentDir = "changelog.d"

// notesFileFormat takes the major and minor version numbers: v0.5.0 and
// v0.5 both fold into docs/release-notes-v0.5.md, the shape the existing
// notes files already use.
const notesFileFormat = "docs/release-notes-v%d.%d.md"

// patchNotesFileFormat is the notes file of a patch release (vX.Y.Z with Z
// above 0), so it never collides with the notes of the release it patches.
const patchNotesFileFormat = "docs/release-notes-v%d.%d.%d.md"

// categoryPrefixes are the fragment filename categories, in assembly order.
var categoryPrefixes = []string{"added", "changed", "deprecated", "fixed", "removed", "security"}

var fragmentName = regexp.MustCompile(`^(?:` + strings.Join(categoryPrefixes, "|") + `)-[a-z0-9][a-z0-9-]*\.md$`)

// notesFileRe matches a notes file name and captures the version in it.
var notesFileRe = regexp.MustCompile(`^release-notes-(v[0-9]+\.[0-9]+(?:\.[0-9]+)?)\.md$`)

var versionRe = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)(?:\.([0-9]+))?$`)

type options struct {
	dir       string
	version   string
	out       string
	check     bool
	notesPath bool
	releaseOf string
}

func main() {
	var opts options
	flag.StringVar(&opts.dir, "dir", ".", "repository root")
	flag.StringVar(&opts.version, "version", "", "release being cut, vX.Y or vX.Y.Z (assemble mode)")
	flag.StringVar(&opts.out, "o", "", "write the assembled notes to this path (or - for stdout) instead of docs/release-notes-vX.Y.md, and keep the fragments")
	flag.BoolVar(&opts.check, "check", false, "check fragment naming and release drift instead of assembling")
	flag.BoolVar(&opts.notesPath, "notes-path", false, "print the notes file path for -version and exit")
	flag.StringVar(&opts.releaseOf, "release-for", "", "print the release tag the given docs/release-notes file belongs to and exit")
	flag.Parse()
	if err := run(opts); err != nil {
		log.Fatal(err)
	}
}

func run(opts options) error {
	if opts.check {
		if opts.version != "" || opts.out != "" {
			return fmt.Errorf("-check takes no -version or -o")
		}
		return checkFragments(opts.dir)
	}
	if opts.releaseOf != "" {
		tag, err := releaseFor(opts.releaseOf)
		if err != nil {
			return err
		}
		fmt.Println(tag)
		return nil
	}
	if opts.notesPath {
		rel, err := notesPathFor(opts.version)
		if err != nil {
			return err
		}
		fmt.Println(rel)
		return nil
	}
	return assemble(opts.dir, opts.version, opts.out)
}

// checkFragments is the lint gate: every fragment must be named
// <category>-<slug>.md and be non-empty, and no fragment may survive the
// release it should have folded into.
func checkFragments(dir string) error {
	names, err := fragmentNames(dir)
	if err != nil {
		return err
	}
	var bad []string
	for _, name := range names {
		if !fragmentName.MatchString(name) {
			bad = append(bad, fmt.Sprintf("%s: name must be <category>-<slug>.md with category one of %s", name, strings.Join(categoryPrefixes, ", ")))
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, fragmentDir, name))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(body)) == "" {
			bad = append(bad, fmt.Sprintf("%s: fragment is empty", name))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("changelog.d: %s", strings.Join(bad, "; "))
	}
	return checkDrift(dir, names)
}

// checkDrift fails when a fragment that already existed at the latest v*
// tag is still present: that fragment survived the release it should have
// been folded into. On a tag push CI builds that very tag (GitHub Actions
// sets GITHUB_REF_TYPE=tag and GITHUB_REF_NAME to it), so that tag is left
// out of the comparison: its fragments are the ones the release is about
// to fold in, not drift. Git
// failures (no repository, shallow checkout without tags) skip the drift
// check with a note instead of failing, so the lint gate stays usable
// everywhere.
func checkDrift(dir string, names []string) error {
	tags, err := git(dir, "tag", "--list", "v*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "assemble-changelog: git tag failed (%v), skipping release drift check\n", err)
		return nil
	}
	var building string
	if os.Getenv("GITHUB_REF_TYPE") == "tag" {
		building = os.Getenv("GITHUB_REF_NAME")
	}
	var latest string
	var latestV [3]int
	for _, tag := range strings.Fields(tags) {
		if tag == building {
			continue
		}
		v, ok := parseVersion(tag)
		if !ok {
			continue
		}
		if latest == "" || compareVersions(v, latestV) > 0 {
			latest, latestV = tag, v
		}
	}
	if latest == "" {
		return nil
	}
	tree, err := git(dir, "ls-tree", latest, fragmentDir+"/")
	if err != nil {
		fmt.Fprintf(os.Stderr, "assemble-changelog: cannot read the changelog.d tree at %s (%v), skipping release drift check\n", latest, err)
		return nil
	}
	present := make(map[string]bool)
	for _, line := range strings.Split(tree, "\n") {
		if i := strings.LastIndexByte(line, '\t'); i >= 0 {
			present[filepath.Base(line[i+1:])] = true
		}
	}
	var stale []string
	for _, name := range names {
		if present[name] {
			stale = append(stale, name)
		}
	}
	if len(stale) > 0 {
		return fmt.Errorf("changelog.d: %s existed at release tag %s and was never consumed; assemble the next release notes (docs/release.md)", strings.Join(stale, ", "), latest)
	}
	return nil
}

// notesPathFor returns the notes file for a release, relative to the
// repository root.
func notesPathFor(version string) (string, error) {
	v, ok := parseVersion(version)
	if !ok {
		return "", fmt.Errorf("-version must look like vX.Y or vX.Y.Z, got %q", version)
	}
	if v[2] > 0 {
		return fmt.Sprintf(patchNotesFileFormat, v[0], v[1], v[2]), nil
	}
	return fmt.Sprintf(notesFileFormat, v[0], v[1]), nil
}

// releaseFor returns the release tag a notes file belongs to: the inverse
// of notesPathFor, so a major.minor file maps to the .0 release.
func releaseFor(path string) (string, error) {
	m := notesFileRe.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return "", fmt.Errorf("%q is not a release-notes-vX.Y.md or release-notes-vX.Y.Z.md file", path)
	}
	v, ok := parseVersion(m[1])
	if !ok {
		return "", fmt.Errorf("%q names an unparseable version", path)
	}
	tag := fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2])
	if rel, err := notesPathFor(tag); err != nil || filepath.Base(rel) != filepath.Base(path) {
		// release-notes-v0.5.0.md: a .0 release keeps its notes in the
		// major.minor file, so this name belongs to no release.
		return "", fmt.Errorf("%q is not the notes file of any release; %s uses %s", path, tag, rel)
	}
	return tag, nil
}

// assemble folds every fragment into the release notes for version and
// deletes the fragments, unless out names another destination.
func assemble(dir, version, out string) error {
	rel, err := notesPathFor(version)
	if err != nil {
		return err
	}
	names, err := fragmentNames(dir)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("changelog.d has no fragments to assemble")
	}
	var unrecognized []string
	for _, name := range names {
		if !fragmentName.MatchString(name) {
			unrecognized = append(unrecognized, name)
		}
	}
	if len(unrecognized) > 0 {
		return fmt.Errorf("changelog.d: unrecognized category: %s", strings.Join(unrecognized, ", "))
	}
	notes, err := renderNotes(version, dir, names)
	if err != nil {
		return err
	}
	notesPath := out
	consume := false
	if notesPath == "" {
		notesPath = filepath.Join(dir, rel)
		consume = true
		if _, err := os.Stat(notesPath); err == nil {
			return fmt.Errorf("%s already exists", notesPath)
		}
	}
	if notesPath == "-" {
		if _, err := os.Stdout.WriteString(notes); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(notesPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(notesPath, []byte(notes), 0o644); err != nil {
			return err
		}
	}
	if consume {
		for _, name := range names {
			if err := os.Remove(filepath.Join(dir, fragmentDir, name)); err != nil {
				return err
			}
		}
		fmt.Fprintf(os.Stderr, "assemble-changelog: assembled %d fragments into %s and removed them from %s\n", len(names), notesPath, fragmentDir)
	} else {
		fmt.Fprintf(os.Stderr, "assemble-changelog: assembled %d fragments into %s and kept %s\n", len(names), notesPath, fragmentDir)
	}
	return nil
}

func renderNotes(version, dir string, names []string) (string, error) {
	grouped := make(map[string][]string)
	for _, name := range names {
		category := strings.SplitN(strings.TrimSuffix(name, ".md"), "-", 2)[0]
		grouped[category] = append(grouped[category], name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Buzzsaw %s release notes\n", version)
	for _, category := range categoryPrefixes {
		group := grouped[category]
		if len(group) == 0 {
			continue
		}
		sort.Strings(group)
		fmt.Fprintf(&b, "\n## %s\n\n", heading(category))
		for _, name := range group {
			body, err := os.ReadFile(filepath.Join(dir, fragmentDir, name))
			if err != nil {
				return "", err
			}
			writeFragment(&b, name, string(body))
		}
	}
	return b.String(), nil
}

func heading(category string) string {
	return strings.ToUpper(category[:1]) + category[1:]
}

// writeFragment renders one fragment as a list item: the filename names
// the change, and the body follows with continuation lines indented so a
// multi-paragraph fragment stays inside the same item.
func writeFragment(b *strings.Builder, name, body string) {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	fmt.Fprintf(b, "- %s: %s\n", name, lines[0])
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("  " + line + "\n")
	}
}

func fragmentNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, fragmentDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			return nil, fmt.Errorf("changelog.d/%s is a directory", entry.Name())
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

func parseVersion(s string) ([3]int, bool) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, false
	}
	var v [3]int
	for i, digits := range m[1:] {
		if digits == "" {
			continue
		}
		n, err := strconv.Atoi(digits)
		if err != nil {
			return [3]int{}, false
		}
		v[i] = n
	}
	return v, true
}

func compareVersions(a, b [3]int) int {
	for i, x := range a {
		if x != b[i] {
			if x < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func git(dir string, args ...string) (string, error) {
	var stdout bytes.Buffer
	argv := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}
