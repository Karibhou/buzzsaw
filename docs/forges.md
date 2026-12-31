# Forges

The merge queue talks to a git host only through `forge.Forge` (see `docs/design-merge-queue.md`). Pick the host with `--forge`; every adapter passes the same conformance suite (`internal/mergeq/forgetest`).

| `--forge` | Host | Queue (`queue run`) | `queue shadow` | `unstick` | `loop` | Default token env |
|---|---|---|---|---|---|---|
| `github` (default) | github.com, GitHub Enterprise Server | yes | yes | yes | yes | `GITHUB_TOKEN`, `GH_TOKEN` or `gh auth token` (queue), `GH_TOKEN` or `gh auth token` (unstick, loop) |
| `forgejo` | Forgejo, Codeberg | yes | no | not yet | not yet | `FORGEJO_TOKEN` |
| `gitea` | Gitea | yes | no | not yet | not yet | `GITEA_TOKEN` |
| `gitlab` | gitlab.com, self-managed GitLab | yes | no | not yet | not yet | `GITLAB_TOKEN` |

Override the token variable with `--token-env`. Self-hosted instances: pass `--api-url` or set `BUZZSAW_FORGE_URL` (the flag wins).

The capability columns are code, not prose: one table in the forge registry (`internal/mergeq/forges/forges.go`) records which commands each forge serves, and every forge list a user sees derives from it, so the flag surface cannot drift from the behavior again. The `--forge` help of `queue`, `unstick` and `loop`, the `-forge` synopsis in `buzzsaw queue`'s usage, the `--pr-source` help of `measure`, `diagnose` and `serve`, the `unstick` and `loop` rejections and the `--pr-source` validation all read that table. `queue shadow` is the one queue mode whose GitHub-only check still lives beside its adapter (`githubAdapter`), because it reads GitHub-specific PR history rather than the forge contract. Per-forge queue options are validated the same way: `forges.Open` rejects a flag set for a forge that ignores it (`-exclude-branches`, `-allow-forks` and `-app-id` are GitHub only; `-list-cache` and `-git-merge` are Forgejo/Gitea only), naming the flag and the forges that honor it, so a manifest carried from one forge to another fails loudly instead of running with a silently dropped setting. An unset flag keeps the forge default everywhere.

On GitHub every command resolves its token through one shared contract (`internal/ghtoken`): the named environment variables in order, then `gh auth token`, with `GITHUB_TOKEN` and `GH_HOST` removed from the environment passed to `gh` so `gh` reports its stored credentials for the host the command calls and not a credential its environment re-selects. The fallback always names that host (`gh auth token --hostname <host>`, the host of `--api-url`, default github.com), so a `GH_HOST` pointing at another instance cannot hand the command a credential for a host it never calls. The queue commands (`queue run`, `queue shadow`, `queue report`) read `GITHUB_TOKEN`, then `GH_TOKEN`, then `gh auth token`, so a queue inside GitHub Actions keeps the workflow token and the README quickstart's `export GH_TOKEN=$(gh auth token)` also covers the queue. An explicit `--token-env` is read on its own, with no fallback. `unstick` and `loop` pin the fallback to the host of their `--api-url`, so a GitHub Enterprise base URL gets that instance's credential; `serve` does the same for capacity issue filing on a GitHub-backed source, which also calls the `--api-url` root instead of `api.github.com`. `unstick`, `loop`, `measure`, `diagnose` and `serve` read `GH_TOKEN`, then `gh auth token`, and do not read `GITHUB_TOKEN` (`serve` checks `BUZZSAW_CAPACITY_TOKEN` first for issue filing, see [capacity-detection.md](capacity-detection.md)). When a queue command finds no token it logs a warning at startup before it calls the API unauthenticated (60 requests an hour, and private repositories answer 404); under GitHub App auth no warning is logged, because the adapter mints its own tokens.

