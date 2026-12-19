# buzzsaw unstick report: o/r

- base: main @ base1
- profile: hive, mode: dry-run, forge: fake
- generated: 2026-12-01T00:00:00Z
- ownership: hive owns red and merge management; this report is read-only and --apply refuses without --ack-owner hive
- API calls: 9 of 600, cache hits 0 (measured)

## Summary

- open PRs: 4 (measured)
- merge-ready: 1 (measured)
- governor-owned actions: 2 (measured)
- unlockable with one action: 1 (measured)
- merges unlocked if every action is taken: 1.9 (estimate)

| class | PRs (measured) |
|---|---|
| conflict | 1 |
| infra-stale | 1 |
| merge-ready | 1 |
| pending | 1 |

## Merge-ready

| PR | title | owner | mergeable_state |
|---|---|---|---|
| #10 | pr 10 | hive | clean |

## Next actions

| PR | action | class | owner | confidence | reason |
|---|---|---|---|---|---|
| #11 | rerun-failed | infra-stale | hive | 0.90 | Docker Build failed pulling from a registry (Docker Hub auth or 429) and passes on the base branch |

## Not actionable by buzzsaw

| PR | class | action | reason |
|---|---|---|---|
| #12 | conflict | comment | merge conflict with the base branch, only the author can resolve it |
| #13 | pending | skip | CI is still running |
