# Design: forge-neutral merge queue

Status: draft with a v0 slice in `internal/mergeq`. Goal: any team on any git host
can sustain a high merge rate with few extra CI minutes per merge, and can turn the
queue off instantly. GitHub's native queue is one optional backend, not a dependency.

## Why not only the native queue

| Limit | Effect |
|---|---|
| Needs GitHub (org-owned repos on Team or Enterprise Cloud) | Personal repos get HTTP 403 when creating a `merge_queue` rule (verified). No GitLab, Forgejo, Gitea, plain git. GHE Server only on versions that ship it. |
| Sized by `merge_group` builds | Without batching each merge costs one full build (135 runner min for Hive). Ceiling is `builds in parallel * 60 / CI wall`, so 5 merges/hr per concurrent build at 12 min. |
| Policy bound to merge commits | Hive's `native-queue-policy` proves each member head is an ancestor of the group head. Squash queues never contain the PR head, so the check fails by design (and forward-merge PRs must be merge commits). |

The queue here uses only: temporary branches, CI status of a commit, and a
non-force ref update. Every forge can do those.

## Components

```
            admission (label, API, Hive)           CI (any system)
                    |                                   ^
                    v                                   | push or webhook
   +--------+  ListQueued   +-----------+ CreateTempRef +-----------+
   | Forge  |<------------->| mergeq    |-------------->| citrigger |
   | adapter|  RefStatus    | (core)    |   Trigger     +-----------+
   |        |<--------------| Tick()    |
   |        |  FastForward  | batching, |
   +--------+<--------------| speculate,|
                            | bisect    |
                            +-----------+
```

### 1. Queue core (`internal/mergeq`)

Deterministic: no agents, no randomness, time injected through `Config.Now`.

* **Batching.** Up to `BatchSize` (B) admitted PRs per batch; a short batch flushes after
  `MaxWait` (the `-max-wait` flag, default 2m), or at once if the lead PR has priority > 0 (hotfix).
* **Speculative pipeline.** Up to `Depth` (D) batches build at once, each stacked on the
  previous batch's commit. Only the head batch can land, by fast-forward of a commit CI
  already tested, so the base never holds an untested tree.
* **Bisect.** A red batch of n members is split in halves retried at the front of the line
  (frozen membership); a red single member is ejected with a comment and a failed label.
  Batches stacked behind a red batch contain it and are discarded and rebuilt.
* **Invalidation.** Hold or withdrawal of a member, a pushed new head, a moved base, or a
  conflict discards the affected batch and everything behind it. A conflicting PR is
  ejected with a "rebase and re-queue" comment.
* **Priority and hold.** Order is priority, admission time, number. Holds exclude a PR and
  invalidate any batch that includes it.

Extra CI cost per merge is `M * builds_per_merge`, where M is the full-suite minutes per
build (Hive: 135). Measured in the simulation below.

### 2. Forge interface (`internal/mergeq/forge`)

```go
Kind() string
ListQueued(ctx, base) ([]PR, error)            // admitted open PRs: exact head SHA, hold, priority
BaseTip(ctx, base) (string, error)
CreateTempRef(ctx, name, parent, members) (sha, error) // *ConflictError names the PR
RefStatus(ctx, name, sha) (Status, error)      // Pending | Success | Failure
FastForward(ctx, base, sha) error              // ErrBaseMoved if not a fast-forward
DeleteRef(ctx, name) error                     // idempotent
Comment(ctx, number, body) error
Dequeue(ctx, number, reason) error
```

Optional `Notifier.Wake()` lets a webhook receiver wake the loop early; polling remains
the source of truth, so a lost event costs latency only.

Adapters:

| Adapter | Temp ref | CI status | Land | State |
|---|---|---|---|---|
| GitHub and GHE (`mergeq/github`) | `POST /git/refs` + `POST /merges` per member | combined status + check runs | `PATCH /git/refs/heads/<base>` with `force:false` | v0 |
| Forgejo and Gitea | same endpoints (Gitea/Forgejo expose refs, merges via PR API or git push) | commit statuses | branch update API or git push | shipped (`mergeq/forgejo`), live conformance in CI |
| GitLab | branch API + merge via git push | pipelines for a ref | push fast-forward (merge-train API optional) | shipped (`mergeq/gitlab`), live conformance in CI |
| Plain git remote | local clone `git merge --no-ff`, `git push` of temp branch | hook or file the CI writes | `git push` (non-force) | planned |

