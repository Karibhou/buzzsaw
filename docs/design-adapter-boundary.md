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

## Tekton adapter (planned)

The merge queue already drives Tekton CI: the `tekton` trigger POSTs to a Tekton
Triggers EventListener, and the default `noop` trigger covers Tekton Pipelines
as Code starting on push to `buzzsaw/queue/**` (`docs/ci-triggers.md`). What is
planned is the `ci.Adapter` for `measure` and `diagnose`, which reads
`PipelineRun` and `TaskRun` custom resources:

| Normalized | Tekton |
|---|---|
| Run | PipelineRun (`status.startTime`, `completionTime`, `creationTimestamp`) |
| Job | TaskRun (matrix instances are separate TaskRuns) |
| queue time | creationTimestamp to startTime |
| head and PR | labels or params set by the trigger (for example Pipelines as Code annotations) |

The adapter will be selected with `--adapter tekton` and read with a kubeconfig.
It is not implemented yet.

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
