// Package server exposes measure, diagnose and size as a small read-only JSON API.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/procmetrics"
	"github.com/hivecommons/buzzsaw/internal/repostats"
	"github.com/hivecommons/buzzsaw/internal/size"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

const (
	// DefaultAddr binds to localhost only; the API can spend GitHub rate limit.
	DefaultAddr    = "127.0.0.1:8088"
	readTimeout    = 10 * time.Second
	writeTimeout   = 10 * time.Minute
	requestTimeout = 9 * time.Minute
	// maxPagesCap bounds the client-controlled max_pages parameter. The API
	// is unauthenticated and every page is a GitHub API call on the server
	// token, so an unbounded value lets one request pin the request timeout
	// and drain the shared rate limit. Twice the adapter default of 50.
	maxPagesCap = 100
	// replayPRsCap bounds the client-controlled replay_prs parameter the
	// same way: every replayed PR costs one PullRequestFiles call on the
	// server token, so an unbounded value lets one request pin the request
	// timeout and drain the shared rate limit. Twice the diagnose default
	// of 200.
	replayPRsCap = 400
)

// drainTimeout is the budget in-flight requests get to finish once Serve
// starts shutting down: requestTimeout plus a margin for writing the
// response, so a SIGTERM from an image rollout or node drain never aborts a
// request the API contract itself permits (the memoized /v1/unstick and
// /v1/loop computations are documented to run minutes). The Deployment in
// deploy/buzzsaw-serve.yaml sets terminationGracePeriodSeconds to the same
// 600 seconds, so the kubelet waits the drain out instead of SIGKILLing
// mid-request. Tests may lower it.
var drainTimeout = requestTimeout + time.Minute

// repoPattern limits repo to two GitHub path segments before it reaches an adapter.
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

// basePattern limits base to branch-name characters before it reaches an
// adapter. Branch names nest across single slashes (fix/123-thing), so slash
// separated segments are allowed, but empty segments and every character that
// could steer an adapter URL off the intended ref endpoint (query and fragment
// metacharacters, spaces, percent escapes) are rejected; dot segments are
// rejected by validateBase.
var basePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)

// Backend is what the handlers call. Tests substitute a fake.
type Backend struct {
	Measure  func(ctx context.Context, s app.Source) (measure.Report, error)
	Diagnose func(ctx context.Context, s app.Source, o diagnose.Options) (diagnose.Diagnosis, error)
	Panel    func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error)
	Unstick  func(ctx context.Context, q UnstickQuery) (unstick.Report, error)
	Loop     func(ctx context.Context, q UnstickQuery) (loop.Report, error)
	// RepoStats aggregates the learned per-repository stage durations; repos
	// nil means every repository recorded. Reading it never calls the forge.
	RepoStats func(repos []string, now time.Time) repostats.Doc
}

// LiveBackend uses the real adapters selected by base: the backend
// (github-actions or tekton), its PR source and the cache location come from
// serve's configuration, while each request supplies the repository and
// window through the query. base.CacheDir may be empty. Unstick and loop
// still read the GitHub forge (docs/forges.md).
func LiveBackend(base app.Source) Backend {
	with := func(s app.Source) app.Source {
		s.Backend, s.Kubeconfig, s.Namespace = base.Backend, base.Kubeconfig, base.Namespace
		s.PRSource, s.ForgeURL, s.TokenEnv = base.PRSource, base.ForgeURL, base.TokenEnv
		s.CacheDir, s.NoCache = base.CacheDir, base.NoCache
		return s
	}
	return Backend{
		Measure: func(ctx context.Context, s app.Source) (measure.Report, error) {
			return app.Measure(ctx, with(s), time.Now().UTC())
		},
		Diagnose: func(ctx context.Context, s app.Source, o diagnose.Options) (diagnose.Diagnosis, error) {
			return app.Diagnose(ctx, with(s), time.Now().UTC(), o)
		},
		Panel: func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error) {
			return app.Panel(ctx, with(s), time.Now().UTC(), o)
		},
		Unstick: liveUnstick(base.CacheDir, base.NoCache, base.ForgeURL),
		Loop:    liveLoop(base.CacheDir, base.NoCache, base.ForgeURL),
		RepoStats: func(repos []string, now time.Time) repostats.Doc {
			return app.RepoStatsView(base, repos, now)
		},
	}
}

