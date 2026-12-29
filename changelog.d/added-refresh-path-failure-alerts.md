The `buzzsaw.serve` alert group now pages when serve's best-effort panel
enrichment lookups or capacity issue filings start failing:
`BuzzsawPanelEnrichFailures` on `buzzsaw_panel_enrich_failures_total` and
`BuzzsawCapacityFilingErrors` on `buzzsaw_capacity_filing_errors_total`.
Both counters already shipped and serve SLO objective 6 (`docs/slo.md`)
names them as objectives, but no rule read either series: a fine-grained
token without the scope a source needs, a mistyped `BUZZSAW_HIVE_URL` or a
capacity filing without a writable token kept the panel fresh
(`buzzsaw_panel_state` 1, `/readyz` 200), so the scoreboard, merge
coverage, issue links, review timings or the forge filing went missing
while every other alert stayed green, and a capacity shortfall stayed
unreported on the forge. The new runbook sections
(`runbooks/serve.md`) map the `source` label to the credential at fault
and name the no-token and dry-run cases, and the sole-signal test pins
both expressions to the rules file and the runbook so a rule and its
section cannot drift apart.
