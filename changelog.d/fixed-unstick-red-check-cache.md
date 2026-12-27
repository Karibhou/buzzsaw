`unstick` and `loop` no longer cache the checks of a commit that has a failed
check. A re-run of failed jobs, including the one `--apply` starts for
`rerun-failed`, replaces the result on the same head SHA, but later rounds kept
reading the old failure, so the PR was not reported merge-ready until its head
changed. The same held for a red check on the base tip. Only all-green results
are cached now, and failures an earlier version left in the cache directory are
ignored. A red commit costs its check reads again on every round.
