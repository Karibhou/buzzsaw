// Command checkforgeversions compares the forge host versions the live
// conformance tier pins by digest with the release lines each upstream
// currently maintains, so a pinned line that no longer receives security
// fixes is reported even while its tag still points at the pinned digest.
// The digest watch in pin-check cannot see that class of staleness: a frozen
// tag on an end-of-life version keeps matching its pin forever.
//
// It reads the pins from the live conformance workflows, asks each upstream
// which lines it maintains, and prints one measured line per forge. It exits
// 0 even when a pinned line is unmaintained: the report is the signal, and
// with -stale-report it is also written to a file, so a caller can file it
// the way pin-check files digest drift. It exits 1 when a pin is missing or
// an upstream cannot be read or parsed, so the check fails loudly instead of
// silently passing.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// httpTimeout bounds every upstream request, so an unresponsive host fails
// the check instead of hanging the job.
const httpTimeout = 30 * time.Second

// The upstream endpoints the maintained lines are read from. They are
// variables so the tests can point them at a fake upstream.
var (
	forgejoDocsURL   = "https://forgejo.org/docs/latest/"
	giteaReleasesURL = "https://api.github.com/repos/go-gitea/gitea/releases?per_page=100"
	gitlabPolicyURL  = "https://docs.gitlab.com/policy/maintenance/"
)

// versionLine names an upstream release line: a major version alone (Forgejo
// 15, Gitea 29) or a major.minor pair (GitLab 19.6). A patch level is not
// part of a line: the pin names the exact bytes, the line names the release
// train those bytes belong to.
type versionLine struct {
	major, minor int
	hasMinor     bool
}

// String renders the line the way its vendor names it: a minor of zero is
// not written, because Gitea 29.0 and Forgejo 17.0 are the lines 29 and 17.
func (l versionLine) String() string {
	if !l.hasMinor || l.minor == 0 {
		return strconv.Itoa(l.major)
	}
	return fmt.Sprintf("%d.%d", l.major, l.minor)
}

// less orders lines by release train, so 19.7 sorts after 19.6 and 29 after
// 28.5.
func (l versionLine) less(other versionLine) bool {
	if l.major != other.major {
		return l.major < other.major
	}
	return l.minor < other.minor
}

// sameLine reports whether two lines name the same release train.
func (l versionLine) sameLine(other versionLine) bool {
	return l.major == other.major && l.minor == other.minor
}

// matches reports whether the pinned line refers to the maintained line: a
// pin naming only a major matches every line of that major, because the
// workflow pins the moving head of the train (gitea/gitea:29), while a pin
// naming a minor must be that exact train (gitlab-ce:19.6.4 names 19.6).
func (pinned versionLine) matches(maintained versionLine) bool {
	if pinned.major != maintained.major {
		return false
	}
	if !pinned.hasMinor {
		return true
	}
	return !maintained.hasMinor || maintained.minor == pinned.minor
}

// parseLine reads a version from a tag, a release name or a maintained-list
// entry: an optional leading "v", an optional trailing suffix after a hyphen
// (GitLab's 19.6.4-ce.0, release candidates), and up to three dotted
// numbers, of which the patch is dropped.
func parseLine(s string) (versionLine, error) {
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 || parts[0] == "" {
		return versionLine{}, fmt.Errorf("cannot read a version from %q", s)
	}
	var line versionLine
	var err error
	line.major, err = strconv.Atoi(parts[0])
	if err != nil || line.major < 0 {
		return versionLine{}, fmt.Errorf("cannot read a version from %q", s)
	}
	if len(parts) > 1 {
		if parts[1] == "" {
			return versionLine{}, fmt.Errorf("cannot read a version from %q", s)
		}
		line.minor, err = strconv.Atoi(parts[1])
		if err != nil || line.minor < 0 {
			return versionLine{}, fmt.Errorf("cannot read a version from %q", s)
		}
		line.hasMinor = true
	}
	return line, nil
}

// maintainedLine is a release line the upstream still maintains, with the
// note the upstream gives it (latest, LTS, security fixes).
type maintainedLine struct {
	line versionLine
	note string
}

// forge describes one host of the live conformance tier: where its pin
// lives, and how to learn which lines its upstream maintains.
type forge struct {
	name  string // the adapter name, as docs/forges.md calls it
	image string // the image repository the workflow pins, without registry

	// maintained returns the lines the upstream currently maintains, in
	// the order they should be reported.
	maintained func(*http.Client) ([]maintainedLine, error)
}

// forges is the live conformance tier, in the order docs/forges.md lists
// it. Every entry must keep a matching digest pin in the workflows, or the
// check fails rather than skipping the forge.
var forges = []forge{
	{name: "forgejo", image: "forgejo/forgejo", maintained: forgejoMaintained},
	{name: "gitea", image: "gitea/gitea", maintained: giteaMaintained},
	{name: "gitlab", image: "gitlab/gitlab-ce", maintained: gitlabMaintained},
}

