`Simulate` in `internal/mergeq/review` now picks the next readiness review
with one linear pass over the waiting pool instead of rebuilding a candidate
list and fully sorting it on every pick. The selection order is unchanged
(the golden simulation table stays byte-identical), and the starved cells
that dominated `TestSimulateTable` under the race detector get much faster.
