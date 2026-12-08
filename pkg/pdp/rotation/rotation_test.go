package rotation

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/store/local/keystore"
	"github.com/fil-forge/piri/pkg/wallet"
)

// fakeNode models the registry, Curio's eth_keys pdp key and Curio's sender.
// A sent change lands when its receipt is awaited.
type fakeNode struct {
	local    common.Address
	provider Provider
	balance  *big.Int
	queued   int
	pending  *ChangeWorkerSend
	sent     []common.Address
}

var _ Node = (*fakeNode)(nil)

func (f *fakeNode) LocalKey(context.Context) (common.Address, error) { return f.local, nil }
func (f *fakeNode) Provider(context.Context) (Provider, error)       { return f.provider, nil }
func (f *fakeNode) Balance(context.Context, common.Address) (*big.Int, error) {
	return f.balance, nil
}
func (f *fakeNode) QueuedSends(context.Context, common.Address) (int, error) { return f.queued, nil }

func (f *fakeNode) ChangeWorkerSend(context.Context, common.Address) (ChangeWorkerSend, bool, error) {
	if f.pending == nil {
		return ChangeWorkerSend{}, false, nil
	}
	return *f.pending, true, nil
}

func (f *fakeNode) SendChangeWorker(_ context.Context, _, newWorker common.Address) (common.Hash, error) {
	f.sent = append(f.sent, newWorker)
	f.pending = &ChangeWorkerSend{Hash: common.HexToHash("0xc0ffee"), NewWorker: newWorker}
	return f.pending.Hash, nil
}

func (f *fakeNode) WaitReceipt(_ context.Context, hash common.Hash) (bool, error) {
	if f.pending == nil || f.pending.Hash != hash {
		return false, errors.New("unknown transaction")
	}
	f.provider.Worker = f.pending.NewWorker
	return true, nil
}

func (f *fakeNode) ReplaceWorkerKey(_ context.Context, keyMaterial string) (common.Address, error) {
	sk, err := crypto.HexToECDSA(keyMaterial)
	if err != nil {
		return common.Address{}, err
	}
	addr := crypto.PubkeyToAddress(sk.PublicKey)
	if addr != f.provider.Worker {
		return common.Address{}, errors.New("not the on-chain worker")
	}
	f.local = addr
	return addr, nil
}

type rotationFixture struct {
	node    *fakeNode
	wallet  *wallet.LocalWallet
	params  Params
	config  []common.Address
	rotator *Rotator
	w, n    common.Address
}

func newRotationFixture(t *testing.T) *rotationFixture {
	t.Helper()
	w := common.HexToAddress("0x1111111111111111111111111111111111111111")
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	n := crypto.PubkeyToAddress(sk.PublicKey)
	wlt, err := wallet.NewWallet(keystore.NewMemKeyStore())
	require.NoError(t, err)

	f := &rotationFixture{
		node: &fakeNode{
			local:    w,
			provider: Provider{ID: big.NewInt(18), Worker: w, Payee: w, Active: true},
			balance:  new(big.Int).Set(MinWorkerBalance),
		},
		wallet: wlt,
		params: Params{Payee: w, NewWorker: n, NewKey: keystore.KeyInfo{PrivateKey: crypto.FromECDSA(sk)}},
		w:      w,
		n:      n,
	}
	f.rotator = &Rotator{
		Node:        f.node,
		Keystore:    wlt,
		CheckConfig: func(common.Address, common.Address) error { return nil },
		WriteConfig: func(owner, payee common.Address) error {
			f.config = []common.Address{owner, payee}
			return nil
		},
	}
	return f
}

func (f *rotationFixture) requireRotated(t *testing.T) {
	t.Helper()
	require.Equal(t, f.n, f.node.provider.Worker)
	require.Equal(t, f.w, f.node.provider.Payee)
	require.Equal(t, f.n, f.node.local)
	has, err := f.wallet.Has(t.Context(), f.n)
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, []common.Address{f.n, f.w}, f.config)
}

func TestRotate(t *testing.T) {
	f := newRotationFixture(t)

	require.NoError(t, f.rotator.Run(t.Context(), f.params))

	f.requireRotated(t)
	require.Equal(t, []common.Address{f.n}, f.node.sent)
}

func TestRotateResumes(t *testing.T) {
	t.Run("after the change landed and before the key swap", func(t *testing.T) {
		f := newRotationFixture(t)
		f.node.provider.Worker = f.n
		// The payee's own messages now revert and wait in the queue; they no
		// longer block anything.
		f.node.queued = 3

		require.NoError(t, f.rotator.Run(t.Context(), f.params))

		f.requireRotated(t)
		require.Empty(t, f.node.sent)
	})

	t.Run("while the change is in flight", func(t *testing.T) {
		f := newRotationFixture(t)
		f.node.pending = &ChangeWorkerSend{Hash: common.HexToHash("0xbeef"), NewWorker: f.n}
		f.node.queued = 1

		require.NoError(t, f.rotator.Run(t.Context(), f.params))

		f.requireRotated(t)
		require.Empty(t, f.node.sent)
	})

	t.Run("after it finished", func(t *testing.T) {
		f := newRotationFixture(t)
		require.NoError(t, f.rotator.Run(t.Context(), f.params))

		require.NoError(t, f.rotator.Run(t.Context(), f.params))

		f.requireRotated(t)
		require.Len(t, f.node.sent, 1)
	})
}

func TestRotateRefuses(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(f *rotationFixture)
		wantErr string
	}{
		{
			name: "payee is another wallet",
			setup: func(f *rotationFixture) {
				f.node.provider.Payee = common.HexToAddress("0x3333333333333333333333333333333333333333")
			},
			wantErr: "only the registry owner can change the payee",
		},
		{
			name:    "messages from the payee are pending",
			setup:   func(f *rotationFixture) { f.node.queued = 2 },
			wantErr: "2 messages from " + "0x1111111111111111111111111111111111111111" + " are unsent or unconfirmed",
		},
		{
			name:    "new key has no gas",
			setup:   func(f *rotationFixture) { f.node.balance = big.NewInt(1) },
			wantErr: "fund it with at least 1 FIL",
		},
		{
			name: "config cannot be rewritten",
			setup: func(f *rotationFixture) {
				f.rotator.CheckConfig = func(common.Address, common.Address) error { return errors.New("read-only file system") }
			},
			wantErr: "the config cannot be rewritten, so the rotation has not started: read-only file system",
		},
		{
			name:    "new key is the current wallet",
			setup:   func(f *rotationFixture) { f.params.NewWorker = f.w },
			wantErr: "is the current wallet",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newRotationFixture(t)
			tc.setup(f)

			require.ErrorContains(t, f.rotator.Run(t.Context(), f.params), tc.wantErr)

			require.Empty(t, f.node.sent)
			require.Equal(t, f.w, f.node.local)
			require.Nil(t, f.config)
		})
	}
}
