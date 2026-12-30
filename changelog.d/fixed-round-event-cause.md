A failed `loop` or `unstick` watch round now records its cause in the
`round` event's `detail` (`; cause: <error>`), so the `--events` log on the
persistent volume says why a run failed after a pod recreation has lost the
stderr. The BuzzsawLoopStale runbook reads the cause from the event log first.
