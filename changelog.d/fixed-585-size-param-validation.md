`GET /v1/size` now rejects `Inf`, `NaN` and out-of-range values for the
model parameters it previously accepted unchecked (`h1`, `m1`, `m2`,
`ci_wall_min`, `queue_wait_min`, `min_per_head`, `stale_prob`,
`node_cost_hr`, `heads_per_pr`), answering 400 with the standard error
body instead of computing with them. Before the fix such inputs could
make the model produce `Inf` or `NaN`, and the response was committed as
HTTP 200 with an empty or truncated body, so a dashboard or poller
parsing the body got a parse error with no status signal to alert on.
The same failure mode is closed for every endpoint: a response that
cannot be serialized is now a 500 with the standard `{"error": ...}`
body rather than a silent 200.
Closes hivecommons/buzzsaw#585.
