`loop --apply --watch` with `--metrics-addr` now retries after one interval
when a round cannot read the forge (a revoked token, an outage). It used to
exit 1, so the shipped Deployment crash-looped, the last-success gauge reset
on every start and `BuzzsawLoopStale` never fired. A supervised rollout with a
bad token therefore no longer shows as a crash loop: watch the alert,
`/healthz` or the pod log. Without `--metrics-addr` the run still exits 1.
