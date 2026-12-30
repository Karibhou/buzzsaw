// Package forges selects a merge queue adapter by name, so the CLI and the
// server accept one --forge flag for every supported host.
package forges

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghtoken"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgejo"
	"github.com/hivecommons/buzzsaw/internal/mergeq/github"
	"github.com/hivecommons/buzzsaw/internal/mergeq/gitlab"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
)

// Supported forge names.
const (
	GitHub  = "github"
	Forgejo = "forgejo"
	Gitea   = "gitea"
	GitLab  = "gitlab"
)

// URLEnv is the environment variable that supplies the API base URL when no
// flag does; it applies to every forge.
const URLEnv = "BUZZSAW_FORGE_URL"

// Names lists the accepted values of --forge.
func Names() []string { return []string{GitHub, Forgejo, Gitea, GitLab} }

// Options are the forge-independent settings.
type Options struct {
	Forge    string
	Repo     string // owner/name (GitLab: group/subgroup/project)
	APIURL   string
	Token    string
	DryRun   bool
	Labels   policy.Labels
	Priority map[string]int
	// GitHub only: head branch prefixes kept out of the queue (nil = sync/, topup/) and fork admission.
	ExcludeBranches []string
	AllowForks      bool
	// TokenSource (GitHub only) replaces Token with refreshing App tokens.
	TokenSource func(context.Context) (string, error)
	// Log receives adapter diagnostics for every forge: one line per
	// retried response, a spent retry budget, or the start of a long
	// rate-limit wait.
	Log func(format string, args ...any)
	// ListCacheTTL (Forgejo and Gitea only) is how long one open pull request list is shared between callers.
	ListCacheTTL time.Duration
	// GitMerge (Forgejo and Gitea only) builds batches with git instead of scratch pull requests.
	GitMerge bool
}

// DefaultTokenEnv is the token variable consulted when none is named.
func DefaultTokenEnv(name string) string {
	switch strings.ToLower(name) {
	case Forgejo:
		return "FORGEJO_TOKEN"
	case Gitea:
		return "GITEA_TOKEN"
	case GitLab:
		return "GITLAB_TOKEN"
	}
	return "GITHUB_TOKEN"
}

// ResolveToken returns the API token for forge name. An explicit env (from
// --token-env) is read as is. Without one, the GitHub forge resolves through
// the shared ghtoken contract for the host of apiURL: GITHUB_TOKEN first, so
// a queue inside GitHub Actions keeps the workflow token, then GH_TOKEN, then
// `gh auth token --hostname <host>`, the same fallback the measure, serve and
// unstick commands use. Naming the host (default github.com) keeps the
// fallback on the credential for the instance the queue calls, so a GH_HOST
// pointing elsewhere cannot hand it one for a different host. Other forges
// read their DefaultTokenEnv. err is set when no token was found, and the
// caller decides whether to go on unauthenticated.
func ResolveToken(name, env, apiURL string) (string, error) {
	if env == "" && (name == "" || strings.EqualFold(name, GitHub)) {
		return ghtoken.ResolveForURL(apiURL, ghtoken.GitHubTokenEnv, ghtoken.GHTokenEnv)
	}
	if env == "" {
		env = DefaultTokenEnv(name)
	}
	if t := strings.TrimSpace(os.Getenv(env)); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("no API token: %s is not set", env)
}

// ResolveURL returns the flag value, else the environment fallback.
func ResolveURL(flag string) string {
	if flag != "" {
		return flag
	}
	return os.Getenv(URLEnv)
}

// Open builds the adapter for o.Forge (default github).
func Open(o Options) (forge.Forge, error) {
	if o.Repo == "" {
		return nil, fmt.Errorf("-repo is required")
	}
	url := ResolveURL(o.APIURL)
	switch strings.ToLower(o.Forge) {
	case "", GitHub:
		return github.New(github.Config{BaseURL: url, Token: o.Token, Repo: o.Repo, QueueLabel: o.Labels.Queue,
			AdmitLabels: o.Labels.AdmitAll, AdmitAnyLabels: o.Labels.AdmitAny,
			RequiredChecks: o.Labels.RequiredChecks, HoldLabels: o.Labels.Hold,
			PriorityLabels: o.Labels.Priority, DryRun: o.DryRun, Log: o.Log,
			ExcludeBranchPrefixes: o.ExcludeBranches, AllowForks: o.AllowForks, TokenSource: o.TokenSource}), nil
	case Forgejo, Gitea:
		if url == "" {
			return nil, fmt.Errorf("%s needs an API base URL (-api-url or %s), for example https://host/api/v1", o.Forge, URLEnv)
		}
		return forgejo.New(forgejo.Config{Kind: strings.ToLower(o.Forge), BaseURL: url, Token: o.Token, Repo: o.Repo,
			Labels: o.Labels, DryRun: o.DryRun, Log: o.Log, ListCacheTTL: o.ListCacheTTL, GitMerge: o.GitMerge}), nil
	case GitLab:
		return gitlab.New(gitlab.Config{BaseURL: url, Token: o.Token, Repo: o.Repo, Labels: o.Labels, DryRun: o.DryRun, Log: o.Log}), nil
	}
	return nil, fmt.Errorf("unknown forge %q (want one of %s)", o.Forge, strings.Join(Names(), ", "))
}
