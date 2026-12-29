`BuzzsawEventLogRotateFailures` now pages on
`buzzsaw_events_rotate_failures_total`. The counter already shipped, but no
rule read it, so rotation or pruning could fail while event writes still
succeeded: every other alert and `/healthz` stayed green while the
`-events` size caps went unenforced and the log grew toward a full volume
(on the loop, the one shared with the guard state). The series is
label-free, so one rule covers the queue, the loop and unstick; the new
runbook section says to find the owner by its `-metrics-addr` endpoint.
