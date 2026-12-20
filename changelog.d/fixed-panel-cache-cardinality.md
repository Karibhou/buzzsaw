`serve`: bound the `/metrics` panel-health series and the panel cache. The
`repo` label cardinality of `buzzsaw_panel_refresh_errors_total`,
`buzzsaw_panel_state` and `buzzsaw_panel_last_success_seconds` is now limited
to repos that have computed at least once, the same guard the business series
use, so repos requested through the unauthenticated `/v1/panel` that never
resolve add no series. The cache itself is capped at `BUZZSAW_PANEL_CACHE_MAX`
entries (default 256, or `--panel-cache-max`), evicting the least recently
requested, and the current count is exported as `buzzsaw_panel_cache_entries`
so the cap being hit is visible.
