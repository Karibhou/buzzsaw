// Package ghtoken is the one GitHub token-resolution contract shared by every
// buzzsaw component that calls the GitHub API: the Actions adapter behind
// measure, diagnose, unstick, loop and serve (internal/ghactions) and the
// merge queue's GitHub forge behind queue run, queue shadow and queue report.
//
// Resolution tries the named environment variables in order and then falls
// back to `gh auth token`. Callers choose only which variables come first, so
// each keeps its documented precedence while sharing the fallback. The
// fallback always names the host the caller will call, passed as a host
// (ResolveForHost), as the host of an API URL (ResolveForURL) or defaulted to
// github.com, so it returns that host's credential and no other.
package ghtoken

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// Environment variables the callers resolve from.
const (
	// GHTokenEnv is the variable gh itself reads first.
	GHTokenEnv = "GH_TOKEN"
	// GitHubTokenEnv is the variable GitHub Actions sets for a workflow.
	GitHubTokenEnv = "GITHUB_TOKEN"
	// DefaultHost is the host every caller that does not name an API URL
	// talks to, and the host the gh fallback resolves for.
	DefaultHost = "github.com"
)

// ghHostEnv is the variable gh uses to select the host it resolves a
// credential for when no --hostname is given.
const ghHostEnv = "GH_HOST"

// ErrNoToken reports that no variable was set and `gh auth token` returned
// nothing usable.
var ErrNoToken = errors.New("no GitHub token")

// ghAuthToken runs `gh auth token --hostname host`. GITHUB_TOKEN and GH_HOST
// are removed from the gh environment: the first so gh reports its stored
// credentials, not a workflow token already considered (or deliberately
// skipped) by the caller, the second so gh cannot re-select a host and hand
// back a credential for an instance the caller never calls. Tests replace it.
var ghAuthToken = func(host string) (string, error) {
	cmd := exec.Command("gh", "auth", "token", "--hostname", host)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, GitHubTokenEnv+"=") || strings.HasPrefix(e, ghHostEnv+"=") {
			continue
		}
		cmd.Env = append(cmd.Env, e)
	}
	out, err := cmd.Output()
	return string(out), err
}

// Resolve returns the first non-blank value of envs, else the output of
// `gh auth token` for DefaultHost. The error wraps ErrNoToken and says how
// to supply one.
func Resolve(envs ...string) (string, error) {
	return ResolveForHost(DefaultHost, envs...)
}

// ResolveForHost is Resolve for callers that name the host they will call:
// the gh fallback asks for that host's credential, and a GH_HOST pointing
// elsewhere cannot change which credential is returned. A blank host means
// DefaultHost.
func ResolveForHost(host string, envs ...string) (string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		host = DefaultHost
	}
	for _, name := range envs {
		if t := strings.TrimSpace(os.Getenv(name)); t != "" {
			return t, nil
		}
	}
	out, gerr := ghAuthToken(host)
	if gerr != nil {
		return "", fmt.Errorf("%w: %s", ErrNoToken, hint(envs))
	}
	if t := strings.TrimSpace(out); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("%w: `gh auth token` returned nothing; %s", ErrNoToken, hint(envs))
}

// ResolveForURL is Resolve for callers that name the API base URL they will
// call (a GitHub Enterprise --api-url): the gh fallback asks for that URL's
// host credential. A blank URL, or one that names no host, means
// DefaultHost.
func ResolveForURL(apiURL string, envs ...string) (string, error) {
	return ResolveForHost(hostOf(apiURL), envs...)
}

// hostOf returns the hostname apiURL names, or "" when it is empty or names
// no host, which ResolveForHost reads as the default github.com.
func hostOf(apiURL string) string {
	if apiURL == "" {
		return ""
	}
	u, err := url.Parse(apiURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// hint says how to supply a token: "set GH_TOKEN or run `gh auth login`".
func hint(envs []string) string {
	if len(envs) == 0 {
		return "run `gh auth login`"
	}
	return "set " + strings.Join(envs, " or ") + " or run `gh auth login`"
}
