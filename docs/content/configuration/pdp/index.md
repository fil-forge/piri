# pdp

PDP (Provable Data Possession) service configuration.

| Key | Default | Env | Dynamic |
|-----|---------|-----|---------|
| `pdp.owner_address` | - | `PIRI_PDP_OWNER_ADDRESS` | No |
| `pdp.payee_address` | `pdp.owner_address` | `PIRI_PDP_PAYEE_ADDRESS` | No |
| `pdp.lotus_endpoint` | - | `PIRI_PDP_LOTUS_ENDPOINT` | No |
| `pdp.lotus_auth_token` | - | `PIRI_PDP_LOTUS_AUTH_TOKEN` | No |
| `pdp.storage_terms_id` | - | `PIRI_PDP_STORAGE_TERMS_ID` | No |
| `pdp.contracts.payment_token` | network preset | `PIRI_PDP_CONTRACTS_PAYMENT_TOKEN` | No |

## Fields

### `owner_address`

Ethereum address that owns the proof set.

### `payee_address`

Ethereum address that receives the node's storage payments. Defaults to `owner_address`. The address needs its `0x` prefix, and a mixed-case address must carry a valid EIP-55 checksum. Piri never signs with this address, so its key does not need to be in the Piri wallet. Piri reads it only when the node first registers with the provider registry; on a registered node, changing it does nothing. `piri client pdp provider status` shows the payee the registry holds.

### `lotus_endpoint`

Filecoin Lotus node WebSocket endpoint.

### `lotus_auth_token`

Bearer token for a Lotus node or hosted RPC provider that requires
authentication. Store the raw token; Piri prepends `Bearer ` when it sends the
`Authorization` header. Leave it unset for endpoints that need no auth.

### `storage_terms_id`

The FWSS storage terms record that new proof sets are created under. A terms
record fixes the token a data set pays in, its decimals and its price, and a
data set keeps the terms it was created with. Write it as `0x` followed by
exactly 64 hex digits, leading zeros included; Piri refuses to start with any
other form. `0x` and 64 zeros selects record zero, the USDFC terms, through
the storage terms payload.

### `contracts.payment_token`

Address of the ERC-20 token this node is paid in. Piri settles only the Filecoin
Pay rails that pay this node in this token, and advertises it as the payment
token when the node registers with the provider registry. Set it to the token
of the storage terms in `storage_terms_id`. A `--network` preset supplies the
USDFC address of that network.

`pdp.contracts.usdfc_token` and `PIRI_PDP_CONTRACTS_USDFC_TOKEN` are deprecated
names of this key. Piri still reads them and logs a warning. It refuses to
start when `payment_token` and `usdfc_token` name different addresses.

Leave it unset to create proof sets the way Piri always has, which FWSS also
treats as record zero. Changing it does not affect a proof set that already
exists.

The signing service must support storage terms. Before it sends the create
transaction, Piri checks that the signature it got back covers the terms ID,
and fails with an error saying the signing service predates storage terms if
it does not. The record must also be registered and enabled on the FWSS
contract, or the transaction reverts.

`piri init` reads it from `--base-config` and writes it into the generated
config.

## TOML

```toml
[pdp]
owner_address = "0x1234..."
payee_address = "0x5678..."
lotus_endpoint = "wss://lotus.example.com/rpc/v1"
lotus_auth_token = "YOUR_TOKEN_HERE"
# Optional. Leave unset to create data sets without storage terms.
# storage_terms_id = "0x<64 hex digits>"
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
payment_token = "0x..."
```

</details>
