package forgeprs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/tekton"
)

// The source satisfies the delegate contract the Tekton adapter types.
var _ tekton.PRSource = (*Source)(nil)

// fakeForge serves the two pull request endpoints the source reads and
// counts the requests it saw, so tests can pin caching and paging.
type fakeForge struct {
	mu       sync.Mutex
	served   []string
	auth     string
	pull     string   // body of /repos/o/r/pulls/N
	files    []string // paths the file list serves
	pageSize int
}

func (f *fakeForge) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1")
		f.mu.Lock()
		f.served = append(f.served, path+"?"+r.URL.RawQuery)
		f.auth = r.Header.Get("Authorization")
		f.mu.Unlock()
		switch {
		case path == "/repos/o/r/pulls/7":
			fmt.Fprint(w, f.pull)
		case path == "/repos/o/r/pulls/7/files":
			q := r.URL.Query()
			if q.Get("limit") != "50" {
				t.Errorf("files page limit = %q, want 50", q.Get("limit"))
			}
			var page int
			fmt.Sscanf(q.Get("page"), "%d", &page)
			from := (page - 1) * f.pageSize
			if from < 0 || from >= len(f.files) {
				fmt.Fprint(w, `[]`)
				return
			}
			to := min(from+f.pageSize, len(f.files))
			var b strings.Builder
			b.WriteByte('[')
			for i, name := range f.files[from:to] {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"filename":%q}`, name)
			}
			b.WriteByte(']')
			fmt.Fprint(w, b.String())
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// snapshot reads the fake's recorded state under its lock.
func (f *fakeForge) snapshot() (served []string, auth string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.served), f.auth
}

func (f *fakeForge) requests() []string {
	served, _ := f.snapshot()
	return served
}

func (f *fakeForge) authorization() string {
	_, auth := f.snapshot()
	return auth
}

// TestPullRequest table-tests merged state: a merged PR, a closed unmerged
// one (final, so cached after the first read) and an open one (never final,
// so never cached).
func TestPullRequest(t *testing.T) {
	tests := []struct {
		name       string
		pull       string
		wantMerged bool
		wantReads  int
	}{
		{"merged", `{"state":"closed","merged":true,"merged_at":"2026-12-20T10:00:00Z"}`, true, 1},
		{"closed unmerged", `{"state":"closed","merged":false}`, false, 1},
		{"open", `{"state":"open","merged":false}`, false, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeForge{pull: tt.pull}
			srv := httptest.NewServer(f.handler(t))
			defer srv.Close()
			s, err := New(Config{Kind: "forgejo", BaseURL: srv.URL + "/api/v1", Token: "tok", Repo: "o/r",
				Cache: diskcache.DirCache{Dir: t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			pr, err := s.PullRequest(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if pr.Number != 7 || pr.Merged != tt.wantMerged {
				t.Fatalf("pull request = %+v, want merged=%v", pr, tt.wantMerged)
			}
			if got := f.authorization(); got != "token tok" {
				t.Errorf("Authorization = %q, want the forge token", got)
			}
			pr, err = s.PullRequest(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if pr.Merged != tt.wantMerged {
				t.Fatalf("second read = %+v, want merged=%v", pr, tt.wantMerged)
			}
			if got := len(f.requests()); got != tt.wantReads {
				t.Errorf("%d API reads for two calls on a %s PR, want %d", got, tt.name, tt.wantReads)
			}
		})
	}
}

// TestPullRequestFiles pins the file list: pages of 50 are followed until a
// short page, and the list is cached after the first read.
func TestPullRequestFiles(t *testing.T) {
	var names []string
	for i := 0; i < 120; i++ {
		names = append(names, fmt.Sprintf("file%03d", i))
	}
	f := &fakeForge{pull: `{}`, files: names, pageSize: 50}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	s, err := New(Config{BaseURL: srv.URL + "/api/v1", Repo: "o/r", Cache: diskcache.DirCache{Dir: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	files, err := s.PullRequestFiles(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 120 || files[0] != names[0] || files[119] != names[119] {
		t.Fatalf("got %d files, want 120 with the first and last in order", len(files))
	}
	var pages int
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "/repos/o/r/pulls/7/files?") {
			pages++
		}
	}
	if pages != 3 { // 50 + 50 + 20: the short third page ends the listing
		t.Errorf("%d file pages read, want 3", pages)
	}
	files, err = s.PullRequestFiles(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 120 {
		t.Fatalf("cached read returned %d files, want 120", len(files))
	}
	if got := len(f.requests()); got != 3 {
		t.Errorf("%d API reads after two calls, want 3 (three pages, then the cache)", got)
	}
}

// TestNewRequiresBaseURL pins that a missing API root fails at construction
// with the forge named.
func TestNewRequiresBaseURL(t *testing.T) {
	_, err := New(Config{Kind: "gitea", Repo: "o/r"})
	if err == nil {
		t.Fatal("want an error naming the missing API base URL")
	}
	for _, want := range []string{"gitea", "API base URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q named", err, want)
		}
	}
}

// TestCacheScopeKeysByHost pins that the same OWNER/REPO on two hosts keeps
// separate cache entries: a read against one host never serves the other's
// state.
func TestCacheScopeKeysByHost(t *testing.T) {
	cache := diskcache.DirCache{Dir: t.TempDir()}
	one := &fakeForge{pull: `{"state":"closed","merged":true}`}
	srvOne := httptest.NewServer(one.handler(t))
	defer srvOne.Close()
	two := &fakeForge{pull: `{"state":"closed","merged":false}`}
	srvTwo := httptest.NewServer(two.handler(t))
	defer srvTwo.Close()
	s1, err := New(Config{BaseURL: srvOne.URL + "/api/v1", Repo: "o/r", Cache: cache})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.PullRequest(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	s2, err := New(Config{BaseURL: srvTwo.URL + "/api/v1", Repo: "o/r", Cache: cache})
	if err != nil {
		t.Fatal(err)
	}
	pr, err := s2.PullRequest(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Merged {
		t.Fatal("the second host served the first host's cached merge state")
	}
	if got := len(two.requests()); got != 1 {
		t.Errorf("the second host saw %d reads, want 1 (no cache sharing)", got)
	}
}

// TestForgePRSurfaceRegistered covers this package's half of the surface
// registry through a full read: PR state fetched through a disk cache is
// counted under the forgepr label in /metrics (a miss on the first read, a
// hit on the cached second read) rather than landing under "other". The
// counters are process-wide, so the assertion compares snapshots from
// before and after the two reads.
func TestForgePRSurfaceRegistered(t *testing.T) {
	f := &fakeForge{pull: `{"state":"closed","merged":true}`}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	s, err := New(Config{BaseURL: srv.URL + "/api/v1", Repo: "o/r", Cache: diskcache.DirCache{Dir: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	before := diskcache.ReadCacheStats()
	for range 2 {
		if _, err := s.PullRequest(context.Background(), 7); err != nil {
			t.Fatal(err)
		}
	}
	after := diskcache.ReadCacheStats()
	if want := before.Misses["forgepr"] + 1; after.Misses["forgepr"] != want {
		t.Errorf("misses under forgepr = %d after the reads, want %d", after.Misses["forgepr"], want)
	}
	if want := before.Hits["forgepr"] + 1; after.Hits["forgepr"] != want {
		t.Errorf("hits under forgepr = %d after the reads, want %d", after.Hits["forgepr"], want)
	}
}