The GitHub adapter does not use `merge_group`, so it also works on GHE and on repos where
a native queue rule cannot be created. The queue identity needs push access to the base
(ruleset bypass actor, or an unprotected base). Merge method is merge commit: PR heads
stay ancestors of the base, so authorship, DCO trailers and the "merged" state survive.

### 3. Sharing a contract with Hive's `src/pkg/forge`

Hive already has `forge.Forge` with GitHub, Gitea, Forgejo and GitLab implementations
plus `Merger`, `CommitStatusReader` and `IssueWriter`. The queue interface reuses those
names and semantics (`CombinedStatus` is `RefStatus`, comment and label calls are the same).
To avoid duplicated forge clients:

1. Buzzsaw keeps the contract and the conformance suite (`internal/mergeq/forgetest`)
   in its own module with no dependency on Hive (Hive needs go 1.26, Buzzsaw 1.24).
2. Hive adds a `QueueForge` interface equal to `mergeq/forge.Forge`, implemented by thin
   methods on its existing GitHub/Gitea/Forgejo/GitLab types, and runs the same
   conformance suite in its tests.
   Decision (ADR): the suite stays in this repo and Hive copies it, pinned to a buzzsaw tag.
   A shared `forgecontract` module is deferred until a second consumer needs it; two Go
   versions (1.24 and 1.26) and the release cadence make a shared module a cost today.
3. Until then Buzzsaw's adapters are minimal REST clients; they are replaceable by Hive's
   clients behind the same interface with no core change.

### 4. CI trigger abstraction (`internal/mergeq/citrigger`)

`Trigger(ctx, Target{Ref, SHA, Base, PRs})`. `Noop` for push-triggered CI (GitHub
Actions on `buzzsaw/queue/**` (the `-ref-prefix` default), GitLab CI, Forgejo Actions,
Tekton Pipelines as Code).
`Webhook` for Tekton EventListeners, Jenkins and custom systems (JSON, HMAC-SHA256 header
`X-Buzzsaw-Signature-256`). CI reports back through commit statuses or check runs on the
temp commit; adapters read it with `RefStatus`.

Also provided: `GitHubActions` (workflow_dispatch on the temp ref with `sha`, `base`
and `prs` inputs, for workflows that pushes by `GITHUB_TOKEN` cannot start), `GitLab`
(pipelines API) and `Tekton` (POST to a Tekton Triggers EventListener, signed for the
stock github interceptor). `citrigger.Open` and `buzzsaw queue run -trigger KIND` select
one. All HTTP triggers share one conformance test. Recipes, the status contract and what
is and is not proven live are in `docs/ci-triggers.md`.

### 5. Conformance suite (`internal/mergeq/forgetest`)

Every adapter runs `forgetest.Run` against a host harness: exact head SHAs and holds;
temp ref merges, does not move base, lands by fast-forward and leaves PRs merged;
pending then success then failure states; conflicts name the PR and clean up;
`ErrBaseMoved`; idempotent delete; dequeue and comment. The in-memory fake and the
GitHub adapter (against a REST mock backed by the same git model) pass it in v0.
A new adapter adds a test that calls `forgetest.Run` with a `Harness` (see
`internal/mergeq/fake/fake_test.go` for the smallest example). `forgetest.Run` also covers
the optional `RefLister` when an adapter implements it. All four forges (GitHub, Forgejo,
Gitea, GitLab) run the suite in CI against REST mocks backed by the shared git model:
that proves the adapters follow each host's documented API, not that a real host behaves the same.

