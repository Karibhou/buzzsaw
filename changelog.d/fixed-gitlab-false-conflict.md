The GitLab queue no longer drops a merge request for a conflict that does not
exist. GitLab can report a conflict, or refuse the merge, while its own check of
a new merge request is unfinished or was decided on stale branch data, and it
keeps that answer until it is asked to check again. The adapter now asks for a
recheck and reports a conflict only when GitLab repeats it and the commits allow
one. Any other refusal is retried within a bound of attempts and time; past the
bound the error reads "GitLab did not finish checking mergeability" and the
merge request stays queued.