One exception: on the `tekton` adapter, `measure`, `diagnose` and `serve` read PR state from the forge that hosts the repository, selected with `--pr-source` (default `github`, which keeps the `GH_TOKEN` resolution above). With `--pr-source forgejo` or `gitea` they read `FORGEJO_TOKEN` or `GITEA_TOKEN` (`--token-env` overrides it, `--api-url` or `BUZZSAW_FORGE_URL` names the host) and need no GitHub token at all.

## Forgejo and Gitea

```
buzzsaw queue run --forge forgejo --api-url https://git.example.com/api/v1 \
  --repo owner/name --base main
```

Admission is by label (`queue`, held by `hold`, failed marker `queue/failed`; the admission and hold labels take the same flags as GitHub, and `queue run` has no flag for the failed marker). The failed label is created on first use. A title starting with `WIP:` or `Draft:` holds the PR.

Neither host can merge two commits or move a ref through its API, so the adapter uses short-lived pull requests whose scratch branches are `buzzsaw/scratch/*` and are always deleted:

- a member is merged into the temporary batch branch with the `merge` style; a refused merge is reported as a conflict for that PR;
- the base is advanced with the `fast-forward-only` style, which the host refuses when the base moved. The host also refuses for other reasons (branch protection, required approvals), so after a refusal the adapter checks whether the base tip is still an ancestor of the batch: only if it is not does it report `ErrBaseMoved` and the queue rebuild; otherwise the refusal is reported as an error on every tick and the green batch is kept.

CI status is the combined commit status of the batch tip, so CI must report commit statuses (Forgejo/Gitea Actions and most external CI do). Gitea and Forgejo compute mergeability asynchronously, so a refused merge is retried for several seconds before it is called a conflict. The token needs write access to the repository (branches, pull requests, issues).

## GitLab

```
buzzsaw queue run --forge gitlab --api-url https://gitlab.example.com/api/v4 \
  --repo group/subgroup/project --base main
```

The default API root is `https://gitlab.com/api/v4`; the token (`GITLAB_TOKEN`, sent as `PRIVATE-TOKEN`) needs the `api` scope and Developer or higher (Maintainer if the base is protected). Labels work as on Forgejo. A merge request in draft state is held.

GitLab also lacks a merge-commits and a move-ref endpoint, so the adapter uses scratch merge requests exactly as the Forgejo adapter does. Before landing it checks that the base tip is an ancestor of the batch (otherwise `ErrBaseMoved`), and it checks again when GitLab refuses the merge, so a refusal with an unmoved base is reported as an error and keeps the green batch. Set the project merge method to **Fast-forward merge** so the base lands on exactly the tested commit; with **Merge commit** the base lands on a merge commit with an identical tree.

Under **Fast-forward merge** a member that is not a fast-forward of the batch is rebased on a scratch branch, so it reaches the base under a new SHA and GitLab does not mark its merge request merged. After the batch lands, the adapter removes the queue label from that merge request and closes it, so it shows as closed rather than merged, with the "Merged by buzzsaw queue" comment. A merge request that received new commits in the meantime stays open. A close that fails is logged without failing the landing; the queue skips that merge request and retries the close on each listing. This memory lasts only as long as the process, so a restart before the close succeeds admits the merge request again. Members that were not rebased are marked merged by GitLab itself.

CI status is the newest non-cancelled pipeline for the commit. If CI only runs for merge request events, set a CI trigger (below) or add a `push` rule for `buzzsaw/queue/*` branches.

## CI triggers

Most CI starts on push to the temporary branch. Where it does not, select a trigger with `buzzsaw queue run -trigger github-actions|gitlab|tekton|webhook`. Recipes, flags and the status contract are in [ci-triggers.md](ci-triggers.md).

## Live conformance

Beyond the mock tier, the same suite runs against real hosts. Results below are measured by CI runs on this repository, not estimates.

| Host | Where it runs | Entry point |
|---|---|---|
| Forgejo 15 (LTS) container | job `forge-live (forgejo)` in `ci.yml`, every pull request | `TestLiveForgejoGiteaConforms` |
| Gitea 29 container | job `forge-live (gitea)` in `ci.yml`, every pull request | `TestLiveForgejoGiteaConforms` |
| GitLab CE 19.6 container | job `gitlab-live` in `live.yml`, on pull requests touching the adapters and on demand | `TestLiveGitLabConforms` |

