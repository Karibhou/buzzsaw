Each group in `deploy/buzzsaw-alerts.yaml` now ships a rule that fires when
the component's metrics have been gone for 15 minutes:
`BuzzsawServeMetricsAbsent`, `BuzzsawQueueMetricsAbsent` and
`BuzzsawLoopMetricsAbsent`. Every other rule needs its series to exist, so a
component scaled to zero, crash looping before its metrics listener starts or
dropped from scrape discovery paged nobody. Before applying the file, delete
the rule of any component you do not run, including a queue kept at 0
replicas, and silence the queue's rule during a deliberate pause. The runbooks
gain matching sections.
