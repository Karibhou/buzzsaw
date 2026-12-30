The `cmd/buzzsaw` tests no longer wait out second-scale run bounds to
observe behavior that appears in tens of milliseconds. The shadow-run
tests bound their runs with `-duration 500ms` instead of 3s and 5s (the
`-poll 50ms` flag still yields several ticks, and the `/healthz` bound
the failing-tick test awaits still trips at 150ms), the supervised loop
tests pace with `-interval 100ms` instead of 1s, and the metrics retry
bounds `metricsRetryMin` and `metricsRetryMax` are now variables the
bind-retry test shrinks to milliseconds instead of sleeping through the
production first-retry second (a deployed run keeps the same defaults,
and each run captures its bounds before the retry goroutine starts, so
a test restoring them cannot race it). The package took about 19s per
CI run (measured); the estimate for the new bounds is 3 to 4s, with no
assertion weakened: every poll loop still checks the same conditions at
the same 10 to 50ms granularity, only the run bounds and retry backoff
shrank to match.