Real-host smoke tier: `internal/mergeq/forges/smoke_test.go` is read-only (DryRun refuses
any non-GET request) and skipped by default. Run it with
`BUZZSAW_SMOKE_FORGE=gitea BUZZSAW_SMOKE_REPO=owner/name [BUZZSAW_SMOKE_URL=...] [BUZZSAW_SMOKE_BASE=main] go test ./internal/mergeq/forges -run Smoke -v`
plus the forge's token variable. Run once against github.com (public repo, no token).

Live conformance tier: the same suite also runs in CI against containerised hosts, and
those runs exercise the write path (the tests create repositories and branches): Forgejo 11
and Gitea 1.24 in the `forge-live` job of `ci.yml` on every pull request
(`TestLiveForgejoGiteaConforms`), and GitLab CE 17.11 in the `gitlab-live` job of `live.yml`
on pull requests touching the adapters and on demand (`TestLiveGitLabConforms`). Not done:
write-path conformance against a production host (the CI tier runs the host software in
containers), and the plain git remote adapter. The live results so far and how to run the
suite against your own instance are in `docs/forges.md`.

### 6. Tiers (per `buzzsaw-plan`)

Tiers are config presets (`-tier NAME`, `mergeq.TierByName`); explicit `-batch`, `-depth` and `-lanes` override them.
The simulated numbers below are **simulated** on the fake forge. Separately, the real queue was run once against a Forgejo testbed with emulated CI at 342 and about 1,800 PRs/hr offered (docs/results.md, "Queue tier load tests on a forge testbed"). Those runs did not confirm the simulated "keeps up at 1%" claims at a 12 minute build, and neither tier is verified. Nothing has run against a production host or real CI.

| Preset | Offered load | Shape | Status |
|---|---|---|---|
| `250k` | 28.5/hr avg, 86/hr peak | one lane, B=6, D=5 | simulated 80/hr at 1% bad; usable live |
| `1m` | 114 avg, 342 peak | one lane, B=8, D=11 | simulated; holds 342/hr only at about 0% post-CI failures, so not a 1M answer |
| `1m-lanes` | 342 peak | 4 lanes of the 250k preset, split by PR number | simulated; keeps up at 1% bad, falls behind at 3%; runs live on lane branches (`-tier 1m-lanes`, or any count with `-lanes N`) |
| `5m` | 571 avg, 1,712 peak | 20 lanes of the 250k preset | simulated; keeps up at 1% bad, falls behind at 3%; runs live on lane branches (`-tier 5m`, or any count with `-lanes N`) |

Routing: `ByNumber` (what `queue run` uses) ignores what a PR touches. `ByPath` (first matching prefix rule) and `ByOwners`
(CODEOWNERS text mapped to lanes; last matching line wins) route by touched files. Files come from the optional
`forge.PR.Files` field, or from the optional `forge.FileLister` interface that `Partitioned` calls when `Files` is nil. Only the
fake forge implements `FileLister` so far; no GitHub, Forgejo or GitLab adapter lists PR files yet, so on a real host path and
CODEOWNERS routing fall back to the fallback lane until one does. `queue run` has no path or CODEOWNERS flag yet.
Integration lane: `mergeq.Integrator` merges each lane branch tip into the trunk through a temporary branch, CI and a
fast-forward, the same path a lane uses. It builds all pending tips in one branch; on a conflict or red build it retries one
lane at a time and skips a lane tip that fails alone until the lane moves. It does not rebase lane branches, so lanes whose
changes overlap in the same files will conflict at integration. `queue run -integrate` runs it next to the lanes.
Verified by unit tests on the fake forge (path routing, CODEOWNERS parsing, lanes integrating into the trunk, a conflicting
lane skipped while the others land). The tier throughput numbers below were simulated without the integration lane, so they do
not include its extra builds. Nothing here has run against a real host.
Each lane gets its own base and temp-ref prefix (`<prefix>/<lane>`).
`buzzsaw queue run` names lane i's landing branch `<base>-lane-<i>` (the dash keeps the ref outside the trunk branch's
namespace: git cannot store `refs/heads/main/lane-0` next to an existing `refs/heads/main`) and refuses to start until
the operator has created those branches at the trunk tip (for example `git push origin main:refs/heads/main-lane-0`).
PRs must target the lane branch they route to. Lane runs share one event log (the lane is the variant, so
`queue report` summarises each lane) and one metrics endpoint (every sample carries a `lane` label).