// New returns the HTTP handler.
func New(b Backend, opts ...Option) http.Handler {
	var pc *panelCache
	for _, o := range opts {
		o(&pc)
	}
	if pc != nil {
		pc.seed(b)
	}
	uc := &memo[UnstickQuery, unstick.Report]{ttl: unstick.TTL(), max: MemoCacheMax()}
	lc := &memo[UnstickQuery, loop.Report]{ttl: unstick.TTL(), max: MemoCacheMax()}
	mux := http.NewServeMux()
	st := &reqStats{}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	// /readyz fails when every counted panel is stale, for example after the
	// token is revoked or the rate limit is spent (see panelCache.ready). It
	// reads the panel cache only, so a probe never spends GitHub rate limit.
	// The body carries no upstream error text; /v1/panel reports last_error
	// per panel.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if pc != nil {
			if !pc.ready() {
				http.Error(w, "not ready: every counted panel is stale or failing to refresh", http.StatusServiceUnavailable)
				return
			}
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		st.write(w)
		uc.write(w, "unstick")
		lc.write(w, "loop")
		writeRateBudget(w)
		writeGithubRetries(w)
		writeCacheStats(w)
		procmetrics.Write(w)
		if pc == nil {
			return
		}
		pc.writeHealth(w)
		mw := panel.NewMetricsWriter(w)
		for _, p := range pc.panels() {
			mw.WritePanel(p)
		}
	})
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		spec, err := Spec()
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(spec)
	})
	mux.HandleFunc("GET /v1/measure", func(w http.ResponseWriter, r *http.Request) {
		src, err := sourceFrom(r.URL.Query())
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		rep, err := b.Measure(ctx, src)
		respond(w, rep, err)
	})
	mux.HandleFunc("GET /v1/diagnose", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		src, err := sourceFrom(q)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		var opts diagnose.Options
		if opts.ReplayPRs, err = replayPRsParam(q); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if opts.MinSamples, err = intParam(q, "min_samples"); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if opts.CacheCapGB, opts.CacheOverageUSD, err = cacheParams(q); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		format := q.Get("format")
		if format != "" && format != "json" && format != "issues" {
			fail(w, http.StatusBadRequest, fmt.Errorf("unknown format %q", format))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		d, err := b.Diagnose(ctx, src, opts)
		if err == nil && format == "issues" {
			respond(w, d.Issues(), nil)
			return
		}
		respond(w, d, err)
	})
	mux.HandleFunc("GET /v1/panel", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		src, err := sourceFrom(q)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		var opts diagnose.Options
		if opts.ReplayPRs, err = replayPRsParam(q); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if opts.MinSamples, err = intParam(q, "min_samples"); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if pc != nil {
			respond(w, pc.get(b, panelKey(src, opts), src, opts), nil)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		p, err := b.Panel(ctx, src, opts)
		respond(w, p, err)
	})
	mux.HandleFunc("GET /v1/repo-stats", func(w http.ResponseWriter, r *http.Request) {
		if b.RepoStats == nil {
			fail(w, http.StatusNotImplemented, fmt.Errorf("repo stats are not available on this backend"))
			return
		}
		// The repo filter can be repeated; each value must name one
		// repository before it reaches the store.
		var repos []string
		seen := map[string]bool{}
		for _, v := range r.URL.Query()["repo"] {
			if err := validateRepo(v); err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
			if !seen[v] {
				seen[v] = true
				repos = append(repos, v)
			}
		}
		// Without a filter the answer covers the configured repositories;
		// without configured repositories, every repository recorded.
		if len(repos) == 0 && pc != nil {
			repos = pc.configuredRepos()
		}
		doc := b.RepoStats(repos, time.Now().UTC())
		// A repository whose refresh fails keeps its last figures with their
		// as_of and the error, so one failure does not hide the others.
		if pc != nil {
			errs := pc.lastErrors()
			for i := range doc.Repos {
				doc.Repos[i].Error = errs[doc.Repos[i].Repo]
			}
		}
		respond(w, doc, nil)
	})
	mux.HandleFunc("GET /v1/unstick", func(w http.ResponseWriter, r *http.Request) {
		uq, err := unstickQuery(r.URL.Query())
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		rep, err := uc.get(ctx, uq, b.Unstick)
		respond(w, rep, err)
	})
	mux.HandleFunc("GET /v1/loop", func(w http.ResponseWriter, r *http.Request) {
		uq, err := unstickQuery(r.URL.Query())
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if b.Loop == nil {
			fail(w, http.StatusNotImplemented, fmt.Errorf("loop status is not available on this backend"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		rep, err := lc.get(ctx, uq, b.Loop)
		respond(w, rep, err)
	})
	mux.HandleFunc("GET /v1/size", func(w http.ResponseWriter, r *http.Request) {
		p, tier, err := sizeParams(r.URL.Query())
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		res, err := size.Compute(p)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		res.Tier = tier
		respond(w, res, nil)
	})
	return instrument(mux, st)
}

// Serve runs the server until ctx is cancelled.
func Serve(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: readTimeout, WriteTimeout: writeTimeout}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		logger.Error("listen failed", "error", err)
		return err
	case <-ctx.Done():
		return drain(srv)
	}
}

