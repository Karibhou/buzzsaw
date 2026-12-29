Serve SLO objective 5 (`docs/slo.md`), the merge pace against the pace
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
