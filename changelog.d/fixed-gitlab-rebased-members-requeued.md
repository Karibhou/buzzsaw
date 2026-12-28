On a GitLab project that uses the "Fast-forward merge" method, the queue no
longer re-admits merge requests it has already landed. A batch member that had
to be rebased reached the base branch under a new SHA, so GitLab left its merge
request open with the queue label and the next tick tested it again. The adapter
now removes the label and closes such a merge request after its batch lands,
unless it received new commits in the meantime. A failed close is logged, does
not fail the landing, and is retried on each queue listing, which leaves the
landed merge request out of the queue until the close succeeds.
