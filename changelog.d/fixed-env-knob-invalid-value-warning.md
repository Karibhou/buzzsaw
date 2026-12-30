The unstick and loop pacing and guard knobs (`BUZZSAW_UNSTICK_BATCH`,
`BUZZSAW_UNSTICK_INTERVAL`, `BUZZSAW_UNSTICK_BUDGET`,
`BUZZSAW_LOOP_MAX_READMITS`, `BUZZSAW_LOOP_COOLDOWN`) now log one WARN line
naming the variable, the rejected value and the default kept when the value
is not a positive integer or duration. Before, `BUZZSAW_UNSTICK_BATCH=1.0`
silently ran with the default. The defaults are unchanged.
