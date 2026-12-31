CI no longer saves an empty Go build cache. Every job in the `ci` workflow
used `actions/setup-go` with its default cache, so they raced for one shared
key, and `sync-release-notes`, which compiles nothing on most pushes, won the
race and saved an empty cache that every later run restored. Only
`build-test-lint`, the one job that compiles the whole repository, now keeps
the cache; the other jobs set `cache: false`. Runs of `build-test-lint` should
stop recompiling every package from scratch (estimate: about 116s down to 70
to 80s). The poisoned entry for the current `go.sum` key must be evicted once
for the first save to come from `build-test-lint`.
