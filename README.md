# Buzzsaw

**Buzzsaw cuts CI minutes.** It measures what your CI really costs, diagnoses where the minutes go, and sizes the runners and merge queue you need to hit a target merge rate.

Open source (Apache-2.0), GitHub Actions first; the merge queue drives Tekton CI today, and `measure` and `diagnose` read Tekton PipelineRuns.

## Why

Per-run speedups are not enough at high merge rates. The metric that matters is **runner minutes per merged PR**, because stale bases and reruns multiply the cost of every PR. Buzzsaw reports that number, shows the sinks behind it, and models what capacity you need.

## Quickstart

```sh
make build
export GH_TOKEN=$(gh auth token)   # or rely on `gh auth token` automatically

bin/buzzsaw measure  --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16 --branch main
bin/buzzsaw diagnose --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16
bin/buzzsaw measure  --repo OWNER/REPO --adapter tekton --kubeconfig ~/.kube/config --namespace tekton
bin/buzzsaw size     --merges-per-year 250000
bin/buzzsaw serve    --addr 127.0.0.1:8088
bin/buzzsaw queue shadow --repo OWNER/REPO --base main
bin/buzzsaw unstick  --repo OWNER/REPO --profile hive     # read-only PR backlog triage
bin/buzzsaw loop     --repo OWNER/REPO --profile hive     # unstick and queue feed each other (dry run)
```

`queue` has three subcommands: `run` (live adapter, temporary branches; `--forge github|forgejo|gitea|gitlab`), `shadow` (virtual queues, read-only against a live repo) and `report` (summarise an event log). See `docs/design-merge-queue.md`. With `-metrics-addr`, the queue serves `GET /healthz` for readiness. It requires a successful tick on every lane within three poll intervals. Use `/healthz?probe=liveness` for liveness so the first tick has that window to finish. With `--hive-url` the queue also waits for reviews without ejecting (`docs/review-readiness.md`). Review wait, in-review time, history and `/metrics`: `docs/review-time.md`.

`diagnose` also prints a waste table: runner minutes that produced no result, by class (unchanged scheduled runs on the same SHA, duplicate same-SHA triggers, reruns that stayed red, timed out jobs, cancelled jobs, wait or polling jobs holding a runner idle). Each job is counted in one class only, so the classes never sum above the total, and every row carries example run links and a fix hint. The GitHub adapter lists `pull_request` runs only, so `unchanged-schedule` is marked not observed (never a measured zero) and `duplicate-event` counts only same-SHA `pull_request` retriggers; the table and JSON (`observed`, `coverage`, `events_listed`) say so; classes above 5% of a workflow's minutes become recommendations that cite that evidence.

`diagnose` takes two knobs that shape every rule: the docs-only analysis and the replay safety check read the last `--replay-prs` merged PRs (default 200), and no rule fires on fewer than `--min-samples` observations (default 5), so a thin window yields no recommendation rather than one resting on a coincidence.

`diagnose` also ranks artifact storage on GitHub Actions: count and GB per workflow and per artifact name pattern, the retention-days distribution, uploads per head and per merged PR, and an estimated monthly storage cost. The `artifact-retention` rule fires on workflows whose median artifact retention is longer than `--retention-days` (default 7) and add up to at least 1 GB or 1000 artifacts. Release artifacts kept on purpose are excluded by `--artifact-allow` (glob patterns on workflow or artifact name, default `*release*`, env `BUZZSAW_ARTIFACT_ALLOW`); pass an empty value to disable the allowlist. Naming the workflow of artifacts from non-PR runs costs one API read per run, capped by `BUZZSAW_ARTIFACT_RUN_LOOKUPS` (default 50); a run whose metadata cannot be read leaves the workflow unnamed instead of failing the diagnosis. At most 50 pages (the 5000 newest artifacts) are read: when that limit is hit before the start of the window the report sets `truncated`, labels itself `estimate` and every count, GB and cost is a lower bound.

`unstick` classifies why open PRs are not merging (infra-stale, own-trivial, real failure, conflict, needs-human) and plans paced batches; read-only by default, `--apply` runs only allowlisted actions behind a kill switch. See `docs/unstick.md`.

`loop` closes the circuit between unstick and the merge queue: ready or fixed PRs go to queue admit, queue ejections come back for classification, a comment or label, and guarded re-admission (max re-admits, cool-down, parking, kill switch). Dry run by default; `GET /v1/loop` serves the panel. See `docs/loop.md`.

