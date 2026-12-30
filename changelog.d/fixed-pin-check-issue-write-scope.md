The `pin-check` workflow no longer grants its job write access to issues on
pull request runs. The `issues: write` permission sat at workflow level, so
every trigger inherited it, but the issue-writing steps only run on the weekly
schedule and on demand; a pull request that touches the pinned CI images (or
the workflow file itself) verified the pins while holding an unused write
scope, and any step later added to that job would have silently inherited it.
The workflow-level grant is now read-only and the drift filing lives in its
own job, gated to the scheduled and manual triggers, which is the only place
that holds `issues: write`.
