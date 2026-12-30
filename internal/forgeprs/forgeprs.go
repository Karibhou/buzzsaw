// Package forgeprs reads PR state from forges other than GitHub, against the
// Forgejo and Gitea v1 REST API (Codeberg and self-hosted instances alike,
// the two hosts share the API). It serves the PR half of the ci.Adapter
// contract that the Tekton adapter delegates, merged state and changed files
// (see internal/tekton.PRSource); internal/app wires it in as that delegate
// for --pr-source forgejo and gitea.
package forgeprs

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/mergeq/restclient"
)

// Listing behavior constants: the file-list page size (50 is the server cap
// on Forgejo and Gitea) and the page ceiling one files call may follow, so a
// pathological PR cannot pin the request.
const (
	filePageSize = 50
	maxFilePages = 50
)

// stateClosed marks a pull request whose state is final: merged or refused,
// it never changes again, so the first read can cache it.
const stateClosed = "closed"

// Cache key formats. The keys carry the API host as well as the repository,
// because the same OWNER/REPO exists on many hosts, and a prefix of their
// own so they never collide with the GitHub adapter's cache entries when one
// directory serves both.
const (
	prCacheKey    = "forgepr/%s/%s/pr/%d"
	filesCacheKey = "forgepr/%s/%s/files/%d"
)

// Cache stores final PR state between calls; it is the shared disk cache
// shape (internal/diskcache), so one cache directory serves every backend.
type Cache = diskcache.Cache

// The forgepr key prefix and its /metrics label, registered with the disk
// cache so this package owns its own surface instead of the cache knowing
// the prefix.
func init() {
	diskcache.RegisterSurface("forgepr/", "forgepr")
}

// pullRequest is the Forgejo and Gitea pull response, as far as the source
// reads it: the state (open or closed, and closed is final) and the merged
// verdict.
type pullRequest struct {
	State  string `json:"state"`
	Merged bool   `json:"merged"`
}

// Config selects the repository. BaseURL is the API root, for example
// https://codeberg.org/api/v1 or https://git.example.com/api/v1.
type Config struct {
	// Kind names the forge in errors: "forgejo" (default) or "gitea". The
	// two hosts share the v1 API this package reads; the name is diagnostic
	// only.
	Kind    string
	BaseURL string
	Token   string
	Repo    string // owner/name
	HTTP    *http.Client
	Cache   Cache
}

// Source reads PR state from one Forgejo or Gitea repository.
type Source struct {
	repo  string
	scope string
	api   restclient.Client
	cache Cache
}

// New builds the source for repo ("owner/name"). A missing BaseURL fails
// here, before any request is made.
func New(c Config) (*Source, error) {
	kind := c.Kind
	if kind == "" {
		kind = "forgejo"
	}
	if c.BaseURL == "" {
		return nil, fmt.Errorf("%s: PR state needs an API base URL, for example https://host/api/v1", kind)
	}
	cache := c.Cache
	if cache == nil {
		cache = diskcache.NopCache{}
	}
	cl := restclient.Client{BaseURL: strings.TrimRight(c.BaseURL, "/") + "/repos/" + c.Repo, HTTP: c.HTTP}
	if c.Token != "" {
		cl.HeaderName, cl.HeaderVal = "Authorization", "token "+c.Token
	}
	return &Source{repo: c.Repo, scope: cacheScope(c.BaseURL), api: cl, cache: cache}, nil
}

// cacheScope namespaces cache entries by API host, so the same OWNER/REPO on
// two hosts never shares PR state.
func cacheScope(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimRight(baseURL, "/")
}

// PullRequest returns merge state for a PR. A closed PR is final, so the
// first read caches it and later reads never touch the forge again.
func (s *Source) PullRequest(ctx context.Context, number int) (ci.PullRequest, error) {
	key := fmt.Sprintf(prCacheKey, s.scope, s.repo, number)
	var d pullRequest
	if s.cache.Load(key, &d) {
		return ci.PullRequest{Number: number, Merged: d.Merged}, nil
	}
	if err := s.get(ctx, "/pulls/"+strconv.Itoa(number), &d); err != nil {
		return ci.PullRequest{}, err
	}
	if d.State == stateClosed {
		s.cache.Save(key, d)
	}
	return ci.PullRequest{Number: number, Merged: d.Merged}, nil
}

// PullRequestFiles returns the paths changed by a PR, paged through the
// forge file list and cached after the first read.
func (s *Source) PullRequestFiles(ctx context.Context, number int) ([]string, error) {
	key := fmt.Sprintf(filesCacheKey, s.scope, s.repo, number)
	var files []string
	if s.cache.Load(key, &files) {
		return files, nil
	}
	var err error
	if files, err = s.files(ctx, number); err != nil {
		return nil, err
	}
	s.cache.Save(key, files)
	return files, nil
}

// files pages through one pull request's file list until a short page ends
// it, at most maxFilePages pages of filePageSize paths.
func (s *Source) files(ctx context.Context, number int) ([]string, error) {
	var out []string
	for page := 1; page <= maxFilePages; page++ {
		var d []struct {
			Filename string `json:"filename"`
		}
		q := url.Values{"limit": {strconv.Itoa(filePageSize)}, "page": {strconv.Itoa(page)}}
		if err := s.get(ctx, "/pulls/"+strconv.Itoa(number)+"/files?"+q.Encode(), &d); err != nil {
			return nil, err
		}
		for _, f := range d {
			out = append(out, f.Filename)
		}
		if len(d) < filePageSize {
			return out, nil
		}
	}
	return out, nil
}

// get reads one API path into out.
func (s *Source) get(ctx context.Context, path string, out any) (err error) {
	_, err = s.api.Do(ctx, http.MethodGet, path, nil, out)
	return
}
