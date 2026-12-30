The integration lane (`queue run -integrate`) now pages when its tick
panics: `BuzzsawQueueIntegrateTickPanics` on
`buzzsaw_queue_integrate_tick_panics_total`. The counter already shipped,
but no rule read it, and a recovered panic unwinds past the error recording,
so `BuzzsawQueueTickErrors` stayed flat for it while the loop's retry kept
the stuck gauges and `/healthz` green; lane tips only the panicked tick was
carrying sat unmerged on their lane branches with every alert quiet, and
finding the bug needed an operator scraping the counter by hand. The
runbook section tells the bug from a failing forge lane and names the stack
to report.
