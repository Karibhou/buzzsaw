A re-run workflow run is no longer reported with the jobs of an earlier attempt.
The jobs cache was keyed by run id, which a re-run keeps, so job results and
timings stayed stale in a running server and in the cache directory. Each later
attempt is now fetched once and cached under its own key; cached first attempts
are still used.
