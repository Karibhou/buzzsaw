The loop manifest now pins `BUZZSAW_DIR_CACHE_BYTES` to 256 MiB. The disk
cache `--cache-dir /state` enables shares the 2 Gi state claim with the
guard state and the event log, whose rotation keeps 1536 MiB at the cap, so
the 512 MiB process default plus the events bound is the whole claim: a
loop that filled its cache while the event log sat at its bound left the
state save no bytes, and the write that failed with ENOSPC was the guard
state save, restarting the loop with the round it had just applied
unrecorded. The pinned budget leaves 256 MiB of headroom over both bounds.
Re-apply `deploy/buzzsaw-loop.yaml` to pick it up; the claim size is
unchanged, so existing volumes need nothing.
