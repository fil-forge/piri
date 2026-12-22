# Manager

Aggregation manager configuration.

| Key                                     | Default | Env                                          | Dynamic |
|-----------------------------------------|---------|----------------------------------------------|---------|
| `pdp.aggregation.manager.poll_interval` | `30s`   | `PIRI_PDP_AGGREGATION_MANAGER_POLL_INTERVAL` | Yes     |
| `pdp.aggregation.manager.batch_size`    | `10`    | `PIRI_PDP_AGGREGATION_MANAGER_BATCH_SIZE`    | Yes     |
| `pdp.aggregation.manager.max_tasks`     | `3`     | `PIRI_PDP_AGGREGATION_MANAGER_MAX_TASKS`     | No      |

## Overview

The manager is the final stage of the aggregation pipeline before chain submission. 
It buffers completed aggregates and submits them to the blockchain in batches.

**How it works:**

- Aggregates are buffered as they complete
- When `poll_interval` elapses OR `batch_size` is reached, the buffer is submitted
- Each batch is submitted by a `PDPAddRoots` task, which sends one AddRoots
  transaction and waits for it to confirm. At most [`max_tasks`](#max_tasks)
  such tasks run at once, and a failed task is retried up to 50 times

**Dynamic Configuration:** Both `poll_interval` and `batch_size` can be changed at runtime using the admin API. 
Changes take effect immediately. `max_tasks` is read at startup, so changing it needs a restart.

## Fields

### `poll_interval`
The frequency in which the aggregation manager submits roots to the chain.

### `batch_size`
The maximum number of roots to submit in a single message.

### `max_tasks`
How many `PDPAddRoots` tasks run at once, so how many AddRoots transactions the node has in flight. `0`, or
leaving the key out, means the default of 3.

Each task holds its slot until its transaction confirms. If `piri_pdp_aggregated_blobs` (see
[Monitoring](../../../operator-guide/monitoring.md#aggregation-pipeline-health)) keeps growing while batches land,
raise `batch_size` first, which also lowers the gas per root, then `max_tasks`. A higher `max_tasks` spends gas
sooner, and once the backlog clears, free slots go to partial batches, which cost more gas per root.

## Gas Usage

The manager configuration directly affects gas costs for chain submission.

### How batching reduces gas

Each blockchain transaction has:

- **Fixed costs**: Transaction overhead, signature verification
- **Variable costs**: Per-root data storage

By batching multiple roots into a single transaction, you amortize fixed costs across more roots.

### Configuration trade-offs

| Setting | Effect | Gas Impact |
|---------|--------|------------|
| Higher `batch_size` | More roots per transaction | Lower gas per root |
| Lower `batch_size` | Fewer roots per transaction | Higher gas per root |
| Higher `poll_interval` | More time to fill batches | Better batching, lower gas |
| Lower `poll_interval` | Less time to fill batches | Faster finality, potentially higher gas |

### Recommendations

**High-volume nodes** (many blobs/hour):

- Use default or higher `batch_size` (10+)
- Use moderate `poll_interval` (30s-60s)
- Batches will naturally fill, optimizing gas

**Low-volume nodes** (few blobs/hour):

- Consider higher `poll_interval` (60s-300s) to allow batches to fill
- Or accept higher per-root gas cost for faster finality

**Cost-sensitive deployments**:

- Maximize `batch_size` and `poll_interval`
- Trade finality speed for gas efficiency

## TOML

```toml
[pdp.aggregation.manager]
poll_interval = "30s"
batch_size = 10
max_tasks = 3
```
