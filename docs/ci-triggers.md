# CI triggers and the status contract

The queue builds a temporary branch (`buzzsaw/queue/N`) for each batch and waits for CI to report on that commit. Two things must hold for every CI system: CI starts on the temp commit, and CI reports a result on that same commit.

The `buzzsaw/queue` prefix in every recipe below is the queue's `-ref-prefix` default. A run started with a different `-ref-prefix` (for example to run two queues against one repository) needs its CI configuration moved to the new prefix, or no CI starts on the temp branches (see [design-merge-queue.md](design-merge-queue.md#running-it)).

## Starting CI

Pick one with `buzzsaw queue run -trigger KIND`.

| Kind | How CI starts | Flags |
|---|---|---|
| `noop` (default) | CI starts on push to `buzzsaw/queue/**`: GitHub Actions, GitLab CI, Forgejo Actions, Tekton Pipelines as Code | none |
| `github-actions` | `workflow_dispatch` on the temp ref, for workflows that pushes made with `GITHUB_TOKEN` cannot start | `-trigger-workflow ci.yml`, token from the forge token or `-trigger-token-env` |
| `gitlab` | pipelines API on the temp ref, variables `BUZZSAW_SHA`, `BUZZSAW_BASE`, `BUZZSAW_PRS` | token as above |
| `tekton` | POST to a Tekton Triggers EventListener | `-trigger-url`, `-trigger-secret-env`, `-trigger-token-env` |
| `webhook` | signed JSON POST for Jenkins or any custom system | `-trigger-url`, `-trigger-secret-env` |

With GitHub App auth (`-app-id`, `-app-key-file`), `github-actions` also needs `-trigger-token-env` naming an environment variable that holds a separate token with Actions write. The App token is not used for the dispatch, and the queue requests no Actions permission for it. Without that flag the dispatch uses the forge token variable (`GITHUB_TOKEN`, then `GH_TOKEN`, then `gh auth token`, or only the variable named by `-token-env`), and goes out unauthenticated if none resolves.

Every HTTP trigger delivers the same fields: `ref`, `sha`, `base` and `prs` (an empty list is `[]`). Credentials are never written into error messages: the GitHub Actions and Tekton triggers quote a bounded prefix (300 bytes) of a non-2xx response body, so the host's reason reaches the tick's error log, with each credential the adapter sent redacted first; the GitLab trigger drops the body entirely, because its host can quote the private token in prose.

### Webhook

Body: `{"ref","sha","base","prs":[...]}`. When a secret is set, header `X-Buzzsaw-Signature-256: sha256=<hex HMAC-SHA256 of the raw body>`. Any non-2xx response is an error; the batch is dropped and retried on the next tick.

### Tekton EventListener

The body adds `prs_csv` (string, for TriggerBinding params) and `repo` to the webhook fields. The signature is sent in both `X-Hub-Signature-256` and `X-Buzzsaw-Signature-256`, so the stock `github` interceptor can verify it with the same secret. Header `X-Buzzsaw-Event: queue-build` allows a CEL filter.

```yaml
apiVersion: triggers.tekton.dev/v1beta1
kind: TriggerBinding
metadata: {name: buzzsaw-queue}
spec:
  params:
    - {name: sha, value: "$(body.sha)"}
    - {name: ref, value: "$(body.ref)"}
    - {name: base, value: "$(body.base)"}
    - {name: prs, value: "$(body.prs_csv)"}
    - {name: repo, value: "$(body.repo)"}
---
apiVersion: triggers.tekton.dev/v1beta1
kind: EventListener
metadata: {name: buzzsaw-queue}
spec:
  triggers:
    - name: queue-build
      interceptors:
        - ref: {name: cel}
          params:
            - name: filter
              value: "header.match('X-Buzzsaw-Event', 'queue-build')"
      bindings: [{ref: buzzsaw-queue}]
      template: {ref: buzzsaw-queue-run}
```

To verify the HMAC at the listener, add a `github` interceptor with `secretRef` before the CEL one and drop its event type filter. The TriggerTemplate must create a PipelineRun that checks out `sha` and reports status as below.

### Tekton Pipelines as Code

No trigger needed. Use `noop` and match the temp branches on the PipelineRun:

```yaml
metadata:
  annotations:
    pipelinesascode.tekton.dev/on-event: "[push]"
    pipelinesascode.tekton.dev/on-target-branch: "[refs/heads/buzzsaw/queue/*]"
```

## Reporting back (status contract)

CI must write a result on the temp commit SHA, not on a branch name:

1. Pending or absent means keep waiting. A commit with no signal yet is pending.
2. Success only when every required signal is green. Name the required checks with `-required-checks` (or publish one aggregate job), otherwise a commit with only some checks reported would look green.
3. Failure on any required signal. A cancelled run of a superseded duplicate is ignored; it is not a failure.
4. Write it with the host's native mechanism: GitHub commit statuses or check runs, GitLab pipeline status, Forgejo and Gitea commit statuses. Tekton writes through a git status task (for example the `github-set-status` catalog task) using the `sha` param.

The conformance suite in `internal/mergeq/forgetest` pins how each adapter reads this (pending, then success or failure), and `internal/mergeq/citrigger/conformance_test.go` pins what each trigger sends.

## What is proven

Proven by tests against HTTP mocks: request shape, signing, authentication, error handling and cancellation for webhook, tekton, github-actions and gitlab.

Proven live, measured by CI runs of `.github/workflows/live.yml` on this repository:

- **Tekton Triggers**: a kind cluster with the latest Tekton Pipelines and Triggers releases runs the recipe in `test/live/tekton.yaml` (the `github` interceptor verifying the HMAC, then the CEL filter, binding and template from this page). `TestLiveTektonEventListenerStartsRun` sends a correctly signed event and checks that a TaskRun starts with the `sha`, `ref`, `base`, `prs` and `repo` params and succeeds, and that a badly signed event starts no run.
- **GitLab**: a GitLab CE 17.11 container with a project holding a `.gitlab-ci.yml`. `TestLiveGitLabTriggerCreatesPipeline` calls the trigger and checks that a pipeline appears on the temporary ref carrying `BUZZSAW_SHA`, `BUZZSAW_BASE` and `BUZZSAW_PRS`. The container has no runner, so pipeline creation and variables are what is verified, not job execution.

Not proven: Tekton Pipelines as Code, a hosted Tekton cluster behind an authenticating ingress (the `Token` option), and gitlab.com itself.
