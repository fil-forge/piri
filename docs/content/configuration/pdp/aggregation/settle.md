# Settle

Configuration for moving staged blobs to their permanent keys.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.aggregation.settle.max_tasks` | `64` | `PIRI_PDP_AGGREGATION_SETTLE_MAX_TASKS` | No |

## Overview

A blob uploaded without its digest is stored under a temporary key. Once it is accepted, a `PDPSettle` task moves it
to the key of its digest, and only then can its CommP be calculated. The blob is retrievable throughout. A blob
uploaded with its digest skips this step.

On a filesystem store the move is a rename. On an S3 store it is a copy that the object store makes, so the task
mostly waits and uses little of Piri's own CPU.

## Fields

### `max_tasks`

How many `PDPSettle` tasks run at once. `0`, or leaving the key out, means the default of 64. It is read at startup,
so changing it needs a restart.

The rate blobs settle at is `max_tasks` divided by the time one copy takes: 64 tasks at 10 seconds each settle 6.4
blobs a second. If `pdp_unsettled_blobs` keeps growing while `piri_pdp_settle_running_tasks` sits at
`piri_pdp_settle_max_tasks`, raise it.

Each running task makes the object store copy one more blob, so if copies slow down as you raise the value, the
object store is the limit. The task engine also sets aside 32 MiB of memory for each running task.

## TOML

```toml
[pdp.aggregation.settle]
max_tasks = 64     # Staged blobs moved at once; 0 or absent means 64
```
