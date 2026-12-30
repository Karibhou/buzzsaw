# Roadmap

Buzzsaw's measure of success is **runner minutes per merged PR**, and the first
place to show it moving is Hive, at a goal of 250k merged PRs per year. This
page orders the work ahead. It sets no dates. What has been measured, and what
has not, is in [`docs/results.md`](docs/results.md).

## Now: an "after" measurement on Hive

The baseline on `hivecommons/hive` exists. The comparison does not. In order:

1. Run `buzzsaw queue shadow` against Hive (read-only). See
   [`deploy/README.md`](deploy/README.md).
2. Review the `buzzsaw loop` dry run, then enable `--apply`. See
   [`docs/loop.md`](docs/loop.md).
3. Run a live queue batch on Hive's `v6` branch and compare it with any landing
   path Hive already runs on that branch.
4. Record the result in `docs/results.md`, over a window equal to the baseline's.

Steps 2 and 3 write to Hive, so a repository owner decides when they start.
The steps, and the owner decision steps 2 and 3 wait on, are tracked in
[#439](https://github.com/hivecommons/buzzsaw/issues/439).

## Alongside: releases operators can follow

Release what is on `main` and keep the deploy manifests on a build that a
release describes. The procedure is in [`docs/release.md`](docs/release.md).
This does not wait on the Hive steps above.

## Next: the Tekton adapter is complete

The Tekton `ci.Adapter` for `measure` and `diagnose` has landed
([#435](https://github.com/hivecommons/buzzsaw/issues/435),
[`docs/design-adapter-boundary.md`](docs/design-adapter-boundary.md)):
`--adapter tekton` reads PipelineRuns and TaskRuns through a kubeconfig.
What closed the remaining gaps
([#481](https://github.com/hivecommons/buzzsaw/issues/481)): PR state now
comes from the forge that hosts the repository, so a Tekton deployment on
Forgejo or Gitea (`--pr-source forgejo|gitea`) reports merged PRs and
changed files without a GitHub token, and `serve` takes the same backend
flags, so the HTTP endpoints serve a Tekton source. Run and job numbers,
merged PRs and the panel all work off Tekton now; what is still GitHub only
on a Tekton source is `unstick` and `loop` (see Later).

## Later

No order between these, and none has a release target.

- `buzzsaw file` and `buzzsaw verify`: file recommendations as issues, then
  re-measure the saving after merge. Both are described in
  [`docs/design-adapter-boundary.md`](docs/design-adapter-boundary.md).
- `unstick` and `loop` on Forgejo, Gitea and GitLab, which have the queue only.
- A PR source on GitLab (Forgejo and Gitea ship one; GitLab's merge request
  API is a separate shape).
- A queue adapter for a plain git remote, see
  [`docs/design-merge-queue.md`](docs/design-merge-queue.md).
- Evidence for the 1M and 5M tiers with real CI. Today they rest on testbed runs
  with emulated CI, which did not sustain either rate, and on simulation.

## Changing this page

Update it in the pull request that finishes or reorders an item.
