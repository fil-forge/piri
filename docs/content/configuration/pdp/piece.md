# Piece

Bounds the size of a single piece (blob) this node will accept, and how many uploads it receives at once.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.piece.max_padded_size` | `268435456` (256 MiB) | `PIRI_PDP_PIECE_MAX_PADDED_SIZE` | Yes |
| `pdp.piece.max_concurrent_uploads` | `64` | `PIRI_PDP_PIECE_MAX_CONCURRENT_UPLOADS` | No |

## Overview

This is the limit enforced when a blob is allocated and again when it is uploaded.
An allocation above it fails with a `BlobSizeLimitExceeded` receipt; an upload above it is cut off mid-stream with `413 Request Entity Too Large`.

The value is a **padded** size — the size of the FR32 merkle tree the piece occupies, not the number of bytes an uploader sends.
The raw limit is derived from it and is always smaller.

## Why padded, and why a power of two

A padded tree size is always a power of two, so raw sizes round *up* to the next one.
That makes a raw limit a trap: the difference between two adjacent raw values can double the size of the piece's tree.

| Raw bytes | Pads to |
|-----------|---------|
| `266338304` | 256 MiB |
| `266338305` | **512 MiB** |

Configuring the padded size makes that impossible to get wrong.
Non-powers-of-two are rejected rather than silently rounded, because a limit of 384 MiB would otherwise behave exactly as 256 MiB with no indication why.

To convert: `max_raw = max_padded / 128 * 127`.
So the 256 MiB default admits raw blobs up to `266338304` bytes.

| `max_padded_size` | Raw limit |
|-------------------|-----------|
| `268435456` (256 MiB) | `266338304` |
| `536870912` (512 MiB) | `532676608` |
| `1073741824` (1 GiB) | `1065353216` |

## The floor

The minimum accepted value is the default itself: **256 MiB** (`268435456`).
The limit is raise-only.
Network clients decide how to shard an upload against a network-wide constant, before they know which node will store it, so a node configured below the network default would reject blobs every other node accepts.
An operator may accept more than the default, never less.

## The ceiling

The maximum accepted value is **1 GiB** (`1073741824`), and it is not adjustable.
It is Curio's `MaxMemtreeSize`, the largest merkle tree Curio builds in memory.

How a proof uses memory depends on the padded size of the challenged sub-piece:

- **Up to 32 MiB:** the proof builds the sub-piece's full merkle tree in memory, peaking at roughly **3× the padded size**. Curio budgets 100 MiB for the prove task on this basis.
- **Above 32 MiB:** the proof uses the proof cache. After a piece is parked, the `PDPv0_SaveCache` task reads it once and stores one hash per 4 MiB of padded data. Each proof then reads only the challenged 4 MiB section, so its memory does not grow with the piece. Until a piece's layer is built, its proofs fail.

Building a layer streams the piece once, so raising this knob costs read time after a piece is parked, not proving memory.

## Relationship to aggregation

None.
[`min_aggregate_size`](aggregation/aggregator.md) is a separate knob measuring a different thing — see that page.

## Dynamic configuration

Changes take effect immediately, with no restart:

```console
$ piri client admin config set pdp.piece.max_padded_size 536870912 --persist
```

Values that are not a power of two, are below the 256 MiB default, or exceed 1 GiB are rejected.

An upload already in flight when the limit is lowered is re-checked against the new limit and refused.

Lowering the limit bounds **future ingest only**.
Pieces accepted under a higher limit remain stored and keep proving for as long as they are in a data set, from their proof cache layer like any piece above 32 MiB — raising the limit temporarily does not shed the obligation when it is lowered again.

## Concurrent uploads

`max_concurrent_uploads` is how many piece uploads (`PUT /pdp/piece/upload/{id}`) the node receives at once.
An upload past it is refused with `503 Service Unavailable` and a `Retry-After: 10` header, before any of its body is read, and the client should send it again after that many seconds.

Every upload holds memory until it ends, so this limit bounds what uploads cost the node.
With an S3 store, an upload of up to 16 MiB streams to the store and holds almost nothing; a larger one holds 16 MiB of part buffers (two 8 MiB parts in flight).
The Go heap grows up to about twice its live size between collections, so the default of 64 keeps uploads within about 2 GiB.
Size the node's memory limit with that in mind before raising the value, and lower it on a node with less memory.

`piri_pdp_piece_uploads_in_flight` and `piri_pdp_piece_uploads_rejected` ([telemetry](../../concepts/telemetry.md)) show how close the node runs to the limit.
A steady rate of rejections means clients send more uploads than the node accepts at once: their uploads take longer, but none is lost to the node running out of memory.

The value must be zero (the default) or positive. A change takes effect on restart.

## TOML

```toml
[pdp.piece]
max_padded_size = 268435456
max_concurrent_uploads = 64
```
