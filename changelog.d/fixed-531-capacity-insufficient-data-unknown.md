The runner capacity status now reports `unknown` wherever the detector
itself declines to judge, instead of `ok`. Before, `state: "ok"` and
`buzzsaw_capacity_state{repo} 0` were shown for 1 to 4 recent queue
samples with a failed live queue read, or with a sub-threshold queued
count, exactly the observations the detector answers with "insufficient
data" and no action; only zero samples plus a failed read reported
`unknown`. A quietly broken jobs API read on a low-traffic repository was
therefore indistinguishable from genuinely fine capacity. The `unknown`
summary now names the cause ("no queue samples and the live queue was not
read" or "too few queue samples to judge"), so the documented recorded
cause reaches `/v1/panel`; enough samples with a failed live read, an
idle queue and a queue over the threshold are still judged as before.
Closes hivecommons/buzzsaw#531.
