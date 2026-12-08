# wallet

Manage wallet addresses.

## Usage

```
piri wallet [command]
```

## Subcommands

### [list](list.md)

List all wallet addresses.

### [import](import.md)

Import an address to the wallet.

### [rotate-worker](rotate-worker.md)

Move this node's worker to a new key and keep the current wallet as payee.

### [remove](remove.md)

Remove an address from the wallet.

You must import a wallet before you can start a Piri node. The wallet is used as the owner address for submitting PDP proofs to the blockchain.
