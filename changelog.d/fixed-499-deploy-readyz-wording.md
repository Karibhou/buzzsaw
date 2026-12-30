The deploy guide's upgrade steps said `/readyz` returns 503 while any
configured panel is stale or failing to refresh, the opposite of the code
(`panelCache.ready` answers 503 only once every counted panel is stale) and
of `README.md`, `docs/slo.md` and `runbooks/serve.md`. An operator rolling
out an upgrade could expect one broken repo to fail readiness and pull the
pod from the Service, then conclude the probe or the `BuzzsawReadyzFailing`
alert was broken when it did not. The guide now states the code's semantics,
points at `buzzsaw_panel_state{repo}` for the single broken repo, and links
to the serve runbook and README instead of restating their rules.
