# Proposal: Hive runbook note for backlog unsticking

Status: proposal, for Hive maintainers to adopt or reject. It is not a Hive PR. It describes how Hive operators and agents should use `buzzsaw unstick` ([docs/unstick.md](unstick.md)) when the open PR backlog grows or CI stalls.

## When to run it

- Open PR backlog above a threshold you choose (the drain started at 68), or merges per hour fall below the pace line on the Buzzsaw panel.
- A shared CI dependency fails for many PRs at once (Docker Hub buildkit pull failures, runner capability loss, registry 429).

## Steps

1. **Dry run**: `buzzsaw unstick --repo hivecommons/hive --profile hive > unstick.json`. Read `summary` first: `merge_ready`, `unlockable`, class counts, `budget.stopped`.
2. **Check the base**: if many PRs are `base-broken`, the cause is not fixed. Fix CI on main first (registry credentials, runner pool); do not rerun.
3. **Apply one batch**: `buzzsaw unstick ... --apply`. Look at `applied`. Repeat after the interval, or use `--loop` under supervision.
4. **Humans handle the rest**: `own-trivial` (retitle with an emoji, rename the changelog fragment, fill template fields, add doc rows), `conflict` (ask the author to rebase), `real-failure` (author fixes tests or coverage), `needs-human` (forks, bot PRs, holds, Dockerfile changes).
5. **Stop**: create the file named by `BUZZSAW_UNSTICK_KILL_FILE` or set `BUZZSAW_UNSTICK_DISABLE=1`.

## Rules of the road

- Pace merges: about 5 to 8 per 8 to 10 minutes. Faster merging stales the remaining branches and causes a rebase storm.
- Prefer `update-branch` over `rerun-failed` when the branch is behind a base that carries the fix.
- Never merge held, fork, bot-managed or Dockerfile-touching PRs through this path.
- Ignored checks (`tide`, probot DCO, `mobile-shots`) never block; keep the list in the profile reviewed.
- Keep the GitHub token for this separate from other automation, and let the rate-limit floor protect it.

## Agent consumers (optional)

An agent reads `recommendations` and may: retitle PRs recommended `fix-title`, post the `proposal` text as a comment for `own-trivial`, ask authors to rebase on `conflict`, and open a CI-fix issue when many PRs share a `base-broken` or corroborated `infra-stale` check. Agents must not override `confidence`, class or the allowlist. If no agent is available, a human or a cron job running the CLI is a complete consumer.

## Open questions for Hive

- Should `mergeable_state` blocked (required reviews missing) count as mergeable? The hive profile says yes because Hive merges with admin squash.
- Is `min_checks: 3` right for Hive's smallest PRs?
- Who owns the kill switch file location?
