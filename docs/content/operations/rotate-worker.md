# Move the Worker to a New Key

A node set up with one wallet uses that wallet, W, for two roles in the provider registry: the worker, which submits PDP proofs and pays their gas, and the payee, which receives the node's payments. Rotating the worker moves proving to a new key, N, and keeps W as the payee. Payments keep going to W, and no payment rail changes. Afterwards W can leave the node and be kept offline.

The node cannot change its payee. Only the registry owner can call `changePayee`, so this procedure keeps the payee and moves the worker instead.

## Before you start

- **The registry must support worker changes.** The worker moves through the registry's `changeServiceProvider` call, signed by the payee. The mainnet registry has it (version 1.3.0). The provider registry in the current calibration preset is version 1.0.0 and does not, so calibration nodes cannot rotate their worker.
- **W must be the worker and the payee.** `piri client pdp provider status` shows both as `worker` and `payee`.
- **Fund N.** From the moment the change lands, N pays the gas for every proving message. The command requires N to hold at least 1 FIL.
- **Let W's messages settle.** The command refuses to start while messages from W are unsent or unconfirmed, because they would revert once N is the worker. Run it again a little later if it reports queued messages.
- **Generate N** the way you generated W, for example with `lotus wallet new delegated` and `lotus wallet export`, and save it to a file.

## Rotate

1. Stop `piri serve`.
2. Run the rotation with the node's config file and N's wallet file:

    ```bash
    piri wallet rotate-worker --config piri-config.toml worker.hex
    ```

    The command starts the node's message sender with no proving tasks, so nothing else sends from W during the change. It imports N into the piri wallet, sends `changeServiceProvider` from W, and waits for it to confirm. As soon as the registry names N as worker, W is rejected for proving, so the command switches the node's sending key to N straight away. It then sets `pdp.owner_address` to N and `pdp.payee_address` to W in the config file.

3. Start `piri serve` again. `piri client pdp provider status` now shows N as `address` and `worker`, and W as `payee`.

If the command stops partway, for example on a dropped connection or Ctrl-C, run it again with the same file. It reads what already happened on chain and on the node and finishes from there. It never sends a second `changeServiceProvider`.

Once the change has landed, `piri serve` refuses to start until the rotation has finished. At start the node checks that its sending key is the registry worker, so it never proves with a key the registry no longer accepts. If the command stopped before the change landed, W is still the worker and the node starts as before. If the node cannot read the registry at start, it logs a warning and starts.

## Deployments that run `piri init` on start

Some deployments regenerate the config with `piri init` before every start, as the systemd unit in [Best practices](best-practices.md) and Forge's own deployment do. Init writes the config from its flags, so it replaces what `rotate-worker` wrote. Before you start `piri serve` again:

- Replace the file passed to `--wallet-file` with N's wallet file, and replace the secret it is written from, such as the wallet key in AWS Secrets Manager.
- Add `--payee-address <W>` to the init flags. With the Forge terraform module, set `payee_address` to W.

If init still gets W's wallet file, it makes W the owner again, and `piri serve` refuses to start because the node's sending key is N. If init gets N without `--payee-address`, the config no longer records W as payee.

## Take W off the node

The rotation leaves W's key in the piri wallet. Back it up first. W controls the node's earnings, and it is the only wallet that can rotate the worker again or remove the provider from the registry. Then remove it:

```bash
piri wallet remove --config piri-config.toml --yes <W>
```

The command refuses to remove the key in `pdp.owner_address`.

## Data sets created before the rotation

Each data set records the worker it was created with. N proves and manages every data set, old and new. Ending the service on a data set created before the rotation (`terminateService`) is the exception: the contract accepts it only from W or the payer. Piri does not terminate data sets itself, so this matters only if you need to end one by hand.
