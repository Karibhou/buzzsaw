# Deploying and releasing buzzsaw

`deploy/` ships three manifests, and all pin the same immutable image tag, so what
runs in the cluster is exactly the commit the pin names:

- `deploy/buzzsaw-serve.yaml`, the read-only panel server (`buzzsaw serve`)
  for a Hive dashboard;
- `deploy/buzzsaw-queue.yaml`, the merge queue write path (`buzzsaw queue
  run`) that batches and lands merges on a real base branch;
- `deploy/buzzsaw-loop.yaml`, the supervised loop governor (`buzzsaw loop
  --apply --watch`), described in [`docs/loop.md`](../docs/loop.md).

This document is the operator release loop for all of them: first-time setup lives
in each manifest's header comment, and everything below covers upgrading to
a new image, verifying the new release, and rolling back, plus how the queue
and loop Deployments are set up and supervised.

## Pick the image tag

The ci workflow's publish-image job publishes `ghcr.io/hivecommons/buzzsaw` (linux/amd64
only) in two shapes:

- on every push to `main`, as `sha-<short>`, where `<short>` is the first 7
  hex characters of the commit SHA (`git rev-parse --short=7 <commit>` in
  this repository gives the tag for that commit);
- on `v*` tags, as the tag name itself (`v0.4.0` and so on).

Prefer a `v*` release tag when one exists for the code you want: it names a
reviewed release and survives `git log` greps. Between releases, use the
`sha-<short>` tag of the `main` commit being deployed. Either way the tag is
immutable, so the same pin always deploys the same bytes. How a `v*` tag is
cut, and where its release notes come from, is documented in
[`docs/release.md`](../docs/release.md).

`v0.5.1` is the first release safe to run the queue on: it reads every page
of a commit's statuses and check runs, on every forge, before ruling a batch
green. Do not run the queue on `v0.5.0` or earlier, or on `sha-105b2f2`:
those read only the first page, so a batch with a failing check on a later
page can land. On `-forge github` the fix is also in `sha-9c5e8c0` and
later tags. With `-forge forgejo`, `gitea` or `gitlab` it came later:
`sha-9c5e8c0` and every older tag still read only one page there, so run
`sha-53d8666` or a later tag on those forges.

Do not run the loop on `v0.5.1`, `sha-9c5e8c0` or anything earlier: there a
supervised `loop --watch` exits when nothing is planned or a round fails, so
the Deployment restarts over and over and `BuzzsawLoopStale` cannot fire. The
manifests pin `sha-7cccb60`, which keeps watching.

