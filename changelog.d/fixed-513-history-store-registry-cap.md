The per-repo state `buzzsaw serve` keeps behind the panel cache is now
bounded like the cache itself. The open history stores and the history and
enrichment error counts of a repo are dropped once no panel entry for it is
left, and at most `BUZZSAW_PANEL_CACHE_MAX` stores (default 256) stay in
memory after each prune, so an unauthenticated caller working through public
repositories or branches no longer grows memory and scrape cost for the life
of the process. No trend is lost: a dropped store is reopened from its file on
the next request, while a dropped error count restarts from zero. Files under
`<cache-dir>/history/` that nothing has written for longer than
`BUZZSAW_HISTORY_RETENTION` (default 7d) are removed, since every point in
them has expired. `/metrics` reports the stores held in memory as
`buzzsaw_history_stores`.