`measure`, `diagnose` and `size` take `--json` for machine output (`diagnose` also takes `--format`, where `json` is one of the values). `unstick` has no `--json`: it takes `--format json` or `--format markdown`, and JSON is the default. `loop` and `queue` take no output-format flag: `loop` always writes its round report to stdout as JSON, and `queue` records its rounds in the `--events` JSON-lines log (default `-`, stdout). `serve` exposes the same JSON over HTTP (see `docs/openapi.json`, `docs/recommendation-schema.json`, `docs/using-buzzsaw-with-hive.md`; `buzzsaw serve --print-openapi` prints the served OpenAPI document without starting a server). `GET /v1/panel` is served from a background-refreshed cache (`BUZZSAW_PANEL_REFRESH`, default 10m; first request returns `state: warming`); the cache holds at most `BUZZSAW_PANEL_CACHE_MAX` entries (default 256, or `--panel-cache-max`), evicting the least recently requested, and `/metrics` reports the count as `buzzsaw_panel_cache_entries` (and the trend stores held in memory, bounded by the same cap, as `buzzsaw_history_stores`) and emits panel series only for configured repos and repos that have computed at least once. `GET /v1/unstick` and `GET /v1/loop` serve memoised results for `BUZZSAW_UNSTICK_TTL` (default 2m); each memo holds at most `BUZZSAW_MEMO_CACHE_MAX` entries (default 256, or `--memo-cache-max`), evicting the least recently used and dropping entries past the TTL, and `/metrics` reports the counts as `buzzsaw_unstick_cache_entries` and `buzzsaw_loop_cache_entries`. The on-disk cache behind every endpoint (`--cache-dir`) is capped twice, at `BUZZSAW_DIR_CACHE_MAX` entries (default 4096) and `BUZZSAW_DIR_CACHE_BYTES` bytes (default 512MiB), evicting the oldest by file modification time under either cap (the byte cap bounds what the entry cap cannot: one entry can hold a thousand job records, so a few hundred entries can fill a cache volume with the entry count far under its cap; a failed save also enforces the caps, so a volume the cache filled sheds its oldest entries and recovers on its own), and `/metrics` reports its hits and misses per surface as `buzzsaw_cache_hits_total{cache}` and `buzzsaw_cache_misses_total{cache}` (a closed label set: `jobs`, `pr`, `files`, `run`, `forgepr`, `unstick_checks`), the evictions as `buzzsaw_cache_evictions_total{reason}` (a closed two-value set: `bytes`, `entries`), plus the entry count as `buzzsaw_cache_entries` and the on-disk bytes as `buzzsaw_cache_bytes`; every failed cache write is also counted as the label-free `buzzsaw_cache_save_errors_total` (the log line is rate-limited to one line per minute, the counter is not, so a full or unwritable cache volume is visible to anything scraping `/metrics`) instead of dropped silently. The panel history store (`<cachedir>/history/`) reports the same way: a failed write (full or read-only cache volume) is logged once per refresh and counted as `buzzsaw_history_write_errors_total{repo}` (configured or computed-once repos only), and a store file discarded at startup because it cannot be read or parsed is logged once, so a lost trend is visible rather than looking like a fresh deploy. The panel's best-effort enrichment lookups report the same way: a failed issue link, merged PR list, queue merge marking, merge count or hive review timing lookup is logged once per refresh as `panel enrichment failed repo=<repo> source=<source>: <err>` and counted as `buzzsaw_panel_enrich_failures_total{repo,source}` (the same configured or computed-once repo guard; the source label is the closed set `issues`, `merged_prs`, `queue_merged`, `merged_count`, `review_timings`), so a fine-grained token or a mistyped `BUZZSAW_HIVE_URL` degrades the dashboard visibly instead of looking like absent data. `GET /healthz` is liveness and always answers 200; `GET /readyz` answers 503 from cache state only, once the counted panels are all stale or failing to refresh (for example a revoked token or a spent rate limit). Set `serve --repo OWNER/REPO` (comma separated, env `BUZZSAW_SERVE_REPO`) to name the configured repos: their panels refresh from startup, are never evicted, and are the only ones counted, so a first refresh that fails also answers 503 and a caller's request for another repo cannot change readiness. Without `--repo`, only panels that have computed at least once count, so a token that is bad from the start leaves `/readyz` at 200. `/metrics` also counts every response as `buzzsaw_http_requests_total{route,code}` and accumulates the request duration as `buzzsaw_http_request_duration_seconds_count` and `_sum{route}` per endpoint; `route` is the registered pattern (never the raw path, so the label set stays bounded), and requests that match no pattern (404 or 405) are counted under `route="unmatched"`. `/metrics` also exposes the shared GitHub core rate-limit budget as two label-free gauges, `buzzsaw_github_rate_remaining` and `buzzsaw_github_rate_reset_seconds` (seconds until reset, measured at exposition), once any response has carried core rate-limit headers; an absent series means the budget has not been observed yet, not that it is spent. Every `/metrics` exposition, serve and the `-metrics-addr` endpoint the queue and watch loops serve alike, also carries the Go runtime and build gauges `buzzsaw_go_goroutines`, `buzzsaw_go_heap_alloc_bytes`, `buzzsaw_process_uptime_seconds` and `buzzsaw_build_info{version}` (the value is always 1; the single version label is a closed one-value set taken from the build version), all measured at exposition, so goroutine or memory growth under the serve memory cap is visible in a scrape before it becomes an OOM kill, and a scrape can tell which build is serving after a restart. In every command, a rate-limit wait longer than 30 seconds logs one line naming the wait and the reset time, so throttling is not mistaken for an outage. Every operational log line goes to stderr as leveled `key=value` text (`level=ERROR` for failures, `WARN` for degraded-but-serving states, `INFO` for lifecycle); `BUZZSAW_LOG_LEVEL` (`debug`, `info` the default, `warn`, `error`) sets the verbosity, so `debug` shows the per-request success lines without a code edit. Other knobs: `BUZZSAW_JOB_BUDGET` (default 300 job fetches per refresh), `BUZZSAW_RATE_FLOOR` (default 100), `BUZZSAW_DIR_CACHE_MAX` (default 4096 disk cache entries) and `BUZZSAW_DIR_CACHE_BYTES` (default 512MiB disk cache bytes). The tuning knobs named in this paragraph (`BUZZSAW_PANEL_REFRESH`, `BUZZSAW_PANEL_CACHE_MAX`, `BUZZSAW_MEMO_CACHE_MAX`, `BUZZSAW_DIR_CACHE_MAX`, `BUZZSAW_DIR_CACHE_BYTES`, `BUZZSAW_JOB_BUDGET`, `BUZZSAW_RATE_FLOOR`) and the caps `BUZZSAW_ARTIFACT_RUN_LOOKUPS`, `BUZZSAW_REVIEW_TIME_MAX_PRS`, `BUZZSAW_HISTORY_RETENTION` and `BUZZSAW_HISTORY_MAX_BUCKETS`, along with `BUZZSAW_PUSH_BATTERY_MINUTES` and `BUZZSAW_BATCH_WINDOW_MINUTES`, share one reader: a value that is unset, unparseable or below the knob's minimum keeps the default, and a set value that cannot be used logs one `WARN` line per value naming the variable, the rejected value and the default kept, so a typo'd knob shows in the log instead of silently running the default.

