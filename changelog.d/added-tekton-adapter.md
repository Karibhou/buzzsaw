`measure` and `diagnose` now run against Tekton CI: `--adapter tekton`
reads `PipelineRun` and `TaskRun` custom resources from the cluster's
Kubernetes API through a kubeconfig (`--kubeconfig`, `--namespace`, or the
in-cluster service account config inside the cluster), so the cost
diagnosis half of Buzzsaw reaches the forge named in the repository
description. Runs map with their conclusion, queue time and matrix
TaskRuns; PR state (merged PRs, changed files) is still read from the
GitHub forge, so `GH_TOKEN` stays required. See
`docs/design-adapter-boundary.md` for the mapping and its limits.