// drain shuts the server down, giving in-flight requests drainTimeout to
// finish. Shutdown aborts nothing on its own: it only stops accepting new
// connections and waits, so as long as the budget covers the request budget
// the shutdown that ends the process is what a caller sees, not a severed
// connection. Only a budget spent while a request is still in flight
// reports context.DeadlineExceeded.
func drain(srv *http.Server) error {
	sctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	err := srv.Shutdown(sctx)
	if err != nil {
		logger.Error("shutdown failed", "error", err)
	}
	return err
}

func sourceFrom(q url.Values) (app.Source, error) {
	s := app.Source{Repo: q.Get("repo"), Since: q.Get("since"), Until: q.Get("until"), Branch: q.Get("branch")}
	if err := validateRepo(s.Repo); err != nil {
		return s, err
	}
	var err error
	if s.MaxPages, err = intParam(q, "max_pages"); err != nil {
		return s, err
	}
	if s.MaxPages > maxPagesCap {
		return s, fmt.Errorf("max_pages must be at most %d", maxPagesCap)
	}
	// min_samples gates the measure change CI split; diagnose and the panel
	// read the same parameter into their own options for rule firing.
	if s.MinSamples, err = intParam(q, "min_samples"); err != nil {
		return s, err
	}
	return s, nil
}

// replayPRsParam reads the replay_prs query parameter of the diagnose and
// panel routes, bounding it the way sourceFrom bounds max_pages.
func replayPRsParam(q url.Values) (int, error) {
	n, err := intParam(q, "replay_prs")
	if err != nil {
		return 0, err
	}
	if n > replayPRsCap {
		return 0, fmt.Errorf("replay_prs must be at most %d", replayPRsCap)
	}
	return n, nil
}

func validateRepo(repo string) error {
	if repo == "" {
		return fmt.Errorf("repo is required")
	}
	if !repoPattern.MatchString(repo) || strings.Contains(repo, "..") || strings.HasSuffix(repo, "/.") {
		return fmt.Errorf("repo must be OWNER/REPO")
	}
	return nil
}

// validateBase rejects base values that could steer the adapter's
// authenticated GitHub request off the /repos/OWNER/REPO/git/ref/heads/
// endpoint it is meant to read. The empty case never reaches it:
// unstickQuery applies the main default first.
func validateBase(base string) error {
	if !basePattern.MatchString(base) || strings.Contains(base, "..") {
		return fmt.Errorf("base must be a branch name")
	}
	return nil
}

