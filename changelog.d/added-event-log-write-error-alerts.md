The queue and the loop now page when their event log writes fail:
`BuzzsawQueueEventLogErrors` on `buzzsaw_queue_event_log_errors_total`
and `BuzzsawLoopEventLogErrors` on `buzzsaw_loop_event_log_errors_total`.
Both counters already shipped, but no rule read either, so a full or
read-only events volume kept ticks and rounds succeeding (every other
alert and `/healthz` green) while the audit trail silently stopped and
`queue report` under-reported the run. The new runbook sections name the
volume causes (full, read-only, lost `fsGroup`) and say to re-derive the
missing window from forge state after the repair.
