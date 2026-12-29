The loop alert group now pages when the loop stops acting on PRs it cannot
read: the new `BuzzsawLoopUnreadPRs` warning fires on
`buzzsaw_loop_unread_prs > 0` held for 30 minutes, with a
`BuzzsawLoopUnreadPRs` section in `runbooks/loop.md` naming the per-round
WARN line, the budget and rate-floor causes, and the fixes. Before, a loop
dropping PRs every round (API budget, rate floor or a failed read) kept
`last_round_success_seconds` fresh and `/healthz` at 200, so
`BuzzsawLoopStale` and `BuzzsawLoopActionFailures` stayed quiet and nobody
was paged while the governor acted on nothing.
