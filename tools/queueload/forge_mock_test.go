package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeForgejo answers the queueload client's calls from maps, the way a real
// host would: branches point at shas, a sha has a tree of file paths, PRs get
// numbers, and statuses are recorded per sha. fail maps a "METHOD prefix" to
// an HTTP status the handler returns instead, and failOnce does the same for
// the first matching request only.
type fakeForgejo struct {
	mu       sync.Mutex
	branches map[string]string   // branch name to sha
	trees    map[string][]string // sha to the file paths it holds
	nextID   int
	prCount  int
	prBase   map[int]string
	labels   map[int][]string
	statuses map[string]string
	repos    map[string]bool
	fail     map[string]int
	failOnce map[string]int
}

func newFakeForgejo() *fakeForgejo {
	f := &fakeForgejo{
		branches: map[string]string{}, trees: map[string][]string{},
		prBase: map[int]string{}, labels: map[int][]string{},
		statuses: map[string]string{}, repos: map[string]bool{},
		fail: map[string]int{}, failOnce: map[string]int{},
	}
	f.addBranchLocked("main", nil)
	return f
}

func (f *fakeForgejo) sha() string {
	f.nextID++
	return "sha" + strconv.Itoa(f.nextID)
}

func (f *fakeForgejo) addBranchLocked(name string, paths []string) string {
	s := f.sha()
	f.branches[name] = s
	f.trees[s] = append([]string(nil), paths...)
	return s
}

// addFilesLocked commits one more file to a branch, the way a contents POST
// does, and moves the branch to a fresh sha.
func (f *fakeForgejo) addFilesLocked(branch string, paths ...string) string {
	old, ok := f.branches[branch]
	if !ok {
		return ""
	}
	s := f.sha()
	f.branches[branch] = s
	f.trees[s] = append(append([]string(nil), f.trees[old]...), paths...)
	return s
}

func (f *fakeForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if code, ok := f.fail[r.Method+" "+r.URL.Path]; ok {
		w.WriteHeader(code)
		return
	}
	if code, ok := f.failOnce[r.Method+" "+r.URL.Path]; ok {
		delete(f.failOnce, r.Method+" "+r.URL.Path)
		w.WriteHeader(code)
		return
	}
	dec := json.NewDecoder(r.Body)
	var in map[string]any
	_ = dec.Decode(&in)
	str := func(k string) string {
		if v, ok := in[k].(string); ok {
			return v
		}
		return ""
	}
	write := func(code int, v any) {
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	path := r.URL.Path
	switch {
	case path == "/user/repos" && r.Method == http.MethodPost:
		f.repos[str("name")] = true
		write(http.StatusCreated, map[string]string{"name": str("name")})
	case strings.HasPrefix(path, "/repos/u/r") && strings.Contains(path, "/labels") && strings.Contains(path, "/issues/"):
		write(http.StatusOK, nil)
	case strings.HasPrefix(path, "/repos/u/r/labels"):
		write(http.StatusOK, nil)
	case path == "/repos/u/r" && r.Method == http.MethodPatch:
		if !f.repos["r"] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		write(http.StatusOK, nil)
	case strings.HasPrefix(path, "/repos/u/r/contents/"):
		file := strings.TrimPrefix(path, "/repos/u/r/contents/")
		branch := str("branch")
		if _, ok := f.branches[branch]; !ok || str("content") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.addFilesLocked(branch, file)
		write(http.StatusCreated, nil)
	case path == "/repos/u/r/branches" && r.Method == http.MethodPost:
		// old_ref_name is a branch name or a commit sha: the tool passes the
		// tip sha it just read.
		name, old := str("new_branch_name"), str("old_ref_name")
		base, ok := f.branches[old]
		if !ok {
			base = old // a sha: the tree must exist under it
		}
		if _, ok := f.trees[base]; !ok || name == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.addBranchLocked(name, f.trees[base])
		write(http.StatusCreated, map[string]string{"name": name})
	case strings.HasPrefix(path, "/repos/u/r/branches/") && r.Method == http.MethodGet:
		name := strings.TrimPrefix(path, "/repos/u/r/branches/")
		sha, ok := f.branches[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		write(http.StatusOK, map[string]any{"commit": map[string]string{"id": sha}})
	case strings.HasPrefix(path, "/repos/u/r/git/refs/heads/"):
		prefix := strings.TrimPrefix(path, "/repos/u/r/git/refs/heads/")
		var refs []map[string]any
		for name, sha := range f.branches {
			if strings.HasPrefix(name, prefix) {
				refs = append(refs, map[string]any{"ref": "refs/heads/" + name, "object": map[string]string{"sha": sha}})
			}
		}
		write(http.StatusOK, refs)
	case strings.HasPrefix(path, "/repos/u/r/git/trees/"):
		rest := strings.TrimPrefix(path, "/repos/u/r/git/trees/")
		sha := rest
		paths, ok := f.trees[sha]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("recursive") == "true" {
			perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			if perPage <= 0 {
				perPage = treePage
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page <= 0 {
				page = 1
			}
			lo, hi := (page-1)*perPage, page*perPage
			if lo > len(paths) {
				lo = len(paths)
			}
			if hi > len(paths) {
				hi = len(paths)
			}
			var tree []map[string]string
			for _, p := range paths[lo:hi] {
				tree = append(tree, map[string]string{"path": p, "type": "blob"})
			}
			write(http.StatusOK, map[string]any{"tree": tree})
			return
		}
		// A plain listing names the top-level entries: a directory that
		// holds queued files shows up as path "bad" or "good", which is what
		// the CI emulator reads to pick a status color.
		dirs := map[string]bool{}
		var tree []map[string]string
		for _, p := range paths {
			if seg := strings.SplitN(p, "/", 2)[0]; strings.Contains(p, "/") {
				if !dirs[seg] {
					dirs[seg] = true
					tree = append(tree, map[string]string{"path": seg, "type": "tree"})
				}
			} else {
				tree = append(tree, map[string]string{"path": p, "type": "blob"})
			}
		}
		write(http.StatusOK, map[string]any{"tree": tree})
	case path == "/repos/u/r/pulls" && r.Method == http.MethodPost:
		f.prCount++
		f.prBase[f.prCount] = str("base")
		write(http.StatusCreated, map[string]int{"number": f.prCount})
	case strings.HasPrefix(path, "/repos/u/r/pulls/") && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "/repos/u/r/pulls/"))
		f.prBase[n] = str("base")
		write(http.StatusOK, nil)
	case strings.HasPrefix(path, "/repos/u/r/statuses/"):
		sha := strings.TrimPrefix(path, "/repos/u/r/statuses/")
		f.statuses[sha] = str("state")
		write(http.StatusCreated, nil)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// start serves the fake host and hands back its URL.
func (f *fakeForgejo) start(t *testing.T) string {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}
