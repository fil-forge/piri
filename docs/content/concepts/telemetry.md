# Telemetry

Piri uses [OpenTelemetry](https://opentelemetry.io/) to emit metrics and traces for observability. You can configure custom collectors to send this data to your own monitoring infrastructure.

## Metrics

Piri emits metrics via OTLP (OpenTelemetry Protocol) that can be consumed by any compatible collector.

### Host Metrics

System-level metrics for monitoring node health:

| Metric                                   | Type  | Unit  | Description                         |
|------------------------------------------|-------|-------|-------------------------------------|
| <nobr>`system_cpu_utilization`</nobr>    | Gauge | 0-1   | System-wide CPU utilization         |
| <nobr>`system_memory_used_bytes`</nobr>  | Gauge | bytes | System memory in use                |
| <nobr>`system_memory_total_bytes`</nobr> | Gauge | bytes | Total system memory                 |
| <nobr>`piri_datadir_used_bytes`</nobr>   | Gauge | bytes | Disk space used by data directory   |
| <nobr>`piri_datadir_free_bytes`</nobr>   | Gauge | bytes | Free disk space for data directory  |
| <nobr>`piri_datadir_total_bytes`</nobr>  | Gauge | bytes | Total disk space for data directory |

### Go Runtime Metrics

The Go runtime's own view of the process, from OpenTelemetry's
[runtime instrumentation](https://pkg.go.dev/go.opentelemetry.io/contrib/instrumentation/runtime).
They show where Piri's CPU and memory go: how much CPU garbage collection takes,
how often it runs and how much time it stops the process for, the heap, and the
goroutine count. The CPU time is the runtime's estimate, split by what the
runtime spent it on; compare its rate with the container's CPU use from
cAdvisor.

Piri turns on two of the instrumentation's opt-in metrics, `go.cpu.time` and
`go.memory.gc.cycles`, by adding them to the experimental `OTEL_GO_X_RUNTIME_METRICS_OPTIN` environment variable at start,
keeping anything an operator listed there. The second column is the name after
a Prometheus-facing collector converts it (see [Grafana](#grafana) below).

| Metric | Prometheus name | Type | Description |
|--------|-----------------|------|-------------|
| <nobr>`go.cpu.time`</nobr> | `go_cpu_time_seconds_total` | Counter | CPU time the runtime estimates it spent, by `go.cpu.state` and `go.cpu.detailed_state` |
| <nobr>`go.memory.gc.cycles`</nobr> | `go_memory_gc_cycles_total` | Counter | Completed GC cycles |
| <nobr>`go.memory.used`</nobr> | `go_memory_used_bytes` | Gauge | Memory the runtime holds, by `go.memory.type` and `go.memory.detailed_type` |
| <nobr>`go.memory.gc.goal`</nobr> | `go_memory_gc_goal_bytes` | Gauge | Heap size at which the next GC cycle ends |
| <nobr>`go.memory.allocated`</nobr> | `go_memory_allocated_bytes_total` | Counter | Bytes allocated on the heap |
| <nobr>`go.memory.allocations`</nobr> | `go_memory_allocations_total` | Counter | Heap allocations |
| <nobr>`go.memory.limit`</nobr> | `go_memory_limit_bytes` | Gauge | `GOMEMLIMIT`, when set |
| <nobr>`go.goroutine.count`</nobr> | `go_goroutine_count` | Gauge | Live goroutines |
| <nobr>`go.processor.limit`</nobr> | `go_processor_limit` | Gauge | `GOMAXPROCS`, which follows the container's CPU quota |
| <nobr>`go.config.gogc`</nobr> | `go_config_gogc_percent` | Gauge | `GOGC` |
| <nobr>`go.schedule.duration`</nobr> | `go_schedule_duration_seconds` | Histogram | Time a runnable goroutine waited for a CPU; it grows when the process has more work than CPUs |

**Labels:**

| Label | Description |
|-------|-------------|
| `go.cpu.state` | `gc`, `scavenge`, `user` (Go code, Piri's own work) or `idle` (CPU within `GOMAXPROCS` that nothing used) |
| `go.cpu.detailed_state` | The runtime's finer class: `gc/mark/assist` (GC work charged to the goroutines that allocate, such as request handlers), `gc/mark/dedicated`, `gc/mark/idle`, `gc/pause`, `scavenge/assist`, `scavenge/background`, `user`, `idle` |
| `go.memory.type` | `stack` or `other` |
| `go.memory.detailed_type` | The runtime's memory class: `heap/objects` is the heap's live and not yet swept objects; `heap/free`, `heap/unused`, `heap/stacks`, `os-stacks`, `metadata/*`, `profiling/buckets` and `other` make up the rest |

`go.schedule.duration` carries the Go runtime's own buckets, about 160, so it
adds about 165 series per Piri. The time GC stops the process is the
`gc/pause` detailed state of `go.cpu.time`. The distribution of individual pauses,
`go.memory.gc.pause.duration`, is another opt-in of the same size; an operator
who needs it can list it in `OTEL_GO_X_RUNTIME_METRICS_OPTIN`.

### Job Queue Metrics

Track task execution in internal job queues:

| Metric                      | Type          | Description                      |
|-----------------------------|---------------|----------------------------------|
| <nobr>`active_jobs`</nobr>  | UpDownCounter | Currently running jobs           |
| <nobr>`queued_jobs`</nobr>  | UpDownCounter | Jobs waiting in queue            |
| <nobr>`failed_jobs`</nobr>  | Counter       | Permanently failed jobs          |
| <nobr>`job_duration`</nobr> | Histogram     | Job execution duration (seconds) |

**Labels:**

| Label | Description |
|-------|-------------|
| `queue` | Name of the job queue: `replication` or `egress-tracker` |
| `job_name` | Type of job being executed |
| `status` | Job outcome (`success` or `failure`) |
| `attempt` | Retry attempt number (1-based) |
| `failure_reason` | Reason for permanent failure (only on `failed_jobs`) |

The job's type is `job_name` and not `job` because a collector turns each
attribute into a Prometheus label, and `job` there is the reserved target label
it derives from the service name. An attribute of that name silently replaces
it.

`replication` and `egress-tracker` are the only two queues. PDP runs on a
separate scheduler inside Piri, reported by the PDP metrics below.

### PDP Metrics

The chain head the PDP pipeline last saw, the proving schedule of the node's
proof sets, the epoch each was last proven, and when the proving tasks last
ran. Only `piri_pdp_proofset_last_proven_epoch` is read from the chain, so it
is the one that confirms a proof landed; the rest come from Curio's database.
See
[Monitoring > PDP Proving Health](../operator-guide/monitoring.md#pdp-proving-health)
for example alerts.

| Metric                                                       | Type  | Unit  | Description                                                  |
|--------------------------------------------------------------|-------|-------|--------------------------------------------------------------|
| <nobr>`piri_chain_head_epoch`</nobr>                         | Gauge | epoch | Epoch of the last tipset the chain scheduler applied         |
| <nobr>`piri_chain_head_timestamp_seconds`</nobr>             | Gauge | s     | Unix timestamp of that tipset                                |
| <nobr>`piri_pdp_proofset_next_challenge_epoch`</nobr>        | Gauge | epoch | Challenge epoch Curio scheduled for the current proving period (written when the scheduling transaction is sent; mid-window for the first period) |
| <nobr>`piri_pdp_proofset_challenge_window_epochs`</nobr>     | Gauge | epoch | Length of the proof set's challenge window                   |
| <nobr>`piri_pdp_proofset_proving_period_epochs`</nobr>       | Gauge | epoch | Length of the proof set's proving period                     |
| <nobr>`piri_pdp_proofsets_unrecoverable`</nobr>              | Gauge | count | Number of proof sets Curio has stopped proving after an unrecoverable failure |
| <nobr>`piri_pdp_proofsets_deferred`</nobr>                   | Gauge | count | Number of proof sets whose proving Curio has deferred, for about a day, after a failed `nextProvingPeriod` or init message |
| <nobr>`piri_pdp_worker_balance_fil`</nobr>                   | Gauge | FIL   | Balance of the worker, the key that pays the gas of every PDP message |
| <nobr>`piri_pdp_proofset_last_proven_epoch`</nobr> | Gauge | epoch | Epoch PDPVerifier last accepted a proof for the proof set, read from the chain on each collection |
| <nobr>`piri_pdp_proofset_deletion_drain_queued_timestamp_seconds`</nobr> | Gauge | s | Unix time the proof set was queued to drain its scheduled piece removals; absent when none is queued. PDPVerifier 3.5.0 rejects `nextProvingPeriod` until the drain finishes |
| <nobr>`piri_pdp_proofset_untracked_add_pieces_confirmed_epoch`</nobr> | Gauge | epoch | Epoch the proof set's oldest successful `addPieces` transaction whose pieces Curio has not recorded was confirmed at; absent when there is none. A set waiting on it never starts proving |
| <nobr>`piri_pdp_proof_cache_pending_oldest_seconds`</nobr> | Gauge | s | How long ago the oldest parked piece above 32 MiB padded whose proof cache layer, which Curio needs to prove it, the `PDPv0_SaveCache` task has not yet checked, or built if missing, was parked; 0 when none waits |
| <nobr>`piri_pdp_pending_piece_removals`</nobr> | Gauge | {blob} | Released blobs whose removal has not finished; their bytes stay stored until it does |
| <nobr>`piri_pdp_pending_piece_removals_oldest_seconds`</nobr> | Gauge | s | How long ago the oldest blob still waiting for its removal was released; 0 when none waits |
| <nobr>`piri_pdp_task_last_success_timestamp_seconds`</nobr>  | Gauge | s     | Unix time a PDP task last finished a run on the node without a retryable error; for `PDPv0_Prove` this is not "last proof landed" |

**Labels:**

| Label | Description |
|-------|-------------|
| `proof_set` | Proof set ID (the `piri_pdp_proofset_*` metrics; unrecoverable proof sets are only counted in `piri_pdp_proofsets_unrecoverable`) |
| `task_name` | `PDPv0_Prove`, `PDPv0_ProvPeriod`, `PDPv0_InitPP` or `PDPv0_ProcDel` (`piri_pdp_task_last_success_timestamp_seconds`) |
| `address` | The worker's address (`piri_pdp_worker_balance_fil`) |

### Chain RPC Metrics

Piri reaches the chain through two clients on its Lotus endpoint: the Lotus API
(including the `ChainNotify` subscription the chain scheduler reads) and the
eth API. Every call through either is counted by its outcome, and a probe makes
one cheap read through each every 30 seconds (`eth_blockNumber` and
`Filecoin.ChainHead`), so a node with no chain work to do still reports an
endpoint that went away. The probe's calls are counted too. A WebSocket
endpoint checks the key only when a connection opens, so every 5 minutes Piri
also opens and closes a fresh connection with the clients' credentials,
counted as `client="endpoint"`, `method="Handshake"`: a key the endpoint has
stopped accepting shows there while the open connections still work. See
[Monitoring > Chain RPC Health](../operator-guide/monitoring.md#chain-rpc-health)
for example alerts.

| Metric                                                       | Type    | Unit  | Description                                                  |
|--------------------------------------------------------------|---------|-------|--------------------------------------------------------------|
| <nobr>`piri_chain_rpc_calls`</nobr>                          | Counter | count | Calls to the chain RPC endpoint, by `client`, `method` and `outcome` |
| <nobr>`piri_chain_rpc_subscriptions_closed`</nobr>           | Counter | count | Subscriptions that closed while Piri was still reading them, by `client` and `method`; for `ChainNotify`, each is a dropped WebSocket |
| <nobr>`piri_chain_rpc_reachable`</nobr>                      | Gauge   |       | 1 when the last probe call through the `client` succeeded, 0 when it failed |

**Labels:**

| Label | Description |
|-------|-------------|
| `client` | `lotus` or `eth`, or `endpoint` for the handshake probe (`piri_chain_rpc_calls` only) |
| `method` | The Go method called, such as `ChainHead`, `ChainNotify`, `BlockNumber` or `SendTransaction`, or `Handshake` for the handshake probe |
| `outcome` | `ok`; `unauthorized` (HTTP 401 or 403: the endpoint refused the key); `rate_limited` (HTTP 429, JSON-RPC error -32005, or an error that names a rate limit); `unavailable` (no answer, a failed or dropped connection, or HTTP 5xx); `timeout`; `canceled` (the caller gave up, which says nothing about the endpoint); `not_found` (the endpoint has no such block, transaction or receipt; mostly receipt polls for transactions not yet mined, so the count rises with the number of pending transactions); `error` (the endpoint answered with an error about the call itself, such as a reverted call) |

A refused reconnect of the Lotus WebSocket shows as `unavailable`, not by its
HTTP status: the Lotus client does not report it. The eth client dials again on
each call and does, and the handshake probe always does.

### PDP Database Pool Metrics

Every PDP task and every `blob/accept` shares one Postgres connection pool,
sized by the `pool_max_conns` parameter on the Postgres URL (see
[Database configuration](../configuration/repo/database.md)). These report
pgx's own counters for that pool, read in memory at each collection. See
[Monitoring > PDP Database Pool](../operator-guide/monitoring.md#pdp-database-pool)
for how to read them.

| Metric                                                       | Type    | Unit  | Description                                                  |
|--------------------------------------------------------------|---------|-------|--------------------------------------------------------------|
| <nobr>`piri_pdp_db_pool_connections`</nobr>                  | Gauge   | count | Open connections, by `state`: held by a caller (`acquired`) or waiting unused (`idle`) |
| <nobr>`piri_pdp_db_pool_max_connections`</nobr>              | Gauge   | count | Configured maximum size of the pool                          |
| <nobr>`piri_pdp_db_pool_acquires`</nobr>                     | Counter | count | Connections handed out by the pool                           |
| <nobr>`piri_pdp_db_pool_acquire_seconds`</nobr>              | Counter | s     | Time callers spent obtaining a connection, waiting or not    |
| <nobr>`piri_pdp_db_pool_acquires_waited`</nobr>              | Counter | count | Acquires that waited for a connection to be released or opened because none was free |
| <nobr>`piri_pdp_db_pool_acquire_wait_seconds`</nobr>         | Counter | s     | Time those acquires spent waiting                            |
| <nobr>`piri_pdp_db_pool_acquires_cancelled`</nobr>           | Counter | count | Acquires abandoned because the caller's context ended before a connection was free |

**Labels:**

| Label | Description |
|-------|-------------|
| `state` | `acquired` or `idle` (`piri_pdp_db_pool_connections`) |

### Aggregation Pipeline Metrics

The entry and exit of the aggregation pipeline. An accepted blob waits out
[`pdp.aggregation.commp.delay`](../configuration/pdp/aggregation/commp.md#delay)
before a CommP task claims it; the removal sweep cancels the blob's pipeline
row if the blob is released before it is aggregated. Once a blob is folded
into an aggregate it waits for a `PDPAddRoots` task to add the aggregate's root
on chain, which deletes the blob's pipeline row. See
[Monitoring > Aggregation Pipeline Health](../operator-guide/monitoring.md#aggregation-pipeline-health)
for an example alert.

| Metric                                                    | Type      | Unit  | Description                                                  |
|-----------------------------------------------------------|-----------|-------|--------------------------------------------------------------|
| <nobr>`piri_pdp_settle_max_tasks`</nobr>                  | Gauge     | count | How many settle tasks the node runs at once ([`max_tasks`](../configuration/pdp/aggregation/settle.md#max_tasks)) |
| <nobr>`piri_pdp_settle_running_tasks`</nobr>              | Gauge     | count | Settle tasks running now; at `piri_pdp_settle_max_tasks` every slot is busy |
| <nobr>`piri_pdp_commp_held_blobs`</nobr>                  | Gauge     | count | Accepted blobs waiting out the CommP delay                   |
| <nobr>`piri_pdp_commp_due_blobs`</nobr>                   | Gauge     | count | Accepted blobs past the delay that no CommP task has claimed yet |
| <nobr>`piri_pdp_commp_due_blobs_oldest_seconds`</nobr>    | Gauge     | s     | How long the oldest unclaimed blob has been past the delay   |
| <nobr>`piri_pdp_commp_claimed_blobs`</nobr>               | Gauge     | count | Blobs whose CommP task is running or waiting for a slot      |
| <nobr>`piri_pdp_commp_claimed_blobs_oldest_seconds`</nobr> | Gauge    | s     | How long the oldest of those has been past the delay         |
| <nobr>`piri_pdp_commp_max_tasks`</nobr>                   | Gauge     | count | How many CommP tasks the node runs at once ([`max_tasks`](../configuration/pdp/aggregation/commp.md#max_tasks)) |
| <nobr>`piri_pdp_commp_running_tasks`</nobr>               | Gauge     | count | CommP tasks running now; at `piri_pdp_commp_max_tasks` every slot is busy |
| <nobr>`piri_pdp_commp_task_duration_seconds`</nobr>       | Histogram | s     | How long a CommP task run took, by `outcome`; buckets at 10ms, 50ms, 100ms, 250ms, 500ms, 1s, 2.5s, 5s, 10s, 30s, 1m and 5m |
| <nobr>`piri_pdp_commp_hashed_bytes`</nobr>                | Counter   | bytes | Bytes given to the CommP hasher, by `source`. A blob whose CommP is already known, or whose digest is its CommP, adds nothing |
| <nobr>`piri_pdp_pipeline_cancelled`</nobr>                | Counter   | count | Pipeline rows the removal sweep cancelled before aggregation |
| <nobr>`piri_pdp_pipeline_cancelled_age_seconds`</nobr>    | Histogram | s     | Age of a cancelled row since the blob's acceptance; buckets at 1m, 5m, 15m, 30m, 1h, 2h, 6h, 1d and 7d |
| <nobr>`piri_pdp_pending_removal_retained_bytes`</nobr>    | Gauge     | bytes | Padded bytes of blobs pending removal still stored and proven because their aggregate root holds a live sub-piece, as of the last removal sweep; each sub-piece counted once. It holds its last value between sweeps; across processes sharing one database, aggregate with `max`, not `sum` |
| <nobr>`piri_pdp_root_deletions_scheduled`</nobr>          | Counter   | count | On-chain deletions scheduled for aggregate roots whose every sub-piece was released; a failed deletion is scheduled, and counted, again |
| <nobr>`piri_pdp_aggregated_blobs`</nobr>                  | Gauge     | count | Blobs folded into an aggregate whose root has not been added on chain |
| <nobr>`piri_pdp_aggregated_blobs_oldest_seconds`</nobr>   | Gauge     | s     | How long ago the oldest of those blobs was folded into its aggregate; 0 when there are none |

**Labels:**

| Label | Description |
|-------|-------------|
| `stage` | `before_commp` when the blob's CommP was never computed (the delay saved it), `after_commp` when it was computed but not yet aggregated, which with [`inline`](../configuration/pdp/aggregation/commp.md#inline) on is nearly every blob (`piri_pdp_pipeline_cancelled*`) |
| `source` | `store` for bytes read back from the blob store, by CommP tasks and `pdp/info`; `upload` for bytes hashed while they were uploaded, those of uploads that then failed included (`piri_pdp_commp_hashed_bytes`) |
| `outcome` | `ok` when the task read and hashed the blob, recorded its CommP and handed the row on, `reused` when it did so with a CommP already known (from the upload, an earlier run or a piece CID) and hashed nothing, `skipped` when there was nothing to compute (the row was cancelled, or an earlier attempt recorded the CommP), `error` when the run failed and will be retried (`piri_pdp_commp_task_duration_seconds`) |

### IPNI Publishing Metrics

The advertisement queue's backlog. Publishing is asynchronous, so the
`blob/accept` receipt can no longer report a failure to advertise; a backlog
that keeps growing, or an age that does, is how a publisher that is down or
failing shows up.

| Metric                                             | Type  | Unit | Description                                  |
|----------------------------------------------------|-------|------|----------------------------------------------|
| <nobr>`ipni_pending_adverts`</nobr>                | Gauge |      | Advertisements queued and not yet published  |
| <nobr>`ipni_pending_adverts_oldest_seconds`</nobr> | Gauge | s    | Age of the oldest advertisement still queued |

### Piece Upload Metrics

Uploads of piece data (`PUT /pdp/piece/upload/:uploadUUID`) in progress, from
the moment the route takes the request until the bytes are hashed and written
to the blob store. With the S3 blob store, each upload in progress holds the
client's part buffers, up to 64 MiB at the default
[upload parts](../configuration/repo/index.md#s3upload_part_concurrency) (4 of
16 MiB), so the count times
64 MiB accounts for most of a busy node's heap. With
[`inline`](../configuration/pdp/aggregation/commp.md#inline) CommP on, hashing
can add about 25 MB to each. The count is the upload rate
times how long each upload takes: a count that grows while the rate stays flat
means uploads are slowing down. The HTTP server metrics below have no count of
requests in progress.

| Metric | Type | Unit | Description |
|--------|------|------|-------------|
| <nobr>`piri_pdp_piece_uploads_in_progress`</nobr> | UpDownCounter | count | Piece uploads the node is receiving and storing now |

### HTTP Server Metrics

Standard OpenTelemetry HTTP instrumentation:

| Metric                                        | Type      | Description        |
|-----------------------------------------------|-----------|--------------------|
| <nobr>`http.server.request.duration`</nobr>   | Histogram | Request latency    |
| <nobr>`http.server.request.body.size`</nobr>  | Histogram | Request body size  |
| <nobr>`http.server.response.body.size`</nobr> | Histogram | Response body size |

The [echo-otel](https://github.com/labstack/echo-otel) middleware records these under the
instrumentation scope `github.com/labstack/echo-otel/v5`, following the OpenTelemetry HTTP
semantic conventions.

**Labels:**

| Label | Description |
|-------|-------------|
| `http.request.method` | Request method, or `_OTHER` for a method outside the standard set |
| `http.route` | Matched route pattern, such as `/pdp/proof-sets/:proofSetID` |
| `http.response.status_code` | Status code sent to the client |
| `error.type` | Set on a 5xx response: the status code, or the Go type of the error the handler returned, or `panic`. Absent on 1xx–4xx |
| `url.scheme` | `http` or `https` |
| `network.protocol.name`, `network.protocol.version` | Usually `http` and `1.1` |

### Server Info

Build and runtime information:

| Metric                          | Type | Description     |
|---------------------------------|------|-----------------|
| <nobr>`piri_server_info`</nobr> | Info | Server metadata |

**Labels:**

| Label | Description |
|-------|-------------|
| `version` | Piri software version |
| `commit` | Git commit hash of the build |
| `built_by` | Build system identifier |
| `build_date` | When the binary was compiled |
| `start_time_unix` | Server start time (Unix timestamp) |
| `server_type` | Server mode; `serve full` is the only server, so always `full` |
| `did` | Server's Decentralized Identifier |
| `owner_address` | Ethereum address of node owner |
| `public_url` | Server's publicly accessible URL |
| `proof_set` | PDP proof set ID |

## Traces

Distributed tracing provides end-to-end visibility into operations:

| Span                           | Description                                     |
|--------------------------------|-------------------------------------------------|
| <nobr>`access.grant`</nobr>    | Issuing a delegation in response to `access/grant` |
| <nobr>`blob.allocate`</nobr>   | Allocating space for a blob                     |
| <nobr>`blob.accept`</nobr>     | Accepting an uploaded blob                      |
| <nobr>`blob.reject`</nobr>     | Rejecting an allocation                         |
| <nobr>`blob.release`</nobr>    | Releasing a previously accepted blob            |
| <nobr>`AddRoots`</nobr>        | Adding roots to a PDP proof set                 |
| <nobr>`ipni.publish_batch`</nobr> | Building and committing a batch of IPNI advertisements |
| <nobr>`ipni.put_adverts`</nobr> | Writing a batch's adverts to the blob store, as `objectstore.put` spans with `objectstore.name=ipni` |
| <nobr>`ipni.announce`</nobr> | Announcing a new head to the configured indexers once its batch commits, with one `PUT` client span per indexer. A failed announce gets an error status; indexers still find the head when they next poll |

HTTP requests are also traced by the echo-otel middleware, which names its spans after the
method and matched route (for example `GET /pdp/proof-sets/:proofSetID`), so those appear
alongside the operation spans above. A request that ends in a 5xx response or a panic gets an
error span status and the `error.type` attribute. Health checks (`/healthz`, `/livez` and
`/readyz`) are left out of both these traces and the HTTP server metrics: container
healthchecks poll them every few seconds.

Piri traces every request. A request that arrives with a W3C Trace Context `traceparent` header
joins the caller's trace and follows its sampling decision; one that arrives without one starts a
new trace, sampled. This is the OpenTelemetry SDK's default sampler, `parentbased_always_on`. To
sample less, set the standard `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` environment
variables, for example `OTEL_TRACES_SAMPLER=parentbased_traceidratio` and
`OTEL_TRACES_SAMPLER_ARG=0.1` to start a trace for one request in ten.

## Integration

### Prometheus

Use an [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) with a Prometheus exporter:

```yaml
# otel-collector-config.yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: "0.0.0.0:4318"

exporters:
  prometheus:
    endpoint: "0.0.0.0:9090"

service:
  pipelines:
    metrics:
      receivers: [otlp]
      exporters: [prometheus]
```

Configure Piri to send metrics to your collector:

```toml
[[telemetry.metrics]]
endpoint = "localhost:4318"
insecure = true
publish_interval = "30s"
```

### Jaeger

For distributed tracing, configure a Jaeger backend with OTLP support:

```toml
[[telemetry.traces]]
endpoint = "jaeger:4318"
insecure = true
```

### Grafana

Connect your Prometheus datasource and create dashboards using the metrics above. Key metrics to monitor:

- **System health**: `system_cpu_utilization`, `system_memory_used_bytes`, `piri_datadir_free_bytes`
- **CPU use**: `go.cpu.time` by `go.cpu.state`, `piri_pdp_commp_running_tasks` against `piri_pdp_commp_max_tasks`
- **Job queue health**: `active_jobs`, `failed_jobs`, `job_duration`
- **API performance**: `http.server.request.duration` (p95, p99)

A collector converting to Prometheus renames these: dots become underscores, a
counter gains `_total`, a unit the name does not already carry is appended, and
a unit-less gauge gains `_ratio`. So the four above are queried as
`system_cpu_utilization_ratio`, `failed_jobs_total`, `job_duration_seconds` and
`http_server_request_duration_seconds`.

Piri reports itself as `service.name` `piri` in `service.namespace` `forge`, the
namespace Forge's services share. A Prometheus-facing collector joins the two
into `job`, as `forge/piri`, and maps the node DID Piri reports as
`service.instance.id` to `instance`. Piri's other resource attributes, such as
its version and deployment environment, are on one `target_info` series per
Piri, joined on `job` and `instance`, rather than on every series; a version
label on every series would start a new series for each metric at every
upgrade. To read the version alongside a metric:

```promql
failed_jobs_total * on (job, instance) group_left (service_version) target_info
```

The standard `OTEL_RESOURCE_ATTRIBUTES` environment variable overrides any of these attributes. An
operator running several Piris on one host can name each one, for example
`OTEL_RESOURCE_ATTRIBUTES=service.instance.id=staging/eu-central-3/piri-1`, so `instance` reads as
that name instead of the DID.

## Configuration

See [Configuration > telemetry](../configuration/telemetry.md) for collector setup options.
