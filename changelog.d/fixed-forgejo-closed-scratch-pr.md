Forgejo and Gitea close the pull requests of a deleted branch from a queue,
after the delete itself has answered and by branch name alone, so a scratch
pull request the adapter opened into a re-created branch of the same name
(a temp ref deleted on a conflict and rebuilt by the next attempt, a scratch
branch deleted after a merge and rebuilt for the same head) was closed by
the deletion event of the branch it replaced, and the merge of the dead pull
request answered 404 until the retry budget ran out and failed the batch.
The adapter now reads the pull request's own state when its merge answers
404, and replaces a closed, unmerged scratch pull request with a fresh one
instead of retrying the dead one.
