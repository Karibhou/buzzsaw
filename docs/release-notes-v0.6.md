# Buzzsaw v0.6.0 release notes

Buzzsaw v0.6.0 builds with Go 1.27.5, addressing the Go standard-library
security finding tracked in [#557](https://github.com/hivecommons/buzzsaw/issues/557).
It also adds repository statistics, splits measured change CI time into
waiting and running, expands Tekton support, and adds operator alerts and
runbooks.

## Added

- `measure` (and `/v1/measure` and `/v1/panel`) now splits each merged
  change's CI time into waiting for a runner and running, as `change_ci`:
  wall time from the change's first job queued to its last job completed on
  the head that merged, across attempts, with the part of it during which a
  job was queued and none was running (blocked waiting) and the part during
  which one was running, each as p50 and p90, plus the median waiting share.
  Every figure is measured from job timestamps, never estimated; changes
  whose jobs lack a timestamp are not counted, and the section is left out until
  `--min-samples` (default 5, `min_samples` on the endpoints) changes carry
  full timestamps. It is computed in the same panel refresh, so a dashboard
  reading it costs no extra API calls. On `/v1/panel` the `min_samples`
  parameter is shared with the diagnose rules: it also sets the minimum
  observations before a rule fires, and the two cannot be set
  independently. See `docs/using-buzzsaw-with-hive.md`.
- `BuzzsawEventLogRotateFailures` now pages on
  `buzzsaw_events_rotate_failures_total`. The counter already shipped, but no
  rule read it, so rotation or pruning could fail while event writes still
  succeeded: every other alert and `/healthz` stayed green while the
  `-events` size caps went unenforced and the log grew toward a full volume
  (on the loop, the one shared with the guard state). The series is
  label-free, so one rule covers the queue, the loop and unstick; the new
  runbook section says to find the owner by its `-metrics-addr` endpoint.
- The queue and the loop now page when their event log writes fail:
  `BuzzsawQueueEventLogErrors` on `buzzsaw_queue_event_log_errors_total`
  and `BuzzsawLoopEventLogErrors` on `buzzsaw_loop_event_log_errors_total`.
  Both counters already shipped, but no rule read either, so a full or
  read-only events volume kept ticks and rounds succeeding (every other
  alert and `/healthz` green) while the audit trail silently stopped and
  `queue report` under-reported the run. The new runbook sections name the
  volume causes (full, read-only, lost `fsGroup`) and say to re-derive the
  missing window from forge state after the repair.
- The weekly `pin-check` run now also compares the forge versions the live
  conformance tier pins with the release lines each upstream currently
  maintains (Forgejo's latest and LTS lines, Gitea's current and previous
  line, GitLab's maintained minors), and opens an issue when a tested line
  has fallen out of security maintenance. The digest watch alone cannot see
  that class of staleness: an end-of-life tag keeps matching its pinned
  digest forever, so the tier could keep running host software no operator
  should. The new `tools/checkforgeversions` performs the comparison and
  fails loudly when an upstream cannot be read or a pin goes missing from
  the workflows; pull requests that touch the pins or the tool run it
  without filing.
- The integration lane (`queue run -integrate`) now says when it gives up on a
  lane tip that conflicts or fails CI on its own: a warn log line names the lane,
  tip and cause, the new `buzzsaw_queue_integrate_skipped_lanes` gauge counts
  lanes that have not reached the trunk since, and the
  `BuzzsawQueueLaneNotIntegrating` alert pages on it. Before, ticks kept
  succeeding while that lane's merged PRs silently stayed off the trunk.
- The integration lane (`queue run -integrate`) now pages when its tick
  panics: `BuzzsawQueueIntegrateTickPanics` on
  `buzzsaw_queue_integrate_tick_panics_total`. The counter already shipped,
  but no rule read it, and a recovered panic unwinds past the error recording,
  so `BuzzsawQueueTickErrors` stayed flat for it while the loop's retry kept
  the stuck gauges and `/healthz` green; lane tips only the panicked tick was
  carrying sat unmerged on their lane branches with every alert quiet, and
  finding the bug needed an operator scraping the counter by hand. The
  runbook section tells the bug from a failing forge lane and names the stack
  to report.
- The queue now pages when a landed PR's merge notice fails to post:
  `BuzzsawQueueLandCommentErrors` on
  `buzzsaw_queue_land_comment_errors_total`. The counter already shipped,
  but no rule read it, so a queue whose token lost the comment write scope
  (or a forge whose comment API failed) kept landing PRs with
  `buzzsaw_queue_landed_total` rising, ticks succeeding and every other
  queue alert green while each merged PR carried no trace of how or why it
  merged: a landing is a fast-forward of the base branch, not a PR merge,
  so the notice is the only record on the PR. The new runbook section names
  the causes (token scope, forge outage) and says no restart is needed;
  the event log's failed `comment` events and `queue report`'s "Comments
  lost" column name the PRs that landed without a notice.
- The per-lane queue now counts recovered tick panics in `buzzsaw_queue_tick_panics_total{lane}`. Before, a panic that unwound past the tick health record was counted nowhere, so an intermittent panic left every queue metric and alert green. `tick_errors_total` keeps its meaning and does not count panics.
- The loop alert group now pages when the loop stops acting on PRs it cannot
  read: the new `BuzzsawLoopUnreadPRs` warning fires on
  `buzzsaw_loop_unread_prs > 0` held for 30 minutes, with a
  `BuzzsawLoopUnreadPRs` section in `runbooks/loop.md` naming the per-round
  WARN line, the budget and rate-floor causes, and the fixes. Before, a loop
  dropping PRs every round (API budget, rate floor or a failed read) kept
  `last_round_success_seconds` fresh and `/healthz` at 200, so
  `BuzzsawLoopStale` and `BuzzsawLoopActionFailures` stayed quiet and nobody
  was paged while the governor acted on nothing.
- Serve SLO objective 5 (`docs/slo.md`), the merge pace against the pace
  line, now pages: `buzzsaw_panel_pace_avg_per_hr{repo}` and
  `buzzsaw_panel_pace_peak_per_hr{repo}` export the pace line next to the
  window rate on the serve `/metrics` endpoint (previously the constants lived
  only in the `/v1/panel` `pace` object, so any rule needed a hardcoded site
  constant), and the new `BuzzsawMergePaceBelowLine` warning in the
  `buzzsaw.serve` group fires when the rate sits below the pace line for 30
  minutes while the queue holds admitted PRs, the objective's offered-work
  gate. Unlike `BuzzsawQueueMergesStalled`, which needs zero landings for 6
  hours, it fires while PRs still land below the line, where every other
  alert stayed green. The runbook (`runbooks/queue.md`) gains the matching
  section, which reads the scoreboard, tells review waits, a stuck batch and
  supply below the line apart, and notes the no-queue shape (queue at 0
  replicas) as a follow-up: no exported series yet gates it.
- Each group in `deploy/buzzsaw-alerts.yaml` now ships a rule that fires when
  the component's metrics have been gone for 15 minutes:
  `BuzzsawServeMetricsAbsent`, `BuzzsawQueueMetricsAbsent` and
  `BuzzsawLoopMetricsAbsent`. Every other rule needs its series to exist, so a
  component scaled to zero, crash looping before its metrics listener starts or
  dropped from scrape discovery paged nobody. Before applying the file, delete
  the rule of any component you do not run, including a queue kept at 0
  replicas, and silence the queue's rule during a deliberate pause. The runbooks
  gain matching sections.
- The `buzzsaw.serve` alert group now pages when serve's best-effort panel
  enrichment lookups or capacity issue filings start failing:
  `BuzzsawPanelEnrichFailures` on `buzzsaw_panel_enrich_failures_total` and
  `BuzzsawCapacityFilingErrors` on `buzzsaw_capacity_filing_errors_total`.
  Both counters already shipped and serve SLO objective 6 (`docs/slo.md`)
  names them as objectives, but no rule read either series: a fine-grained
  token without the scope a source needs, a mistyped `BUZZSAW_HIVE_URL` or a
  capacity filing without a writable token kept the panel fresh
  (`buzzsaw_panel_state` 1, `/readyz` 200), so the scoreboard, merge
  coverage, issue links, review timings or the forge filing went missing
  while every other alert stayed green, and a capacity shortfall stayed
  unreported on the forge. The new runbook sections
  (`runbooks/serve.md`) map the `source` label to the credential at fault
  and name the no-token and dry-run cases, and the sole-signal test pins
  both expressions to the rules file and the runbook so a rule and its
  section cannot drift apart.
- `serve` now answers `GET /v1/repo-stats`: how long a change usually spends in
  each stage (`checks`, `review_wait`, `in_review`), learned per repository from
  per-change samples over a rolling window (`BUZZSAW_REPO_STATS_WINDOW`, default
  7 days), every configured repository in one answer with an optional repeatable
  `repo` filter. A hive managing many repositories can send new work where there
  is room and hold back the full ones, and say why in one sentence ("checks take
  34 minutes"), without growing a second measurement: reading the endpoint never
  calls the forge, and filling the store reuses what the panel refresh already
  reads (no added API call per repository). The `checks` stage carries the
  wait/run split of `change_ci` along; below the minimum sample count
  (`BUZZSAW_REPO_STATS_MIN_SAMPLES`, default 5) a stage says so with its samples
  and no durations; a repository whose refresh fails keeps its last figures with
  their `as_of` and an error. Samples survive a restart and are capped
  (`BUZZSAW_REPO_STATS_MAX_SAMPLES`, default 10000 per repository); reading a
  repository reopens its persisted samples, so a quiet repository stays answered
  after the idle sweep drops its panels, and a store file untouched for longer
  than the window is swept away so the persisted stores stay bounded. Works for
  the GitHub Actions and Tekton backends alike. See `docs/repo-stats.md`.
- Unit tests now cover review-time clock building (`ReviewClocks`,
  `fetchEvidence` and `clocksFor` in `internal/app`): per-head event
  matching, exclusion of the review's own check, superseded heads, the
  per-refresh fetch budget, cached evidence reuse, failed reads staying
  out of the cache, and hive timing overriding local throttle history,
  which previously had no direct tests.
- The `buzzsaw.serve` alert group now ships `BuzzsawServe5xx`, which fires
  when any route other than `/readyz` answers 5xx (a failed computation's
  502, or a handler panic, which the instrument middleware records as a 500)
  within 10 minutes. Serve SLO objective 4 (`docs/slo.md`) already named any
  such response a violation, but no rule selected 5xx codes on user-facing
  routes, so a panic or a persistent 502 on `/v1/panel` paged nobody; the
  runbook (`runbooks/serve.md`) gains the matching section, which tells a
  reported 502 with a failure cause apart from a recovered panic and points
  at the log lines that carry both.
- The `buzzsaw.serve` alert group now ships `BuzzsawServeLatencyHigh`, which
  fires when the mean latency of a serialization-only route (`GET /v1/panel`
  or `GET /v1/size`) stays above 1 second for 15 minutes. Serve SLO objective 3
  (`docs/slo.md`) already named that mean an objective, but no rule referenced
  the duration series, so a serve-side slowdown (a growing panel payload, cache
  lock contention or serialization cost) paged nobody while the staleness,
  readiness, rate and 5xx alerts all stayed green; the runbook
  (`runbooks/serve.md`) gains the matching section, which tells a payload
  problem from lock contention and names the knobs to retune, including the
  threshold itself, which objective 3 defines as a starting target to tighten
  per site.
- `buzzsaw serve` now takes the backend flags, so the HTTP endpoints
  (`/v1/measure`, `/v1/diagnose`, `/v1/panel`) serve a Tekton source:
  `--adapter tekton` with `--kubeconfig` and `--namespace`, and
  `--pr-source` with `--api-url` when the forge is not GitHub, configure
  every request through the same code path the CLI uses. The backend is
  chosen at startup, not per request, and serve refuses to start on an
  unknown name or a non-GitHub PR source without its API root, so a
  misconfiguration is a startup error rather than a panel that never
  refreshes. `/v1/unstick` and `/v1/loop` still read the GitHub forge. See
  `docs/design-adapter-boundary.md`.
- `measure` and `diagnose` now run against Tekton CI: `--adapter tekton`
  reads `PipelineRun` and `TaskRun` custom resources from the cluster's
  Kubernetes API through a kubeconfig (`--kubeconfig`, `--namespace`, or the
  in-cluster service account config inside the cluster), so the cost
  diagnosis half of Buzzsaw reaches the forge named in the repository
  description. Runs map with their conclusion, queue time and matrix
  TaskRuns; PR state (merged PRs, changed files) is still read from the
  GitHub forge, so `GH_TOKEN` stays required. See
  `docs/design-adapter-boundary.md` for the mapping and its limits.
- `measure` and `diagnose` on the `tekton` adapter now read PR state from the
  forge that hosts the repository instead of always from GitHub: pass
  `--pr-source forgejo` or `--pr-source gitea` with `--api-url` (or
  `BUZZSAW_FORGE_URL`) and a token from `FORGEJO_TOKEN` or `GITEA_TOKEN`
  (`--token-env` overrides the variable), and merged PRs and changed files
  come from that forge's v1 API. A Tekton deployment whose repository is not
  on GitHub no longer needs `GH_TOKEN` at all; the GitHub default keeps the
  old behaviour. Closed PR state and file lists are cached on disk the way the
  GitHub adapter caches them, and the panel skips its GitHub-only enrichment
  (issue links, queue landing comments) for a non-GitHub forge instead of
  failing against a host that does not hold the repository. See
  `docs/design-adapter-boundary.md`.
- The queue now pages when GitHub App installation token mints fail:
  `BuzzsawTokenMintFailures` on `buzzsaw_token_mints_total{result="error"}`.
  The counter already shipped, but no rule read it, so a mint endpoint
  failing inside the 10 minute renewal window kept ticks succeeding on the
  cached token (every other alert and `/healthz` green) until it expired,
  and a credential break paged only through the generic tick error alert.
  The new runbook section tells the transient shape from a rotated key or
  suspended installation and uses `buzzsaw_token_expiry_seconds` to show how
  long the cached token has left.
- `deploy/buzzsaw-alerts.yaml` gains a `buzzsaw.unstick` group, with
  `runbooks/unstick.md`, for supervised `unstick --apply --loop` runs: a stale
  round, failing actions, unread PRs, event log write failures and missing
  metrics now page. Delete `BuzzsawUnstickMetricsAbsent` if no supervisor keeps
  such a run going, since a finished run exports nothing.

## Changed

- - The `BUZZSAW_CAPACITY_*` knobs now go through the same environment reader
    as the other `BUZZSAW_*` tunables, so a rejected value logs the shared
    `ignoring invalid NAME="value", keeping default D` warning (once per value,
    the first time it is read) instead of the capacity-only wording. Accepted
    values are unchanged. The unstick and loop kill switches share one
    implementation of their existing rule: any value but `0` or `false`
    engages them.
- CI now enforces the coverage policy that `codecov.yml` described but no
  workflow ever ran: the test job measures total statement coverage from its
  `coverage.out` profile and fails a pull request whose total drops below the
  floor recorded in `.coverage-floor`, 60.9% (main's recorded 61.9% minus the
  1% drop the old gate allowed). `codecov.yml` is deleted, so the gate needs
  no external service; a pull request that raises coverage raises the floor
  in the same change. The profile artifact upload and the job summary line
  are unchanged.
- `make lint`, and so CI, now fails when a file holds an em or en dash. The
  rule was written in `AGENTS.md` and `CONTRIBUTING.md` but nothing checked it,
  and one violation was waiting in a changelog fragment for the next release
  notes. The new `tools/checkdashes` prints the file and line of each dash.
- The `cmd/buzzsaw` tests no longer wait out second-scale run bounds to
  observe behavior that appears in tens of milliseconds. The shadow-run
  tests bound their runs with `-duration 500ms` instead of 3s and 5s (the
  `-poll 50ms` flag still yields several ticks, and the `/healthz` bound
  the failing-tick test awaits still trips at 150ms), the supervised loop
  tests pace with `-interval 100ms` instead of 1s, and the metrics retry
  bounds `metricsRetryMin` and `metricsRetryMax` are now variables the
  bind-retry test shrinks to milliseconds instead of sleeping through the
  production first-retry second (a deployed run keeps the same defaults,
  and each run captures its bounds before the retry goroutine starts, so
  a test restoring them cannot race it). The package took about 19s per
  CI run (measured); the estimate for the new bounds is 3 to 4s, with no
  assertion weakened: every poll loop still checks the same conditions at
  the same 10 to 50ms granularity, only the run bounds and retry backoff
  shrank to match.
- Buzzsaw now builds with Go 1.27.5 instead of the end-of-life Go 1.24, which
  no longer gets security fixes and left 48 known standard library
  vulnerabilities in the shipped binary (measured with govulncheck). A weekly
  govulncheck workflow now watches for new ones, and the image scan fails on
  HIGH as well as CRITICAL findings.
- The live conformance tier now runs against Forgejo 15, the long-term support
  line, instead of Forgejo 11, which no longer receives security fixes. The
  image is pinned by tag and digest (15.0.15, measured from the registry on
  2026-12-30), and the tested-version table in docs/forges.md names the new
  line. The adapter is unchanged; the Forgejo 11 testbed figures in the load
  studies keep their version label because they were measured on that release.
- The live conformance tier now runs against Gitea 29, the current release line
  (v29.0.0, 2026-12-28), instead of Gitea 1.24, which no longer receives
  security fixes. The image is pinned by tag and digest (29, measured from
  Docker Hub on 2026-12-30), and the tested-version table in docs/forges.md
  names the new line.
- The live conformance tier now runs against GitLab CE 19.6 instead of GitLab
  CE 17.11, which no longer receives security fixes. The image is pinned by
  tag and digest (19.6.4-ce.0, measured from Docker Hub on 2026-12-30), and the
  tested-version table in docs/forges.md names the new line. The 19.6 image
  reports Docker-healthy before its first reconfigure finishes, so the
  gitlab-live job now retries the root token mint and its API probe until the
  host has converged.
- CI's total statement coverage sat at 81.2% (measured, ci.yml run 52765030876),
  below the 85% bar the org audit set. Tests now cover the least-measured
  packages: the `queueload` testbed against an in-memory Forgejo host (4.2%
  before), the `forgetest` conformance suite and its host-mock helpers, the
  `fake` forge's mock surface and error branches, the shared `testutil`
  fixtures, and the small helpers in `stats`, `ci`, `forge` and `review`.
  Total coverage measured from the same profile shape is now above the bar, and
  `.coverage-floor` rises with it, from 60.9% to 85.0%, so a pull request can
  no longer land below the bar the audit set.
- Removed three unused symbols (`headsRunPerWindow`, `simPR.reviewed` and
  `Source.candsErr`) that carried misleading doc comments. Behavior is
  unchanged.
- Removed three functions that no code path called, including tests
  (`ghactions.DirCacheMax`, `ghactions.DirCacheBytes` and
  `mergeq.Integrator.SinceLastTickSuccess`), as reported by deadcode. The
  disk cache limits are still read from `BUZZSAW_DIR_CACHE_MAX` and
  `BUZZSAW_DIR_CACHE_BYTES`, and `Queue.SinceLastTickSuccess` is unchanged.
  Behavior is unchanged.
- - The `BUZZSAW_UNSTICK_*` and `BUZZSAW_LOOP_*` knobs now read through the
    shared `envknob` reader, so rejected values log the standard
    `ignoring invalid NAME="value", keeping default D` warning once per value
    instead of unstick's private warning format. `BUZZSAW_UNSTICK_ACK_OWNER`
    also trims surrounding whitespace via `envknob.String`. Accepted values are
    unchanged.

## Fixed

- The `buzzsaw.queue` alert group now ships `BuzzsawQueueStuckAcrossRestarts`,
  which fires when the time since the last successful queue tick has crossed
  the `/healthz` bound (90 seconds, three times the default 30 second poll
  interval; scale it with `-poll`) for at least ten 30 second samples inside
  an hour. Under the shipped `deploy/buzzsaw-queue.yaml` liveness probe a
  wedged queue restarts roughly every 3 minutes and the gauge resets at every
  process start, so the existing `BuzzsawQueueStuck` (30 minutes without a
  successful tick) could never fire; the new rule counts past-bound samples
  instead of the gauge value, so the restart loop cannot hide the stall.
  The `/metrics` exposition no longer waits for a running tick either: a tick
  holds the queue's lock for its whole run, so a hung forge call or a rate wait
  inside it could starve the scrape of samples; the snapshot is now served
  from the last finished tick, with the tick health gauge recomputed without
  the lock.
  Closes hivecommons/buzzsaw#393.
- The queue and loop Deployments now probe `/healthz` for readiness.
  With this build, `kubectl rollout status` waits for a successful tick
  on every queue lane (including the optional integrator) or a successful
  loop round. For liveness checks on queue, loop and unstick, use
  `/healthz?probe=liveness` to allow three poll or pacing intervals for
  the first success. See `deploy/README.md` for the image upgrade and
  verification steps.
- `queue run`, `queue shadow` and `queue report` on GitHub now resolve their
  token through the same contract as `measure`, `serve` and `unstick`:
  `GITHUB_TOKEN` first (so a queue inside GitHub Actions keeps the workflow
  token), then `GH_TOKEN`, then `gh auth token`. Before, they read only
  `GITHUB_TOKEN`, so a shell set up by the README quickstart
  (`export GH_TOKEN=$(gh auth token)`) ran the queue unauthenticated, with no
  error, until it hit the 60 requests an hour limit or a private repository's
  404. A queue command that still finds no token now logs a warning at startup.
  An explicit `--token-env` is read on its own, as before. The `gh auth token`
  fallback now names the host the command calls (`--hostname`, the host of
  `--api-url`, default github.com) and ignores `GH_HOST`, so a credential stored
  for another instance can no longer be sent to the wrong host.
  `unstick` and `loop` pin the fallback the same way, to the host of their
  `--api-url`, so a GitHub Enterprise base URL gets that instance's credential
  and never github.com's. The github-actions trigger now dispatches to the
  resolved forge URL (`--api-url`, else `BUZZSAW_FORGE_URL`), the host its
  token was resolved for.
- The on-disk cache behind every serve and loop endpoint is now bounded in
  bytes as well as entries. `BUZZSAW_DIR_CACHE_BYTES` (default 512MiB, half
  the serve claim) drops the oldest entries by file modification time once a
  directory holds more than the budget, and a failed save enforces it too, so
  a cache volume that is already full sheds its oldest entries on the next
  write attempt instead of failing every save until an operator intervenes:
  the entry cap counted entries but never bytes, and one `jobs` entry can
  hold a thousand full job records, so an unauthenticated caller working
  through large public repositories could fill the `buzzsaw-cache` claim (or,
  on the loop, the `/state` claim shared with the guard state, crash-looping
  the deployment) with the entry count far under its cap. `/metrics` counts
  the removals as `buzzsaw_cache_evictions_total{reason}` (`bytes` or
  `entries`) so the budget's work is visible, and the serve runbook now
  documents the manual fallback: deleting `<cache-dir>/[0-9a-f]*.json` is
  always safe, the history store under `<cache-dir>/history/` is not
  disposable.
- The live Tekton job now installs Tekton Pipelines and Triggers from
  pinned versioned manifest URLs (pipeline v1.6.0, triggers v0.34.0) and
  checks each manifest's sha256 against digests recorded in the workflow
  before applying anything to the kind cluster. The upstream bucket serves
  its latest/ paths from whichever release is newest and publishes no
  checksum sidecar next to the manifests, so before, every matching pull
  request applied whatever the bucket happened to serve, unverified, and
  two runs a week apart could install different software. Bumping the
  pinned versions is now a deliberate, reviewed change, made the same way
  as the kubeconform pin in ci.yml.
- The deploy guide's upgrade steps said `/readyz` returns 503 while any
  configured panel is stale or failing to refresh, the opposite of the code
  (`panelCache.ready` answers 503 only once every counted panel is stale) and
  of `README.md`, `docs/slo.md` and `runbooks/serve.md`. An operator rolling
  out an upgrade could expect one broken repo to fail readiness and pull the
  pod from the Service, then conclude the probe or the `BuzzsawReadyzFailing`
  alert was broken when it did not. The guide now states the code's semantics,
  points at `buzzsaw_panel_state{repo}` for the single broken repo, and links
  to the serve runbook and README instead of restating their rules.
- The per-repo state `buzzsaw serve` keeps behind the panel cache is now
  bounded like the cache itself. The open history stores and the history and
  enrichment error counts of a repo are dropped once no panel entry for it is
  left, and at most `BUZZSAW_PANEL_CACHE_MAX` stores (default 256) stay in
  memory after each prune, so an unauthenticated caller working through public
  repositories or branches no longer grows memory and scrape cost for the life
  of the process. No trend is lost: a dropped store is reopened from its file on
  the next request, while a dropped error count restarts from zero. Files under
  `<cache-dir>/history/` that nothing has written for longer than
  `BUZZSAW_HISTORY_RETENTION` (default 7d) are removed, since every point in
  them has expired. `/metrics` reports the stores held in memory as
  `buzzsaw_history_stores`.
- - The capacity detector now logs one warning at startup for each `BUZZSAW_CAPACITY_*` variable whose value it discards (naming the variable, the rejected value and the default kept), and `docs/capacity-detection.md` documents the fallback.
- `Simulate` in `internal/mergeq/review` now picks the next readiness review
  with one linear pass over the waiting pool instead of rebuilding a candidate
  list and fully sorting it on every pick. The selection order is unchanged
  (the golden simulation table stays byte-identical), and the starved cells
  that dominated `TestSimulateTable` under the race detector get much faster.
- `serve` validated the `repo` query parameter on /v1/unstick and /v1/loop but
  took `base` raw, and the GitHub adapter spliced it into the authenticated ref
  lookup path unescaped, so a caller could steer the request off the intended
  endpoint with dot segments or query and fragment metacharacters and read the
  upstream error body that came back. `base` is now checked against a
  branch-name pattern at the server boundary, and the adapter escapes the branch
  and prefix values it splices into ref paths per segment, as the Forgejo
  adapter already did, so the escaping also covers the values other callers
  pass to the write paths.
- The `replay_prs` query parameter of the unauthenticated `/v1/diagnose` and
  `/v1/panel` routes is now capped at 400, twice the default of 200, and
  rejected with the same 400 error shape the `max_pages` cap returns. Every
  replayed PR costs one `PullRequestFiles` call on the server token, so an
  unbounded value let one request replay as many merged PRs as the run window
  held, pinning the request for its full 9 minute timeout and draining the
  shared GitHub rate budget every other consumer of the token depends on. The
  OpenAPI document records the maximum (#521).
- The runner capacity status now reports `unknown` wherever the detector
  itself declines to judge, instead of `ok`. Before, `state: "ok"` and
  `buzzsaw_capacity_state{repo} 0` were shown for 1 to 4 recent queue
  samples with a failed live queue read, or with a sub-threshold queued
  count, exactly the observations the detector answers with "insufficient
  data" and no action; only zero samples plus a failed read reported
  `unknown`. A quietly broken jobs API read on a low-traffic repository was
  therefore indistinguishable from genuinely fine capacity. The `unknown`
  summary now names the cause ("no queue samples and the live queue was not
  read" or "too few queue samples to judge"), so the documented recorded
  cause reaches `/v1/panel`; enough samples with a failed live read, an
  idle queue and a queue over the threshold are still judged as before.
  Closes hivecommons/buzzsaw#531.
- - The panel `capacity` state is now `unknown` whenever the detector declines to judge for lack of data (fewer than `BUZZSAW_CAPACITY_MIN_SAMPLES` recent samples while the queue is not fully idle, or a failed live queue read), instead of `ok`, matching `docs/capacity-detection.md`.
- The `tekton-live` CI job now runs its kind node image and the test recipe's
  `busybox` step image pinned by digest, and the weekly `pin-check` watch
  re-resolves both, reading `test/live/tekton.yaml` alongside the workflow
  files. The recipe's step image was pulled by mutable tag, so whoever can move
  that tag on Docker Hub could change what the job runs on pull requests without
  the change appearing in a reviewed diff. The node image was already pinned by
  kind's built-in default; the pin is now explicit here, so a change to it is
  reviewed and watched.
- GitHub release pages now carry the curated release notes even when a tag
  is cut before its notes PR merges. The release job reads the notes file
  from `main` before it falls back to assembling raw fragments, and a new
  `sync-release-notes` job replaces a release body with its notes file
  whenever a push to `main` adds or changes that file. `make
  release-notes-sync VERSION=vX.Y.Z` does the same by hand, for release
  pages published before this change such as v0.5.0 and v0.5.1.
- Forge API errors now redact the forge token the way GitHub errors already
  did. The REST client the Forgejo, Gitea and GitLab adapters share replaces
  the auth header value (and the credential alone, when a scheme qualifies
  it as `token <cred>`) with `[redacted]` before an error body is quoted, so
  a misbehaving endpoint that echoes what it was given can no longer push
  the token into the loop and queue error output or the durable event log.
  The redaction helper moved from `internal/ghrest` into the shared
  `internal/redact` package, so the GitHub and forge clients keep one
  contract.
  Closes hivecommons/buzzsaw#554.
- The `tekton-live` CI job no longer fails spuriously in its setup when the
  Tekton Triggers controller has not yet created the `el-buzzsaw-queue`
  Deployment. That Deployment is not in `test/live/tekton.yaml`: the
  controller creates it while reconciling the recipe's EventListener, and
  `kubectl wait` errors at once with NotFound when the object is missing, so
  the step's wait spent none of its 180 second budget on the creation window
  and the job failed whenever the apply landed inside the controller's
  warm-up, before the Go test even started. The wait now retries around that
  window with a short per-attempt budget, the same shape as the GitLab token
  step's retry in the same workflow, and then probes once more with the full
  budget, so the step still fails when the Deployment never goes Available.
  Closes hivecommons/buzzsaw#555.
- `buzzsaw serve` no longer holds a capacity manager forever for every distinct
  repository ever requested. The managers are now pruned with the other per-repo
  registries (open history stores and error counts) when a panel leaves the
  cache, and a rejected capacity environment value is logged once per process
  instead of once per repository.
- `buzzsaw serve` no longer keeps a capacity detector state file under
  `<cachedir>/capacity/` forever for every repository ever requested. Files no
  detector holds are removed once they have not been written for
  `BUZZSAW_CAPACITY_STATE_RETENTION` (default 7d), except a state that records
  an open capacity issue, which is kept so the issue is not filed twice.
- The `build` event in the `-events` log now means what
  `buzzsaw_queue_builds_total` means: a temporary commit whose CI dispatch
  started. Before, it was written when the temporary ref was created, before
  the queue told CI to build it, so a broken trigger (a dead EventListener, a
  refused `workflow_dispatch`) read as build progress: every retry wrote
  another `build` line plus a causeless `cancel` line, about 120 pairs an hour
  at the default poll, and `queue report`'s Builds, Builds/merge and Extra CI
  min/merge columns inflated exactly then, while the counter and the
  per-minute `stats` line's `builds=N` told the truth. A dispatch that fails
  now leaves no `build` line at all. The `cancel` event gained a `detail`
  naming why the ref was torn down (a failed dispatch with its error, a base
  that moved, members that changed, a bisect teardown), folded to one line,
  so a trail read after the pod is gone no longer needs the stderr tick log,
  which does not survive it, to tell a trigger outage from an invalidation.
  Lane queues keep both behaviours through the lane wrapper.
- The load-test manifests under `test/load/` now run supported upstream
  lines and pin every third-party image by digest, and the weekly
  `pin-check` watch reads them alongside the workflow files. The tier ran
  `alpine:3.20`, a line out of security support since April 2026, and
  Forgejo host and Actions runner images from the unmaintained 11 line,
  all by mutable tag: whoever can move those tags controlled what runs in
  the namespace `docs/results.md` tells a developer to create, with no
  reviewed diff involved. The alpine runner pods move to 3.25, the Forgejo
  host to 15 (the LTS line the live conformance tier tests) and the
  Actions runners to 13, each pinned to the digest its tag pointed at
  when the change was made (measured from the registries), so a moved or
  repushed tag is surfaced by the weekly drift check instead of silently
  followed. The check's host split no longer mistakes a bare reference
  with a dotted tag, such as `alpine:3.25`, for a registry host, which
  kept the resolve step from reading the alpine pin at all.
- `GET /v1/size` now rejects `Inf`, `NaN` and out-of-range values for the
  model parameters it previously accepted unchecked (`h1`, `m1`, `m2`,
  `ci_wall_min`, `queue_wait_min`, `min_per_head`, `stale_prob`,
  `node_cost_hr`, `heads_per_pr`), answering 400 with the standard error
  body instead of computing with them. Before the fix such inputs could
  make the model produce `Inf` or `NaN`, and the response was committed as
  HTTP 200 with an empty or truncated body, so a dashboard or poller
  parsing the body got a parse error with no status signal to alert on.
  The same failure mode is closed for every endpoint: a response that
  cannot be serialized is now a 500 with the standard `{"error": ...}`
  body rather than a silent 200.
  Closes hivecommons/buzzsaw#585.
- `buzzsaw queue run` now rejects a per-forge flag set for a forge that
  ignores it, instead of accepting it silently: `-exclude-branches`,
  `-allow-forks` and `-app-id` are GitHub only, and `-list-cache` and
  `-git-merge` are Forgejo/Gitea only, so for example
  `buzzsaw queue run -forge gitlab -git-merge` now exits with an error
  naming the flag and the forges that honor it. Before, such a run exit 0
  and the queue ran with the named option silently dropped, so a manifest
  migrated from one forge to another changed admission or batching behavior
  with no error, no warning and no log line. An unset flag keeps the forge
  default everywhere, so existing invocations that pass no per-forge flag
  are unaffected.
  Closes hivecommons/buzzsaw#589.
- A supervised `buzzsaw loop --apply --watch` run whose guard state file exists
  but does not parse no longer crash-loops. A zero-length or partial file, the
  kind a node crash or power loss between the save's write and its rename can
  leave, used to make every start exit 1 before `/healthz` or `/metrics` came
  up, so the pod stayed in CrashLoopBackOff until a person moved the file by
  hand. The run now moves the file aside to `<path>.corrupt-<UTC stamp>`,
  keeping its content for diagnosis, logs one error line naming both paths and
  starts from an empty state with `buzzsaw_loop_state_fresh_start` at 1, the
  same visible guard reset a missing file causes. An unsupervised run still
  exits 1 and leaves the file in place. The state save now syncs the temp file
  before the rename and the directory after it, so a host crash no longer
  leaves a truncated file behind, and `runbooks/loop.md` describes both cases.
- `internal/diskcache` now sweeps leftover `w-*` save temporary files older
  than 24 hours on startup, periodic saves, eviction, and failed-save budget
  enforcement. A killed process (such as an OOM kill) can leave `w-*` files
  behind before rename, and because eviction and usage gauges only track
  32-hex `.json` entries, those temporaries previously accumulated without
  bound on the cache claim.
- `build-test-lint` now keys its `actions/setup-go` cache on both `go.mod` and
  `go.sum` via `cache-dependency-path`. This abandons the poisoned empty cache
  entry left on `main` before #569 without requiring manual cache eviction, so
  the next run compiles once, saves a populated build and module cache, and
  restores it on subsequent runs.
- The `measure`, `diagnose` and `serve` read path now sends its GitHub calls
  through `internal/ghrest`, the one owner of the GitHub REST contract,
  instead of a second hand-rolled client. Error bodies GitHub returns on that
  path are now redacted of the token before they reach logs and diagnostics,
  and errors carry the HTTP status `ghrest.Status` reads. The read path now
  uses the shared policy: 3 attempts on a transport error or 5xx (was 5), a
  30s request timeout (was 60s) and 2s of rate-limit slack (was 1s). A spent
  rate limit is still waited out (up to 15 minutes) and retried within the
  call, and the `BUZZSAW_RATE_FLOOR` pre-call wait is unchanged.
- The duplication check (`go run ./tools/checkdupl`, part of `make lint`) now
  fails when `.dupl-baseline` holds an entry that no current `dupl` match uses,
  and lists each stale key. Before, such entries were ignored, so a baseline
  left behind by a refactor could silently excuse the same duplicate if it came
  back. The 7 stale entries on `main` are removed.
- Capacity issue filing now targets the API root of the deployment: on
  `buzzsaw serve --capacity-file-issues`, `--api-url` (or `BUZZSAW_FORGE_URL`)
  names the GitHub Enterprise root the filer calls, with the token resolved
  for that host, so a GHES deployment can file its capacity issues at all
  (previously the filer always called `api.github.com` and nothing at startup
  said so). Filing also joins the process-wide GitHub rate budget `/metrics`
  reports and retries transient transport errors and 5xx responses within a
  tick, and a spent rate limit fails that tick at once (the next tick
  retries) instead of stalling the panel refresh. The write side of the
  GitHub REST contract (the merge queue forge, the capacity filer and the
  workflow-dispatch trigger) now shares one transport in `internal/ghrest`,
  so request headers, API version, error shape, retry policy, API root and
  rate-budget participation have a single owner.
- CI no longer saves an empty Go build cache. Every job in the `ci` workflow
  used `actions/setup-go` with its default cache, so they raced for one shared
  key, and `sync-release-notes`, which compiles nothing on most pushes, won the
  race and saved an empty cache that every later run restored. Only
  `build-test-lint`, the one job that compiles the whole repository, now keeps
  the cache; the other jobs set `cache: false`. Runs of `build-test-lint` should
  stop recompiling every package from scratch (estimate: about 116s down to 70
  to 80s). The poisoned entry for the current `go.sum` key must be evicted once
  for the first save to come from `build-test-lint`.
- The unstick and loop pacing and guard knobs (`BUZZSAW_UNSTICK_BATCH`,
  `BUZZSAW_UNSTICK_INTERVAL`, `BUZZSAW_UNSTICK_BUDGET`,
  `BUZZSAW_LOOP_MAX_READMITS`, `BUZZSAW_LOOP_COOLDOWN`) now log one WARN line
  naming the variable, the rejected value and the default kept when the value
  is not a positive integer or duration. Before, `BUZZSAW_UNSTICK_BATCH=1.0`
  silently ran with the default. The defaults are unchanged.
- The serve-side environment knobs now say when they discard a value.
  `BUZZSAW_JOB_BUDGET`, `BUZZSAW_RATE_FLOOR`, `BUZZSAW_PANEL_REFRESH`,
  `BUZZSAW_PANEL_CACHE_MAX`, `BUZZSAW_MEMO_CACHE_MAX`,
  `BUZZSAW_DIR_CACHE_MAX`, `BUZZSAW_DIR_CACHE_BYTES`,
  `BUZZSAW_ARTIFACT_RUN_LOOKUPS`, `BUZZSAW_REVIEW_TIME_MAX_PRS`,
  `BUZZSAW_HISTORY_RETENTION` and `BUZZSAW_HISTORY_MAX_BUCKETS` keep their
  defaults when a value is unset, unparseable or below the knob's minimum,
  as before, but a set value that cannot be used now logs one `WARN` line
  per value naming the variable, the rejected value and the default kept.
  During a rate-limit incident an operator lowering `BUZZSAW_JOB_BUDGET` or
  `BUZZSAW_RATE_FLOOR` with a value the process could not use could not
  tell the configured value from the ignored one: the load and the floor
  stayed where they were, and nothing in the log said why.
- `queue`: an explicit `-exclude-branches=""` (or any value with no non-empty
  prefixes) on the GitHub forge now disables the prefix list, as the flag help
  documents. The flag wiring collapsed such a value to a nil list, which the
  adapter read as "use the defaults" (`sync/`, `topup/`), so an operator who
  asked for no excluded prefixes still got forward-merge PRs silently skipped.
  An unset flag keeps the defaults.
- The `--pr-source` help of `measure`, `diagnose` and `serve`, and the
  `-forge` synopsis in `buzzsaw queue`'s usage, now derive from the
  per-forge capability table in `internal/mergeq/forges` that the `--forge`
  help and the unstick, loop and PR source validation already read, so every
  forge list a user sees comes from that one table. Before, both were
  hand-maintained beside the registry and could advertise forges the
  commands reject, the drift #507 named.
- `unstick --help` and `loop --help` now list only the forges those commands
  can run on. Before, both advertised `github, forgejo, gitea, gitlab` and then
  failed on everything but `github`. An unsupported or unknown `--forge` is now
  rejected as soon as the flags are parsed, with exit code 2 like any other
  usage error (it was 1), and the message names the command that lacks support.
  The list comes from one per-forge capability table in
  `internal/mergeq/forges`, which `--pr-source` validation reads too.
- Forgejo and Gitea close the pull requests of a deleted branch from a queue,
  after the delete itself has answered and by branch name alone, so a scratch
  pull request the adapter opened into a re-created branch of the same name
  (a temp ref deleted on a conflict and rebuilt by the next attempt, a scratch
  branch deleted after a merge and rebuilt for the same head) was closed by
  the deletion event of the branch it replaced, and the merge of the dead pull
  request answered 404 until the retry budget ran out and failed the batch.
  The adapter now reads the pull request's own state when its merge answers
  404, and replaces a closed, unmerged scratch pull request with a fresh one
  instead of retrying the dead one.
- The queue no longer drops a bisect group when starting its build fails because
  the base branch tip cannot be read or CI cannot be triggered. The group is
  built again on the next tick instead of returning to the pool, where it could
  rebatch as the same red batch.
- The GitHub queue no longer treats every refused landing as a moved base. Only
  a "not a fast forward" answer does that now; a refusal by branch protection or
  a ruleset is reported as an error and the green build is kept, instead of being
  thrown away and rebuilt without end.
- When the GitLab queue reports a merge conflict, the log now identifies the
  scratch merge request, its target and the decision that led to the conflict.
  It includes the HTTP status and GitLab's last reported merge status and error,
  so operators can distinguish a reported conflict, a failed rebase and a merge
  that GitLab kept refusing after retries.
- The GitLab queue no longer drops a merge request for a conflict that does not
  exist. GitLab can report a conflict, or refuse the merge, while its own check of
  a new merge request is unfinished or was decided on stale branch data, and it
  keeps that answer until it is asked to check again. The adapter now asks for a
  recheck and reports a conflict only when GitLab repeats it and the commits allow
  one. Any other refusal is retried within a bound of attempts and time; past the
  bound the error reads "GitLab did not finish checking mergeability" and the
  merge request stays queued.
- The GitLab and Forgejo/Gitea queues no longer treat a refused landing as a
  moved base when the base has not moved. After a refusal the adapter checks
  whether the base tip is still an ancestor of the batch; if it is, a refusal by
  branch protection or a missing approval is reported as an error and the green
  build is kept, instead of being thrown away and rebuilt without end.
- On a GitLab project that uses the "Fast-forward merge" method, the queue no
  longer re-admits merge requests it has already landed. A batch member that had
  to be rebased reached the base branch under a new SHA, so GitLab left its merge
  request open with the queue label and the next tick tested it again. The adapter
  now removes the label and closes such a merge request after its batch lands,
  unless it received new commits in the meantime. A failed close is logged, does
  not fail the landing, and is retried on each queue listing, which leaves the
  landed merge request out of the queue until the close succeeds.
- Buzzsaw now logs one `WARN` per rejected value of `BUZZSAW_PUSH_BATTERY_MINUTES`
  or `BUZZSAW_BATCH_WINDOW_MINUTES`. The warning names the variable, the value
  and the default kept, so operators can see when heads attribution or the
  batching simulation used the default window after a typo.
- The integration lane (`queue run -integrate`) no longer abandons a green build
  when landing it on the trunk fails for a reason other than a moved trunk, such
  as a 5xx answer or a Forgejo mergeability check that is still computing. It
  keeps the temporary branch and retries the landing on the next tick, as the
  queue does, instead of leaking the branch until the next restart and spending
  another CI build on the same lane tips.
- A queue run with more than one lane (`queue run -lanes 2` or a tier) dropped
  the optional host readings inside its lane wrapper: each lane queue saw
  neither the branch listing, nor the retry counters, nor the request budget
  the adapter and its recorder reported. Orphaned `lane-N` temporary branches
  from a crashed run were never deleted at start, lane snapshots carried no
  `forge_rate_*` or retry series, and the rate budget alert could not fire for
  lanes. The lane wrapper now forwards every optional forge interface, and a
  test fails when a wrapper drops one again.
- `loop --apply --watch` with `--metrics-addr` now retries after one interval
  when a round cannot read the forge (a revoked token, an outage). It used to
  exit 1, so the shipped Deployment crash-looped, the last-success gauge reset
  on every start and `BuzzsawLoopStale` never fired. A supervised rollout with a
  bad token therefore no longer shows as a crash loop: watch the alert,
  `/healthz` or the pod log. Without `--metrics-addr` the run still exits 1.
- `deploy/buzzsaw-loop.yaml` and `deploy/buzzsaw-queue.yaml` now carry the
  standard `prometheus.io/scrape`, `prometheus.io/port` and
  `prometheus.io/path` annotations on their pod templates, matching
  `deploy/buzzsaw-serve.yaml`. An annotation-based collector therefore finds
  the loop's port 9103 and the queue's port 9102 `/metrics` endpoints with no
  extra setup. Without them the loop's alert rules (`BuzzsawLoopStale`,
  `BuzzsawLoopActionFailures`, `BuzzsawLoopStateFreshStart`) evaluated series
  nothing collected: a hung or failing loop was restarted by the liveness
  probe with no page and no explanation reaching a human. Re-apply the
  manifests to pick the annotations up; a Prometheus Operator cluster can
  instead select the `buzzsaw-loop` Service with a ServiceMonitor on port
  `metrics`.
- The loop manifest now pins `BUZZSAW_DIR_CACHE_BYTES` to 256 MiB. The disk
  cache `--cache-dir /state` enables shares the 2 Gi state claim with the
  guard state and the event log, whose rotation keeps 1536 MiB at the cap, so
  the 512 MiB process default plus the events bound is the whole claim: a
  loop that filled its cache while the event log sat at its bound left the
  state save no bytes, and the write that failed with ENOSPC was the guard
  state save, restarting the loop with the round it had just applied
  unrecorded. The pinned budget leaves 256 MiB of headroom over both bounds.
  Re-apply `deploy/buzzsaw-loop.yaml` to pick it up; the claim size is
  unchanged, so existing volumes need nothing.
- A supervised `buzzsaw loop --apply --watch` run whose guard state cannot be
  saved no longer exits into a restart-reapply cycle. The batch reaches the
  forge before the save runs, so its guards (comment and action dedupe,
  re-admit counts, the ledger) exist only in memory when the save fails:
  exiting restarted the pod into the stale state file, replayed the batch and
  failed the same way again, once per restart for as long as the volume
  stayed unwritable, re-posting diagnosis comments, re-running
  `update-branch` under running CI and re-admitting past the cap. The run now
  stays alive, keeps its in-memory guards and suspends applying: later rounds
  collect and report but skip the writes, retrying only the save, and applying
  resumes once one succeeds. Every failed save is counted in the new
  `buzzsaw_loop_state_save_errors_total` counter, the failing rounds still
  age `buzzsaw_loop_last_round_success_seconds` so `BuzzsawLoopStale` fires,
  and both `/healthz` probes answer 200 with the suspension as their reason,
  because a liveness restart is exactly the replay the suspension prevents.
  An unsupervised run still exits 1 on a failed save.
- `loop --apply --watch` with `--metrics-addr` now keeps watching when nothing
  is planned. It used to exit 0, so the shipped `deploy/buzzsaw-loop.yaml`
  Deployment restarted it over and over on an idle repository: `/metrics` was
  down between restarts, the loop counters reset each time and
  `BuzzsawLoopStale` had no series to fire on. Without `--metrics-addr` the run
  still ends when nothing more is planned.
- The `pin-check` workflow no longer grants its job write access to issues on
  pull request runs. The `issues: write` permission sat at workflow level, so
  every trigger inherited it, but the issue-writing steps only run on the weekly
  schedule and on demand; a pull request that touches the pinned CI images (or
  the workflow file itself) verified the pins while holding an unused write
  scope, and any step later added to that job would have silently inherited it.
  The workflow-level grant is now read-only and the drift filing lives in its
  own job, gated to the scheduled and manual triggers, which is the only place
  that holds `issues: write`.
- The deploy manifests now pin `sha-7cccb60`. On the previous pin,
  `sha-9c5e8c0`, the supervised loop exited when nothing was planned or a round
  failed, so `deploy/buzzsaw-loop.yaml` kept restarting and `BuzzsawLoopStale`
  could not fire. Re-apply the manifests to pick up the new image.
- The queue's `BUZZSAW_APP_ID` and `BUZZSAW_APP_INSTALLATION_ID` knobs now go
  through the shared environment reader: a value that does not parse as a
  non-negative integer (a quoted id, a thousands separator, trailing
  whitespace) logs one `WARN` line naming the variable, the rejected value and
  the default kept, instead of silently turning App auth off. Defaults and the
  token fallback order are unchanged.
  Closes hivecommons/buzzsaw#563.
- A failed `queue` or integration lane reconcile tick now records a `tick`
  event in the `-events` audit trail (rate-limited to once per minute per lane,
  with the one-line cause in `detail` and reset on the next successful tick), so
  outage windows and their causes survive pod recreations after stderr is gone.
  `queue report` folds `tick` events into a "Tick errors" column, and the
  `BuzzsawQueueTickErrors` runbook points to the event log first.
- The event recorder now forwards a forge's file listing, so path based lane
  routing is no longer hidden from a queue that records events. No GitHub,
  Forgejo, Gitea or GitLab adapter lists PR files yet, so PR size is still
  unknown on real hosts.
  Closes hivecommons/buzzsaw#395.
- A re-run workflow run is no longer reported with the jobs of an earlier attempt.
  The jobs cache was keyed by run id, which a re-run keeps, so job results and
  timings stayed stale in a running server and in the cache directory. Each later
  attempt is now fetched once and cached under its own key; cached first attempts
  are still used.
- A temp ref delete that fails while a forge adapter rolls back a failed
  batch build (a member conflict, or an error while staging the members) was
  dropped without a trace, so a `buzzsaw/queue/...` branch could stay on the
  host with no log line and no counter, and later collide with a reused name
  or keep scratch pull requests open. Those deletes now go through one shared
  rollback helper in all three adapters: a failure increments the new
  `buzzsaw_queue_forge_cleanup_errors_total` counter (adapter-wide like the
  other `forge_` series, so it carries no lane label) and logs one line
  naming the ref. The queue's own `cleanup_errors_total` keeps counting the
  build-start rollback it already covered.
- A failed `loop` or `unstick` watch round now records its cause in the
  `round` event's `detail` (`; cause: <error>`), so the `--events` log on the
  persistent volume says why a run failed after a pod recreation has lost the
  stderr. The BuzzsawLoopStale runbook reads the cause from the event log first.
- `buzzsaw serve --api-url` now applies to `/v1/unstick` and `/v1/loop` as well.
  Before, those two endpoints always read github.com with a github.com
  credential, so a GitHub Enterprise deployment got 404s or, worse, the answer
  for a same-named public repository.
- `unstick` and `loop` no longer cache the checks of a commit that has a failed
  check. A re-run of failed jobs, including the one `--apply` starts for
  `rerun-failed`, replaces the result on the same head SHA, but later rounds kept
  reading the old failure, so the PR was not reported merge-ready until its head
  changed. The same held for a red check on the base tip. Only all-green results
  are cached now, and failures an earlier version left in the cache directory are
  ignored. A red commit costs its check reads again on every round.
