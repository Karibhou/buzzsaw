package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serveFixture serves a testdata document as one upstream endpoint.
func serveFixture(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Errorf("read fixture: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// serveBody serves a fixed document as every upstream endpoint, for pages
// that no longer hold what the parser reads.
func serveBody(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// serveUpstreams points every upstream endpoint at its fixture server, and
// restores the real URLs when the test ends.
func serveUpstreams(t *testing.T, forgejo, gitea, gitlab string) {
	t.Helper()
	forgejoDocsURL = forgejo
	giteaReleasesURL = gitea
	gitlabPolicyURL = gitlab
	t.Cleanup(func() {
		forgejoDocsURL = "https://forgejo.org/docs/latest/"
		giteaReleasesURL = "https://api.github.com/repos/go-gitea/gitea/releases?per_page=100"
		gitlabPolicyURL = "https://docs.gitlab.com/policy/maintenance/"
	})
}

// serveAllFixtures points each upstream endpoint at its own fixture.
func serveAllFixtures(t *testing.T) {
	t.Helper()
	forgejo := serveFixture(t, "forgejo-docs.html")
	gitea := serveFixture(t, "gitea-releases.json")
	gitlab := serveFixture(t, "gitlab-policy.html")
	serveUpstreams(t, forgejo.URL, gitea.URL, gitlab.URL)
}

// writeWorkflows writes live conformance workflows pinning the given tags
// into a fresh repository root, and returns the root. An empty tag leaves
// that forge unpinned.
func writeWorkflows(t *testing.T, forgejo, gitea, gitlab string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ci := ""
	if forgejo != "" {
		ci += "            image: codeberg.org/forgejo/forgejo:" + forgejo + "@sha256:bdd1a2a2f684d323e865dfcfa0344ce2c84a9b2a0565b7721d18b1ca79080749\n"
	}
	if gitea != "" {
		ci += "            image: docker.io/gitea/gitea:" + gitea + "@sha256:33bc0c980fc8e4b4760f14b4c0beeed6c0539127f8c14d7b1a474091b54b2605\n"
	}
	live := ""
	if gitlab != "" {
		live = "            gitlab/gitlab-ce:" + gitlab + "@sha256:1479c25f46fd57b3aee2f4075180b8d12545f4675c160f5f2d30ca07f8e027ed\n"
	}
	for name, content := range map[string]string{
		"ci.yml":   "jobs:\n  forge-live:\n" + ci,
		"live.yml": "jobs:\n  gitlab-live:\n" + live,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// assertLines compares the maintained lines a parser returned with the
// lines the fixture holds.
func assertLines(t *testing.T, got, want []maintainedLine, what string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %+v, want %+v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d] = %+v, want %+v", what, i, got[i], want[i])
		}
	}
}

func TestParseLine(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want versionLine
	}{
		{"15", versionLine{major: 15}},
		{"29", versionLine{major: 29}},
		{"1.27", versionLine{major: 1, minor: 27, hasMinor: true}},
		{"19.6", versionLine{major: 19, minor: 6, hasMinor: true}},
		{"v17.0.5", versionLine{major: 17, minor: 0, hasMinor: true}},
		{"19.6.4-ce.0", versionLine{major: 19, minor: 6, hasMinor: true}},
	} {
		got, err := parseLine(tc.in)
		switch {
		case err != nil:
			t.Errorf("parseLine(%q): %v", tc.in, err)
		case got != tc.want:
			t.Errorf("parseLine(%q) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
	for _, in := range []string{"", "v", "x", "1.", "1.x", "1.2.3.4"} {
		if got, err := parseLine(in); err == nil {
			t.Errorf("parseLine(%q) = %+v, want an error", in, got)
		}
	}
}

func TestVersionLineString(t *testing.T) {
	for _, tc := range []struct {
		in   versionLine
		want string
	}{
		{versionLine{major: 15}, "15"},
		{versionLine{major: 17, minor: 0, hasMinor: true}, "17"},
		{versionLine{major: 19, minor: 6, hasMinor: true}, "19.6"},
	} {
		if got := tc.in.String(); got != tc.want {
			t.Errorf("%+v.String() = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVersionLineMatches(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pinned     versionLine
		maintained versionLine
		want       bool
	}{
		{"major pin on its line", versionLine{major: 29}, versionLine{major: 29, minor: 0, hasMinor: true}, true},
		{"major pin on another major", versionLine{major: 29}, versionLine{major: 28, minor: 5, hasMinor: true}, false},
		{"minor pin on its line", versionLine{major: 19, minor: 6, hasMinor: true}, versionLine{major: 19, minor: 6, hasMinor: true}, true},
		{"minor pin on the next minor", versionLine{major: 19, minor: 6, hasMinor: true}, versionLine{major: 19, minor: 7, hasMinor: true}, false},
		{"minor pin on a major-only line", versionLine{major: 17, minor: 0, hasMinor: true}, versionLine{major: 17}, true},
	} {
		if got := tc.pinned.matches(tc.maintained); got != tc.want {
			t.Errorf("%s: %+v.matches(%+v) = %v, want %v", tc.name, tc.pinned, tc.maintained, got, tc.want)
		}
	}
}

// TestWorkflowPins guards the coupling between this tool and the workflows:
// restructuring the live conformance tier without updating the tool must
// fail here, not pass silently.
func TestWorkflowPins(t *testing.T) {
	pins, err := workflowPins("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"forgejo/forgejo", "gitea/gitea", "gitlab/gitlab-ce"} {
		tag, ok := pins[image]
		if !ok {
			t.Errorf("no pin found for %s in the live conformance workflows", image)
			continue
		}
		if _, err := parseLine(tag); err != nil {
			t.Errorf("the %s pin %q does not name a version: %v", image, tag, err)
		}
	}
}

// expectedLine builds one expected entry for the parser tables below.
func expectedLine(major, minor int, note string) maintainedLine {
	return maintainedLine{line: versionLine{major: major, minor: minor, hasMinor: true}, note: note}
}

func TestMaintainedLines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		fetch   func(*http.Client) ([]maintainedLine, error)
		want    []maintainedLine
	}{
		{
			name:    "forgejo",
			fixture: "forgejo-docs.html",
			fetch:   forgejoMaintained,
			want: []maintainedLine{
				expectedLine(17, 0, "latest"),
				expectedLine(15, 0, "lts"),
			},
		},
		{
			name:    "gitea",
			fixture: "gitea-releases.json",
			fetch:   giteaMaintained,
			want: []maintainedLine{
				expectedLine(29, 0, "current"),
				expectedLine(28, 5, "previous"),
			},
		},
		{
			name:    "gitlab",
			fixture: "gitlab-policy.html",
			fetch:   gitlabMaintained,
			want: []maintainedLine{
				expectedLine(19, 7, "bug and security fixes"),
				expectedLine(19, 6, "security fixes"),
				expectedLine(19, 5, "security fixes"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serveFixture(t, tc.fixture)
			serveUpstreams(t, srv.URL, srv.URL, srv.URL)
			got, err := tc.fetch(&http.Client{})
			if err != nil {
				t.Fatal(err)
			}
			assertLines(t, got, tc.want, tc.name+"Maintained")
		})
	}
}

func TestMaintainedLinesPageChanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		fetch   func(*http.Client) ([]maintainedLine, error)
		wantErr string
	}{
		{
			name:    "forgejo without version labels",
			body:    "<html><body>documentation without a version selector</body></html>",
			fetch:   forgejoMaintained,
			wantErr: "no Latest or LTS version label found",
		},
		{
			name:    "gitea without a stable release",
			body:    "[]",
			fetch:   giteaMaintained,
			wantErr: "no stable release found",
		},
		{
			name:    "gitlab without the maintained versions list",
			body:    "<html><body>the maintenance policy moved elsewhere</body></html>",
			fetch:   gitlabMaintained,
			wantErr: "maintained versions sentence was not found",
		},
		{
			name:    "gitlab with an unreadable list item",
			body:    "<p>The following GitLab release versions are currently maintained:</p><ul><li>see the handbook</li></ul>",
			fetch:   gitlabMaintained,
			wantErr: "cannot read a maintained version",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serveBody(t, tc.body)
			serveUpstreams(t, srv.URL, srv.URL, srv.URL)
			_, err := tc.fetch(&http.Client{})
			if err == nil {
				t.Fatalf("%s succeeded on a changed page, want an error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s error = %q, want it to mention %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestRun(t *testing.T) {
	// The report of a tier where every pin sits on a maintained line.
	maintainedReport := []string{
		"forgejo: pinned 15, maintained 17 (latest), 15 (lts) (measured)",
		"gitea: pinned 29, maintained 29 (current), 28.5 (previous) (measured)",
		"gitlab: pinned 19.6, maintained 19.7 (bug and security fixes), 19.6 (security fixes), 19.5 (security fixes) (measured)",
	}
	// The stale report of a tier whose Forgejo pin fell out of maintenance.
	forgejoStale := "forgejo: pinned 11 is not maintained upstream, maintained 17 (latest), 15 (lts) (measured)\n"
	for _, tc := range []struct {
		name      string
		tags      [3]string // the forgejo, gitea and gitlab pin tags, empty for unpinned
		status    int
		wantOut   []string
		wantErr   string
		wantStale string
	}{
		{name: "every pin maintained", tags: [3]string{"15", "29", "19.6.4-ce.0"}, status: 0, wantOut: maintainedReport},
		{
			name:   "one pin stale",
			tags:   [3]string{"11", "29", "19.6.4-ce.0"},
			status: 0,
			wantOut: []string{
				"forgejo: pinned 11 is not maintained upstream, maintained 17 (latest), 15 (lts) (measured)",
				// The maintained gitea pin must not be flagged with it.
				"gitea: pinned 29, maintained 29 (current), 28.5 (previous) (measured)",
			},
			wantStale: forgejoStale,
		},
		{name: "a pin missing from the workflows", tags: [3]string{"15", "29", ""}, status: 1, wantErr: "no digest pin for gitlab/gitlab-ce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveAllFixtures(t)
			root := writeWorkflows(t, tc.tags[0], tc.tags[1], tc.tags[2])
			stalePath := filepath.Join(t.TempDir(), "stale")
			var out, errOut strings.Builder
			if status := run(root, stalePath, &out, &errOut); status != tc.status {
				t.Fatalf("run() = %d, want %d; output:\n%s%s", status, tc.status, out.String(), errOut.String())
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(out.String(), want) {
					t.Errorf("run() output missing %q, got:\n%s", want, out.String())
				}
			}
			if tc.wantErr != "" && !strings.Contains(errOut.String(), tc.wantErr) {
				t.Errorf("run() stderr missing %q, got:\n%s", tc.wantErr, errOut.String())
			}
			// When the check ran, the stale report holds the
			// unmaintained-pin lines and nothing else, so the filing
			// job quotes only them; when it failed it writes no file.
			if tc.status == 0 {
				staleReport, err := os.ReadFile(stalePath)
				if err != nil {
					t.Fatal(err)
				}
				if string(staleReport) != tc.wantStale {
					t.Errorf("the stale report = %q, want %q", staleReport, tc.wantStale)
				}
			}
		})
	}
}

func TestRunUnreachableUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(forbid))
	t.Cleanup(srv.Close)
	serveUpstreams(t, srv.URL, srv.URL, srv.URL)
	root := writeWorkflows(t, "15", "29", "19.6.4-ce.0")
	var out, errOut strings.Builder
	if status := run(root, "", &out, &errOut); status != 1 {
		t.Fatalf("run() = %d, want 1; output:\n%s%s", status, out.String(), errOut.String())
	}
}

// forbid answers every request with HTTP 403, standing in for an upstream
// host the check cannot read.
func forbid(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusForbidden)
}