Queue core options (all opt-in): `-adaptive-batch` and `-min-batch` (halve B on red, grow on green),
`-parallel-bisect` (build both bisect halves on the base tip instead of stacked), `-isolate-failures` (a red batch's members leave the pool and are bisected by isolation builds on the base tip while the pool keeps landing; `-bisect-fanout` default 2, `-max-bisect-builds` caps isolation builds per red batch, `-isolation-slots` caps concurrent isolation builds; a PR that is red alone is ejected and its head SHA remembered so it is not re-batched, and when every group of a split builds green alone the members only fail together, so they are stacked like a legacy bisect instead of being freed to batch together again), `-metrics-addr` (Prometheus text at `/metrics`, plus a `GET /healthz` probe).
Tick health: `buzzsaw_queue_tick_errors_total` counts reconcile ticks that returned an error (forge, auth, network or CI
dispatch failure) and `buzzsaw_queue_last_tick_success_seconds` is the measured time since the last tick that returned none (since
start when none has), both per lane. A panic in the integration lane's tick is recovered by its loop (the lane loops
already recovered theirs), logged to stderr with its stack and retried, and counted in
`buzzsaw_queue_integrate_tick_panics_total`, so a scrape can tell a reconcile-path bug from a failing forge. With
`-integrate` the endpoint also carries `buzzsaw_queue_integrate_tick_errors_total`
and `buzzsaw_queue_integrate_last_tick_success_seconds`, plus the integration lane's own counters
(`buzzsaw_queue_integrate_integrations_total`, `_builds_total`, `_conflicts_total`, `_failures_total`,
`_orphans_removed_total`, `_trigger_errors_total`, `_cleanup_errors_total`), so a lane whose builds all go red or conflict without erroring is
visible in a scrape, and `buzzsaw_queue_integrate_skipped_lanes` counts the lanes whose tip failed alone and have not
reached the trunk since. An idle queue keeps the gauge near the poll interval; a stuck one
(for example a revoked App token) grows it without bound, so alert on it (`deploy/buzzsaw-alerts.yaml` ships a rule for it, with the procedure in `runbooks/queue.md`). Tick errors are also logged to stderr at error severity (leveled `key=value` lines; `BUZZSAW_LOG_LEVEL` sets the verbosity), and a metrics listener that fails to bind is retried with backoff (1s doubling to 1m).
The same `-metrics-addr` listener also serves `GET /healthz` as the process's probe: it answers
200 while every lane, and with `-integrate` the integration lane, has completed a successful
tick recently, and 503 once the longest time since a successful tick passes a small multiple of
the poll interval (3 polls), so a healthy idle queue never trips it. The probe checks the
queue's required dependency, a recently successful reconcile against the forge, rather than
mere process liveness: tick panics are recovered by the loop precisely so they do not kill the
process, and a hung loop kills nothing either, so a pod whose queue has been failing for hours
still passes any check that only connects to it. Set `-metrics-addr` for any supervised queue
run (Kubernetes liveness or readiness probe, systemd watchdog socket, load balancer check):
the probe target exists only on that listener, and the metrics endpoint keeps answering while
the probe fails, because that is where the diagnosis lives.
Review gate health: with `-hive-url` a gate that cannot be read (missing or invalid dashboard
token, hive down, a 15-second-per-page timeout) makes the queue fail open, so a broken review
source never stalls it. `buzzsaw_queue_review_gate_errors_total` counts those ticks per lane;
the cause is no longer discarded: the first failure of a run and then at most one per minute is
logged to stderr at warn severity ("review gate unreadable, queue failed open", naming the lane
and the error) and recorded as a `gate` event in the `-events` log (ok false, cause in the
detail, one per report window rather than per tick), which `queue report` folds into its
"Gate fail-open" column, so a revoked token, hive downtime and a timeout are told apart next
to the merges the outage allowed.
Rate budget: a spent GitHub rate limit is the other stall mode (every API call waits for the reset, up to 15 minutes,
with no tick error). The endpoint also carries `buzzsaw_queue_forge_rate_remaining` and
`buzzsaw_queue_forge_rate_reset_seconds` (GitHub; label-free, because the budget belongs to the shared token, and
omitted until a response has carried the rate-limit headers, so an absent series means never observed, not spent), and
a wait longer than 30 seconds logs one line naming the wait and the reset time.
Event log health: `buzzsaw_queue_event_log_errors_total` counts per lane the writes to the `-events` log that failed
(disk full, volume unmounted). The queue keeps mutating while the log fails, so a non-zero count means the run's audit
trail has a hole in it and `queue report` under-reports the run; the first failure is also logged to stderr, at most once
a minute, naming the variant and the error. The log's growth is counted too: `buzzsaw_queue_events_total` and
`buzzsaw_queue_event_log_bytes_total` (measured) report per lane the events and bytes written, so an operator can read
the audit trail's growth rate from a scrape and size the volume it lives on. The file itself is bounded: once it reaches
`-events-rotate-bytes` (default 512 MiB, 0 never rotates) it is renamed `FILE-TIMESTAMP` and writing continues in a
fresh file, keeping at most `-events-rotate-keep` old files (default 2, oldest deleted beyond that). A rotation or
prune that fails leaves writing in the old file, so the audit trail never loses its writer, and it is no longer silent:
`buzzsaw_events_rotate_failures_total` (label-free, one event log per process) counts every failed attempt, so a scrape
shows the caps are not being enforced, and the first failure is logged to stderr at most once a minute, naming the
error. `queue report` reads the current file; a rotated file can be fed to it by hand. The loop and unstick event
histories rotate at the
same defaults.
Landing notices: a queue landing is a fast-forward of the base branch, not a PR merge, so the "Merged by buzzsaw queue
in <sha>." comment is the only trace the queue leaves on the PR. When posting that one comment fails (forge hiccup,
permissions change, rate limit) the merge stands, and the failure is no longer silent:
`buzzsaw_queue_land_comment_errors_total` counts it per lane, the event log records a `comment` event per notice with
the outcome (ok false and the error for a lost one), `queue report` folds lost notices into its "Comments lost" column,
and one stderr line at error severity names the variant, the PR and the error, like a tick error.
Testbed and simulated results for `-isolate-failures -bisect-fanout 3 -max-bisect-builds 5` are in docs/results.md.
Temp branches are named `prefix/<runid>-<seq>`. On the first tick, a forge implementing the optional `forge.RefLister`
(the fake and all four forges: GitHub, Forgejo, Gitea and GitLab) has leftovers from a crashed run deleted; the integration lane runs the same sweep under its own
`buzzsaw/integrate` prefix, so a restart mid-build does not leak its branches (and the scratch pull requests behind
them on Forgejo and Gitea) forever. The Forgejo and Gitea v1 API has no prefix filter, so
those adapters read all branch pages and filter. When a CI dispatch fails and the rollback delete of the temp branch fails too,
the failure is counted in `buzzsaw_queue_cleanup_errors_total` (and its `buzzsaw_queue_integrate_` counterpart) and
named in the logged tick error instead of being discarded. A failed dispatch has its own signal too:
`buzzsaw_queue_trigger_errors_total` (and its `buzzsaw_queue_integrate_` counterpart) counts every CI trigger the
queue could not start (a `workflow_dispatch` 422, an EventListener that is down), so it is distinguishable from a forge
outage in `tick_errors_total`, and `builds_total` counts a batch only once its dispatch started a build, so a trigger
that fails every batch no longer reads as build progress. The GitHub Actions and Tekton triggers quote a bounded
prefix (300 bytes) of the error response body in the tick's error log, so the host's reason (a workflow that does not
declare `workflow_dispatch`, a missing input, an unknown ref) is visible instead of only the status line; each
credential the adapter sent is redacted first, because a misbehaving endpoint can echo what it was given. The GitLab
trigger keeps dropping the body: its host can quote the private token in prose. After a restart PRs lose their original enqueue time (adapters do not set `EnqueuedAt`),
so ordering falls back to priority, then PR number.

