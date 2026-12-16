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
on disk. Runs whose `pull_requests` field is empty (common for fork PRs) are
attributed through the PR list by head repo and branch within the PR lifetime.

## Tekton (planned for v0.2)

A Tekton adapter reads `PipelineRun` and `TaskRun` custom resources:

| Normalized | Tekton |
|---|---|
| Run | PipelineRun (`status.startTime`, `completionTime`, `creationTimestamp`) |
| Job | TaskRun (matrix instances are separate TaskRuns) |
| queue time | creationTimestamp to startTime |
| head and PR | labels or params set by the trigger (for example Pipelines as Code annotations) |

The adapter will be selected with `--adapter tekton` and read with a kubeconfig.
No Tekton code ships in v0.1.

## Recommendations and the v0.2 interfaces

Recommendations are the contract (`docs/recommendation-schema.json`). Each has a
stable ID, measured evidence, a deterministic replay safety check and a rollback.
`internal/recommend` defines two interfaces that are intentionally unimplemented
in v0.1:

- `Filer`: create or update issues, deduplicating on the hidden marker
  `<!-- buzzsaw:id=bz-... -->` (`buzzsaw file`).
- `Verifier`: re-measure after merge over 20 or more heads and report the measured
  saving (`buzzsaw verify`).

Agents may optionally consume the issues, but the replay check decides safety.