`serve` also measures how long checks wait for a runner (`queue_seconds` and `capacity` in `/v1/panel`) and detects a runner capacity shortfall; it can open one hive issue for it, but filing is off by default (dry run) until you set `BUZZSAW_CAPACITY_FILE_ISSUES=true` or `--capacity-file-issues`. See `docs/capacity-detection.md`. `measure` and `/v1/panel` also split each merged change's CI time into waiting for a runner and running (`change_ci`, gated by `--min-samples`/`min_samples`, default 5): measured from job timestamps on the head that merged across attempts, so a dashboard can say of a change's CI time how much needs runners and how much needs a faster pipeline. See `docs/using-buzzsaw-with-hive.md`. `serve` also answers `GET /v1/repo-stats`: learned per-repository stage durations (checks, review wait, in review) over a rolling window (default 7 days), every configured repository in one answer, from per-change samples the panel refresh records at no extra API call, so a hive can send work where there is room and say why in one sentence ("checks take 34 minutes"). See `docs/repo-stats.md`.

## Forges

| `--forge` | Host | Queue | Unstick | Loop |
|---|---|---|---|---|
| `github` (default) | github.com, GitHub Enterprise | yes | yes | yes |
| `forgejo` | Forgejo, Codeberg | yes | not yet | not yet |
| `gitea` | Gitea | yes | not yet | not yet |
| `gitlab` | GitLab | yes | not yet | not yet |

Self-hosted: `--api-url` or `BUZZSAW_FORGE_URL`. See `docs/forges.md`.

## Tiers

