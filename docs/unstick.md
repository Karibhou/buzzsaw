# buzzsaw unstick

`buzzsaw unstick` answers one question for a repository with a PR backlog: **why is each open PR not merging, and what is the cheapest next action?** It is deterministic Go. No agent or LLM decides anything. The recommendations are the contract; humans, scripts or Hive agents may consume them (see [Hive runbook proposal](hive-runbook-unstick.md)).

It codifies the loop that took Hive's open PR backlog from 68 to about 31 in about 1.5 hours (about 25 merges per hour, 60 at peak) after Docker Hub buildkit pull failures stalled CI.

## Use

```sh
buzzsaw unstick --repo OWNER/REPO --base main --profile hive      # read-only dry run, JSON
buzzsaw unstick --repo OWNER/REPO --profile hive --format markdown # the weekly dry-run report
curl 'http://127.0.0.1:8088/v1/unstick?repo=OWNER/REPO&profile=hive'   # same document, read-only API

buzzsaw unstick --repo OWNER/REPO --profile hive --apply --ack-owner hive          # execute the first batch only
buzzsaw unstick --repo OWNER/REPO --profile hive --apply --ack-owner hive --loop   # one batch per interval until done
```

Read-only is the default and is enforced at the transport: the GitHub adapter is built so that any non-GET request is refused. `--apply` builds a writable adapter and is the only way to write. `GET /v1/unstick` can never apply.

## The loop

1. **Classify** every open PR (below).
2. **Act** on the cheap ones: update-branch, rerun failed jobs, fix a trivial own fault, comment a diagnosis.
3. **Merge** green PRs in paced batches (`BUZZSAW_UNSTICK_BATCH` per `BUZZSAW_UNSTICK_INTERVAL`, default 6 per 9m) so CI is never overloaded and branches do not go stale faster than they can be re-tested. Within a batch the order is merge, then rerun-failed, then update-branch, so a merge never makes a branch you just updated stale.
4. **Frugal API use**: REST only, no GraphQL; a per-run call budget, a rate-limit floor, and reuse of CI results for completed commits.

## Classes

| class | meaning | typical action |
|---|---|---|
| `merge-ready` | all non-ignored checks green, mergeable state allowed | `merge` |
| `infra-stale` | failing check matches an infrastructure signature (registry auth or 429, runner capability) and the same check is green on the base tip, or fails on several PRs at once | `rerun-failed`, or `update-branch` if the branch is behind |
| `own-trivial` | PR's own cheap fault: title emoji or type, changelog fragment name, template fields, missing doc rows | `fix-title` or `comment` |
| `real-failure` | a test, build or coverage check fails and matches nothing above | `skip` |
| `base-broken` | the same check also fails on the base tip, the cause is not fixed yet | `skip` |
| `conflict` | merge conflict or needs-rebase label | `comment` |
| `stale-branch` | green but behind a base that requires up to date branches | `update-branch` |
| `needs-human` | fork, bot-managed, draft, hold label, green but touches a reviewed path, or an unexpected mergeable state | `skip` |
| `pending` | CI still running, or fewer checks reported than the minimum | `skip` |
| `unknown` | not examined (budget or rate floor reached) or could not be read | `skip` |

When a PR has several failing checks, the most severe class wins (real-failure, base-broken, own-trivial, infra-stale). When the failures span
more than one class the recommendation carries `evidence.failure_mix` (class to check
names), so the infrastructure share of a red PR is visible next to its real share.
The `hive` profile also treats a `test (...)` shard that fails on 10 or more open PRs
while the base is green or unreported as `base-broken` (a shared cause, so the author
is not asked to fix it). That threshold is an estimate from one v6 dry-run
(a shard failing on 16 open PRs), not a measured flake rate.

## Output

`GET /v1/unstick` and the CLI print the same document (see `docs/openapi.json`):

```json
{
  "schema_version": "1", "repo": "hivecommons/hive", "profile": "hive", "mode": "dry-run",
  "base": {"branch": "main", "sha": "..."},
  "ownership": {"governor": "hive", "report_only": true, "acknowledged": false},
  "recommendations": [{
    "pr": 24650, "class": "infra-stale", "recommended_action": "rerun-failed", "confidence": 0.9, "owner": "hive",
    "reason": "Docker Build failed pulling from a registry (Docker Hub auth or 429) and passes on the base branch",
    "evidence": {"checks": [{"name": "Docker Build", "conclusion": "failure", "base_conclusion": "success",
                             "failing_on_prs": 5, "rule": "docker-hub-pull"}],
                 "base": {"branch": "main", "sha": "..."}, "head_sha": "...", "mergeable_state": "clean"}
  }],
  "plan": {"max_per_interval": 6, "interval_seconds": 540,
           "steps": [{"index": 0, "offset_seconds": 0, "actions": [{"pr": 24628, "action": "merge"}]}]},
  "summary": {"total": 31, "classes": {"merge-ready": 9}, "merge_ready": 9, "governor_owned": 15, "unlockable": 6,
              "estimated_merges_unlocked": 14.2, "estimate_label": "estimate"},
  "budget": {"max_calls": 600, "calls_used": 112, "cache_hits": 20}
}
```

