// Package forges selects a merge queue adapter by name, so the CLI and the
// server accept one --forge flag for every supported host.
package forges

import (
	"context"
	"fmt"
	"os"
	"slices"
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

// Capability is one part of buzzsaw that needs an adapter per forge.
type Capability string

// Capabilities a forge can have. The values name them in error messages.
const (
	CapQueue    Capability = "queue"
	CapUnstick  Capability = "unstick"
	CapLoop     Capability = "loop"
	CapPRSource Capability = "PR source"
)

// registry records what each forge supports, in the order help text lists
// them. Flag help and validation derive from it, so a new adapter is
// announced by adding its capability here.
var registry = []struct {
	name string
	caps []Capability
}{
	{GitHub, []Capability{CapQueue, CapUnstick, CapLoop, CapPRSource}},
	{Forgejo, []Capability{CapQueue, CapPRSource}},
	{Gitea, []Capability{CapQueue, CapPRSource}},
	{GitLab, []Capability{CapQueue}},
}

// Names lists the forges the merge queue accepts for --forge.
func Names() []string { return Supporting(CapQueue) }

// Supporting lists the forges that have capability c.
func Supporting(c Capability) []string {
	var names []string
	for _, f := range registry {
		if slices.Contains(f.caps, c) {
			names = append(names, f.name)
		}
	}
	return names
}

// Supports reports whether the named forge has capability c. Names are case
// insensitive and an empty name is the default, GitHub.
func Supports(name string, c Capability) bool {
	return slices.Contains(Supporting(c), Normalize(name))
}

// Normalize returns the canonical spelling of a forge name: lower case, with
// GitHub for an empty one.
func Normalize(name string) string {
	if name == "" {
		return GitHub
	}
	return strings.ToLower(name)
}

// CheckFlag validates a --forge value for the command that needs capability
// c. The error tells a forge the command does not cover yet from an unknown
// one, and lists the forges the command honors.
func CheckFlag(name string, c Capability) error {
	supported := strings.Join(Supporting(c), ", ")
	switch {
	case Supports(name, c):
		return nil
	case Supports(name, CapQueue):
		return fmt.Errorf("--forge %s is not supported by %s yet (supported: %s); the merge queue supports it", name, c, supported)
	}
	return fmt.Errorf("unknown --forge %q (want one of %s)", name, supported)
}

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

// Validate rejects per-forge options set for a forge that ignores them (each
// field's comment names its forges). The queue is a write path, so a setting
// the chosen forge would silently drop must fail the run, the same way
// -app-id is GitHub only and CheckFlag names a forge a command does not
// serve: the error names the flag and the forges that honor it. Zero values
// are valid everywhere, so an unset field keeps meaning "forge default". An
// unknown forge name passes, because Open reports it itself.
func (o Options) Validate() error {
	name := Normalize(o.Forge)
	if !slices.Contains(Names(), name) {
		return nil
	}
	for _, c := range []struct {
		flag      string
		set       bool
		honoredBy []string
	}{
		{"-exclude-branches", o.ExcludeBranches != nil, []string{GitHub}},
		{"-allow-forks", o.AllowForks, []string{GitHub}},
		{"-app-id", o.TokenSource != nil, []string{GitHub}},
		{"-list-cache", o.ListCacheTTL != 0, []string{Forgejo, Gitea}},
		{"-git-merge", o.GitMerge, []string{Forgejo, Gitea}},
	} {
		if c.set && !slices.Contains(c.honoredBy, name) {
			return fmt.Errorf("%s is %s only, not %s", c.flag, strings.Join(c.honoredBy, "/"), name)
		}
	}
	return nil
}

// Open builds the adapter for o.Forge (default github).
func Open(o Options) (forge.Forge, error) {
	if o.Repo == "" {
		return nil, fmt.Errorf("-repo is required")
	}
	if err := o.Validate(); err != nil {
		return nil, err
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
