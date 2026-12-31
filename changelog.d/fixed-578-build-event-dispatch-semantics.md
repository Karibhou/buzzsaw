The `build` event in the `-events` log now means what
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
