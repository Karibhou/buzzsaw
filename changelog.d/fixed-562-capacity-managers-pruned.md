`buzzsaw serve` no longer holds a capacity manager forever for every distinct
repository ever requested. The managers are now pruned with the other per-repo
registries (open history stores and error counts) when a panel leaves the
cache, and a rejected capacity environment value is logged once per process
instead of once per repository.
