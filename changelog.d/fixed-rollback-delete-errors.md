A temp ref delete that fails while a forge adapter rolls back a failed
batch build (a member conflict, or an error while staging the members) was
dropped without a trace, so a `buzzsaw/queue/...` branch could stay on the
host with no log line and no counter, and later collide with a reused name
or keep scratch pull requests open. Those deletes now go through one shared
rollback helper in all three adapters: a failure increments the new
`buzzsaw_queue_forge_cleanup_errors_total` counter (adapter-wide like the
other `forge_` series, so it carries no lane label) and logs one line
naming the ref. The queue's own `cleanup_errors_total` keeps counting the
build-start rollback it already covered.
