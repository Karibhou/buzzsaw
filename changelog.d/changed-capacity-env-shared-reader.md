- The `BUZZSAW_CAPACITY_*` knobs now go through the same environment reader
  as the other `BUZZSAW_*` tunables, so a rejected value logs the shared
  `ignoring invalid NAME="value", keeping default D` warning (once per value,
  the first time it is read) instead of the capacity-only wording. Accepted
  values are unchanged. The unstick and loop kill switches share one
  implementation of their existing rule: any value but `0` or `false`
  engages them.