## Simulation (v0, `go test ./internal/mergeq -run Simulate -v`)

Fake forge, CI wall 12 min, arrivals every 42 s for 3 h (86/hr), 1% of PRs fail after
PR-level CI (the failures the queue exists to catch), 30 s tick:

| Config | Merges/hr | Builds per merge | Extra min per merge at 135 min per build | p90 wait |
|---|---|---|---|---|
| B=1, D=4 | 19.7 (capped at D*60/12=20) | 1.00 | 135 | queue grows |
| B=6, D=5 | 80.3 | 0.24 | 32 | 1 h 13 min |

At a 3% post-CI failure rate the same queue falls to about 50 merges/hr: each bad PR
costs about log2(B) build cycles of isolation and discards everything stacked behind it.
Keeping post-CI failures near 1% (green PR checks required before admission, flaky-test
quarantine) matters more than any queue tuning.

Tier simulations (`BUZZSAW_SIM_TIERS=1 go test ./internal/mergeq -run SimulateTiers -v`, about 1.5 min, seed 86, all simulated):

| Config | Load | Bad rate | Result |
|---|---|---|---|
| 250k B6 D5 | 86/hr | 1% | 80.3 merges/hr, p90 73 min |
| 250k B6 D5 | 86/hr | 3% | 50.3 merges/hr, p90 2 h 11 |
| 250k + parallel bisect | 86/hr | 1% / 3% | p90 59 min / 56.3 merges/hr, p90 1 h 35 |
| 250k + adaptive batch | 86/hr | 1% | no gain (more builds per merge) |
| 1m B8 D11, one lane | 342/hr | 0% | 316 merges/hr, p90 13 min |
| 1m B8 D11, one lane | 342/hr | 0.2% / 0.5% / 1% / 3% | about 213-233 / 118-124 / 85 / 47 merges/hr |
| 4 lanes of 250k | 342/hr | 1% / 3% | keeps up, p90 about 1 h 58 / 54 unmerged after a 6 h drain |
| 20 lanes of 250k | 1,712/hr | 1% / 3% | keeps up, p90 about 2 h / 206 unmerged |

