# CommP

CommP (Piece Commitment) configuration.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.aggregation.commp.delay` | `1h` | `PIRI_PDP_AGGREGATION_COMMP_DELAY` | Yes |
| `pdp.aggregation.commp.max_tasks` | `0` (three quarters of the CPU quota, 3 cores per task) | `PIRI_PDP_AGGREGATION_COMMP_MAX_TASKS` | No |
| `pdp.aggregation.commp.inline` | `false` | `PIRI_PDP_AGGREGATION_COMMP_INLINE` | No |
| `pdp.aggregation.commp.job_queue.workers` | `runtime.NumCPU()` | `PIRI_PDP_AGGREGATION_COMMP_JOB_QUEUE_WORKERS` | No |
| `pdp.aggregation.commp.job_queue.retries` | `50` | `PIRI_PDP_AGGREGATION_COMMP_JOB_QUEUE_RETRIES` | No |
| `pdp.aggregation.commp.job_queue.retry_delay` | `10s` | `PIRI_PDP_AGGREGATION_COMMP_JOB_QUEUE_RETRY_DELAY` | No |

## Overview

CommP calculation is the first stage of the aggregation pipeline. When a blob is uploaded, it enters this queue to have 
its Piece Commitment hash calculated. This hash is required for creating aggregates that can be submitted to the 
blockchain.

**Performance Note:** CommP calculation is CPU-intensive. One calculation keeps up to three cores busy, because the
hasher runs each layer of the Merkle tree in its own goroutine (measured hashing from memory; a slower blob store
feeds it less). [`max_tasks`](#max_tasks) bounds how many run at once.

## Fields

### `delay`

How long an accepted blob waits before its CommP is calculated and it enters aggregation. The blob is
retrievable throughout; only its first proof moves later by this much.

A blob deleted inside the delay costs no CommP (unless [`inline`](#inline) is on, which calculates it during
the upload), no parked piece, and no root added on-chain that its removal would then retire. Deletions of
freshly written data cluster in the first minutes after writing and tail off within about an hour, so the
default of one hour saves nearly all the work a delay can save. Lengthening it past that buys little; shortening it to `0` makes every blob
enter CommP at acceptance.

The setting is read when a blob is claimed, so a change applies to blobs already waiting. Setting it
to `0` releases them on the task engine's next poll (a few seconds).

Alongside the default, `piri_pdp_pipeline_cancelled_age_seconds` (see
[Telemetry](../../../concepts/telemetry.md#aggregation-pipeline-metrics)) records how old each
cancelled blob was, which is the node's own measure of what a given delay would have saved.

### `max_tasks`

How many CommP calculations the node runs at once. The default, `0`, sizes it at each start from the CPU
quota of the process: CommP gets three quarters of it, at three cores per calculation, and at least one task runs.
The last quarter is for request handling and garbage collection, and keeps the container below its CPU limit.

| CPU quota | Default `max_tasks` |
|-----------|---------------------|
| 1 to 7    | 1                   |
| 16        | 4                   |
| 32        | 8                   |
| 64        | 16                  |

The quota is Go's `GOMAXPROCS`, which follows a container's CPU limit (Docker's `cpus`, a Kubernetes CPU
limit) and otherwise counts every core of the host. Piri logs the value in force at startup
(`commp task concurrency`) and exports it as `piri_pdp_commp_max_tasks`.

Leave it at `0` unless measurement says otherwise. A higher value finishes a burst of due blobs sooner and
takes CPU from uploads and retrievals while it runs; `piri_pdp_commp_claimed_blobs_oldest_seconds` (see
[Monitoring](../../../operator-guide/monitoring.md#aggregation-pipeline-health)) shows whether the cap keeps up.

### `inline`

Calculates a blob's CommP from its bytes as they are uploaded, in the same pass that verifies their SHA-256,
and records it once the upload completes, with the proof cache layer of a piece large enough to need one. The
CommP task then finds the CommP recorded and reads nothing back from the blob store, nor does the task that saves
proof caches. [`delay`](#delay) and aggregation work as before.

Turn it on when reading blobs back is what limits the blob store. It is off by default, for what it costs:

- **CPU is spent at upload time.** [`max_tasks`](#max_tasks) does not cap it: every upload in progress hashes. Uploads
  slow down when the node is short of CPU.
- **Blobs deleted within the delay are hashed for nothing.** Without `inline`, the delay saves that work.
- **Stored data is no longer read back within an hour or so of its upload.** The CommP task still checks that the
  blob store holds the blob, at its full size, but data damaged in the store is found only by a retrieval or a
  proof.
- **Memory.** Each upload runs about 23 more goroutines and holds up to 25 MB more for a 230 MB blob, up to 33 MB
  for the largest pieces, when hashing falls behind the upload. It holds about 1 MB while hashing keeps up.

CommP is recorded only for uploads named by a SHA-256 digest, or allocated without a digest. Recording it never
fails an upload. The response waits for hashing to finish, which takes longer when the node is short of CPU, and
then at most a quarter of a second for the database. When CommP is not recorded, the CommP task reads and hashes the
blob as it does without `inline`.

The setting can be turned on or off at any restart; blobs already stored are not affected. For the first `delay`
after turning it on, the node hashes new uploads and the blobs uploaded before the restart, so plan for the CPU of
both.

### `job_queue.workers`, `job_queue.retries`, `job_queue.retry_delay`

Not read. CommP runs as a task engine task whose concurrency [`max_tasks`](#max_tasks) sets. `piri init`
still writes these keys, `workers` from the core count of the machine it runs on.

## TOML

```toml
[pdp.aggregation.commp]
delay = "1h"       # Hold accepted blobs before CommP; "0s" disables
max_tasks = 4      # CommP calculations at once; 0 or absent sizes it from the CPU quota
inline = false     # Calculate CommP while a blob is uploaded, so it is not read back

[pdp.aggregation.commp.job_queue]
workers = 4        # Not read
retries = 50       # Not read
retry_delay = "10s" # Not read
```
