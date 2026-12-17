# Forges

The merge queue talks to a git host only through `forge.Forge` (see `docs/design-merge-queue.md`). Pick the host with `--forge`; every adapter passes the same conformance suite (`internal/mergeq/forgetest`).

| `--forge` | Host | Queue (`queue run`) | `queue shadow` | `unstick` | Default token env |
|---|---|---|---|---|---|
| `github` (default) | github.com, GitHub Enterprise Server | yes | yes | yes | `GITHUB_TOKEN` |
| `forgejo` | Forgejo, Codeberg | yes | no | not yet | `FORGEJO_TOKEN` |
| `gitea` | Gitea | yes | no | not yet | `GITEA_TOKEN` |
| `gitlab` | gitlab.com, self-managed GitLab | yes | no | not yet | `GITLAB_TOKEN` |

Override the token variable with `--token-env`. Self-hosted instances: pass `--api-url` or set `BUZZSAW_FORGE_URL` (the flag wins).

## Forgejo and Gitea

```
buzzsaw queue run --forge forgejo --api-url https://git.example.com/api/v1 \
  --repo owner/name --base main
```

Admission is by label (`queue`, held by `hold`, failed marker `queue/failed`, all configurable with the same flags as GitHub). The failed label is created on first use. A title starting with `WIP:` or `Draft:` holds the PR.

Neither host can merge two commits or move a ref through its API, so the adapter uses short-lived pull requests whose scratch branches are `buzzsaw/scratch/*` and are always deleted:

- a member is merged into the temporary batch branch with the `merge` style; a refused merge is reported as a conflict for that PR;
- the base is advanced with the `fast-forward-only` style, which the host refuses when the base moved (`ErrBaseMoved`).

CI status is the combined commit status of the batch tip, so CI must report commit statuses (Forgejo/Gitea Actions and most external CI do). Gitea computes mergeability asynchronously, so a refused merge is retried briefly before it is called a conflict. The token needs write access to the repository (branches, pull requests, issues).

## GitLab

```
buzzsaw queue run --forge gitlab --api-url https://gitlab.example.com/api/v4 \
  --repo group/subgroup/project --base main
```

The default API root is `https://gitlab.com/api/v4`; the token (`GITLAB_TOKEN`, sent as `PRIVATE-TOKEN`) needs the `api` scope and Developer or higher (Maintainer if the base is protected). Labels work as on Forgejo. A merge request in draft state is held.

GitLab also lacks a merge-commits and a move-ref endpoint, so the adapter uses scratch merge requests exactly as the Forgejo adapter does. Before landing it checks that the base tip is an ancestor of the batch (otherwise `ErrBaseMoved`). Set the project merge method to **Fast-forward merge** so the base lands on exactly the tested commit; with **Merge commit** the base lands on a merge commit with an identical tree.

CI status is the newest non-cancelled pipeline for the commit. If CI only runs for merge request events, set a CI trigger (below) or add a `push` rule for `buzzsaw/queue/*` branches.

## CI triggers

Most CI starts on push to the temporary branch. Where it does not, select a trigger with `buzzsaw queue run -trigger github-actions|gitlab|tekton|webhook`. Recipes, flags and the status contract are in [ci-triggers.md](ci-triggers.md).

## Limits

`queue shadow` reads GitHub-specific PR history and is GitHub only. `unstick` is GitHub only; other forges are rejected with a clear error.

Only the GitHub adapter lists the files a PR changes (`forge.PR.Files`), which `-routes` routing needs; the Forgejo, Gitea and GitLab adapters leave it empty, so with those forges every PR routes to the mixed lane.
