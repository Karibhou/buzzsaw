# Cache economics

`buzzsaw diagnose` measures runner minutes. It also reads the Actions cache
of the repository, because a cache that silently evicts makes jobs rebuild
what they expected to restore, and those minutes are attributed to the job,
not to the cache. This page explains what the `cache` section of a
diagnosis contains, where the numbers come from and what each rule needs
before it fires.

## Included cache versus paid overage

GitHub includes 10 GB of Actions cache per repository. When the active
caches of a repository exceed the cap, GitHub evicts the least recently used
entries until the repository fits again, and it also removes any cache not
restored for seven days. Eviction is silent: the next job that asks for the
key gets a miss, rebuilds, and saves a new copy, which pushes another entry
out. A repository that sits at the cap therefore pays twice, once in runner
minutes for the rebuilds and once in the saves that never get a hit.

Paid cache storage, where enabled, keeps caches beyond the included 10 GB and
bills the overage per GB-month. Buzzsaw prices it at 0.07 USD per GB-month by
default. Both numbers are tunables, not constants baked into the output:

| Flag | Query parameter | Default | Meaning |
| --- | --- | --- | --- |
| `--cache-cap-gb` | `cache_cap_gb` | 10 | included cache per repository in GB |
| `--cache-overage-usd` | `cache_overage_usd` | 0.07 | paid price per GB-month above the cap |
| `--cache-entries` | | 1000 | largest N caches read for key and duplication analysis |

## What is measured and what is estimated

The report reads two read-only endpoints: the repository cache usage
(`GET /repos/{owner}/{repo}/actions/cache/usage`) and the cache list sorted
by size (`GET /repos/{owner}/{repo}/actions/caches`). Both need a token with
`actions:read`. When the usage read fails the `cache` section still appears
with a `note` naming the error and no cache rule fires; the rest of the
diagnosis is unaffected.

| Field | Label | Source |
| --- | --- | --- |
| `active_gb`, `active_count` | measured | cache usage endpoint |
| `cap_pct`, `overage_gb` | measured | active size against the configured cap |
| `eviction_risk` | measured | `none` below 80% of the cap, `elevated` from 80%, `high` at or above 100% |
| `top_keys[].size_gb` | measured | cache list |
| `top_keys[].reused` | measured | `last_accessed_at` at least one day after `created_at`, the only hit evidence the API offers |
| `duplicate_families` | measured | keys grouped after replacing digests, versions and long numbers with `*` |
| `est_overage_usd_per_month` | estimate | overage GB times list price; billed only where paid storage is enabled |

Rebuild minutes after an eviction are not visible through the cache API, so
no cache rule claims a per-head minute saving. Each carries
`est_minutes_saved_per_head` of 0 labeled `estimate` with the basis spelled
out, and its measured saving is cache GB in the evidence metrics.

## Rules

Every rule needs a non-empty cache list. A rule that cannot cite a measured
size and, for the ORAS rule, measured reuse, does not fire.

- `cache-cap-thrash` fires when active cache is at or above 90% of the cap.
  Evidence: active GB, share of the cap, cache count, duplicate GB across key
  families, overage GB and the estimated paid overage per month. Proposed
  change: save caches from the default branch only, restore on PRs through
  `restore-keys`, and move the biggest stable artifacts out of the Actions
  cache.
- `cache-duplicate-keys` fires per key family with two or more copies and at
  least 0.5 GB in copies beyond the largest, for the five largest families.
  Per-branch saves of the same lockfile hash are the usual cause. Proposed
  change: save only on the default branch or scope the key without the ref.
- `cache-oras-candidate` fires when the repository is at or above 50% of the
  cap, for each family whose largest copy is at least 1 GB and that has at
  least one copy restored after it was saved. Big and stable caches fit an
  OCI registry better: pushed to GHCR with `oras push` and pulled with
  `oras pull`, they are not subject to the cap or to least recently used
  eviction. The rule asks for a checksum step before the `actions/cache` save
  is removed.

The `oras_candidate` flag is also set on the family in the report itself, so
a dashboard can show it without waiting for the rule threshold.

## Reading the table

```
Actions cache (measured): 9.5 GB in 5 caches, 95% of the included 10 GB cap, eviction risk elevated
  largest keys:
      2.50 GB  refs/heads/main      Linux-go-0123456789abcdef (restored after save, last access 15 d ago)
      2.50 GB  refs/pull/2/merge    Linux-go-fedcba9876543210 (never restored after save, last access 18 d ago)
  key families with copies or ORAS candidates:
      4.50 GB dup  3 copies on 3 refs  Linux-go-*  [ORAS candidate]
```

A PR-ref copy that was never restored after its save is pure cost: the run
that saved it was the only run that could read it. Those are the first keys
to stop saving.
