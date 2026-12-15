# Removal

Limits how fast Piri removes released blobs from its proof sets on chain.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.removal.max_batch_size` | `100` | `PIRI_PDP_REMOVAL_MAX_BATCH_SIZE` | No |

## Overview

When every blob in a root has been released, Piri removes the root from its proof set. A sweep collects the roots that are ready and schedules them for deletion with one `schedulePieceDeletions` transaction per proof set. The blobs' bytes are deleted once the removal is confirmed on chain.

Scheduled deletions block proving until they are processed. PDPVerifier refuses to start the next proving period while any are queued, and Curio processes them only after the challenge window closes, 100 per `processPieceDeletions` transaction, about 2 minutes each. All of that has to finish before the next challenge window opens, or the proof set misses a proving period.

So the sweep sends a proof set at most one batch per proving period:

- A batch holds at most `max_batch_size` roots, lowest piece ID first.
- A proof set with deletions still queued on chain gets no new batch until they are processed. This includes deletions scheduled through the `RemoveRoot` API.
- A proof set whose challenge window has closed gets no new batch until Curio has scheduled its next proving period. Curio processes the queue in that gap, and a batch sent then would hold up the next period again.

A proof set therefore removes at most `max_batch_size` roots per proving period. Released blobs over the limit stay queued and keep their bytes until a later sweep schedules their roots. `piri_pdp_pending_piece_removals` and `piri_pdp_pending_piece_removals_oldest_seconds` show the backlog (see [Monitoring](../../operator-guide/monitoring.md)).

## Fields

### `max_batch_size`

The most roots the sweep schedules for deletion from one proof set in one transaction, and so per proving period. Zero means the default.

The default of 100 keeps every proving period at one `processPieceDeletions` transaction, the least any removal costs: a drain of 3 roots takes about as long as a drain of 100. A smaller value only slows removals down.

Short proving periods leave little time even for one drain. On Calibration a 20-epoch period with a 5-epoch challenge window and a 10-epoch challenge finality leaves about 5 epochs, 2.5 minutes, to process the deletions and send `nextProvingPeriod`, and a single drain has taken from 1.5 to 3.5 minutes there. A proof set with such a period can still miss a period in which it removes roots.

A node with a longer proving period has more time and can raise the limit. With 2,880-epoch periods and 60-epoch windows, as on mainnet, Curio has hours to work through many drain transactions. Allow about 4 epochs per 100 roots, plus the challenge finality and a margin.

```toml
[pdp.removal]
max_batch_size = 100
```
