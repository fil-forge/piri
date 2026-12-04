# remove

Remove an address from the wallet.

## Usage

```
piri wallet remove --yes <address>
```

## Arguments

| Argument | Description |
|----------|-------------|
| `<address>` | The `0x` address whose key to delete |

## Flags

| Flag | Description |
|------|-------------|
| `--yes` | Confirm that the key is backed up. Without it the command only prints the warning. |

## Description

Deletes the key from the piri wallet. The command refuses to remove `pdp.owner_address`, the key the node proves with. Stop `piri serve` first.

After [`rotate-worker`](rotate-worker.md), use it to take the previous wallet off the node. Back that key up first: it stays the payee, controls the node's earnings, and is the only wallet that can rotate the worker again or remove the provider.

## Example

```bash
piri wallet remove --config piri-config.toml --yes 0x1234...
```
