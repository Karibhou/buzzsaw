# CI triggers and the status contract

The queue builds a temporary branch (`buzzsaw/queue/N`) for each batch and waits for CI to report on that commit. Two things must hold for every CI system: CI starts on the temp commit, and CI reports a result on that same commit.

## Starting CI

Pick one with `buzzsaw queue run -trigger KIND`.

| Kind | How CI starts | Flags |
|---|---|---|
| `noop` (default) | CI starts on push to `buzzsaw/queue/**`: GitHub Actions, GitLab CI, Forgejo Actions, Tekton Pipelines as Code | none |
| `github-actions` | `workflow_dispatch` on the temp ref, for workflows that pushes made with `GITHUB_TOKEN` cannot start | `-trigger-workflow ci.yml`, token from the forge token or `-trigger-token-env` |
| `gitlab` | pipelines API on the temp ref, variables `BUZZSAW_SHA`, `BUZZSAW_BASE`, `BUZZSAW_PRS` | token as above |
| `tekton` | POST to a Tekton Triggers EventListener | `-trigger-url`, `-trigger-secret-env`, `-trigger-token-env` |
| `webhook` | signed JSON POST for Jenkins or any custom system | `-trigger-url`, `-trigger-secret-env` |

Every HTTP trigger delivers the same fields: `ref`, `sha`, `base` and `prs` (an empty list is `[]`). Credentials are never written into error messages.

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

Proven by tests against HTTP mocks: request shape, signing, authentication, error handling and cancellation for webhook, tekton, github-actions and gitlab. Not proven: a live Tekton cluster running the recipes above, and a live GitLab instance. Those need real infrastructure.