func intParam(q url.Values, name string) (int, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s %q", name, v)
	}
	return n, nil
}

// cacheParams reads the diagnose cache tunables; zero means the default.
func cacheParams(q url.Values) (capGB, overageUSD float64, err error) {
	if capGB, err = floatParam(q, "cache_cap_gb"); err != nil {
		return 0, 0, err
	}
	overageUSD, err = floatParam(q, "cache_overage_usd")
	return capGB, overageUSD, err
}

func floatParam(q url.Values, name string) (float64, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid %s %q", name, v)
	}
	return f, nil
}

func sizeParams(q url.Values) (size.Params, string, error) {
	merges := 250_000.0
	if v := q.Get("merges_per_year"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return size.Params{}, "", fmt.Errorf("invalid merges_per_year %q", v)
		}
		merges = f
	}
	tier := q.Get("tier")
	if tier == "" {
		tier = size.TierFor(merges)
	}
	p, err := size.Preset(tier)
	if err != nil {
		return p, tier, err
	}
	if q.Has("merges_per_year") {
		p.MergesPerYear = merges
	}
	targets := map[string]*float64{
		"peak_factor": &p.PeakFactor, "heads_per_pr": &p.HeadsPerPR, "min_per_head": &p.MinPerHead, "runner_cpu": &p.RunnerCPU,
		"runner_mem_gib": &p.RunnerMemGiB, "node_cpu": &p.NodeCPU, "node_mem_gib": &p.NodeMemGiB, "queue_wait_min": &p.QueueWaitMin,
		"h1": &p.H1, "m1": &p.M1, "m2": &p.M2, "batch": &p.Batch, "pass_rate": &p.PassRate, "utilization": &p.Utilization,
		"node_cost_hr": &p.NodeCostHr, "ci_wall_min": &p.CIWallMin, "stale_prob": &p.StaleProb, "donor_share": &p.DonorShare,
	}
	for name, dst := range targets {
		if v := q.Get(name); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return p, tier, fmt.Errorf("invalid %s %q", name, v)
			}
			*dst = f
		}
	}
	if n, err := intParam(q, "runners_per_node"); err != nil {
		return p, tier, err
	} else if n > 0 {
		p.RunnersPerNode = n
	}
	return p, tier, nil
}

// respond writes v as the response body. The value is encoded into a buffer
// first: json.Encoder refuses values an input slipped past validation (Inf,
// NaN), and encoding straight to w would commit a 200 whose body is empty or
// truncated with no status signal a client could alert on. A buffer lets the
// failure become a 500 with the standard error body instead.
func respond(w http.ResponseWriter, v any, err error) {
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fail(w, http.StatusInternalServerError, fmt.Errorf("encode response: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(buf.Bytes())
}

// fail writes err as the JSON response body and stashes it on the response
// recorder, so instrument logs the cause next to the status code: the body is
// gone the moment the caller's client disconnects, and without this a 502
// from a spent rate limit, a revoked token or a vanished repository is
// indistinguishable from the log alone.
func fail(w http.ResponseWriter, code int, err error) {
	if rec, ok := w.(*statusRecorder); ok {
		rec.err = err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// unstickQuery parses and validates the query shared by /v1/unstick and /v1/loop.
func unstickQuery(q url.Values) (UnstickQuery, error) {
	uq := UnstickQuery{Repo: q.Get("repo"), Base: q.Get("base"), Profile: q.Get("profile")}
	if err := validateRepo(uq.Repo); err != nil {
		return uq, err
	}
	if uq.Base == "" {
		uq.Base = "main"
	}
	if err := validateBase(uq.Base); err != nil {
		return uq, err
	}
	if uq.Profile == "" {
		uq.Profile = "default"
	}
	_, err := unstick.LoadProfile(uq.Profile)
	return uq, err
}
