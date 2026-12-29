package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
)

// sourceFlags registers the flags shared by measure and diagnose.
func sourceFlags(fs *flag.FlagSet, s *app.Source) {
	fs.StringVar(&s.Repo, "repo", "", "repository as OWNER/REPO (required)")
	fs.StringVar(&s.Since, "since", "", "window start, YYYY-MM-DD or RFC3339 (default: until minus 24h)")
	fs.StringVar(&s.Until, "until", "", "window end, YYYY-MM-DD or RFC3339 (default: now)")
	fs.StringVar(&s.Branch, "branch", "", "only PRs targeting this base branch (default: all)")
	fs.IntVar(&s.MaxPages, "max-pages", 0, "max run-list pages of 100 (default 50)")
	fs.StringVar(&s.CacheDir, "cache-dir", "", "cache directory (default: user cache dir)")
	fs.BoolVar(&s.NoCache, "no-cache", false, "disable the local cache")
	fs.StringVar(&s.Backend, "adapter", "github-actions", "CI backend: github-actions or tekton")
	fs.StringVar(&s.Kubeconfig, "kubeconfig", "", "kubeconfig path for the tekton adapter (default: KUBECONFIG, ~/.kube/config, or in-cluster)")
	fs.StringVar(&s.Namespace, "namespace", "", "Tekton namespace for the tekton adapter (default: kubeconfig context, else default)")
}

// signalContext cancels on SIGINT and SIGTERM. SIGTERM is what a Kubernetes
// rollout or node drain sends; without it registered, the runtime's default
// action exits the process at once and serve's drain of in-flight requests
// never runs.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func now() time.Time { return time.Now().UTC() }

// waitInterval sleeps for seconds, and reports false if ctx ended first.
func waitInterval(ctx context.Context, seconds int) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Duration(seconds) * time.Second):
		return true
	}
}
