`deploy/buzzsaw-loop.yaml` and `deploy/buzzsaw-queue.yaml` now carry the
standard `prometheus.io/scrape`, `prometheus.io/port` and
`prometheus.io/path` annotations on their pod templates, matching
`deploy/buzzsaw-serve.yaml`. An annotation-based collector therefore finds
the loop's port 9103 and the queue's port 9102 `/metrics` endpoints with no
extra setup. Without them the loop's alert rules (`BuzzsawLoopStale`,
`BuzzsawLoopActionFailures`, `BuzzsawLoopStateFreshStart`) evaluated series
nothing collected: a hung or failing loop was restarted by the liveness
probe with no page and no explanation reaching a human. Re-apply the
manifests to pick the annotations up; a Prometheus Operator cluster can
instead select the `buzzsaw-loop` Service with a ServiceMonitor on port
`metrics`.
