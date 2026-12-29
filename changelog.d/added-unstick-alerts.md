`deploy/buzzsaw-alerts.yaml` gains a `buzzsaw.unstick` group, with
`runbooks/unstick.md`, for supervised `unstick --apply --loop` runs: a stale
round, failing actions, unread PRs, event log write failures and missing
metrics now page. Delete `BuzzsawUnstickMetricsAbsent` if no supervisor keeps
such a run going, since a finished run exports nothing.
