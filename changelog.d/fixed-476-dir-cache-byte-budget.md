The on-disk cache behind every serve and loop endpoint is now bounded in
bytes as well as entries. `BUZZSAW_DIR_CACHE_BYTES` (default 512MiB, half
the serve claim) drops the oldest entries by file modification time once a
directory holds more than the budget, and a failed save enforces it too, so
a cache volume that is already full sheds its oldest entries on the next
write attempt instead of failing every save until an operator intervenes:
the entry cap counted entries but never bytes, and one `jobs` entry can
hold a thousand full job records, so an unauthenticated caller working
through large public repositories could fill the `buzzsaw-cache` claim (or,
on the loop, the `/state` claim shared with the guard state, crash-looping
the deployment) with the entry count far under its cap. `/metrics` counts
the removals as `buzzsaw_cache_evictions_total{reason}` (`bytes` or
`entries`) so the budget's work is visible, and the serve runbook now
documents the manual fallback: deleting `<cache-dir>/[0-9a-f]*.json` is
always safe, the history store under `<cache-dir>/history/` is not
disposable.
