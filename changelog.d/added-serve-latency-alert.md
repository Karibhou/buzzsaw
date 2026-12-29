The `buzzsaw.serve` alert group now ships `BuzzsawServeLatencyHigh`, which
fires when the mean latency of a serialization-only route (`GET /v1/panel`
or `GET /v1/size`) stays above 1 second for 15 minutes. Serve SLO objective 3
(`docs/slo.md`) already named that mean an objective, but no rule referenced
the duration series, so a serve-side slowdown (a growing panel payload, cache
lock contention or serialization cost) paged nobody while the staleness,
readiness, rate and 5xx alerts all stayed green; the runbook
(`runbooks/serve.md`) gains the matching section, which tells a payload
problem from lock contention and names the knobs to retune, including the
threshold itself, which objective 3 defines as a starting target to tighten
per site.
