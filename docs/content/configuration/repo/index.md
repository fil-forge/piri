# repo

Storage directory configuration.

| Key | Default           | Env | Dynamic |
|-----|-------------------|-----|---------|
| `repo.data_dir` | `$HOME/.storacha/` | `PIRI_REPO_DATA_DIR` | No |
| `repo.temp_dir` | -                 | `PIRI_REPO_TEMP_DIR` | No |
| `repo.blob_dir` | `data_dir`        | `PIRI_REPO_BLOB_DIR` | No |
| `repo.s3.upload_part_concurrency` | `4` | `PIRI_REPO_S3_UPLOAD_PART_CONCURRENCY` | No |
| `repo.s3.upload_part_size` | `16777216` (16 MiB) | `PIRI_REPO_S3_UPLOAD_PART_SIZE` | No |

## Fields

### `data_dir`

Directory for persistent data (databases, blobs, claims).

### `temp_dir`

Directory for temporary files during processing.

### `blob_dir`

Directory for blob bytes and IPNI adverts when blobs are stored on the
filesystem. These are the data the S3 backend keeps in its bucket.
Piri keeps them in `blob_dir/pdp/datastore` and `blob_dir/ipni`, the same
layout as under `data_dir`. Everything else stays in `data_dir`. Use it to put
blobs on a large storage array and the rest of Piri's state on faster drives.
Ignored when S3 is configured.

To split an existing node, stop Piri, set `blob_dir` to the old `data_dir`,
and move everything except `pdp/datastore` and `ipni` to the new `data_dir`.

### `s3`

S3-compatible object storage for blob bytes and IPNI adverts, in place of
`blob_dir`. Set `endpoint` to the host of the storage API, with a port if it
is not 443, and exactly one of `bucket_prefix` and `path`:

- `bucket_prefix` names a bucket of Piri's own: `piri-` keeps blobs in the
  bucket `piri-pdp` and IPNI adverts under `ipni/` in that bucket. It cannot
  contain `/`.
- `path` uses a bucket shared with other data. It is the bucket name,
  optionally followed by a folder that ends with `/`: `fil-one/piri-0/` keeps
  blobs under `piri-0/pdp/` and IPNI adverts under `piri-0/ipni/` in the bucket
  `fil-one`. `fil-one` alone keeps them under `pdp/` and `ipni/`.

Piri refuses a config that sets both. It creates the bucket on its first start
when it does not exist. Give each Piri a bucket prefix or a folder of its own.
Piri uses HTTPS unless `insecure` is set, which is for development only.

### `s3.upload_part_concurrency`

How many parts of one upload Piri sends at once, from 1 to 10,000. `0`, or
leaving the key out, means the default of 4.

Each upload larger than one part holds `upload_part_concurrency` times
`upload_part_size` bytes of memory while it runs, 64 MiB at the defaults,
whatever its size. A higher value can finish one upload sooner. It also raises that
memory and the number of requests the object store handles at once, both
multiplied by the uploads in progress (`piri_pdp_piece_uploads_in_progress`,
see [Monitoring](../../operator-guide/monitoring.md#memory-use)). Piri logs
both settings at startup (`object store upload parts`).

### `s3.upload_part_size`

The size in bytes of the parts Piri uploads an object in, from 5 MiB
(`5242880`) to 5 GiB (`5368709120`). `0`, or leaving the key out, means the
default of 16 MiB. An object no larger than one part goes in a single request
and holds no part buffers. Piri retries a part the store refuses, but cannot
retry that single request, so a part size above your usual blob size makes more
uploads fail when the store is busy.

S3 allows 10,000 parts in an upload. The largest blob Piri can be set to
accept is just under 1 GiB, about 200 parts of the smallest size, so every
allowed value fits it.

## TOML

```toml
[repo]
data_dir = "/data/piri"
temp_dir = "/tmp/piri"
blob_dir = "/mnt/array/piri"
```

With blobs in S3:

```toml
[repo.s3]
endpoint = "objects.example.com"
path = "fil-one/piri-0/"
upload_part_concurrency = 4   # Parts of one upload sent at once
upload_part_size = 16777216   # 16 MiB

[repo.s3.credentials]
access_key_id = "YOUR_ACCESS_KEY_ID"
secret_access_key = "YOUR_SECRET_ACCESS_KEY"
```

