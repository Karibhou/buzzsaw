# Buzzsaw v0.4.0 release notes

Merge queue work for the 250k, 1M and 5M tiers. Proven means tested; simulated means run on the fake forge only.

## Added

- CI triggers (#60): a real Tekton EventListener trigger, `citrigger.Open`, and `queue run` flags `-trigger`, `-trigger-url`, `-trigger-secret-env`, `-trigger-token-env`, `-trigger-workflow`. Conformance cases for webhook, Tekton, GitHub Actions and GitLab. Fixed a bug where the GitLab trigger leaked the response body into errors.
- Queue core (#63): parallel bisect isolation, adaptive batch size, run-scoped temp branches with orphan cleanup (optional `forge.RefLister`, fake and GitHub), Prometheus metrics (`-metrics-addr`), tier presets (`-tier 250k|1m|1m-lanes|5m`), and a partitioned lane router.
- Forge conformance (#65): read-only real-host smoke test and the decision to copy, not share, the suite with Hive.
- Earlier merged work since v0.3.0: #54 to #59, #61, #62.

## Proven versus simulated

- Proven by tests: adapters against REST mocks for GitHub, Forgejo, Gitea and GitLab; triggers against HTTP mocks; queue logic on the fake forge.
- Simulated only: all throughput numbers. 250k preset about 80 merges/hr at 1% bad. 1M single lane holds 342/hr only at about 0% post-CI failures. 4 and 20 lanes keep up at 1% bad but fall behind at 3%.
- Not proven: any 1M or 5M tier on a real host, live Tekton, live GitLab, containerised Forgejo or Gitea.

## Open follow-ups

#66 (Forgejo and Gitea containers), #67 (live GitLab), #68 (Hive adapters), #69 (integration lane and path routing), #70 (real-infrastructure load tests), #71 (live Tekton and GitLab triggers), #72 (ref listing on other forges). Issues #10, #13 and #14 stay open.
