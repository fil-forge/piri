# pdp

PDP (Provable Data Possession) service configuration.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.owner_address` | - | `PIRI_PDP_OWNER_ADDRESS` | No |
| `pdp.payee_address` | `pdp.owner_address` | `PIRI_PDP_PAYEE_ADDRESS` | No |
| `pdp.lotus_endpoint` | - | `PIRI_PDP_LOTUS_ENDPOINT` | No |
| `pdp.lotus_auth_token` | - | `PIRI_PDP_LOTUS_AUTH_TOKEN` | No |

## Fields

### `owner_address`

Ethereum address the node submits PDP messages from: the provider's worker in the registry. Its key must be in the Piri wallet. [`piri wallet rotate-worker`](../../cli/wallet/rotate-worker.md) changes it.

### `payee_address`

Ethereum address that receives the node's storage payments. Defaults to `owner_address`. The address needs its `0x` prefix, and a mixed-case address must carry a valid EIP-55 checksum. Piri never signs with this address, so its key does not need to be in the Piri wallet. Piri reads it only when the node first registers with the provider registry; on a registered node, changing it does nothing. `piri client pdp provider status` shows the payee the registry holds. After `piri wallet rotate-worker`, it holds the previous wallet, which stays the payee.

### `lotus_endpoint`

Filecoin Lotus node WebSocket endpoint.

### `lotus_auth_token`

Bearer token for a Lotus node or hosted RPC provider that requires
authentication. Store the raw token; Piri prepends `Bearer ` when it sends the
`Authorization` header. Leave it unset for endpoints that need no auth.

## TOML

```toml
[pdp]
owner_address = "0x1234..."
payee_address = "0x5678..."
lotus_endpoint = "wss://lotus.example.com/rpc/v1"
lotus_auth_token = "YOUR_TOKEN_HERE"
```

### [piece](piece.md)

Maximum piece size. Bounds how large a blob this node accepts, and how much memory a proof costs.

### [gas](gas.md)

Gas fee limit configuration. Set per-message-type maximums to defer on-chain messages during congestion.

### [aggregation](aggregation/index.md)

Aggregation system configuration.

<details markdown="1">
<summary>Preset-Managed Fields</summary>

These fields are automatically configured by the `network` preset. You almost never should set them manually. See [Networks](../../concepts/networks.md) for details.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.chain_id` | - | `PIRI_PDP_CHAIN_ID` | No |
| `pdp.payer_address` | - | `PIRI_PDP_PAYER_ADDRESS` | No |

### `chain_id`

Filecoin chain ID. `314` for mainnet, `314159` for calibration.

### `payer_address`

Ethereum address that pays storage providers.

## pdp.signing_service

Configure transaction signing. Use either remote signing service OR local private key (not both).

**Remote signing (recommended for production):**

```toml
[pdp.signing_service]
did = "did:web:signer.forge.storacha.network"
url = "https://signer.forge.storacha.network"
```

**Local signing (development only):**

```toml
[pdp.signing_service]
private_key = "0x..."  # Hex-encoded ECDSA private key
```

## pdp.contracts

Smart contract addresses.

```toml
[pdp.contracts]
verifier = "0x..."
provider_registry = "0x..."
service = "0x..."
service_view = "0x..."
```

</details>