| | 250k (default, v0.1) | 1M | 5M (north star) |
|---|---|---|---|
| Merges/hr avg / 3x peak | 28.5 / 86 | 114 / 342 | 571 / 1,712 |
| Merge queue (`queue run -tier`) | one lane, B=6, D=5 | one lane, B=8, D=11 | 20 lanes, B=6, D=5 |
| Peak runners / nodes (plan defaults) | 138 / 70 | 422 / 211 | 1,589 / 795 |
| Compute per year | about $11k | about $33k | about $125k |

Use `buzzsaw size --tier 250k|1m|5m`. **The sizing defaults are unverified assumptions**, except the 135 runner minutes per head measured on Hive. Replace them with your own `measure` output.

The Merge queue row lists the presets `buzzsaw queue run -tier` selects (see `docs/design-merge-queue.md`, which also covers a `1m-lanes` preset of 4 lanes). The sizing model keeps its own batch input for its cost math (B=4 at 250k, B=6 at 1M, B=8 at 5M, see `docs/sizing-model.md`), so the same tier name selects a different batch size in `buzzsaw size` than in `buzzsaw queue run`.

## Status

Standalone commands: measure, diagnose, size, serve, queue, unstick and loop. `serve` exposes `GET /v1/panel` for the Hive dashboard CI panel. Released: v0.3.0, v0.4.0, v0.5.0 and v0.5.1 (notes in `docs/release-notes-v0.3.md`, `docs/release-notes-v0.4.md`, `docs/release-notes-v0.5.md` and `docs/release-notes-v0.5.1.md`). The merge queue is safe to run from v0.5.1 on ([why older releases are not](deploy/README.md)). The merge queue drives Tekton CI today: the `tekton` trigger posts to a Tekton Triggers EventListener, and the default `noop` trigger covers Tekton Pipelines as Code (`docs/ci-triggers.md`). `measure`, `diagnose` and `serve` also run against Tekton: `--adapter tekton` reads PipelineRuns and TaskRuns through a kubeconfig (`--kubeconfig`, `--namespace`; PR state comes from the forge that hosts the repository, named with `--pr-source`: `github` the default, which keeps `GH_TOKEN`, or `forgejo` or `gitea` with `--api-url`, which need no GitHub token at all), see `docs/design-adapter-boundary.md` and `docs/forges.md`. See `docs/`.

## Deploy

