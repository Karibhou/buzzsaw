The `tekton-live` CI job now runs its kind node image and the test recipe's
`busybox` step image pinned by digest, and the weekly `pin-check` watch
re-resolves both, reading `test/live/tekton.yaml` alongside the workflow
files. The recipe's step image was pulled by mutable tag, so whoever can move
that tag on Docker Hub could change what the job runs on pull requests without
the change appearing in a reviewed diff. The node image was already pinned by
kind's built-in default; the pin is now explicit here, so a change to it is
reviewed and watched.
