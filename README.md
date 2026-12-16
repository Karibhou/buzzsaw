# Buzzsaw

**Buzzsaw cuts CI minutes.** It measures what your CI really costs, diagnoses where the minutes go, and sizes the runners and merge queue you need to hit a target merge rate.

Open source (Apache-2.0), GitHub Actions first, Tekton next.

## Why

Per-run speedups are not enough at high merge rates. The metric that matters is **runner minutes per merged PR**, because stale bases and reruns multiply the cost of every PR. Buzzsaw reports that number, shows the sinks behind it, and models what capacity you need.

## Quickstart

Only `buzzsaw version` and `buzzsaw help` are implemented today. The `measure`, `diagnose`, `size` and `serve` commands below are the planned v0.1 interface and are not available yet.

```sh
make build
bin/buzzsaw version
```

Planned interface:

```sh
export GH_TOKEN=$(gh auth token)   # or rely on `gh auth token` automatically

bin/buzzsaw measure  --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16 --branch main
bin/buzzsaw diagnose --repo OWNER/REPO --since 2026-12-14 --until 2026-12-16
bin/buzzsaw size     --merges-per-year 250000
bin/buzzsaw serve    --addr 127.0.0.1:8088
```

Every planned command will take `--json` for machine output, and `serve` will expose the same JSON over HTTP.

## Tiers

| | 250k (default, v0.1) | 1M | 5M (north star) |
|---|---|---|---|
| Merges/hr avg / 3x peak | 28.5 / 86 | 114 / 342 | 571 / 1,712 |
| Merge queue | batched, B=4 | speculative pipeline, B=6 | about 20 partitioned lanes, B=8 |
| Peak runners / nodes (plan defaults) | 138 / 70 | 422 / 211 | 1,589 / 795 |
| Compute per year | about $11k | about $33k | about $125k |

Once `size` lands, use `buzzsaw size --tier 250k|1m|5m`. **The sizing defaults are unverified assumptions**, except the 135 runner minutes per head measured on Hive. Replace them with your own `measure` output.

## Status

v0.1 targets a standalone tool: measure, diagnose, size, serve (not yet implemented; see Quickstart). A Hive dashboard panel consuming the JSON comes in v0.2, as does the Tekton adapter.

## License

Apache-2.0. See `LICENSE` and `NOTICE`.