`confidence` is the rule's confidence, multiplied by 0.6 when the base branch has no result for the check (the stale diagnosis is then inconclusive). `estimated_merges_unlocked` is merge-ready PRs plus the confidence-weighted count of unlockable ones; it is an **estimate**.

`--format markdown` prints the same facts as the weekly dry-run report a maintainer reads: header and counts, then three tables, **Merge-ready** (PR, owner, mergeable state), **Next actions** (executable actions ranked merge, rerun-failed, update-branch, with owner and confidence) and **Not actionable by buzzsaw** (fix-title, comment, skip). Merge-ready rows and governor-owned rows are distinguished by the `owner` column, so the report says who is expected to land each PR. The golden rendering is `internal/unstick/testdata/report.golden.md`.

## Ownership

A profile may name the governor that owns red and merge management on the repository with `ownership: {governor: NAME}`. The shipped `hive` profile names `hive`: Hive's lite queue already owns merging, updating and rerunning on its repositories, and a second actor doing the same work would race it. When a governor is named:

- every executable recommendation (`merge`, `rerun-failed`, `update-branch`) carries `owner: NAME`, `summary.governor_owned` counts them and `ownership.report_only` is true;
- `--apply` refuses with an ownership error unless the governor is acknowledged by name with `--ack-owner NAME` (or `BUZZSAW_UNSTICK_ACK_OWNER=NAME`); the report is still produced, in dry-run mode. The acknowledgement is deliberate and explicit, the same shape as the kill switch, so a scheduled dry-run cannot drift into applying;
- `buzzsaw loop --apply` takes the same `--ack-owner` flag.

Profiles without `ownership` (the `default` profile and any `--rules FILE` that omits it) behave as before: `--apply` runs the allowlisted actions directly.

## Executor (`--apply`)

Opt-in, allowlisted, one batch per invocation (the pacing contract; `--loop` repeats every interval, at most 100 rounds):

