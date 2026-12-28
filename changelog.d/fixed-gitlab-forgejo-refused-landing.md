The GitLab and Forgejo/Gitea queues no longer treat a refused landing as a
moved base when the base has not moved. After a refusal the adapter checks
whether the base tip is still an ancestor of the batch; if it is, a refusal by
branch protection or a missing approval is reported as an error and the green
build is kept, instead of being thrown away and rebuilt without end.
