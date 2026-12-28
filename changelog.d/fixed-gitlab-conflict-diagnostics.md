When the GitLab queue reports a merge conflict, the log now identifies the
scratch merge request, its target and the decision that led to the conflict.
It includes the HTTP status and GitLab's last reported merge status and error,
so operators can distinguish a reported conflict, a failed rebase and a merge
that GitLab kept refusing after retries.
