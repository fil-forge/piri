// Package rotation moves the worker of a single-wallet provider to a new key
// while the old wallet stays the payee.
//
// A single-wallet node registered wallet W as both its worker (the address
// that submits PDP messages) and its payee. Rotation keeps W as payee and
// makes a new key N the worker: W signs the registry's changeServiceProvider,
// then the node swaps its Curio eth_keys pdp key to N and rewrites its config.
// No payment rail moves, because the payee does not change.
//
// The registry switch is an instant cutover: once the transaction lands, W is
// rejected for proving, so the key swap follows immediately in the same run.
// Every step checks the state it finds, so a run that was interrupted at any
// point finishes from where it stopped without sending a second transaction.
package rotation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/lotus/chain/types"

	"github.com/fil-forge/piri/pkg/store/local/keystore"
)

// MinWorkerBalance is the FIL the new worker must hold before the payee hands
// it the worker role. From the moment the change lands, the new worker pays the
// gas for every proving message, and a worker that cannot pay misses proving
// deadlines. One FIL covers several days of proving at ordinary mainnet base
// fees; it is a floor, not a forecast.
var MinWorkerBalance = types.MustParseFIL("1").Int

// ChangeWorkerReason is the send reason recorded for the changeServiceProvider
// message in Curio's message_sends_eth.
const ChangeWorkerReason = "pdp-change-worker"

// Provider is the registry record of this node's provider.
type Provider struct {
	ID     *big.Int
	Worker common.Address
	Payee  common.Address
	Active bool
}

func (p Provider) registered() bool {
	return p.ID != nil && p.ID.Sign() != 0 && p.Active
}

// ChangeWorkerSend is a changeServiceProvider message from the payee that has
// not failed: it is queued, in flight, or landed.
type ChangeWorkerSend struct {
	Hash      common.Hash
	NewWorker common.Address
}

// Node is the chain and Curio state a rotation reads and changes.
type Node interface {
	// LocalKey returns the address of Curio's eth_keys pdp key.
	LocalKey(ctx context.Context) (common.Address, error)
	// Provider returns the registry record the local key maps to. The registry
	// keeps former workers mapped, so this works before and after the change.
	Provider(ctx context.Context) (Provider, error)
	// Balance returns addr's FIL balance in attoFIL.
	Balance(ctx context.Context, addr common.Address) (*big.Int, error)
	// QueuedSends counts messages from addr that are unsent or not yet
	// confirmed on chain, leaving out changeServiceProvider messages.
	QueuedSends(ctx context.Context, addr common.Address) (int, error)
	// ChangeWorkerSend returns the latest changeServiceProvider message from
	// addr that has not failed.
	ChangeWorkerSend(ctx context.Context, from common.Address) (ChangeWorkerSend, bool, error)
	// SendChangeWorker queues changeServiceProvider(providerId, newWorker) from
	// from and returns its transaction hash.
	SendChangeWorker(ctx context.Context, from, newWorker common.Address) (common.Hash, error)
	// WaitReceipt blocks until the transaction has a receipt and reports
	// whether it succeeded.
	WaitReceipt(ctx context.Context, hash common.Hash) (bool, error)
	// ReplaceWorkerKey stores key as the only eth_keys pdp key. It refuses a
	// key that is not the on-chain worker.
	ReplaceWorkerKey(ctx context.Context, keyMaterial string) (common.Address, error)
}

// Keystore is piri's wallet.
type Keystore interface {
	Import(ctx context.Context, ki *keystore.KeyInfo) (common.Address, error)
}

// Params names the two wallets and holds the new key.
type Params struct {
	// Payee is W, the wallet that is worker and payee today and stays payee.
	Payee common.Address
	// NewWorker is N, the address of NewKey.
	NewWorker common.Address
	// NewKey is N's private key.
	NewKey keystore.KeyInfo
}

// Rotator runs a rotation.
type Rotator struct {
	Node     Node
	Keystore Keystore
	// CheckConfig reports whether WriteConfig(owner, payee) would succeed,
	// without changing the config. Run calls it before it changes anything,
	// so a config it cannot rewrite stops the rotation before the cutover.
	CheckConfig func(owner, payee common.Address) error
	// WriteConfig sets pdp.owner_address to owner and pdp.payee_address to
	// payee in the node's config.
	WriteConfig func(owner, payee common.Address) error
	// Out receives one line per step.
	Out io.Writer
	// PollInterval is how often Run checks the registry for the new worker
	// after the change landed.
	PollInterval time.Duration
}

