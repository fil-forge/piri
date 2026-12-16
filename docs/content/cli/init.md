# init

Initialize your Piri node and register it with the Forge network.

This is a **one-time setup command** that prepares your node to participate in the network. It performs several critical operations:

1. **Validates your configuration** - Checks that all required files and endpoints are accessible
2. **Imports your wallet** - Adds your Filecoin delegated address to Piri's wallet for on-chain transactions
3. **Creates a proof set** - Registers a proof set on the PDP smart contract (this can take up to 5 minutes as it waits for on-chain confirmation)
4. **Registers with the network** - Signs up your node with the Forge delegator service and receives authorization proofs
5. **Generates a configuration file** - Outputs a complete TOML config file that [`piri serve`](serve/index.md) uses to run your node

After initialization completes, you use the generated config file with `piri serve` to start your node. You typically only run `piri init` once per node setup.

This command is **idempotent** - running it multiple times with the same parameters and the same database is safe and will reuse existing resources (like your proof set) rather than creating duplicates. See [Proof set](#proof-set) for how init finds the proof set.

## Prerequisites

Before running this command, you need:

- A synced [Lotus node](../setup/prerequisites.md#lotus-node-setup) with ETH RPC enabled
- A [funded delegated wallet](../setup/prerequisites.md#funded-delegated-wallet) exported to hex format
- An [Ed25519 identity key](../setup/key-generation.md) in PEM format (generated with `piri identity generate`)
- A domain with [TLS configured](../setup/tls-termination.md) pointing to your server
- Directories created for data and temp storage

See the [Setup Guide](../setup/piri-server.md) for the complete walkthrough.

## Usage

```
piri init [flags]
```

## Flags

All flags are required:

| Flag | Description |
|------|-------------|
| `--network <network>` | Network to join (`forge-prod` for mainnet, `warm-staging` for calibration) |
| `--data-dir <path>` | Directory for permanent Piri data (blobs, database) |
| `--temp-dir <path>` | Directory for temporary data during processing |
| `--key-file <path>` | Path to PEM file containing your Ed25519 identity key |
| `--wallet-file <path>` | Path to hex file containing your delegated Filecoin wallet private key |
| `--lotus-endpoint <url>` | WebSocket URL of your Lotus node (e.g., `wss://lotus.example.com/rpc/v1`) |
| `--operator-email <email>` | Contact email for the Forge team to reach you |
| `--public-url <url>` | Public HTTPS URL where your node will be accessible. The node's DID is derived from it, so it must have no path |
| `--db-postgres-url <url>` | PostgreSQL connection string (e.g., `postgres://piri:secret@localhost:5432/piri?sslmode=disable`) |

`--payee-address <address>` is optional. It sets the Ethereum address that receives the node's storage payments, which defaults to the wallet's address. A `pdp.payee_address` in `--base-config` sets it too, and the flag takes precedence. The address needs its `0x` prefix, and a mixed-case address must carry a valid EIP-55 checksum. It applies only when init first registers the node; on a registered node it changes nothing on chain, and init warns if the registry holds a different payee. Init writes it into the generated config as [`pdp.payee_address`](../configuration/pdp/index.md#payee_address).

`--require-existing-proof-set` is optional. It makes init fail instead of creating a proof set; see [Proof set](#proof-set).

`--blob-dir <path>` is optional. It keeps blob bytes and IPNI adverts in a directory other than `--data-dir`, and `init` writes it into the generated config as [`repo.blob_dir`](../configuration/repo/index.md#blob_dir).

## Proof set

A node has one proof set, and creating it costs a 0.1 FIL fee. Init reads the node's PostgreSQL database to decide whether to create one:

- If the database holds one proof set, init uses it.
- If an earlier run sent the creation transaction and stopped before it was confirmed, init waits for that transaction instead of sending another, and uses the proof set it creates. While it waits, it prints the transaction hash and how long it has been waiting. If the transaction failed, init exits with an error naming it, and running init again creates a new proof set.
- If the database holds more than one proof set, or more than one unconfirmed creation, init exits with an error, since it cannot tell which belongs to the node.
- Otherwise, init creates a proof set and pays the fee.

Init run against an empty or wrong database therefore creates a second proof set, and the node starts on it.

### `--require-existing-proof-set`

With `--require-existing-proof-set`, init never creates a proof set. It checks before sending any transaction, including the provider registration, and exits non-zero unless the database holds exactly one confirmed proof set. A creation that is still waiting for confirmation does not count. The error names the PostgreSQL host and database init read (never the password) and the transaction hash of any unconfirmed creation.

Pass the flag on every run that should find an existing node, such as a restart, or a standby taking over a promoted database after a failover. Run init without it only to provision a new node.

## Authenticated Lotus endpoints

A Lotus node or hosted RPC provider that requires a bearer token reads it from
the environment:

```bash
export PIRI_PDP_LOTUS_AUTH_TOKEN=YOUR_TOKEN_HERE
```

There is no CLI flag for the token, which keeps it out of shell history and `ps`
output. `piri init` uses the token for its own on-chain calls and writes it into
the generated config as `pdp.lotus_auth_token`, so `piri serve` picks it up with
no further setup. See [Output](#output) for where the config goes.

## Example

```bash
piri init \
  --network=forge-prod \
  --data-dir=/var/lib/piri/data \
  --temp-dir=/var/lib/piri/temp \
  --key-file=/etc/piri/service.pem \
  --wallet-file=/etc/piri/wallet.hex \
  --lotus-endpoint=wss://lotus.example.com/rpc/v1 \
  --operator-email=admin@example.com \
  --public-url=https://piri.example.com \
  --db-postgres-url="postgres://piri:secret@localhost:5432/piri?sslmode=disable" > config.toml
```

```
Initializing your Piri node on the Forge Network...

[1/5] Validating configuration...
Configuration validated

[2/5] Creating Piri node...
Node created with DID: did:web:piri.example.com

[3/5] Setting up proof set...
Creating new proof set...
Waiting for proof set creation to be confirmed on-chain...
Proof set created with ID: 123

[4/5] Registering with delegator service...
Successfully registered with delegator service
Received delegator proof

[5/5] Generating configuration file...

Initialization complete!
```

## Output

`piri init` writes the config to `piri-config.toml` in the current directory, readable only by the
user that ran it. It replaces any existing file only once the new config is complete, and exits
non-zero if it can't write it. If `piri-config.toml` is a symlink, init replaces the file it points to.

The config holds secrets, such as the Lotus auth token and any database or S3 credentials, so init
doesn't print it to a terminal. When stdout is redirected or piped, init writes the config there too:
use `> config.toml` to save it to a file of your choosing, with restricted permissions. If that write
fails, init exits non-zero, though `piri-config.toml` is already saved. Place the config in
`~/.config/piri/config.toml` for automatic loading by `piri serve`.

## What's Next

After initialization, start your node:

```bash
piri serve --config=config.toml
```

See [`piri serve`](serve/index.md) for details on running the server.
