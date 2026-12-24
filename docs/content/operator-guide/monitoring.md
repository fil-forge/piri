# Monitoring Your Node

Day-to-day operation involves watching for issues before they become problems. This page covers what to monitor and how.

## Key Health Indicators

### Lotus Sync Status

Your Lotus node must stay synced. If it falls behind, your Piri node can't track epochs correctly and may miss proof windows.

Check Lotus sync:

```bash
lotus sync status
```

Look for the chain height and sync status. If significantly behind the network height, investigate immediately.

### Proof Set State

Your proof set state tells you whether proving is healthy:

```bash
piri client pdp proofset state
```

Watch for:

- **Challenge issued but not proven**: Your node should generate proofs promptly
- **Fault state**: The scheduled challenge window has closed and the next proving period is not scheduled yet. It does not tell whether the last proof landed; investigate why the period has not advanced
- **Epochs until next challenge**: Shows how much time before the next proof is due

### Job Queue Health

Monitor your job queues for stuck or failed jobs:

| Queue | Purpose |
|-------|---------|
| `replication` | Data replication transfers |
| `egress-tracker` | Retrieval event submission |

These are the only two job queues. Piece aggregation and the rest of PDP run on
a separate scheduler (Curio's harmonytask engine), which the queue metrics do
not cover; see [PDP Proving Health](#pdp-proving-health) for its metrics.

A growing backlog or high failure rate indicates problems. Check logs for error details.

### Disk Space

Monitor free space in your data directory:

```bash
df -h /path/to/data_dir
```

Running out of space will cause failures. Set up alerts well before capacity is reached.

### System Resources

Basic system health:

- **CPU**: Sustained high usage may indicate resource constraints
- **Memory**: Watch for memory pressure or swapping
- **Network**: Ensure bandwidth is sufficient for replication and retrieval

## Telemetry

Piri emits OpenTelemetry metrics and traces for detailed observability.

### Key Metrics

| Metric | What It Tells You |
|--------|-------------------|
| `active_jobs` | Currently running jobs per queue |
| `queued_jobs` | Jobs waiting in queue |
| `failed_jobs` | Permanently failed jobs (investigate these) |
| `job_duration` | How long jobs take |
| `ipni_pending_adverts` | IPNI advertisements queued and not yet published |
| `ipni_pending_adverts_oldest_seconds` | Age of the oldest queued advertisement |
| `piri_pdp_settle_running_tasks` | Settle tasks running now, each moving a staged blob to its permanent key; at `piri_pdp_settle_max_tasks`, every settle slot is busy |
| `piri_pdp_commp_held_blobs` | Accepted blobs waiting out the CommP delay |
| `piri_pdp_commp_due_blobs` | Blobs past the delay that no CommP task has picked up (near zero outside upload bursts) |
| `piri_pdp_commp_due_blobs_oldest_seconds` | How long the oldest of those has waited |
| `piri_pdp_commp_claimed_blobs_oldest_seconds` | How long the oldest blob with a running or waiting CommP task has been past the delay (drains after an upload burst) |
| `piri_pdp_commp_running_tasks` | CommP tasks running now; at `piri_pdp_commp_max_tasks`, every CommP slot is busy |
| `piri_pdp_commp_task_duration_seconds` | How long a CommP task takes, by outcome |
| `piri_pdp_commp_hashed_bytes` | Bytes the CommP hasher was given, the CPU cost behind CommP, by whether they came from an upload or were read back from the store |
| `piri_pdp_piece_uploads_in_progress` | Piece uploads being received and stored now; with the S3 blob store each holds up to 64 MiB of buffers by default |
| `piri_pdp_pipeline_cancelled` | Blobs removed before aggregation, by whether their CommP had been computed |
| `piri_pdp_aggregated_blobs` | Blobs aggregated but not yet added on chain |
| `piri_pdp_aggregated_blobs_oldest_seconds` | How long ago the oldest of those was aggregated (should stay under about 5 minutes) |
| `piri_pdp_pending_removal_retained_bytes` | Bytes of removed blobs still stored and proven because their aggregate holds a live blob; what aggregation costs in storage, not a fault |
| `piri_pdp_root_deletions_scheduled` | Aggregates sent for on-chain deletion once every blob in them was removed; counts sends, not confirmed deletions, so a failed deletion counts again |
| `system_cpu_utilization` | CPU usage |
| `system_memory_used_bytes` | Memory usage |
| `go.cpu.time` | CPU time the Go runtime spent, by state: `gc` is garbage collection, `user` is Piri's own code |
| `go.memory.used` | Memory the Go runtime holds; `go.memory.detailed_type` `heap/objects` is the heap |
| `go.goroutine.count` | Live goroutines |
| `piri_datadir_free_bytes` | Available disk space |
| `piri_chain_head_timestamp_seconds` | When the chain head the PDP pipeline last saw was produced |
| `piri_chain_rpc_reachable` | Whether the last probe call to the chain RPC endpoint succeeded, per client |
| `piri_chain_rpc_calls` | Calls to the chain RPC endpoint by outcome: `unauthorized` and `rate_limited` name the endpoint's refusals |
| `piri_pdp_proofset_next_challenge_epoch` | The challenge epoch Curio scheduled for each proof set |
| `piri_pdp_proofsets_unrecoverable` | Proof sets Curio has stopped proving |
| `piri_pdp_proofsets_deferred` | Proof sets whose proving Curio has put off for about a day after a failed message |
| `piri_pdp_worker_balance_fil` | FIL left to pay the gas of the node's proving messages |
| `piri_pdp_proofset_last_proven_epoch` | When PDPVerifier last accepted a proof for each proof set |
| `piri_pdp_proofset_deletion_drain_queued_timestamp_seconds` | When each proof set was queued to drain scheduled piece removals, which must finish before its next proving period |
| `piri_pdp_proofset_untracked_add_pieces_confirmed_epoch` | When each proof set's oldest piece addition that Curio has not recorded was confirmed on chain |
| `piri_pdp_proof_cache_pending_oldest_seconds` | How long the oldest piece still waiting for a check of the proof cache layer it needs to be proven has waited |
| `piri_pdp_pending_piece_removals` | Released blobs whose bytes Piri still stores while their removal finishes |
| `piri_pdp_pending_piece_removals_oldest_seconds` | How long the oldest of them has waited |
| `piri_pdp_task_last_success_timestamp_seconds` | When each PDP task last finished a run without a retryable error |
| `piri_pdp_db_pool_acquires_waited` | PDP database acquires that waited for a free connection (rising share means the pool is too small) |
| `piri_pdp_db_pool_acquire_wait_seconds` | Time those acquires spent waiting |

### CPU Use

Piri's CPU follows its upload rate: every accepted blob is hashed for its CommP.
These queries show how busy CommP keeps the node and how much of the CPU goes
to garbage collection. They use the names a Prometheus-facing
collector gives the metrics (see
[Telemetry > Grafana](../concepts/telemetry.md#grafana)).

```promql
# Share of the CPU the Go runtime used that went to garbage collection. Idle
# is left out, so this is the share of the work done, not of the CPU quota.
sum(rate(go_cpu_time_seconds_total{job="forge/piri", go_cpu_state="gc"}[5m]))
  / sum(rate(go_cpu_time_seconds_total{job="forge/piri", go_cpu_state!="idle"}[5m]))

# GC work charged to the goroutines that allocate, such as upload handlers, as
# a share of all GC work. A high share means GC is slowing request handling.
sum(rate(go_cpu_time_seconds_total{job="forge/piri", go_cpu_detailed_state="gc/mark/assist"}[5m]))
  / sum(rate(go_cpu_time_seconds_total{job="forge/piri", go_cpu_state="gc"}[5m]))

# GC cycles per second.
rate(go_memory_gc_cycles_total{job="forge/piri"}[5m])

# Heap size.
go_memory_used_bytes{job="forge/piri", go_memory_detailed_type="heap/objects"}

# CommP slots in use: 1 means every CommP task slot is busy and due blobs wait.
piri_pdp_commp_running_tasks{job="forge/piri"} / piri_pdp_commp_max_tasks{job="forge/piri"}

# Bytes hashed per second, to compare with the upload rate. The source label
# says whether they were hashed during uploads or read back from the store.
rate(piri_pdp_commp_hashed_bytes_total{job="forge/piri"}[5m])

# Average time of a CommP task that hashed a blob.
rate(piri_pdp_commp_task_duration_seconds_sum{job="forge/piri", outcome="ok"}[5m])
  / rate(piri_pdp_commp_task_duration_seconds_count{job="forge/piri", outcome="ok"}[5m])

# Hash rate of one busy CommP task, in bytes per second.
sum by (job, instance) (rate(piri_pdp_commp_hashed_bytes_total{job="forge/piri", source="store"}[5m]))
  / sum by (job, instance) (rate(piri_pdp_commp_task_duration_seconds_sum{job="forge/piri", outcome="ok"}[5m]))
```

The last query divides by the time of CommP tasks only, while
`source="store"` also counts the hashing `pdp/info` does for a
client, so it reads high while `pdp/info` hashes.

### Memory Use

Most of a busy node's heap is the write buffers of the piece uploads in
progress: with the S3 blob store, up to 64 MiB per upload (4 parts of 16 MiB)
unless [`repo.s3`](../configuration/repo/index.md#s3upload_part_concurrency)
sets other part counts or sizes. Calculating CommP
[`inline`](../configuration/pdp/aggregation/commp.md#inline) can add about
25 MB per upload when hashing falls behind.
The number in progress is the upload rate times how long each takes, so it
grows when uploads slow down, before the memory does.

```promql
# Piece uploads in progress.
piri_pdp_piece_uploads_in_progress{job="forge/piri"}

# The heap those uploads hold at most, in bytes, with the S3 blob store and the
# default upload parts.
piri_pdp_piece_uploads_in_progress{job="forge/piri"} * 64 * 1024 * 1024

# Mean upload time, in seconds: uploads in progress over uploads completed
# per second (Little's law).
piri_pdp_piece_uploads_in_progress{job="forge/piri"}
  / sum by (job, instance) (rate(http_server_request_duration_seconds_count{job="forge/piri", http_route="/pdp/piece/upload/:uploadUUID"}[5m]))
```

### Setting Up Metrics Collection

Configure a metrics endpoint:

```toml
[[telemetry.metrics]]
endpoint = "your-collector:4318"
insecure = true
publish_interval = "30s"
```

`endpoint` is a host and optional port, with no scheme and no path: Piri exports over OTLP/HTTP
(port 4318 by convention) and appends `/v1/metrics` itself. See
[Configuration > telemetry](../configuration/telemetry.md).

Send metrics to Prometheus, Grafana, or any OTLP-compatible backend.

### PDP Proving Health

These gauges let an alert tell a node whose chain view has stopped advancing,
or whose proving is failing, from a healthy one. Piri reports the chain head,
what Curio has recorded in its database, and the epoch each proof set was last
proven on chain, and leaves the judgement to the alert. Only
`piri_pdp_proofset_last_proven_epoch` is read back from the chain, so it is the
one that confirms a proof landed.

| Metric | Unit | Labels | What It Tells You |
|--------|------|--------|-------------------|
| `piri_chain_head_epoch` | epoch | | Epoch of the last tipset the PDP chain scheduler applied |
| `piri_chain_head_timestamp_seconds` | unix seconds | | Timestamp of that tipset (its minimum block timestamp) |
| `piri_pdp_proofset_next_challenge_epoch` | epoch | `proof_set` | The challenge epoch Curio scheduled for the proof set's current proving period (`prove_at_epoch`). Curio writes it when it sends the transaction that schedules the period, so it is Curio's schedule rather than confirmed chain state. For the first period it is the middle of the challenge window, not its start |
| `piri_pdp_proofset_challenge_window_epochs` | epochs | `proof_set` | Length of the proof set's challenge window |
| `piri_pdp_proofset_proving_period_epochs` | epochs | `proof_set` | Length of the proof set's proving period |
| `piri_pdp_proofsets_unrecoverable` | count | | Number of the node's proof sets Curio has stopped proving after an unrecoverable failure |
| `piri_pdp_proofsets_deferred` | count | | Number of the node's proof sets whose proving Curio has deferred after a failed `nextProvingPeriod` or init message (`pdp_data_sets.proving_retry_epoch` set). Curio retries about a day later and clears it when a proving period is scheduled, so a deferred set misses the proving periods in between. A message sent from a key the registry no longer names as worker fails this way |
| `piri_pdp_worker_balance_fil` | FIL | `address` | Balance of the worker, the eth_keys pdp key that pays the gas of every PDP message. After a worker rotation this is the new key, not the payee. Absent when the read fails |
| `piri_pdp_proofset_last_proven_epoch` | epoch | `proof_set` | The epoch at which PDPVerifier last accepted a proof for the proof set (`getDataSetLastProvenEpoch`), read from the chain on each collection, so it is what landed rather than what Curio sent. It advances once per proving period while proving works. Before a set's first proof it holds the epoch the set was created, so judge it only for sets with a scheduled challenge. Absent when the chain read fails |
| `piri_pdp_proofset_deletion_drain_queued_timestamp_seconds` | unix seconds | `proof_set` | When the proof set was queued to drain its scheduled piece removals with `processPieceDeletions` (`pdpv0_deletion_drain.created_at`). PDPVerifier 3.5.0 rejects `nextProvingPeriod` while removals are queued, so a drain still queued after a proving period means proving is blocked on it. Absent when no drain is queued |
| `piri_pdp_proofset_untracked_add_pieces_confirmed_epoch` | epoch | `proof_set` | The epoch at which the proof set's oldest `addPieces` transaction that succeeded on chain, but whose pieces Curio has not recorded from its receipt, was confirmed (`pdp_data_set_piece_adds` with `add_message_ok` true and `pieces_added` false). Curio records an add on the next chain head, so a value more than a few epochs behind the head means it cannot read the receipt, for example after a contract upgrade adds an event its parser does not know. A new proof set is not scheduled for proving until its first add is recorded, so none of the schedule-based alerts see this. Absent when there is none |
| `piri_pdp_proof_cache_pending_oldest_seconds` | seconds | | How long ago the oldest parked piece above 32 MiB padded whose proof cache layer the `PDPv0_SaveCache` task has not yet checked, or built if missing, was parked, whether or not a task has claimed it; 0 when none waits. Curio proves a sub-piece of that size only from its layer. Piri normally stores the layer when it parks the piece, so a waiting piece fails its proofs only if its layer is missing or invalid. Piri logs a warning, `storing a parked piece's proof cache layer`, when it could not store one. A blob whose digest is already its CommP is not hashed, so the task builds its layer. The check normally runs within minutes of parking. The age counts from parking, not from when the piece was queued, so when Curio queues an older piece to rebuild a layer that failed validation, the gauge jumps to that piece's age until the rebuild finishes |
| `piri_pdp_pending_piece_removals` | count | | Released blobs still in `pdp_pending_piece_removals`. A blob waits there while the pipeline still uses it and, when it is proven on chain, until its root is removed from the proof set. A root is removed only once every blob aggregated into it has been released, so a blob that shares its root with live blobs stays here until they are released too, and the count does not return to 0 on a node that aggregates. Watch it for a sudden rise after a bulk release, which clears once the sweep has scheduled the roots and Curio has drained them (see [removal](../configuration/pdp/removal.md)) |
| `piri_pdp_pending_piece_removals_oldest_seconds` | seconds | | How long ago the oldest blob still in `pdp_pending_piece_removals` was released; 0 when none waits. A blob waiting on live blobs in its root keeps this growing, so it is no basis for an alert on a node that aggregates |
| `piri_pdp_task_last_success_timestamp_seconds` | unix seconds | `task_name` | When a run of `PDPv0_Prove`, `PDPv0_ProvPeriod`, `PDPv0_InitPP` or `PDPv0_ProcDel` last finished on this node without a retryable error. For `PDPv0_Prove` that includes runs that woke too late, found proving disabled, or had their proof rejected: it shows the task is running, not that proofs are landing |

The names above are what Prometheus sees when the OTLP metrics pass through a
collector such as Grafana Alloy: gauges keep their names, and a name that
already ends in `_seconds` gets no extra unit suffix.

The chain head gauges appear once the first tipset arrives after start-up.
The proof set gauges are read from the database at each collection:

- The schedule gauges (`next_challenge_epoch`, `challenge_window_epochs`,
  `proving_period_epochs`) are reported only while a proof set has a scheduled
  challenge epoch. Curio keeps one from the first proving period on; it is
  cleared only when proving is disabled for the proof set (for example, it has
  no data), when the proof set is marked unrecoverable, or when it is reset to
  start its proving periods again.
- A proof set marked unrecoverable has no per-proof-set series at all; it is
  counted in `piri_pdp_proofsets_unrecoverable` instead.
- `piri_pdp_proofset_deletion_drain_queued_timestamp_seconds` is reported only
  while a drain is queued. A queued drain the task finds empty is dropped on
  its next run, so a short-lived series after removals or an upgrade is normal.
- `piri_pdp_proofset_untracked_add_pieces_confirmed_epoch` is reported only while
  an add is confirmed but untracked, which is normally for less than a
  minute after each add lands.
- After the upgrade that adds the proof cache, every piece already parked
  above 32 MiB waits for its layer to be built, so `piri_pdp_proof_cache_pending_oldest_seconds`
  starts at the age of the oldest piece and falls as the backlog drains.

`piri_pdp_task_last_success_timestamp_seconds` has no series for a task that
has not yet finished a run on this node.

Example alert expressions. `30` is the network's block time in seconds (Lotus's
`build.BlockDelaySecs`: 30 on mainnet and Calibration, but a devnet may differ),
which converts between epochs and wall-clock time. The `node` label and `job`
value depend on how your collector labels targets.

```promql
# Chain head stale: the head has not advanced for 5 minutes (Lotus stalled or
# unreachable, or Piri's chain subscription stuck). A run of null rounds, or a
# slow chain scheduler handler that runs before the head is recorded, can also
# trip it, so allow a `for:` of a few minutes.
time() - max by (node) (piri_chain_head_timestamp_seconds{job="forge/piri"}) > 300

# Proving period not advanced: Curio's recorded challenge window for a proof
# set has closed and Curio has not scheduled the next proving period. The
# current epoch is extrapolated from the wall clock, so this still fires when
# the chain head itself is stale. It catches proving-period scheduling having
# stopped: a stuck head, or the task engine not running. It does NOT catch a
# missed proof: Curio schedules the next period as soon as the window closes,
# whether or not the proof landed. Use a `for:` of a few minutes, since
# scheduling happens just after the window closes.
(
    piri_pdp_proofset_next_challenge_epoch{job="forge/piri"}
  + piri_pdp_proofset_challenge_window_epochs{job="forge/piri"}
)
< on (node) group_left()
(
    max by (node) (piri_chain_head_epoch{job="forge/piri"})
  + (time() - max by (node) (piri_chain_head_timestamp_seconds{job="forge/piri"})) / 30
)

# Proof set unrecoverable: Curio has given up proving a proof set. It does so
# only when the chain says proving cannot continue: the set's payment has ended
# or been terminated, or PDPVerifier no longer has the set live. So it calls
# for finding out why Curio gave up rather than an urgent response. Piri does
# not run Curio's data set deletion, so the count does not go down on its own;
# to alert only when a new one appears, use
# `increase(piri_pdp_proofsets_unrecoverable{job="forge/piri"}[1h]) > 0`.
piri_pdp_proofsets_unrecoverable{job="forge/piri"} > 0

# Proving deferred: Curio has put off proving a proof set for about a day after
# a failed nextProvingPeriod or init message. Check the logs for the failed
# message, and check that the worker is the registry's worker and can pay gas.
piri_pdp_proofsets_deferred{job="forge/piri"} > 0

# Worker running out of gas: the worker pays for every proving message, and a
# worker that cannot pay misses proving deadlines. Pick a threshold that covers
# several days of your node's proving.
piri_pdp_worker_balance_fil{job="forge/piri"} < 1

# Proving is failing: a proof set with a scheduled challenge has not had a
# proof accepted on chain for longer than a proving period plus its challenge
# window. It catches every reason proofs stop landing, whatever Piri reports:
# rejected proofs, proofs that could not be built, a stopped task engine, a
# stuck deletion drain. Requiring the schedule leaves out sets that have not
# started proving, whose last proven epoch is their creation epoch.
(
    max by (node) (piri_chain_head_epoch{job="forge/piri"})
  + (time() - max by (node) (piri_chain_head_timestamp_seconds{job="forge/piri"})) / 30
)
- on (node) group_right()
piri_pdp_proofset_last_proven_epoch{job="forge/piri"}
> on (node, proof_set)
(
    piri_pdp_proofset_proving_period_epochs{job="forge/piri"}
  + piri_pdp_proofset_challenge_window_epochs{job="forge/piri"}
)

# Deletion drain stuck: a proof set has had scheduled piece removals queued for
# longer than a proving period. PDPVerifier 3.5.0 rejects nextProvingPeriod
# until they are drained, so its proving periods stop advancing. Check logs for
# the PDPv0_ProcDel task and its processPieceDeletions transactions.
(
  time() - piri_pdp_proofset_deletion_drain_queued_timestamp_seconds{job="forge/piri"}
)
> on (node, proof_set)
(
  30 * piri_pdp_proofset_proving_period_epochs{job="forge/piri"}
)

# Untracked add pieces: an addPieces transaction for a proof set succeeded on
# chain more than 20 epochs (10 minutes) ago, and Curio has still not recorded
# its pieces. Curio retries the receipt on every chain head without reporting a
# failure, so the set never starts proving and the schedule-based alerts above
# stay quiet. Check logs for warnings about extracting pieces from the receipt.
(
    max by (node) (piri_chain_head_epoch{job="forge/piri"})
  + (time() - max by (node) (piri_chain_head_timestamp_seconds{job="forge/piri"})) / 30
)
- on (node) group_right()
piri_pdp_proofset_untracked_add_pieces_confirmed_epoch{job="forge/piri"}
> 20

# Proof cache backlog: a piece above 32 MiB padded has waited more than 30
# minutes for the PDPv0_SaveCache task to check its proof cache layer, or build
# it if missing. Curio proves such a piece only from the layer. Piri normally
# stores the layer when it parks the piece, so the piece fails its proofs only
# if the layer is missing or invalid. Check logs for the PDPv0_SaveCache task
# and its reads from the blobstore, and for warnings about storing a parked
# piece's proof cache layer. Expect it to fire after the upgrade that adds the
# cache, until the backlog drains. Give the rule a `for` of several minutes: a
# layer Curio rebuilds after it failed validation reads as the piece's full age
# from the start.
piri_pdp_proof_cache_pending_oldest_seconds{job="forge/piri"} > 1800

# Prove task not running: no PDPv0_Prove run has finished in 1.5 proving
# periods. This shows the task engine has stopped proving altogether; it says
# nothing about whether proofs that were sent landed.
(
  time() - max by (node) (piri_pdp_task_last_success_timestamp_seconds{job="forge/piri", task_name="PDPv0_Prove"})
)
> on (node)
(
  1.5 * 30 * max by (node) (max_over_time(piri_pdp_proofset_proving_period_epochs{job="forge/piri"}[1d]))
)
```

A proof transaction that failed on chain, and a prove task that woke after
its challenge window had closed (Curio only logs this), are both recorded as
successful task runs, so only the proving-failure alert catches them. The
prove-task alert is also per node: with several proof sets, proving one keeps
it quiet.

### Chain RPC Health

Piri reads the chain and submits proofs through its Lotus endpoint. These
rules tell why calls to it fail before the chain head goes stale. See
[Telemetry > Chain RPC Metrics](../concepts/telemetry.md#chain-rpc-metrics) for
the outcomes. The counters are cumulative, so Prometheus sees them with a
`_total` suffix.

```promql
# Key refused: the endpoint answered 401 or 403. The key is wrong, revoked or
# expired, and stays so until it is changed, so one call is enough. Piri
# starts the probe calls' unauthorized counts at 0, so their first refusal
# counts as an increase. The handshake probe opens a fresh connection every 5 minutes, so this fires
# within about 5 minutes even while Piri's open connections still work.
sum by (node, instance) (
  increase(piri_chain_rpc_calls_total{job="forge/piri", outcome="unauthorized"}[10m])
) > 0

# Rate limited: more than one call in twenty refused as over a limit. Calls are
# retried, so this is a delay; check the key's limit and what else shares it.
# Keep the window no longer than the rule's evaluation interval and give it a
# `for` of a few intervals: going over a per-minute limit refuses the rest of
# that minute, and a longer window would hold one such burst over the
# threshold long after it ended.
sum by (node, instance) (rate(piri_chain_rpc_calls_total{job="forge/piri", outcome="rate_limited"}[5m]))
/
sum by (node, instance) (rate(piri_chain_rpc_calls_total{job="forge/piri", outcome!="canceled"}[5m]))
> 0.05

# Endpoint unreachable: the probe has failed for one client. Give the rule a
# `for` of a few minutes; one failed probe can be a blip.
min by (node, instance, client) (piri_chain_rpc_reachable{job="forge/piri"}) == 0

# WebSocket keeps dropping: the Lotus ChainNotify subscription closed more than
# five times in an hour. Each drop recovers on its own; many mean a connection
# that keeps failing.
sum by (node, instance) (
  increase(piri_chain_rpc_subscriptions_closed_total{job="forge/piri", method="ChainNotify"}[1h])
) > 5
```

A Piri that cannot connect at start-up exits before it exports anything, so
none of these see it: watch for Piri's metrics going absent, or for its log
line `providing lotus client` or `providing eth client`.

### Aggregation Pipeline Health

An accepted blob waits out
[`pdp.aggregation.commp.delay`](../configuration/pdp/aggregation/commp.md#delay)
before a CommP task claims it. `piri_pdp_commp_held_blobs` is that queue
working as configured: it tracks the ingest rate times the delay. Once a blob
is past the delay the task engine claims it within a poll, so
`piri_pdp_commp_due_blobs` sits near zero and
`piri_pdp_commp_due_blobs_oldest_seconds` near the poll interval. A due count
that keeps growing, or an oldest age of minutes, means claims have stopped:
the task engine is down, or every poll finds other work first.

Claimed blobs are the CommP tasks themselves: `piri_pdp_commp_claimed_blobs`
counts those running or waiting for one of the
[`max_tasks`](../configuration/pdp/aggregation/commp.md#max_tasks) slots
(`piri_pdp_commp_max_tasks`). While the slots keep up,
`piri_pdp_commp_claimed_blobs_oldest_seconds` stays around one CommP's
duration. Once every slot is busy the engine stops claiming, so during an
upload burst larger than the cap both the claimed and the due ages climb, and
they fall again after the burst. An age that keeps growing after the burst
means the cap is below the node's ingest rate; raise `max_tasks` or the
container's CPU limit.

At the other end, a folded aggregate waits for a `PDPAddRoots` task to add its
root on chain. A full batch of
[`pdp.aggregation.manager.batch_size`](../configuration/pdp/aggregation/manager.md#batch_size)
roots is sent at once and a partial one on the next
[`poll_interval`](../configuration/pdp/aggregation/manager.md#poll_interval).
The task then waits for the transaction to confirm before it deletes the
batch's rows. Confirmation takes about a minute: the transaction lands in the
next block and is confirmed one block later, and Piri checks for it every 5
seconds. An attempt times out after eight epochs (4 minutes), and the task
then retries.

At most [`max_tasks`](../configuration/pdp/aggregation/manager.md#max_tasks)
`PDPAddRoots` tasks run at once, three by default, and each holds its slot until
its transaction confirms. One Piri at the defaults adds about three batches a
minute: 30 roots a minute at a `batch_size` of 10. Throughput scales with both
settings.

On a healthy node `piri_pdp_aggregated_blobs_oldest_seconds` stays under a
`poll_interval` plus about a minute, 90 seconds at the defaults, and
`piri_pdp_aggregated_blobs` rises and falls with each batch. An age that keeps
growing means AddRoots has stopped: check the `PDPAddRoots` task's logs and
Piri's chain RPC. If roots are still landing but the age climbs, aggregates are folded faster than they are added; raise
`batch_size` (1 to 500). It is dynamic, so set it at runtime with
`piri client admin config set pdp.aggregation.manager.batch_size 50 --persist`,
or at startup with `PIRI_PDP_AGGREGATION_MANAGER_BATCH_SIZE`. Once batches are
full, raise `max_tasks` and restart.

| Metric | Unit | Labels | What It Tells You |
|--------|------|--------|-------------------|
| `piri_pdp_commp_held_blobs` | count | | Accepted blobs still inside the CommP delay |
| `piri_pdp_commp_due_blobs` | count | | Accepted blobs past the delay with no CommP task yet |
| `piri_pdp_commp_due_blobs_oldest_seconds` | seconds | | How long the oldest of those has been past the delay |
| `piri_pdp_commp_claimed_blobs` | count | | Blobs whose CommP task is running or waiting for a slot |
| `piri_pdp_commp_claimed_blobs_oldest_seconds` | seconds | | How long the oldest of those has been past the delay |
| `piri_pdp_commp_max_tasks` | count | | CommP tasks the node runs at once |
| `piri_pdp_pipeline_cancelled` | count | `stage` | Blobs released before aggregation. `before_commp` ones cost no CommP and no on-chain root; `after_commp` ones had their CommP computed, by a CommP task or, with `inline` on, during the upload, and finalization cleans that up |
| `piri_pdp_pipeline_cancelled_age_seconds` | seconds | `stage` | Age of each cancelled blob since acceptance. The share of cancellations under the delay is what the delay is saving: an on-chain root each, and CommP too for `before_commp` ones. With `inline` on nearly all are `after_commp`, so count both stages. The histogram's shape says whether a shorter or longer delay would save more |
| `piri_pdp_aggregated_blobs` | count | | Blobs folded into an aggregate whose root has not been added on chain |
| `piri_pdp_aggregated_blobs_oldest_seconds` | seconds | | How long ago the oldest of those was folded; 0 when there are none |

```promql
# CommP claims stalled: a blob has been past the delay for 10 minutes without a
# CommP task claiming it. The engine claims due blobs on each poll (seconds)
# while a CommP slot is free, so this is the task engine down or saturated, or
# CommP running at its max_tasks cap for 10 minutes.
max by (node) (piri_pdp_commp_due_blobs_oldest_seconds{job="forge/piri"}) > 600

# AddRoots stalled or falling behind: a blob was aggregated 10 minutes ago and
# its root is still not added on chain. A healthy batch is sent within a poll
# interval and confirmed in about a minute; an attempt times out after 4
# minutes and retries. 10 minutes is AddRoots failing or too slow for the
# fold rate.
max by (node) (piri_pdp_aggregated_blobs_oldest_seconds{job="forge/piri"}) > 600
```

### PDP Database Pool

Every PDP task and every `blob/accept` shares one Postgres connection pool,
sized by the `pool_max_conns` parameter on the Postgres URL (see
[Database configuration](../configuration/repo/database.md)). Each accept makes
several short queries on it, and a burst of accepts and the PDP tasks slow each
other down when the pool is too small. The pool counters say whether that is
happening: the share of acquires that waited for a connection, and how long
they waited on average. Raise `pool_max_conns` while either is high, within
what Postgres's `max_connections` leaves for the other services on the host.

| Metric | Unit | Labels | What It Tells You |
|--------|------|--------|-------------------|
| `piri_pdp_db_pool_connections` | count | `state` | Open connections held by a caller (`acquired`) or waiting unused (`idle`). Acquired at the maximum for sustained periods is the pool saturated |
| `piri_pdp_db_pool_max_connections` | count | | The configured pool size, for the panel and the ratio |
| `piri_pdp_db_pool_acquires` | count | | Connections handed out |
| `piri_pdp_db_pool_acquire_seconds` | seconds | | Time spent obtaining a connection, waiting or not |
| `piri_pdp_db_pool_acquires_waited` | count | | Acquires that waited because no connection was free |
| `piri_pdp_db_pool_acquire_wait_seconds` | seconds | | Time those acquires spent waiting |
| `piri_pdp_db_pool_acquires_cancelled` | count | | Acquires given up because the request ended first, such as an accept timing out in the queue |

The counters are cumulative, so Prometheus sees them with a `_total` suffix
(`piri_pdp_db_pool_acquires_total`, `piri_pdp_db_pool_acquire_wait_seconds_total`).

```promql
# Share of acquires that waited for a connection over the last 5 minutes.
sum by (node) (rate(piri_pdp_db_pool_acquires_waited_total{job="forge/piri"}[5m]))
/ sum by (node) (rate(piri_pdp_db_pool_acquires_total{job="forge/piri"}[5m]))

# Mean wait of the acquires that waited, in seconds.
sum by (node) (rate(piri_pdp_db_pool_acquire_wait_seconds_total{job="forge/piri"}[5m]))
/ sum by (node) (rate(piri_pdp_db_pool_acquires_waited_total{job="forge/piri"}[5m]))

# Pool saturated: a tenth of acquires waited for a connection over 15 minutes.
# Occasional waits during a burst are fine; a sustained share means blob/accept
# and the PDP tasks are queueing for the pool. Raise pool_max_conns.
sum by (node) (rate(piri_pdp_db_pool_acquires_waited_total{job="forge/piri"}[15m]))
/ sum by (node) (rate(piri_pdp_db_pool_acquires_total{job="forge/piri"}[15m])) > 0.1
```

## Logs

Piri logs operational events. Adjust log levels dynamically:

```bash
# Increase verbosity for a subsystem
piri client admin log set pdp debug

# List all log subsystems
piri client admin log list
```

When troubleshooting, increase verbosity for the relevant subsystem, reproduce the issue, then review logs.

The HTTP server logs under the `fx/echo` subsystem: one entry per request, plus the messages of
the HTTP framework and of Go's HTTP server, such as TLS handshake failures. A request whose
handler panicked is logged at error level as `server error`, with the panic message and the stack
trace in the `error` field. The client receives a 500 response that says only
`Internal Server Error`.

The request log's `remote_ip` field and the HTTP spans' `client.address` attribute hold the
client's address. When the request arrives from a loopback, link-local or private address, such
as the nginx proxy in front of Piri, Piri reads the client address from `X-Forwarded-For`.
Otherwise it uses the address of the connection, so a client connecting directly cannot set its
own. A proxy on a public address is not trusted: its own address is recorded instead.

## Health Endpoint

Your node exposes a health endpoint:

```bash
curl https://your-node.example.com/health
```

Use this for load balancer health checks or uptime monitoring.

## Alerts to Configure

Recommended alerts:

| Condition | Severity | Action |
|-----------|----------|--------|
| Lotus sync behind by >100 epochs | Critical | Check Lotus node immediately |
| Chain head not advancing for 5 minutes (`piri_chain_head_timestamp_seconds`) | Critical | Check Lotus and Piri's connection to it |
| Chain RPC endpoint refused the key (`piri_chain_rpc_calls{outcome="unauthorized"}`) | Critical | Check the API key in the Lotus endpoint Piri is given |
| Chain RPC endpoint unreachable for a few minutes (`piri_chain_rpc_reachable`) | Warning | Check the endpoint's status and the node's network |
| Over 5% of chain RPC calls rate limited in three 5-minute windows in a row (`piri_chain_rpc_calls{outcome="rate_limited"}`) | Warning | Check the key's request limit and what else shares it |
| Chain RPC WebSocket dropped more than 5 times in an hour (`piri_chain_rpc_subscriptions_closed`) | Warning | Check the endpoint's status and whether every node is affected |
| Proving period not advanced (`piri_pdp_proofset_next_challenge_epoch`) | Critical | Check the chain head and that PDP tasks are running |
| Proof set unrecoverable (`piri_pdp_proofsets_unrecoverable`) | Warning | Check logs for why Curio gave up on the proof set |
| Proof set proving deferred (`piri_pdp_proofsets_deferred`) | Critical | Check logs for the failed message, and that the worker is the registry worker and holds FIL |
| Worker balance low (`piri_pdp_worker_balance_fil`) | Warning | Fund the worker address |
| Proof set not proven on chain for over a proving period (`piri_pdp_proofset_last_proven_epoch`) | Critical | Check logs for the `PDPv0_Prove` and `PDPv0_ProvPeriod` tasks, and the proof set with `piri client pdp proofset state` |
| Deletion drain queued for over a proving period (`piri_pdp_proofset_deletion_drain_queued_timestamp_seconds`) | Critical | Check logs for the `PDPv0_ProcDel` task and its `processPieceDeletions` transactions |
| Untracked add pieces for over 20 epochs (`piri_pdp_proofset_untracked_add_pieces_confirmed_epoch`) | Warning | Check logs for warnings about extracting pieces from the `addPieces` receipt |
| A piece has waited over 30 minutes for its proof cache layer to be checked or built (`piri_pdp_proof_cache_pending_oldest_seconds`) | Warning | Check logs for the `PDPv0_SaveCache` task and its blobstore reads, and for warnings about storing a parked piece's proof cache layer |
| Disk space <10% free | Warning | Expand storage or clean up |
| Disk space <5% free | Critical | Immediate action required |
| Failed jobs accumulating | Warning | Check logs for root cause |
| No `PDPv0_Prove` run finished in 1.5 proving periods (`piri_pdp_task_last_success_timestamp_seconds`) | Critical | Verify node is running and healthy |
| An aggregated blob has waited over 10 minutes to be added on chain (`piri_pdp_aggregated_blobs_oldest_seconds`) | Warning | Check logs for the `PDPAddRoots` task and the chain RPC; raise `batch_size`, then `max_tasks`, if roots are landing but too slowly |
| A tenth of PDP database acquires waited for a connection over 15 minutes (`piri_pdp_db_pool_acquires_waited`) | Warning | Raise `pool_max_conns` on the Postgres URL |

## Regular Checks

**Daily:**

- Verify Lotus is synced
- Check proof set state for faults
- Review failed job counts

**Weekly:**

- Review disk space trends
- Check for software updates (`piri status upgrade-check`)
- Verify wallet balance for gas

**Monthly:**

- Review overall job success rates
- Check egress payment status
- Consider settling storage payments if accumulated

## Troubleshooting

### Proofs Not Submitting

1. Check Lotus sync status
2. Verify wallet has FIL for gas
3. Check proof set state for errors
4. Review PDP task logs

### Replication Failing

1. Check the `replication` queue for stuck jobs
2. Verify network connectivity to source
3. Check disk space
4. Review the replicator logs

### High Job Failure Rate

1. Identify which queue is failing
2. Check logs for specific error messages
3. Verify external dependencies (Lotus, network, disk)
4. Check if issues are transient or persistent

### High Memory Usage

First check whether the memory belongs to Piri or to the page cache:

```bash
grep -E 'VmRSS|RssAnon|RssFile' /proc/$(pgrep -f 'piri serve')/status
```

`RssAnon` is memory Piri allocated. When it makes up most of `VmRSS`, a heap
profile shows which code holds it. Start Piri with
[`server.pprof_address`](../configuration/server.md#pprof_address) set, for
example `PIRI_SERVER_PPROF_ADDRESS=127.0.0.1:6060`, then capture the profile
on the same host while memory is high:

```bash
curl -s http://127.0.0.1:6060/debug/pprof/heap > heap.pb.gz
```

```bash
go tool pprof -top -sample_index=inuse_space heap.pb.gz
```

A second capture a few minutes later, compared with
`go tool pprof -diff_base heap-1.pb.gz heap-2.pb.gz`, shows what keeps
growing. Profiles contain stack traces and fragments of memory, so share them
only with people you would give access to the node.

For detailed troubleshooting, see the specific subsystem's documentation and logs.
