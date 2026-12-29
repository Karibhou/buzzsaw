The queue and loop Deployments now probe `/healthz` for readiness.
With this build, `kubectl rollout status` waits for a successful tick
on every queue lane (including the optional integrator) or a successful
loop round. For liveness checks on queue, loop and unstick, use
`/healthz?probe=liveness` to allow three poll or pacing intervals for
the first success. See `deploy/README.md` for the image upgrade and
verification steps.