- Only actions in the profile's `apply.allowed_actions` run (shipped profiles: `update-branch`, `rerun-failed`, `merge`). `fix-title`, `comment` and `skip` are never executed; they are for humans and agents.
- `merge` re-reads the PR and its checks immediately before merging. It proceeds only if the head SHA is unchanged and the PR still classifies `merge-ready`, and passes the head SHA to the merge API so a push in between is refused by GitHub.
- Checks in `ignore_checks` (Hive: `tide`, probot DCO, `mobile-shots`) do not block a merge and are not classified.
- **Kill switch**: set `BUZZSAW_UNSTICK_DISABLE=1` or create the file named by `BUZZSAW_UNSTICK_KILL_FILE`. It is checked before the run and before every action.
- **Ownership**: when the profile names a governor, `--apply` needs `--ack-owner NAME` (see [Ownership](#ownership)); otherwise the run stays report-only.
- **Observability**: `--metrics-addr ADDR` serves Prometheus metrics at `/metrics` while unstick runs and `--events FILE` appends a JSON-lines history, the same two signals `buzzsaw loop --watch` has (see docs/loop.md); the families are prefixed `buzzsaw_unstick_` and there is no review-gate family. A round that could not read some PRs in full (API budget, rate floor or a failed read) still counts as successful, so `buzzsaw_unstick_unread_prs` reports how many the last round missed and one `WARN` line names the count and the first cause. The same listener serves `GET /healthz` for readiness. A successful round within three pacing intervals of `--interval` gives 200. Before the first success or after the bound expires, it returns 503. Use `/healthz?probe=liveness` for liveness to allow the first round that interval from startup. Pass `--metrics-addr` on any supervised `--apply --loop` run so the probe target always exists. Alert rules for such a run are the `buzzsaw.unstick` group in `deploy/buzzsaw-alerts.yaml`, with [runbooks/unstick.md](../runbooks/unstick.md). The history is written in the queue's event schema, variant `unstick` (field-level reference: docs/event-log.md). The history file is bounded like the queue's event log: it rotates at 512 MiB (two old files kept), and a rotation that fails is counted in `buzzsaw_events_rotate_failures_total` and logged to stderr at most once a minute.
- The token needs push or admin rights for merges; Buzzsaw does not bypass branch protection itself.

## Rules are data

Rules are YAML, validated strictly (unknown keys, classes, actions, regexes and bad confidences are errors). Embedded profiles: `default` (forge-neutral) and `hive`. Use your own with `--rules FILE`. Start from `internal/unstick/profiles/default.yaml`.

```yaml
version: 1
ignore_checks: ['^tide$', '(?i)^dco$']     # regexes, never block
merge: {method: squash, states: [clean, unstable, behind], min_checks: 3}
apply: {allowed_actions: [update-branch, rerun-failed, merge]}
ownership: {governor: hive}              # optional: --apply then needs --ack-owner hive
pr_rules:      # facts about the PR, first match wins
  - id: fork
    match: {fork: true}                    # also bot, draft, labels_any, author_regex, mergeable_state, files_any
    class: needs-human
    action: skip
    reason: fork PR
check_rules:   # one failing check, first match wins
  - id: docker-hub-pull
    output_regex: '(?i)toomanyrequests|429'
    base: green                            # the same check is green on the base tip
    min_failing_prs: 1                     # or: fails on at least N open PRs at once
    class: infra-stale
    action: rerun-failed
    confidence: 0.9
    reason: "%s failed pulling from a registry"   # %s is the check name
default_failure: {class: real-failure, action: skip, reason: "%s failed"}
```

`files_any` rules cost one API call, so they run only for PRs that are otherwise merge-ready (Hive uses one to hold Dockerfile changes for maintainer review).

## Configuration

| variable | default | meaning |
|---|---|---|
| `BUZZSAW_UNSTICK_BATCH` | 6 | max PR actions per interval (an invalid value keeps the default and logs one warning) |
| `BUZZSAW_UNSTICK_INTERVAL` | 9m | pause between batches, a Go duration such as `9m` (an invalid value keeps the default and logs one warning) |
| `BUZZSAW_UNSTICK_BUDGET` | 600 | max API calls per run (an invalid value keeps the default and logs one warning) |
| `BUZZSAW_RATE_FLOOR` | 100 | stop when GitHub reports this few requests left |
| `BUZZSAW_UNSTICK_TTL` | 2m | `serve` result cache lifetime |
| `BUZZSAW_MEMO_CACHE_MAX` | 256 | max memoised results per endpoint (`/v1/unstick`, `/v1/loop`), evicting the least recently used; the counts are exported as `buzzsaw_unstick_cache_entries` and `buzzsaw_loop_cache_entries` |
| `BUZZSAW_DIR_CACHE_MAX` | 4096 | max entries in the on-disk cache (`--cache-dir`) every endpoint shares, evicting the oldest by file modification time; `/metrics` exports the disk cache hits and misses per surface plus `buzzsaw_cache_entries`, `buzzsaw_cache_bytes` and the failed-write counter `buzzsaw_cache_save_errors_total` |
| `BUZZSAW_DIR_CACHE_BYTES` | 512MiB | max bytes those entries may occupy, evicting the oldest by file modification time once a directory is over the budget (a single jobs entry can hold a thousand job records, so the entry cap alone cannot keep the volume safe); a failed save also enforces the budget, so a full cache volume recovers on its own, and `/metrics` counts the removals as `buzzsaw_cache_evictions_total{reason}` (`bytes` or `entries`) |
| `BUZZSAW_UNSTICK_DISABLE`, `BUZZSAW_UNSTICK_KILL_FILE` | unset | kill switch |
| `BUZZSAW_UNSTICK_ACK_OWNER` | unset | default for `--ack-owner`: the governor whose ownership of the repository you acknowledge before `--apply` |

Cost per PR is about 3 calls (PR detail, check runs, combined status), less when PR-only rules decide early (fork, bot, hold) or the commit's checks are all green and cached. A commit with a failed or pending check is read again every round, because a re-run replaces the result on the same SHA. Budget exhaustion marks the remaining PRs `unknown` rather than guessing.

## Other forges

The classifier and executor use the `unstick.Forge` interface (list open PRs, PR detail, checks, files, update-branch, rerun, merge, comment), not GitHub types. The GitHub adapter (`internal/unstick/ghforge`) is first; implement the interface for Forgejo, Gitea or GitLab, add the forge's `unstick` capability to the registry table in `internal/mergeq/forges/forges.go` (the `--forge` help and validation derive from it), and add a rules profile.

## Tested and not tested

Tested with mocked fixtures drawn from the Hive drain log: classification of each situation, base comparison, corroboration, pacing, budget, rate floor, cache reuse, apply guards (allowlist, kill switch, re-validation), rules validation, the GitHub adapter against a fake HTTP server, and the HTTP endpoint. **Not** tested against a live repository, and the GitHub `update-branch` and `rerun-failed-jobs` calls have not been exercised for real. Try it dry-run first and compare with your own judgment before using `--apply`.