Parallel bisect and adaptive batch did not help at 342/hr. Stacked speculation means one red batch discards everything behind it.

## Running it

```
buzzsaw queue run    -repo OWNER/REPO -base BRANCH [-label queue] [-tier 250k | -batch 6 -depth 5] [-lanes N [-integrate]] [-adaptive-batch -min-batch 2] [-parallel-bisect] [-isolate-failures [-bisect-fanout 3 -max-bisect-builds 5]] [-metrics-addr :9090] [-trigger KIND] -events queue.jsonl
buzzsaw queue shadow -repo OWNER/REPO -base BRANCH -admit-labels lgtm,approved -variants 6:5:0,1:4:0,6:5:0.02 -ci-wall 12m [-metrics-addr :9090] -events shadow.jsonl
buzzsaw queue shadow -repo OWNER/REPO -base BRANCH -label-profile hive -events shadow.jsonl   # admit on Hive stage labels
buzzsaw queue report -events shadow.jsonl -ci-minutes 135 [-repo OWNER/REPO -base BRANCH]
```

* `run` uses the GitHub adapter for real: admitted PRs are batched on `buzzsaw/queue/N` branches (the `-ref-prefix` default; a lane's temp refs sit under `<prefix>/<lane>`), CI runs on push, red batches bisect, green ones fast-forward the base. Name every CI job the build needs in `-required-checks` (or one aggregate job): a commit with only some checks reported would otherwise look green.
* `-ref-prefix` (default `buzzsaw/queue`) names the temporary branch namespace, and CI configuration must match it: every recipe in [ci-triggers.md](ci-triggers.md) starts CI on `buzzsaw/queue/**` (the Tekton Pipelines as Code recipe pins `on-target-branch: "[refs/heads/buzzsaw/queue/*]"`). Running with a different prefix, for example to run two queues against one repository, needs that CI configuration moved to the new prefix too, or batches build with no CI started on them.
* `-max-wait` (default 2m, `MaxWait` above) flushes a short batch once its oldest PR has waited that long, so a pool smaller than `-batch` still lands instead of waiting forever for more PRs.
* with `-lanes N` (or a lane tier) `run` starts N queues routed by PR number; each lands on its own `<base>-lane-<i>` branch, which the operator creates first, and lane branches reach the trunk only with `-integrate`.
* `shadow` is read-only. The GitHub adapter runs with `DryRun` (any non-GET request is refused with `ErrDryRun`), and `internal/mergeq/shadow` gives each variant a virtual host: temp refs are hashes, a build is red only for PRs picked by the variant's failure rate, CI takes `-ci-wall`, fast-forwards move a private tip. Admission is the label set plus a green head: `-admit-labels` (all required), `-admit-any-labels` (any one suffices) and `-hold-labels`, or `-label-profile hive`, which maps the Hive stage labels (`stage/010-actionable` or `stage/020-claimed` admit; `needs-human`, `stage/045-needs-decision` and `do-not-merge/hold` hold) so a shadow run on a Hive repository admits the PRs Hive itself would. Explicit label flags override the profile's values. A PR that really merged stays in the virtual queue until the virtual queue lands it, so both timelines can be compared. `-metrics-addr` serves every variant's snapshot on one endpoint, the variant name as the `lane` label, so tick health is scrapeable during a long comparison run, and its `/healthz` fails once the variant longest without a successful tick passes 3 polls. Not modelled: conflicts between members, real CI flakiness, and reviewers.
* Every call is logged by `internal/mergeq/obs` as JSON lines (admit, build, conflict, result, land, eject, cancel, moved, stats, comment). The field-level schema of a line, the closed event-name set across all variants and the variant values are documented in [event-log.md](event-log.md). `report` turns the log into merges per hour, batch sizes, bisects (red builds with more than one member), builds and extra CI minutes per merge, and time to merge (admit to land) p50 and p90. Lines the reader cannot parse are counted and named in a report footer, so a log truncated by a crashed run cannot shorten the report silently.

### Which PRs `queue run` admits on GitHub

A PR is admitted when it is open against `-base` (with lanes, against the lane branch) and carries the `queue` label (`-label`). `-admit-any-labels`, or the admission labels of `-label-profile`, replace that rule: any one of them admits. `-admit-labels` replaces both: every label in it is required. A draft, or a PR with a `-hold-labels` label, is held. `queue shadow` applies the same label rules.

These PRs are skipped even when labelled, with no line in the event log:

* PRs from forks, unless `-allow-forks` is set. Fork code must not run on the queue runners (see [reference-architecture.md](reference-architecture.md)).
* Head branches starting with `sync/` or `topup/` (forward-merge PRs). `-exclude-branches` replaces the list; an empty value disables it.
* PRs labelled `queue/failed`. An ejection adds that label and removes the `-label` label (`queue`), so to re-queue, remove `queue/failed` and, if admission is by that label, add it again.

### Unattended auth (GitHub App)

`queue run -app-id ID -app-key-file KEY.pem` (env `BUZZSAW_APP_ID`, `BUZZSAW_APP_KEY_FILE`, optional `BUZZSAW_APP_INSTALLATION_ID`) mints installation tokens scoped to `-repo` with only contents, pull_requests and issues write and checks, statuses read. Tokens are renewed 10 minutes before they expire, so the queue uses the App's own rate-limit budget and not a human's. The App token does not cover `-trigger github-actions`: it has no Actions permission and is not used for the `workflow_dispatch` call, so also pass `-trigger-token-env` naming a separate token with Actions write (see [CI triggers](ci-triggers.md#starting-ci)). Without an App, a dedicated bot token in `GITHUB_TOKEN` works; it needs repo write.

## Non-goals and risks

* Not a CI engine or a git host. Policy (who may be admitted, reviews, DCO) stays with the
  caller; the queue only consumes an admission signal.
* Squash landing is out of v0. It needs git-data-API commits per member and a tree proof
  (see rollout doc for the proof validated on GitHub).
* Base-branch push rights for the queue identity are a security decision per host.
