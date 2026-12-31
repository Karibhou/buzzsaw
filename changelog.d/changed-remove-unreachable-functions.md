Removed three functions that no code path called, including tests
(`ghactions.DirCacheMax`, `ghactions.DirCacheBytes` and
`mergeq.Integrator.SinceLastTickSuccess`), as reported by deadcode. The
disk cache limits are still read from `BUZZSAW_DIR_CACHE_MAX` and
`BUZZSAW_DIR_CACHE_BYTES`, and `Queue.SinceLastTickSuccess` is unchanged.
Behavior is unchanged.