To run `serve` for a Hive dashboard panel without building locally, use the published image `ghcr.io/hivecommons/buzzsaw` (published by the `publish-image` job of the `ci` workflow on every push to `main` as `sha-<short>`, and on `v*` tags, only after build, lint and tests pass on that ref; `linux/amd64` only). That job stamps the binary with the same version the image tag carries (the `v*` tag name on tag builds, `sha-<short>` on main pushes; a tag build's sha-<short> alias reports the v* name), so `/metrics` reports it as `buzzsaw_build_info{version}`: after applying a new pinned tag, verify the rollout landed by port-forwarding and scraping that series ([`deploy/README.md`](deploy/README.md) carries the exact commands); a stale pod still serving the old image reports the old version. Every published tag carries provenance and SBOM attestations, and the job scans the pushed image with trivy and fails on fixable high and critical CVEs, so a tag can be tied back to its source revision and was clean of known high and critical vulnerabilities at publication time. To inspect the attestations of a tag yourself, run `docker buildx imagetools inspect ghcr.io/hivecommons/buzzsaw:<tag>`. The Kubernetes manifest [`deploy/buzzsaw-serve.yaml`](deploy/buzzsaw-serve.yaml) applies a Deployment and Service for that image. Its header comment carries the setup steps: create the `buzzsaw-github` token secret (read access to Actions on the target repo), then apply the manifest into the hive's namespace. Point the hive at the service with `HIVE_BUZZSAW_URL=http://buzzsaw.<hive-namespace>.svc:8088`. CI checks the manifest on every pull request: it validates it against the Kubernetes schemas, resolves the pinned image tag against the ghcr registry, and verifies the pinned short sha is a commit reachable from `main`.

The manifest pins an immutable image tag. To upgrade to a new release, verify it is serving (`/readyz`, `buzzsaw_build_info` in `/metrics`, a fresh `/v1/panel`) or roll back to the previous tag, follow the operator release loop in [`deploy/README.md`](deploy/README.md).

The merge queue write path has its own manifest, [`deploy/buzzsaw-queue.yaml`](deploy/buzzsaw-queue.yaml): a supervised Deployment for `buzzsaw queue run` (restart on death, the forge token or GitHub App key as a secret, the `-events` audit trail on a rotated volume, `-metrics-addr` for the queue alert rules). Its header comment carries the setup steps, and [`deploy/README.md`](deploy/README.md) covers first-time setup, the read-only `queue shadow` soak to try before the mutating run, and how the pod is supervised. Read [`docs/ci-triggers.md`](docs/ci-triggers.md) before running the queue against a real repository.

To run the supervised loop governor, [`deploy/buzzsaw-loop.yaml`](deploy/buzzsaw-loop.yaml) applies a one-replica Deployment (with readiness at `/healthz` and liveness at `/healthz?probe=liveness` on the `--metrics-addr` listener and a Service to scrape) plus a PersistentVolumeClaim for the guard state and event log, which must survive restarts or every re-admit budget, comment and action dedupe key, and the ledger resets (see the State section of `docs/loop.md`). Its header comment carries the setup steps: the token secret needs write access to Pull Requests, Issues, Actions and Labels on the target repo, and `--repo` must be set before the first `--apply` run.

The metrics those components expose have consumers shipped next to them:
[`deploy/buzzsaw-alerts.yaml`](deploy/buzzsaw-alerts.yaml) is a PrometheusRule
alerting on the top serve and queue failure modes (sustained `/readyz` 503, a
spent GitHub rate budget, failing cache and history writes, queue tick errors,
a stuck queue, and a lane that lands nothing while holding PRs, plus a `buzzsaw.loop` group for a stalled loop, failing actions, a lost guard state and PRs left unread, a `buzzsaw.unstick` group for a supervised `unstick --apply --loop` run, and one rule per component for metrics that disappear; delete that rule for a component you do not run), and each
alert links its entry in [`runbooks/`](runbooks/) covering symptom, diagnosis
and remediation. Operators without prometheus-operator find the same
expressions in the runbooks, ready to paste into their own stack.

The collection path for those metrics ships in the manifests: every pod
template (serve, queue and loop) carries the standard
`prometheus.io/scrape: "true"`, `prometheus.io/port` and
`prometheus.io/path: /metrics` annotations, so a collector that honors them
(Prometheus with annotation-based pod discovery, and most cluster
collectors) finds each `/metrics` endpoint with no extra setup: serve on
port 8088, the same port as the API, the queue on port 9102 and the loop on
port 9103, both their `--metrics-addr` listeners. That path scrapes pods
directly, not through the Service, so `BuzzsawReadyzFailing` keeps its
target while the pod is unready. Clusters running the Prometheus Operator
can instead select the `buzzsaw` Service with a ServiceMonitor on port
`http` and path `/metrics`, the `buzzsaw-loop` Service with one on port
`metrics`, or the queue pods with a PodMonitor on port `metrics` (the
queue manifest ships no Service).

## More documentation

- [`ROADMAP.md`](ROADMAP.md): the order of the work ahead.
- [`docs/sizing-model.md`](docs/sizing-model.md): how the capacity and cost numbers are derived.
- [`docs/cache-economics.md`](docs/cache-economics.md): the Actions cache section of `diagnose`: included 10 GB cap versus paid overage, duplicate key families, ORAS candidates.
- [`docs/ci-triggers.md`](docs/ci-triggers.md): how CI starts on queue temp branches. Read this first: it is a prerequisite for `queue run`.
- [`docs/design-adapter-boundary.md`](docs/design-adapter-boundary.md): the forge adapter boundary.
- [`docs/results.md`](docs/results.md): measured results.
- [`docs/slo.md`](docs/slo.md): service objectives for the serve API and the merge queue pace line, each tied to an existing metric.
- [`docs/reference-architecture.md`](docs/reference-architecture.md): reference architecture for 250k, 1M and 5M merges per year.
- [`docs/hive-runbook-unstick.md`](docs/hive-runbook-unstick.md): runbook for unsticking PRs on Hive.
- [`docs/event-log.md`](docs/event-log.md): field-level schema of the `-events` JSON-lines audit trail shared by `queue`, `loop` and `unstick`.
- [`docs/repo-stats.md`](docs/repo-stats.md): learned per-repository stage durations over a rolling window, served by `GET /v1/repo-stats`.
- [`docs/forgejo-tuning.md`](docs/forgejo-tuning.md): measured study of PR-creation throughput on a Postgres-backed Forgejo, with a proposed upstream patch.

## License

Apache-2.0. See `LICENSE` and `NOTICE`.