// The workflows that pin the live conformance hosts, and the references
// watched in them: an image, a tag and a digest, as pin-check greps them.
var workflowFiles = []string{
	".github/workflows/ci.yml",
	".github/workflows/live.yml",
}

var pinReference = regexp.MustCompile(`([a-zA-Z0-9./_-]+):([a-zA-Z0-9][a-zA-Z0-9._-]*)@sha256:[0-9a-f]{64}`)

// workflowPins returns the tag each watched image is pinned to, keyed by the
// last two path elements of the image name, so a registry prefix
// (codeberg.org, docker.io) or its absence does not matter.
func workflowPins(root string) (map[string]string, error) {
	pins := make(map[string]string)
	for _, name := range workflowFiles {
		data, err := os.ReadFile(fmt.Sprintf("%s/%s", root, name))
		if err != nil {
			return nil, err
		}
		for _, ref := range pinReference.FindAllStringSubmatch(string(data), -1) {
			segments := strings.Split(ref[1], "/")
			image := strings.Join(segments[len(segments)-2:], "/")
			pins[image] = ref[2]
		}
	}
	return pins, nil
}

func main() {
	root := flag.String("root", ".", "repository root holding .github/workflows")
	stalePath := flag.String("stale-report", "", "write the unmaintained-pin report to this file, empty when every pin is maintained")
	flag.Parse()
	os.Exit(run(*root, *stalePath, os.Stdout, os.Stderr))
}

// run checks every forge of the live tier and prints one measured line per
// forge to out. When stalePath is not empty, the unmaintained-pin lines are
// also written there, one per line, so the filing job can quote them; the
// file is created even when nothing is stale, so its size tells the caller
// whether to file. It returns the process status: 0 when the check ran,
// whether or not a pin is unmaintained, and 1 when it could not run.
func run(root, stalePath string, out, errOut io.Writer) int {
	pins, err := workflowPins(root)
	if err != nil {
		fmt.Fprintf(errOut, "checkforgeversions: read the workflows: %v\n", err)
		return 1
	}
	client := &http.Client{Timeout: httpTimeout}
	var stale []string
	for _, f := range forges {
		tag, ok := pins[f.image]
		if !ok {
			fmt.Fprintf(errOut, "checkforgeversions: no digest pin for %s in %s; the workflows were restructured and this tool needs updating\n",
				f.image, strings.Join(workflowFiles, ", "))
			return 1
		}
		pinned, err := parseLine(tag)
		if err != nil {
			fmt.Fprintf(errOut, "checkforgeversions: forge %s: %v\n", f.name, err)
			return 1
		}
		lines, err := f.maintained(client)
		if err != nil {
			fmt.Fprintf(errOut, "checkforgeversions: forge %s: %v\n", f.name, err)
			return 1
		}
		maintained := describe(lines)
		if anyMatch(pinned, lines) {
			fmt.Fprintf(out, "%s: pinned %s, maintained %s (measured)\n", f.name, pinned, maintained)
			continue
		}
		line := fmt.Sprintf("%s: pinned %s is not maintained upstream, maintained %s (measured)",
			f.name, pinned, maintained)
		stale = append(stale, line)
		fmt.Fprintln(out, line)
	}
	if stalePath != "" {
		report := strings.Join(stale, "\n")
		if report != "" {
			report += "\n"
		}
		if err := os.WriteFile(stalePath, []byte(report), 0o644); err != nil {
			fmt.Fprintf(errOut, "checkforgeversions: write the stale report: %v\n", err)
			return 1
		}
	}
	return 0
}

// anyMatch reports whether the pinned line refers to any maintained line.
func anyMatch(pinned versionLine, lines []maintainedLine) bool {
	for _, m := range lines {
		if pinned.matches(m.line) {
			return true
		}
	}
	return false
}

// describe renders the maintained lines with their notes, for reports.
func describe(lines []maintainedLine) string {
	parts := make([]string, len(lines))
	for i, m := range lines {
		parts[i] = m.line.String()
		if m.note != "" {
			parts[i] = fmt.Sprintf("%s (%s)", parts[i], m.note)
		}
	}
	return strings.Join(parts, ", ")
}

// httpGet fetches a document the maintained lines are read from, with a
// user agent the stricter APIs (GitHub's) require.
func httpGet(client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "buzzsaw-checkforgeversions")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// forgejoDocsLabel matches one entry of the version selector on the Forgejo
// documentation front page, which names the two lines Forgejo maintains: the
// current release and the LTS.
var forgejoDocsLabel = regexp.MustCompile(`(Latest|LTS)\s*\(v(\d+(?:\.\d+)*)\)`)

