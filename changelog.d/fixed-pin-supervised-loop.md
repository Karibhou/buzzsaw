The deploy manifests now pin `sha-7cccb60`. On the previous pin,
`sha-9c5e8c0`, the supervised loop exited when nothing was planned or a round
failed, so `deploy/buzzsaw-loop.yaml` kept restarting and `BuzzsawLoopStale`
could not fire. Re-apply the manifests to pick up the new image.
