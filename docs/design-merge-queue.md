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
  `MaxWait`, or at once if the lead PR has priority > 0 (hotfix).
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
| Forgejo and Gitea | same endpoints (Gitea/Forgejo expose refs, merges via PR API or git push) | commit statuses | branch update API or git push | planned |
| GitLab | branch API + merge via git push | pipelines for a ref | push fast-forward (merge-train API optional) | planned |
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
Actions on `buzzsaw/queue/**`, GitLab CI, Forgejo Actions, Tekton Pipelines as Code).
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
plus the forge's token variable. Run once against github.com (public repo, no token). Not done:
containerised Forgejo and Gitea in CI, a live GitLab, and write-path conformance on a real host.

### 6. Tiers (per `buzzsaw-plan`)

Tiers are config presets (`-tier NAME`, `mergeq.TierByName`); explicit `-batch`, `-depth` and `-lanes` override them.
Every number below is **simulated** on the fake forge. Nothing at 1M or 5M has been run against a real host.

|     Preset |            Offered load |                                          Shape |                                                                                                                                                                                                                                            Status |
|-----------:|------------------------:|-----------------------------------------------:|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------:|
|     `250k` | 28.5/hr avg, 86/hr peak |                             one lane, B=6, D=5 |                                                                                                                                                                                                            simulated 80/hr at 1% bad; usable live |
|       `1m` |       114 avg, 342 peak |                            one lane, B=8, D=11 |                                                                                                                                                                     simulated; holds 342/hr only at about 0% post-CI failures, so not a 1M answer |
| `1m-lanes` |                342 peak | 4 lanes of the 250k preset, split by PR number | simulated; keeps up at 1% bad, falls behind at 3%; runs live on lane branches (`-tier 1m-lanes`, or any count with `-lanes N`); the integration queue that merges lane branches into the trunk (`-integration`) is simulated only, never run live |
|       `5m` |     571 avg, 1,712 peak |                    20 lanes of the 250k preset |       simulated; keeps up at 1% bad, falls behind at 3%; runs live on lane branches (`-tier 5m`, or any count with `-lanes N`); the integration queue that merges lane branches into the trunk (`-integration`) is simulated only, never run live |

Lane routing: by PR number (`-lanes N`), by the files a PR touches, or by CODEOWNERS ownership (both via
`-routes`, see below). Each lane gets its own base and temp-ref prefix (`<prefix>/<lane>`).
`buzzsaw queue run` names lane i's landing branch `<base>-lane-<i>` (the dash keeps the ref outside the trunk branch's
namespace: git cannot store `refs/heads/main/lane-0` next to an existing `refs/heads/main`) and refuses to start until
the operator has created those branches at the trunk tip (for example `git push origin main:refs/heads/main-lane-0`).
PRs must target the lane branch they route to. Lane runs share one event log (the lane is the variant, so
`queue report` summarises each lane) and one metrics endpoint (every sample carries a `lane` label).

Routing by files and the integration queue (v0, simulated only):

* **File lists.** `forge.PR.Files` carries the paths a PR changes. The GitHub adapter fills it on demand
  (`FetchFiles`, set by `queue run` whenever `-routes` is given). The file list is fetched for each listed PR on every tick. The fake forge
  always fills it. The Forgejo, Gitea and GitLab adapters do not yet, so with those forges every PR routes
  to the mixed lane.
* **Path routing** (`-routes FILE`, lines of `PATTERN LANE`): a PR whose files all match rules of one lane routes
  there; a PR touching several lanes, matching no rule, or reported without files routes to the lane the required
  `*` line names (the mixed lane). Pattern syntax follows CODEOWNERS: a leading slash anchors at the root, a
  trailing slash matches a directory's contents, a pattern without a slash matches a file name at any depth,
  `*` matches within one segment and `**` across segments. The first matching rule wins.
* **CODEOWNERS routing** (`-routes FILE` plus `-codeowners FILE`): the routes file lines become `OWNER LANE`, and
  a file's owners are those on the last matching CODEOWNERS pattern (a `!` pattern clears them). A PR whose files
  all resolve to one lane routes there, everything else to the mixed lane.
* **Integration queue** (`-integration`, also available as `-integrate`): a queue whose members are the lane branches. A
  lane tip that has moved past what the trunk integrated is a queued change, batched, built and landed like a
  PR (lane members carry negative numbers in lane order). A lane tip that fails integration alone or
  conflicts is parked until the lane lands newer content and its branch moves; cross-lane breakage therefore needs
  an operator. After a restart a lane whose tip equals the trunk tip is known integrated, but a lane the trunk
  already contains without being at its tip is rebuilt once and lands as a no-op. A lane must not be named
  `integration`, because its temp branches would share the integration queue's prefix.
* Lanes a routing table names land on `<base>-lane-<NAME>`, so lane names must be letters, digits and dashes.
  A PR that targets a lane branch its files do not route to is dropped by that lane's router and queued by
  no lane: the operator sees it sit admitted but unmerged.

Queue core options (all opt-in): `-adaptive-batch` and `-min-batch` (halve B on red, grow on green),
`-parallel-bisect` (build both bisect halves on the base tip instead of stacked), `-metrics-addr` (Prometheus text at `/metrics`).
Temp branches are named `prefix/<runid>-<seq>`. On the first tick, a forge implementing the optional `forge.RefLister`
(fake and GitHub) has leftovers from a crashed run deleted. Forgejo, Gitea and GitLab do not list refs yet, so an
operator must delete orphans there. After a restart PRs lose their original enqueue time (adapters do not set `EnqueuedAt`),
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