// Run makes p.NewWorker the worker of the provider whose payee is p.Payee. It
// sends at most one transaction across any number of runs.
func (r *Rotator) Run(ctx context.Context, p Params) error {
	w, n := p.Payee, p.NewWorker
	if w == n {
		return fmt.Errorf("the new key %s is the current wallet; generate a new key", n.Hex())
	}

	local, err := r.Node.LocalKey(ctx)
	if err != nil {
		return fmt.Errorf("reading the eth_keys pdp key: %w", err)
	}
	if local != w && local != n {
		return fmt.Errorf("eth_keys holds pdp key %s, which is neither the current wallet %s nor the new key %s", local.Hex(), w.Hex(), n.Hex())
	}

	prov, err := r.Node.Provider(ctx)
	if err != nil {
		return fmt.Errorf("reading the registry: %w", err)
	}
	if !prov.registered() {
		return fmt.Errorf("no active provider is registered for %s", local.Hex())
	}
	if prov.Payee != w {
		return fmt.Errorf("the registry pays provider %s to %s, not %s; rotation keeps the current wallet as payee, and only the registry owner can change the payee", prov.ID, prov.Payee.Hex(), w.Hex())
	}
	if prov.Worker != w && prov.Worker != n {
		return fmt.Errorf("the registry worker of provider %s is %s, which is neither %s nor %s", prov.ID, prov.Worker.Hex(), w.Hex(), n.Hex())
	}
	r.printf("Provider %s: worker %s, payee %s\n", prov.ID, prov.Worker.Hex(), prov.Payee.Hex())

	if err := r.CheckConfig(n, w); err != nil {
		return fmt.Errorf("the config cannot be rewritten, so the rotation has not started: %w", err)
	}

	if _, err := r.Keystore.Import(ctx, &p.NewKey); err != nil {
		return fmt.Errorf("importing the new key into the piri wallet: %w", err)
	}
	r.printf("Imported %s into the piri wallet\n", n.Hex())

	if prov.Worker == w {
		if local != w {
			return fmt.Errorf("eth_keys holds %s but the registry worker is still %s", local.Hex(), w.Hex())
		}
		if err := r.changeWorker(ctx, w, n); err != nil {
			return err
		}
	} else {
		r.printf("The registry already names %s as worker\n", n.Hex())
	}

	if local != n {
		stored, err := r.Node.ReplaceWorkerKey(ctx, common.Bytes2Hex(p.NewKey.PrivateKey))
		if err != nil {
			return fmt.Errorf("replacing the eth_keys pdp key: %w", err)
		}
		if stored != n {
			return fmt.Errorf("eth_keys stored %s, expected %s", stored.Hex(), n.Hex())
		}
	}
	r.printf("Curio now sends PDP messages from %s\n", n.Hex())

	if err := r.WriteConfig(n, w); err != nil {
		return fmt.Errorf("the rotation is complete on chain and in eth_keys, but the config was not updated; set pdp.owner_address = %q and pdp.payee_address = %q before starting the node: %w", n.Hex(), w.Hex(), err)
	}
	r.printf("Config: pdp.owner_address = %s, pdp.payee_address = %s\n", n.Hex(), w.Hex())
	return nil
}

// changeWorker gets changeServiceProvider(providerId, n) from w onto the chain,
// either by waiting on one already queued or by sending one, and waits until
// the registry names n as worker.
func (r *Rotator) changeWorker(ctx context.Context, w, n common.Address) error {
	send, found, err := r.Node.ChangeWorkerSend(ctx, w)
	if err != nil {
		return fmt.Errorf("checking for a queued worker change: %w", err)
	}
	hash := send.Hash
	switch {
	case found && send.NewWorker != n:
		return fmt.Errorf("a worker change to %s from %s is already queued or landed (transaction %s); wait for it to confirm or fail", send.NewWorker.Hex(), w.Hex(), send.Hash.Hex())
	case found:
		r.printf("Found the worker change from an earlier run: %s\n", hash.Hex())
	default:
		queued, err := r.Node.QueuedSends(ctx, w)
		if err != nil {
			return fmt.Errorf("checking messages queued from %s: %w", w.Hex(), err)
		}
		if queued > 0 {
			return fmt.Errorf("%d messages from %s are unsent or unconfirmed; once the worker changes they would revert, so wait for them to confirm and run again", queued, w.Hex())
		}
		balance, err := r.Node.Balance(ctx, n)
		if err != nil {
			return fmt.Errorf("reading the balance of %s: %w", n.Hex(), err)
		}
		if balance.Cmp(MinWorkerBalance) < 0 {
			return fmt.Errorf("the new key %s holds %s; fund it with at least %s for proving gas first", n.Hex(), types.FIL{Int: balance}, types.FIL{Int: MinWorkerBalance})
		}
		hash, err = r.Node.SendChangeWorker(ctx, w, n)
		if err != nil {
			return fmt.Errorf("sending changeServiceProvider: %w", err)
		}
		r.printf("Sent changeServiceProvider from %s: %s\n", w.Hex(), hash.Hex())
	}

	ok, err := r.Node.WaitReceipt(ctx, hash)
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", hash.Hex(), err)
	}
	if !ok {
		return fmt.Errorf("changeServiceProvider %s reverted; the worker is unchanged, run again to send a new one", hash.Hex())
	}
	r.printf("changeServiceProvider confirmed\n")
	return r.waitForWorker(ctx, n)
}

// waitForWorker returns once the registry names n as worker. The receipt has
// landed, so only a lagging RPC node can make this wait.
func (r *Rotator) waitForWorker(ctx context.Context, n common.Address) error {
	for {
		prov, err := r.Node.Provider(ctx)
		if err != nil {
			return fmt.Errorf("reading the registry: %w", err)
		}
		if prov.Worker == n {
			return nil
		}
		timer := time.NewTimer(r.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(fmt.Errorf("the registry does not name %s as worker yet", n.Hex()), ctx.Err())
		case <-timer.C:
		}
	}
}

func (r *Rotator) printf(format string, args ...any) {
	if r.Out != nil {
		fmt.Fprintf(r.Out, format, args...)
	}
}
