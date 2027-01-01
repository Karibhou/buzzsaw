`internal/diskcache` now sweeps leftover `w-*` save temporary files older
than 24 hours on startup, periodic saves, eviction, and failed-save budget
enforcement. A killed process (such as an OOM kill) can leave `w-*` files
behind before rename, and because eviction and usage gauges only track
32-hex `.json` entries, those temporaries previously accumulated without
bound on the cache claim.