Tier simulations (`BUZZSAW_SIM_TIERS=1 go test ./internal/mergeq -run SimulateTiers -v`, seed 86, all simulated):

|                            Config |     Load |              Bad rate |                                                              Result |
|----------------------------------:|---------:|----------------------:|--------------------------------------------------------------------:|
|                        250k B6 D5 |    86/hr |                    1% |                                          80.3 merges/hr, p90 73 min |
|                        250k B6 D5 |    86/hr |                    3% |                                          50.3 merges/hr, p90 2 h 11 |
|            250k + parallel bisect |    86/hr |               1% / 3% |                             p90 59 min / 56.3 merges/hr, p90 1 h 35 |
|             250k + adaptive batch |    86/hr |                    1% |                                     no gain (more builds per merge) |
|               1m B8 D11, one lane |   342/hr |                    0% |                                           316 merges/hr, p90 13 min |
|               1m B8 D11, one lane |   342/hr | 0.2% / 0.5% / 1% / 3% |                         about 213-233 / 118-124 / 85 / 47 merges/hr |
|                   4 lanes of 250k |   342/hr |               1% / 3% |          keeps up, p90 about 1 h 58 / 54 unmerged after a 6 h drain |
|     4 lanes of 250k + integration |   342/hr |               1% / 3% |  same lane throughput, builds per merge 0.30 to 0.37 / 0.44 to 0.53 |
| 4 path-routed lanes + integration |   342/hr |               1% / 3% | 173 merges/hr, p90 1 h 32 / 120.5 merges/hr, p90 4 h 19, no backlog |
|                  20 lanes of 250k | 1,712/hr |               1% / 3% |                              keeps up, p90 about 2 h / 206 unmerged |
|    20 lanes of 250k + integration | 1,712/hr |               1% / 3% |  same lane throughput, builds per merge 0.28 to 0.43 / 0.45 to 0.63 |

Parallel bisect and adaptive batch did not help at 342/hr. Stacked speculation means one red batch discards everything behind it.

The integration queue costs about 0.07 to 0.18 extra builds per merge at these loads (one integration batch
amortises several lane landings). Path-routed lanes beat number-routed lanes at 342/hr (173 versus 152 merges/hr
at 1% bad) because bad PRs concentrate in the mixed lane instead of bisecting inside every lane. All numbers are
simulated on the fake forge.

## Running it

```
buzzsaw queue run    -repo OWNER/REPO -base BRANCH [-label queue] [-tier 250k | -batch 6 -depth 5] [-lanes N] [-routes routes.txt [-codeowners CODEOWNERS]] [-integration] [-adaptive-batch -min-batch 2] [-parallel-bisect] [-metrics-addr :9090] [-trigger KIND] -events queue.jsonl
buzzsaw queue shadow -repo OWNER/REPO -base BRANCH -admit-labels lgtm,approved -variants 6:5:0,1:4:0,6:5:0.02 -ci-wall 12m -events shadow.jsonl
buzzsaw queue report -events shadow.jsonl -ci-minutes 135 [-repo OWNER/REPO -base BRANCH]
```

* `run` uses the GitHub adapter for real: admitted PRs are batched on `buzzsaw/queue/N` branches, CI runs on push, red batches bisect, green ones fast-forward the base. Name every CI job the build needs in `-required-checks` (or one aggregate job): a commit with only some checks reported would otherwise look green.
* with `-lanes N` (or a lane tier) `run` starts N queues routed by PR number; each lands on its own `<base>-lane-<i>` branch, which the operator creates first, and the lane branches reach the trunk only through `-integration`.
* with `-routes FILE` the lanes come from the routing table instead of `-lanes`: lines of `PATTERN LANE` route by the files a PR touches, or `OWNER LANE` together with `-codeowners FILE` route by ownership. The one `*` line names the mixed lane, which takes PRs touching several lanes. Each lane lands on `<base>-lane-<NAME>`.
* with `-integration` `run` also starts the integration queue, which merges the lane branches into `-base` (see the integration queue bullet above).
* `shadow` is read-only. The GitHub adapter runs with `DryRun` (any non-GET request is refused with `ErrDryRun`), and `internal/mergeq/shadow` gives each variant a virtual host: temp refs are hashes, a build is red only for PRs picked by the variant's failure rate, CI takes `-ci-wall`, fast-forwards move a private tip. Admission is the label set plus a green head. A PR that really merged stays in the virtual queue until the virtual queue lands it, so both timelines can be compared. Not modelled: conflicts between members, real CI flakiness, and reviewers.
* Every call is logged by `internal/mergeq/obs` as JSON lines (admit, build, result, land, eject, cancel). `report` turns the log into merges per hour, batch sizes, bisects (red builds with more than one member), builds and extra CI minutes per merge, and time to merge (admit to land) p50 and p90.

### Unattended auth (GitHub App)

`queue run -app-id ID -app-key-file KEY.pem` (env `BUZZSAW_APP_ID`, `BUZZSAW_APP_KEY_FILE`, optional `BUZZSAW_APP_INSTALLATION_ID`) mints installation tokens scoped to `-repo` with only contents, pull_requests and issues write and checks, statuses read. Tokens are renewed 10 minutes before they expire, so the queue uses the App's own rate-limit budget and not a human's. Without an App, a dedicated bot token in `GITHUB_TOKEN` works; it needs repo write.

## Non-goals and risks

* Not a CI engine or a git host. Policy (who may be admitted, reviews, DCO) stays with the
  caller; the queue only consumes an admission signal.
* Squash landing is out of v0. It needs git-data-API commits per member and a tree proof
  (see rollout doc for the proof validated on GitHub).
* Base-branch push rights for the queue identity are a security decision per host.
