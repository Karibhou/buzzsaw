# Design note: the adapter boundary

Buzzsaw core is deterministic code. It has no agent or LLM dependency. Everything
that touches a CI system lives behind `ci.Adapter` (`internal/ci`).

```go
type Adapter interface {
    Name() string
    Repo() string
    ListRuns(ctx, Query) ([]Run, error)            // runs with jobs, normalized
    PullRequest(ctx, number) (PullRequest, error)  // merged state, base branch
    PullRequestFiles(ctx, number) ([]string, error)
}
```

`measure`, `diagnose` and `size` only see the normalized `Run`, `Job` and
`PullRequest` types, so a new CI system needs one new adapter and no core change.

## GitHub Actions (v0.1)

`internal/ghactions` talks to the REST API through a small `API` interface. Tests
use a fake. The HTTP client retries with backoff and waits out rate limits
(Retry-After or X-RateLimit-Reset). Completed-run jobs and closed PRs are cached
on disk. A re-run keeps its run id, so jobs are cached per run attempt. Runs
whose `pull_requests` field is empty (common for fork PRs) are attributed through
the PR list by head repo and branch within the PR lifetime.

## Tekton adapter

The merge queue already drives Tekton CI: the `tekton` trigger POSTs to a Tekton
Triggers EventListener, and the default `noop` trigger covers Tekton Pipelines
as Code starting on push to `buzzsaw/queue/**` (`docs/ci-triggers.md`). The
`ci.Adapter` for `measure` and `diagnose` reads `PipelineRun` and `TaskRun`
custom resources (`internal/tekton`):

| Normalized | Tekton |
|---|---|
| Run | PipelineRun (`metadata.creationTimestamp`; terminal when its `Succeeded` condition is True or False) |
| Job | TaskRun (matrix instances are separate TaskRuns) |
| queue time | creationTimestamp to startTime |
| head and PR | labels or params set by the trigger (for example Pipelines as Code annotations) |
| conclusion | the `Succeeded` condition: True is success, False maps by reason (cancel, timeout, else failure) |
| attempt | runs of the same head SHA and pipeline count 1, 2, ... by creation order |

It is selected with `--adapter tekton`, which also takes `--kubeconfig`
(default: `KUBECONFIG`, then `~/.kube/config`, then the in-cluster service
account config) and `--namespace` (default: the kubeconfig context's namespace,
else `default`). The read path is standard library plus `gopkg.in/yaml.v3` for
the kubeconfig: bearer token auth, one CA (inline data or file) or
`insecure-skip-tls-verify`, and `continue`-token pagination. No `client-go`;
kubeconfig entries that authenticate with client certificates are not supported.

Head SHA, PR references, base branch and repository are read from the params the
buzzsaw trigger sets (`sha`, `ref`, `base`, `prs`, `repo`; `docs/ci-triggers.md`)
or, failing those, from Pipelines as Code labels (`pipelinesascode.tekton.dev/sha`,
`target-branch`, `pull-request` or `original-pr-number`, `repository-url`,
`event-type`). A run naming a different repository is dropped; a run naming none
is kept, because it cannot be attributed and dropping it would hide cost. A run
started on a `buzzsaw/queue/**` branch reads as a `merge_group` event with every
PR of the batch.

PR state is not carried by Tekton custom resources, so `PullRequest` and
`PullRequestFiles` are delegated to the forge that hosts the repository:
`internal/app` wires the GitHub adapter in as that delegate (it needs `GH_TOKEN`,
like the GitHub Actions backend). A Tekton deployment whose forge is not GitHub
needs a PR source on that forge before `measure` and `diagnose` can report
merged PRs; run and job numbers work without one.

## Recommendations and the filing interfaces

Recommendations are the contract (`docs/recommendation-schema.json`). Each has a
stable ID, measured evidence, a deterministic replay safety check and a rollback.
`internal/recommend` defines two interfaces that no command implements yet:

- `Filer`: create or update issues, deduplicating on the hidden marker
  `<!-- buzzsaw:id=bz-... -->`. The planned command is `buzzsaw file`; no release
  target is set.
- `Verifier`: re-measure after merge over 20 or more heads and report the measured
  saving. The planned command is `buzzsaw verify`; no release target is set.

Agents may optionally consume the issues, but the replay check decides safety.

Issue filing already ships on another path: runner capacity detection opens,
comments on and closes one deduplicated issue through `IssueForge`
(`internal/capacity/forge.go`), which takes the same find, create, comment and
close approach as `recommend.Filer` against GitHub REST. It runs under
`buzzsaw serve --capacity-file-issues` and is documented in
`docs/capacity-detection.md`.
