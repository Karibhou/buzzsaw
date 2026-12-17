package citrigger

import (
	"fmt"
	"strings"
)

// Trigger names accepted by Open and the CLI.
const (
	KindNoop          = "noop"
	KindWebhook       = "webhook"
	KindTekton        = "tekton"
	KindGitHubActions = "github-actions"
	KindGitLab        = "gitlab"
)

// Kinds lists the accepted trigger names.
func Kinds() []string {
	return []string{KindNoop, KindWebhook, KindTekton, KindGitHubActions, KindGitLab}
}

// Options select and configure a trigger.
type Options struct {
	Kind     string
	Repo     string // owner/name (GitLab: group/project)
	URL      string // webhook or EventListener URL
	Secret   string // HMAC secret for webhook and Tekton
	Token    string // API token (GitHub Actions, GitLab) or bearer token (Tekton)
	Workflow string // GitHub Actions workflow file or ID
	APIURL   string // API base override (GitHub Enterprise, self-hosted GitLab)
}

// Open builds the trigger for o.Kind; an empty kind is Noop.
func Open(o Options) (Trigger, error) {
	switch strings.ToLower(o.Kind) {
	case "", KindNoop:
		return Noop{}, nil
	case KindWebhook:
		if o.URL == "" {
			return nil, fmt.Errorf("trigger webhook needs a URL")
		}
		return Webhook{URL: o.URL, Secret: []byte(o.Secret)}, nil
	case KindTekton:
		if o.URL == "" {
			return nil, fmt.Errorf("trigger tekton needs the EventListener URL")
		}
		return Tekton{URL: o.URL, Repo: o.Repo, Secret: []byte(o.Secret), Token: o.Token}, nil
	case KindGitHubActions:
		owner, repo, ok := strings.Cut(o.Repo, "/")
		if !ok || owner == "" || repo == "" || o.Workflow == "" {
			return nil, fmt.Errorf("trigger github-actions needs repo OWNER/REPO and a workflow")
		}
		return GitHubActions{Owner: owner, Repo: repo, Workflow: o.Workflow, Token: o.Token, BaseURL: o.APIURL}, nil
	case KindGitLab:
		if o.Repo == "" {
			return nil, fmt.Errorf("trigger gitlab needs a project")
		}
		return GitLab{Project: o.Repo, Token: o.Token, BaseURL: o.APIURL}, nil
	}
	return nil, fmt.Errorf("unknown trigger %q (want one of %s)", o.Kind, strings.Join(Kinds(), ", "))
}
