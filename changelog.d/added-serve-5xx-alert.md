The `buzzsaw.serve` alert group now ships `BuzzsawServe5xx`, which fires
when any route other than `/readyz` answers 5xx (a failed computation's
502, or a handler panic, which the instrument middleware records as a 500)
within 10 minutes. Serve SLO objective 4 (`docs/slo.md`) already named any
such response a violation, but no rule selected 5xx codes on user-facing
routes, so a panic or a persistent 502 on `/v1/panel` paged nobody; the
runbook (`runbooks/serve.md`) gains the matching section, which tells a
reported 502 with a failure cause apart from a recovered panic and points
at the log lines that carry both.