**First-reconcile readiness requires an image built with
[PR #470](https://github.com/hivecommons/buzzsaw/pull/470).**
The current `sha-7cccb60` pin can return 200 on `/healthz` before any
reconcile succeeds. Before applying either manifest, use the upgrade
procedure below to pin the published merge build or a later release.
If you roll back to an older image, check the logs for a successful
reconcile before relying on the rollout result.

## Upgrade

1. Set the pin in `deploy/buzzsaw-serve.yaml`, `deploy/buzzsaw-queue.yaml`
   and `deploy/buzzsaw-loop.yaml` to the chosen tag (a test fails when they
   differ, so the panel, the queue and the loop observe the same behaviour).
   The image must be built from a commit that has every command and flag in
   the manifests' args, or the pod crash-loops:

   ```yaml
   image: ghcr.io/hivecommons/buzzsaw:sha-7cccb60
   ```

2. Commit the pin bump. The pin's git history is also how you find the
   previous tag when you need to roll back, so keep every bump as its own
   commit.

3. Apply the manifests you run and wait for the rollout:

   ```sh
   kubectl -n <hive-namespace> apply -f deploy/buzzsaw-serve.yaml
   kubectl -n <hive-namespace> rollout status deploy/buzzsaw
   kubectl -n <namespace> apply -f deploy/buzzsaw-queue.yaml
   kubectl -n <namespace> rollout status deploy/buzzsaw-queue
   kubectl -n <hive-namespace> apply -f deploy/buzzsaw-loop.yaml
   kubectl -n <hive-namespace> rollout status deploy/buzzsaw-loop
   ```

Each Deployment probes readiness every 10 seconds. With `serve --repo`
configured, `/readyz` returns 503 only once every configured panel is
stale or failing to refresh; a single broken repo keeps readiness green,
so watch `buzzsaw_panel_state{repo}` for that (the serve section of
[`README.md`](../README.md) is the reference for `/readyz` semantics, and
[`runbooks/serve.md`](../runbooks/serve.md) covers the per-repo signal).
On builds with the #470 fix, the queue and loop
probe `/healthz`. The queue needs a successful tick on every lane,
including the integrator when enabled. The loop needs a successful
round. A failed first attempt leaves the pod NotReady and the rollout
waiting. Check the pod logs for forge errors and verify the token.

The workers use `/healthz?probe=liveness` for restarts. It allows three
poll or pacing intervals from startup for the first success. Both
probes then return 503 when the last success is older than that bound.

## Verify

From a machine with cluster access, forward the service and check the
endpoints:

```sh
kubectl -n <hive-namespace> port-forward deploy/buzzsaw 8088:8088
curl -fsS localhost:8088/readyz
curl -fsS localhost:8088/metrics | grep buzzsaw_build_info
curl -fsS 'localhost:8088/v1/panel?repo=OWNER/REPO'
```

- `/readyz` answers 200 when the deployment is serving.
- `/metrics` reports the deployed release as
  `buzzsaw_build_info{version="<tag>"}` (the ci workflow's publish-image job stamps the build
  with the same tag it publishes the image under), so the label must match
  the pin you just set.
- `/v1/panel?repo=OWNER/REPO` returns fresh panel data for a configured
  repo. The first request after a restart can answer `state: warming`; the
  background refresh (`BUZZSAW_PANEL_REFRESH`, default 10m) fills it in, and
  configured repos refresh from startup.

For the queue and loop, run each port-forward in a separate terminal
and check the endpoints while the forward is active:

```sh
kubectl -n <namespace> port-forward deploy/buzzsaw-queue 9102:9102
curl -fsS localhost:9102/healthz
curl -fsS localhost:9102/metrics | grep -E 'buzzsaw_build_info|buzzsaw_queue_last_tick_success_seconds'
kubectl -n <hive-namespace> port-forward deploy/buzzsaw-loop 9103:9103
curl -fsS localhost:9103/healthz
curl -fsS localhost:9103/metrics | grep -E 'buzzsaw_build_info|buzzsaw_loop_last_round_success_seconds'
```

- On builds with the #470 fix, `/healthz` returns 200 after a successful
  tick or round while the result is fresh. A 503 response names the
  missing first success or the exceeded freshness bound.
- `buzzsaw_build_info{version="<tag>"}` must match the pin you just set.
- `buzzsaw_queue_last_tick_success_seconds` (queue) and
  `buzzsaw_loop_last_round_success_seconds` (loop) should stay near the poll
  or pacing interval rather than grow.

Also confirm the running pod actually uses the new tag:

```sh
kubectl -n <hive-namespace> get deploy buzzsaw \
  -o jsonpath='{.spec.template.spec.containers[0].image}'
```

## Roll back

Because image tags are immutable per commit, reverting the pin and
re-applying is deterministic: the previous tag deploys the exact previous
bytes.

1. Find the previous tag in the manifest's history:

   ```sh
   git log -p -- deploy/buzzsaw-serve.yaml deploy/buzzsaw-queue.yaml deploy/buzzsaw-loop.yaml
   ```

2. Check first that the older image accepts the current args: `sha-12bdfad`,
   which the queue and loop manifests once pinned, does not and crash-loops.
   If the previous tag is one named above as reading only the first page of
   checks, stop the queue ([Stop or pause the queue](#stop-or-pause-the-queue))
   instead of rolling it back, and do not use `rollout undo` on
   `deploy/buzzsaw-queue`. If it is one named above as unfit for the loop
   (right after the `sha-7cccb60` bump, it is), skip to step 3. Otherwise set
   the pin back to that tag, commit, and re-apply:

   ```sh
   kubectl -n <hive-namespace> apply -f deploy/buzzsaw-serve.yaml
   kubectl -n <hive-namespace> rollout status deploy/buzzsaw
   kubectl -n <namespace> apply -f deploy/buzzsaw-queue.yaml
   kubectl -n <namespace> rollout status deploy/buzzsaw-queue
   kubectl -n <hive-namespace> apply -f deploy/buzzsaw-loop.yaml
   kubectl -n <hive-namespace> rollout status deploy/buzzsaw-loop
   ```

3. If the previous tag is unfit for the loop, do not commit it or apply the
   manifests. `TestDeployManifestsPinOneImage` rejects `sha-9c5e8c0`, `v0.5.1`
   and any mix of pins, and applying `deploy/buzzsaw-loop.yaml` also sets the
   loop back to one replica. Leave the pins in git as they are and change only
   the other running Deployments (leave out the queue if step 2 says to stop
   it):

   ```sh
   kubectl -n <hive-namespace> set image deploy/buzzsaw buzzsaw=ghcr.io/hivecommons/buzzsaw:<previous-tag>
   kubectl -n <hive-namespace> rollout status deploy/buzzsaw
   kubectl -n <namespace> set image deploy/buzzsaw-queue buzzsaw=ghcr.io/hivecommons/buzzsaw:<previous-tag>
   kubectl -n <namespace> rollout status deploy/buzzsaw-queue
   ```

   The loop stays on the newer pin. If the newer pin is what breaks the loop,
   scale it to zero instead
   (`kubectl -n <hive-namespace> scale deploy/buzzsaw-loop --replicas=0`).
   Applying the manifests again brings the newer pin back, so fix forward with
   a new pin bump.

For an immediate mitigation before the pin revert lands, `kubectl -n
<hive-namespace> rollout undo deploy/buzzsaw` (or `kubectl -n <namespace>
rollout undo deploy/buzzsaw-queue`, or `kubectl -n <hive-namespace> rollout
undo deploy/buzzsaw-loop`) returns the Deployment to its previous revision.
The queue carries the same caveat as roll-back step 2: if its previous
revision runs one of the tags named above as reading only the first page of
checks, stop the queue ([Stop or pause the queue](#stop-or-pause-the-queue))
instead of undoing its rollout. The loop has one too: if its previous
revision runs a tag named above as unfit for the loop (right after the
`sha-7cccb60` bump it does), do not `rollout undo deploy/buzzsaw-loop`; scale
it to zero instead. Follow the undo with the pin revert, so the manifest in
git remains the record of what is running, except in the roll-back step 3
case, where git keeps the newer pin.

## The merge queue Deployment

`deploy/buzzsaw-queue.yaml` runs `buzzsaw queue run` as a single-replica
Deployment with `restartPolicy: Always`. The queue runs until interrupted
(`-duration 0` is the default), so the pod is the supervision: a crashed or
evicted pod is replaced and the next tick rebuilds its view from forge
state, losing nothing lasting (`docs/reference-architecture.md`, "Failure
domains and scaling path"). On the `-metrics-addr` listener the
`livenessProbe` calls `GET /healthz?probe=liveness`. It returns 503 when
any queue goes more than three `-poll` intervals (90s at the default
`-poll 30s`) without a successful tick, counting from startup until
the first success. The `readinessProbe` calls `GET /healthz` and requires
each queue to have succeeded within that window. `/metrics` stays
available while either probe fails. The run's health also reaches the alert
rules in `deploy/buzzsaw-alerts.yaml` through the metrics, and a pod that
crash-loops is visible as restarts on the Deployment itself.

### First-time setup

1. Read `docs/ci-triggers.md` first: CI must start on `buzzsaw/queue/**`
   temp refs and report a status on the temp commit, or builds stay pending
   and the batches behind them wait (the stuck-queue alert in
   `deploy/buzzsaw-alerts.yaml` is what surfaces it).

2. Edit the container args in the manifest: `-repo OWNER/REPO`, `-base` and
   `-required-checks` (the checks CI writes on the temp commit). The queue
   has no default repository, so the manifest does not apply as-is.

3. Create the forge token secret. The queue needs write access (merge the
   batch, comment on PRs), a wider scope than the serve panel's read token,
   so it is a separate secret from the panel's:

   ```sh
   kubectl -n <namespace> create secret generic buzzsaw-queue-github \
     --from-literal=token="$(unset GITHUB_TOKEN && gh auth token)"
   ```

   Prefer a dedicated token scoped to contents, pull_requests and issues
   write over a personal token with full access.

4. Apply and watch the first ticks:

   ```sh
   kubectl -n <namespace> apply -f deploy/buzzsaw-queue.yaml
   kubectl -n <namespace> rollout status deploy/buzzsaw-queue
   kubectl -n <namespace> logs deploy/buzzsaw-queue
   ```

### Shadow first: a read-only soak

Before letting the queue mutate anything, the same pod can run the
read-only variant: replace the `run` arg with `shadow` (plus `-variants`
if you want other virtual queue shapes) and re-apply. The pod then runs
virtual queues against the live repo with the same token, event log and
metrics wiring, and nothing it does reaches the forge as a write. Soak it
for a poll cycle or a day, check `/metrics` and the event log below, then
switch the arg back to `run` and re-apply. `queue shadow` supports
`-forge github` only.

### Authentication

The default wiring reads the forge token from the `GITHUB_TOKEN` variable
backed by the `buzzsaw-queue-github` secret. On the github forge the queue
resolves `GITHUB_TOKEN`, then `GH_TOKEN`, then `gh auth token`, the one
contract every command shares (`docs/forges.md`), so a pod with none of them
set warns at startup and runs unauthenticated instead of failing silently. On GitHub, App auth is the recommended
shape: create a GitHub App with contents, pull_requests and issues write
plus checks, statuses and metadata read, then mount its private key as a
secret and set the App id:

```sh
kubectl -n <namespace> create secret generic buzzsaw-queue-app-key \
  --from-file=app-key.pem=app.pem
```

Uncomment the `app-key` volume, its mount and the `BUZZSAW_APP_ID` variable
in the manifest, and add `-app-key-file /secrets/app-key.pem` to the args.
The queue then mints and refreshes short-lived installation tokens scoped
to `-repo` (`docs/reference-architecture.md`, "Security"). For forgejo,
gitea or gitlab, name the forge's token variable (`FORGEJO_TOKEN` and
similar) instead and add `-forge` to the args.

### The event log and its volume

The `-events` audit trail (schema in `docs/event-log.md`) is the durable
record of what the run did: `queue report` summarises it, and a kept trail
is read by hand after an incident. The manifest writes it to a
PersistentVolumeClaim so it survives pod replacement, bounded by rotation:
`-events-rotate-bytes 536870912` (512 MiB, the default) with
`-events-rotate-keep 2` old files kept is 1536 MiB at the cap, which the 2Gi
claim sizes with headroom. Check the growth rate with
`buzzsaw_queue_event_log_bytes_total` on `/metrics`, and feed a rotated file
to `queue report` by hand when you need the older window.

### Metrics

The manifest sets `-metrics-addr 0.0.0.0:9102`, and its pod template
carries the standard `prometheus.io/scrape`, `prometheus.io/port` and
`prometheus.io/path` annotations, so a collector that honors them needs no
extra setup. The queue alert rules in
`deploy/buzzsaw-alerts.yaml` (tick errors, a stuck queue, a review gate
failing open, a lane landing nothing, event log writes failing, metrics
that disappear) match whichever scrape job carries this endpoint; a
collector that does not honor the annotations needs the scrape config
pointed at the pods: a pod-target job, or a Service selecting
`app: buzzsaw-queue` on port 9102 if you scrape through Services. To read
the endpoint by hand:

```sh
kubectl -n <namespace> port-forward deploy/buzzsaw-queue 9102:9102
curl -fsS localhost:9102/metrics | grep buzzsaw_queue_tick_errors_total
```

`buzzsaw_queue_last_tick_success_seconds` is the run's own health signal:
how long ago the last tick succeeded. `buzzsaw_build_info{version="<tag>"}`
must match the image pin.

### Stop or pause the queue

Scaling the Deployment to zero stops the queue; the in-flight tick's forge
calls are cancelled on SIGTERM and the loop exits. Nothing in the repository
holds queue state, so a paused queue simply stops batching: labelled PRs
wait, and unlabelled merges proceed outside the queue as usual.

```sh
kubectl -n <namespace> scale deploy/buzzsaw-queue --replicas=0
```

A paused queue exports no metrics, so `BuzzsawQueueMetricsAbsent` fires after
15 minutes. Silence it in Alertmanager for the length of the pause; if the
queue stays at 0 replicas for good, delete that rule from your copy of
`deploy/buzzsaw-alerts.yaml` ([`runbooks/queue.md`](../runbooks/queue.md)).

The events PVC is not deleted with the Deployment; delete it by name when
you decommission the queue for good and no longer need the audit trail.

## The loop Deployment

`deploy/buzzsaw-loop.yaml` runs `buzzsaw loop --apply --watch` as a
one-replica Deployment with `restartPolicy: Always`. The `--metrics-addr`
listener serves readiness at `/healthz` and liveness at
`/healthz?probe=liveness`. Readiness requires a successful round within
three pacing intervals. Liveness counts from startup until the first
success and fails after that window, so a stalled loop restarts. The
guard state and event log live on a PersistentVolumeClaim that must survive
restarts, or every re-admit budget, comment and action dedupe key, and the
ledger resets. First-time setup (the token secret, `--repo` and
`--ack-owner`) lives in the manifest's header comment and
[`docs/loop.md`](../docs/loop.md).

### Metrics

The manifest sets `--metrics-addr 0.0.0.0:9103`, and its pod template
carries the standard `prometheus.io/scrape`, `prometheus.io/port` and
`prometheus.io/path` annotations, so a collector that honors them needs no
extra setup. The loop alert rules in `deploy/buzzsaw-alerts.yaml` (a
stalled loop, failing actions, a lost guard state, event log writes
failing, PRs left unread, metrics that disappear) match whichever scrape job
carries this endpoint. A Prometheus Operator cluster can instead select the
`buzzsaw-loop` Service with a ServiceMonitor on port `metrics`.
To read the endpoint by hand:

```sh
kubectl -n <hive-namespace> port-forward deploy/buzzsaw-loop 9103:9103
curl -fsS localhost:9103/metrics | grep buzzsaw_loop_last_round_success_seconds
```

`buzzsaw_loop_last_round_success_seconds` is the run's own health signal:
how long ago the last round collected and applied without error.
`buzzsaw_build_info{version="<tag>"}` must match the image pin.