// forgejoMaintained reads the lines the Forgejo docs front page offers: its
// version selector lists the latest release and the LTS, and only those two
// lines receive patches.
func forgejoMaintained(client *http.Client) ([]maintainedLine, error) {
	body, err := httpGet(client, forgejoDocsURL)
	if err != nil {
		return nil, err
	}
	var lines []maintainedLine
	seen := map[versionLine]bool{}
	for _, label := range forgejoDocsLabel.FindAllStringSubmatch(string(body), -1) {
		line, err := parseLine(label[2])
		if err != nil {
			return nil, err
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, maintainedLine{line: line, note: strings.ToLower(label[1])})
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("no Latest or LTS version label found on %s; the page changed and this parser needs updating", forgejoDocsURL)
	}
	newestFirst(lines)
	return lines, nil
}

// newestFirst orders the maintained lines with the newest release train
// first, the order reports list them in.
func newestFirst(lines []maintainedLine) {
	slices.SortFunc(lines, func(a, b maintainedLine) int {
		switch {
		case b.line.less(a.line):
			return -1
		case a.line.less(b.line):
			return 1
		}
		return 0
	})
}

// giteaRelease is one entry of the Gitea releases API.
type giteaRelease struct {
	TagName    string `json:"tag_name"`
	Prerelease bool   `json:"prerelease"`
}

// giteaMaintained derives the lines Gitea maintains from its release list:
// Gitea supports the current and the previous minor line, so the answer is
// the line of the newest stable release and the next older line the list
// holds.
func giteaMaintained(client *http.Client) ([]maintainedLine, error) {
	body, err := httpGet(client, giteaReleasesURL)
	if err != nil {
		return nil, err
	}
	var releases []giteaRelease
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("parse %s: %w", giteaReleasesURL, err)
	}
	var lines []versionLine
	for _, r := range releases {
		if r.Prerelease {
			continue
		}
		line, err := parseLine(r.TagName)
		if err != nil {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("no stable release found in %s", giteaReleasesURL)
	}
	sort.Slice(lines, func(i, j int) bool { return lines[j].less(lines[i]) })
	notes := []string{"current", "previous"}
	maintained := []maintainedLine{{line: lines[0], note: notes[0]}}
	for _, line := range lines[1:] {
		if line.sameLine(maintained[0].line) {
			continue
		}
		maintained = append(maintained, maintainedLine{line: line, note: notes[1]})
		break
	}
	return maintained, nil
}

// gitlabMaintainedList captures the list that follows the sentence
// introducing the maintained versions on GitLab's maintenance policy page.
var (
	gitlabMaintainedIntro = regexp.MustCompile(`are currently maintained`)
	gitlabListItem        = regexp.MustCompile(`<li>\s*([^<]*?)\s*</li>`)
	gitlabVersionNote     = regexp.MustCompile(`^(\d+(?:\.\d+)*)(?:\s*\(([^)]*)\))?$`)
)

// gitlabMaintained reads the maintained versions from GitLab's maintenance
// policy page, the list behind the sentence "The following GitLab release
// versions are currently maintained".
func gitlabMaintained(client *http.Client) ([]maintainedLine, error) {
	body, err := httpGet(client, gitlabPolicyURL)
	if err != nil {
		return nil, err
	}
	page := string(body)
	intro := gitlabMaintainedIntro.FindStringIndex(page)
	if intro == nil {
		return nil, fmt.Errorf("the maintained versions sentence was not found on %s; the page changed and this parser needs updating", gitlabPolicyURL)
	}
	listStart := strings.Index(page[intro[1]:], "<ul")
	if listStart < 0 {
		return nil, fmt.Errorf("no list follows the maintained versions sentence on %s", gitlabPolicyURL)
	}
	listStart += intro[1]
	listEnd := strings.Index(page[listStart:], "</ul>")
	if listEnd < 0 {
		return nil, fmt.Errorf("the maintained versions list on %s is not closed", gitlabPolicyURL)
	}
	var lines []maintainedLine
	for _, item := range gitlabListItem.FindAllStringSubmatch(page[listStart:listStart+listEnd], -1) {
		fields := gitlabVersionNote.FindStringSubmatch(item[1])
		if fields == nil {
			return nil, fmt.Errorf("cannot read a maintained version from list item %q on %s", item[1], gitlabPolicyURL)
		}
		line, err := parseLine(fields[1])
		if err != nil {
			return nil, err
		}
		lines = append(lines, maintainedLine{line: line, note: fields[2]})
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("the maintained versions list on %s is empty", gitlabPolicyURL)
	}
	return lines, nil
}
