# rotate-worker

Move this node's worker to a new key and keep the current wallet as payee.

## Usage

```
piri wallet rotate-worker <new-wallet-file>
```

## Arguments

| Argument | Description |
|----------|-------------|
| `<new-wallet-file>` | Path to the new key, in the format [`import`](import.md) takes |

## Description

The current wallet, `pdp.owner_address`, must be both the worker and the payee of the node's provider in the registry. The command:

1. Imports the new key into the piri wallet.
2. Sends the registry's `changeServiceProvider` from the current wallet and waits until the registry names the new key as worker.
3. Makes the new key the one the node sends PDP messages from.
4. Sets `pdp.owner_address` to the new key and `pdp.payee_address` to the current wallet in the config file.

It refuses to run when the config file cannot be rewritten, when the registry payee is another wallet, when messages from the current wallet are unsent or unconfirmed, when the new key holds less than 1 FIL, when the registry is older than version 1.3.0, or when the current wallet cannot pay the change's gas. While it runs, the node sends no proving messages. Stop `piri serve` first. If the command is interrupted, run it again with the same file: it finishes from the state it finds and never sends a second change.

See [Move the Worker to a New Key](../../operations/rotate-worker.md) for the whole procedure.

## Example

```bash
piri wallet rotate-worker --config piri-config.toml worker.hex
```
