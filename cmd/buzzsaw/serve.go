package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/capacity"
	"github.com/hivecommons/buzzsaw/internal/server"
)

func runServe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", server.DefaultAddr, "listen address (localhost by default; the API spends your GitHub rate limit)")
	cacheDir := fs.String("cache-dir", "", "cache directory (default: user cache dir)")
	noCache := fs.Bool("no-cache", false, "disable the local cache")
	panelCacheMax := fs.Int("panel-cache-max", 0, "maximum cached panel entries, evicting the least recently requested (default 256, env "+server.PanelCacheMaxEnv+")")
	memoCacheMax := fs.Int("memo-cache-max", 0, "maximum memoised results per endpoint (/v1/unstick, /v1/loop), evicting the least recently used (default 256, env "+server.MemoCacheMaxEnv+")")
	fileIssues := fs.Bool("capacity-file-issues", false, "file and update the runner capacity issue in hive (default: dry run, env "+capacity.EnvFileIssues+")")
	issueRepo := fs.String("capacity-issue-repo", "", "repository that receives the capacity issue (default "+capacity.DefaultIssueRepo+", env "+capacity.EnvIssueRepo+")")
	repos := fs.String("repo", os.Getenv(server.ServeRepoEnv), "configured repositories as OWNER/REPO, comma separated: their panels refresh from startup and are the only ones /readyz counts (env "+server.ServeRepoEnv+")")
	var base app.Source
	backendFlags(fs, &base)
	spec := fs.Bool("print-openapi", false, "print the OpenAPI document and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *spec {
		b, err := server.Spec()
		if err != nil {
			fmt.Fprintln(stderr, "serve:", err)
			return 1
		}
		stdout.Write(b)
		return 0
	}
	configured, err := server.ParseRepos(*repos)
	if err != nil {
		fmt.Fprintln(stderr, "serve: --repo:", err)
		return 2
	}
	if err := base.ValidateBackend(); err != nil {
		fmt.Fprintln(stderr, "serve: --adapter:", err)
		return 2
	}
	if *fileIssues {
		os.Setenv(capacity.EnvFileIssues, "true")
	}
	if *issueRepo != "" {
		os.Setenv(capacity.EnvIssueRepo, *issueRepo)
	}
	if *cacheDir == "" {
		*cacheDir = app.DefaultCacheDir()
	}
	base.CacheDir, base.NoCache = *cacheDir, *noCache
	if *panelCacheMax > 0 {
		os.Setenv(server.PanelCacheMaxEnv, strconv.Itoa(*panelCacheMax))
	}
	if *memoCacheMax > 0 {
		os.Setenv(server.MemoCacheMaxEnv, strconv.Itoa(*memoCacheMax))
	}
	ctx, stop := signalContext()
	defer stop()
	fmt.Fprintf(stdout, "buzzsaw serving on http://%s (GET /v1/measure, /v1/diagnose, /v1/panel, /v1/repo-stats, /v1/unstick, /v1/size, /openapi.json)\n", *addr)
	if err := server.Serve(ctx, *addr, server.New(server.LiveBackend(base), server.WithPanelCache(ctx, server.PanelRefreshInterval(), configured...))); err != nil {
		fmt.Fprintln(stderr, "serve:", err)
		return 1
	}
	return 0
}
