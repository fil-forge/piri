# Removal

Controls how Piri removes released blobs from its proof sets on chain.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.removal.max_batch_size` | `100` | `PIRI_PDP_REMOVAL_MAX_BATCH_SIZE` | No |

## Overview

When every blob in a root has been released, Piri removes the root from its proof set. A sweep runs every 30 seconds, collects the roots that are ready, and schedules them for deletion with `schedulePieceDeletions`, splitting each proof set's roots into transactions of at most `max_batch_size`. The blobs' bytes are deleted once the removal is confirmed on chain.

Scheduled deletions block proving until they are processed. PDPVerifier refuses to start the next proving period while any are queued, and Curio processes them only after the challenge window closes, 100 per `processPieceDeletions` transaction, about 2 minutes each, before it sends `nextProvingPeriod`.

Curio marks processed deletions removed before it sends `nextProvingPeriod`. So the sweep schedules nothing for a proof set whose challenge window has closed until Curio has scheduled its next proving period: a batch sent in that gap would hold up the period again. Roots held back go out in the first sweep after it. `piri_pdp_pending_piece_removals` and `piri_pdp_pending_piece_removals_oldest_seconds` show the blobs still waiting (see [Monitoring](../../operator-guide/monitoring.md)).

There is no limit on how many roots a proof set removes per proving period. A large release needs as many drain transactions after the next window closes, and a proof set misses a proving period when they do not finish before its next challenge window opens. On Calibration's 20-epoch periods with a 5-epoch window and a 10-epoch challenge finality that leaves about 2.5 minutes, enough for at most one drain transaction.

## Fields

### `max_batch_size`

The most roots the sweep schedules for deletion in one `schedulePieceDeletions` transaction. A proof set with more ready roots gets several transactions in the same sweep. Zero means the default.

The default of 100 matches the 100 removals Curio drains per `processPieceDeletions` transaction.

```toml
[pdp.removal]
max_batch_size = 100
```
