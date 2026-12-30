A supervised `buzzsaw loop --apply --watch` run whose guard state cannot be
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
