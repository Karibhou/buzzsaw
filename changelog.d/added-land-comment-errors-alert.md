The queue now pages when a landed PR's merge notice fails to post:
`BuzzsawQueueLandCommentErrors` on
`buzzsaw_queue_land_comment_errors_total`. The counter already shipped,
but no rule read it, so a queue whose token lost the comment write scope
(or a forge whose comment API failed) kept landing PRs with
`buzzsaw_queue_landed_total` rising, ticks succeeding and every other
queue alert green while each merged PR carried no trace of how or why it
merged: a landing is a fast-forward of the base branch, not a PR merge,
so the notice is the only record on the PR. The new runbook section names
the causes (token scope, forge outage) and says no restart is needed;
the event log's failed `comment` events and `queue report`'s "Comments
lost" column name the PRs that landed without a notice.