The host images are pinned by digest (`name:tag@sha256:...` in the workflow files), so a moved or repushed upstream tag cannot change what CI runs without the change showing in a reviewed diff. Dependabot's docker ecosystem watches only the `Dockerfile`, so the scheduled `pin-check` workflow re-resolves every pinned tag weekly (the trivy scanner image included) and opens an issue when a pin no longer matches its tag. The same weekly run also checks version currency: `tools/checkforgeversions` compares each pinned line with the release lines its upstream still maintains (Forgejo's latest and LTS lines, Gitea's current and previous line, GitLab's maintained minors) and opens an issue when a tested line has fallen out of security maintenance, a staleness a digest match cannot reveal, because an end-of-life tag keeps resolving to the pinned bytes. When bumping a host version, update the pin and this table together, and prefer upstream release lines still in security maintenance: the table above records the line, not the exact patch, and the pinned digest is the exact bytes CI runs.

Each job starts the host, creates a user and token, and the test creates a fresh repository per case. To run against your own instance, set `BUZZSAW_LIVE_FORGE_URL`, `BUZZSAW_LIVE_FORGE_USER`, `BUZZSAW_LIVE_FORGE_TOKEN` and `BUZZSAW_LIVE_FORGE_KIND` (Forgejo or Gitea), or `BUZZSAW_LIVE_GITLAB_URL` and `BUZZSAW_LIVE_GITLAB_TOKEN` (GitLab, `api` scope), then run `go test -run TestLive ./internal/mergeq/forgejo ./internal/mergeq/gitlab`. The tests create repositories and branches: use a disposable account.

The live tier found three behaviors the mocks did not model, now handled: Forgejo and Gitea answer HTTP 500 (not 404) when deleting a branch that is already gone and when a fast-forward-only merge is refused because the base moved; neither marks a member pull request merged when the queue lands a batch containing its head, so `ListQueued` skips pull requests whose head the base already contains; GitLab computes mergeability asynchronously, so the adapter waits for `detailed_merge_status` before merging, has GitLab recheck a reported conflict before it believes it, and reports "GitLab did not finish checking mergeability" instead of a conflict when the check does not settle within a minute; under the "Fast-forward merge" method it must rebase the second and later batch members onto the batch branch (a rebase that fails is reported as a conflict for that member; landing on the base never rebases). The adapter closes the merge requests of rebased members once their batch has landed.

Measured: all eight suite cases pass on the Forgejo, Gitea and GitLab containers (GitLab run 50068752452 in `live.yml`, 59.8 s for the conformance test; Forgejo and Gitea in `ci.yml` run 50068752357 and later runs of the same job). One Forgejo run in that batch failed a single case on a refused first merge, which is why the retry window was widened; treat the live tier as able to flake on a slow host.

What is not covered: gitlab.com itself (needs a credentialed account and a disposable project; the container run uses the same v4 API), and CI status written by a real runner (the live tier posts commit statuses directly, which is what the adapters read).

## Branch listing

`forge.RefLister` is implemented by every adapter: GitHub, Forgejo, Gitea and GitLab list branches under a prefix, so a queue that crashed mid-run deletes its leftover `buzzsaw/queue/*` branches on start on every host. The Forgejo and Gitea API has no prefix filter, so the adapter reads all branch pages and filters; GitLab filters server side with an anchored search and again client side.

## Limits

`queue shadow` reads GitHub-specific PR history and is GitHub only. `unstick` and `loop` are GitHub only; other forges are rejected at flag validation with the gap named, and the merge queue still serves them. The loop needs a forge adapter that can label PRs, and only the GitHub adapter implements that. The same holds for serve's `/v1/unstick` and `/v1/loop` endpoints, which read the GitHub forge even when serve measures a Tekton source whose PR state comes from another forge.
