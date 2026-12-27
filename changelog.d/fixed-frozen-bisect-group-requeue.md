The queue no longer drops a bisect group when starting its build fails because
the base branch tip cannot be read or CI cannot be triggered. The group is
built again on the next tick instead of returning to the pool, where it could
rebatch as the same red batch.
