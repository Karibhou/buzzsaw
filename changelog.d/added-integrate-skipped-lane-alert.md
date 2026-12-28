The integration lane (`queue run -integrate`) now says when it gives up on a
lane tip that conflicts or fails CI on its own: a warn log line names the lane,
tip and cause, the new `buzzsaw_queue_integrate_skipped_lanes` gauge counts
lanes that have not reached the trunk since, and the
`BuzzsawQueueLaneNotIntegrating` alert pages on it. Before, ticks kept
succeeding while that lane's merged PRs silently stayed off the trunk.
