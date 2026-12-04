package rotation

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"

	"github.com/fil-forge/piri/pkg/internal/testutil"
)

// nonceClient reports a fixed confirmed nonce; CurioNode's message queries
// read nothing else from the chain.
type nonceClient struct {
	ethchain.EthClient
	nonce uint64
}

func (c nonceClient) NonceAt(context.Context, common.Address, *big.Int) (uint64, error) {
	return c.nonce, nil
}

// sendRow is a message_sends_eth row. A nil signedHash is a message Curio
// has not signed yet; success is send_success.
type sendRow struct {
	taskID     int
	from       common.Address
	reason     string
	unsigned   []byte
	nonce      *int64
	signedHash *common.Hash
	success    *bool
}

func insertSend(t *testing.T, db *harmonydb.DB, r sendRow) {
	t.Helper()
	var hash *string
	if r.signedHash != nil {
		h := r.signedHash.Hex()
		hash = &h
	}
	_, err := db.Exec(t.Context(), `
		INSERT INTO message_sends_eth (from_address, to_address, send_reason, send_task_id, unsigned_tx, unsigned_hash, nonce, signed_hash, send_success)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		r.from.Hex(), common.Address{}.Hex(), r.reason, r.taskID, r.unsigned, "0x", r.nonce, hash, r.success)
	require.NoError(t, err)
}

func insertReceipt(t *testing.T, db *harmonydb.DB, hash common.Hash, status string, success *bool) {
	t.Helper()
	_, err := db.Exec(t.Context(), `INSERT INTO message_waits_eth (signed_tx_hash, tx_status, tx_success) VALUES ($1, $2, $3)`,
		hash.Hex(), status, success)
	require.NoError(t, err)
}

// unsignedChange serializes changeServiceProvider(7, newWorker) the way
// Curio's SenderETH stores an unsigned transaction.
func unsignedChange(t *testing.T, newWorker common.Address) []byte {
	t.Helper()
	data, err := contract.PackChangeServiceProvider(big.NewInt(7), newWorker)
	require.NoError(t, err)
	to := common.HexToAddress("0x9999999999999999999999999999999999999999")
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(314),
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
		Gas:       100_000,
		To:        &to,
		Value:     big.NewInt(0),
		Data:      data,
	})
	out, err := tx.MarshalBinary()
	require.NoError(t, err)
	return out
}

func ptr[T any](v T) *T { return &v }

func TestCurioNodeChangeWorkerSend(t *testing.T) {
	db := testutil.NewHarmonyDB(t)
	node := &CurioNode{DB: db}
	w := common.HexToAddress("0x1111111111111111111111111111111111111111")
	n := common.HexToAddress("0x2222222222222222222222222222222222222222")
	other := common.HexToAddress("0x3333333333333333333333333333333333333333")
	change := unsignedChange(t, n)

	// A change that failed to send is not a change.
	insertSend(t, db, sendRow{taskID: 1, from: w, reason: ChangeWorkerReason, unsigned: change, success: ptr(false)})
	// A change from another wallet is not this one's.
	insertSend(t, db, sendRow{taskID: 2, from: other, reason: ChangeWorkerReason, unsigned: change, nonce: ptr(int64(0)), signedHash: ptr(common.HexToHash("0x02")), success: ptr(true)})
	_, found, err := node.ChangeWorkerSend(t.Context(), w)
	require.NoError(t, err)
	require.False(t, found)

	// A change that landed and reverted is not a change either.
	reverted := common.HexToHash("0x03")
	insertSend(t, db, sendRow{taskID: 3, from: w, reason: ChangeWorkerReason, unsigned: change, nonce: ptr(int64(0)), signedHash: &reverted, success: ptr(true)})
	insertReceipt(t, db, reverted, "confirmed", ptr(false))
	_, found, err = node.ChangeWorkerSend(t.Context(), w)
	require.NoError(t, err)
	require.False(t, found)

	// A sent change whose receipt is pending is found, with its target.
	pending := common.HexToHash("0x04")
	insertSend(t, db, sendRow{taskID: 4, from: w, reason: ChangeWorkerReason, unsigned: change, nonce: ptr(int64(1)), signedHash: &pending, success: ptr(true)})
	insertReceipt(t, db, pending, "pending", nil)
	send, found, err := node.ChangeWorkerSend(t.Context(), w)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, ChangeWorkerSend{Hash: pending, NewWorker: n}, send)

	// A newer change Curio has not signed yet is waited for.
	insertSend(t, db, sendRow{taskID: 5, from: w, reason: ChangeWorkerReason, unsigned: change})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = node.ChangeWorkerSend(ctx, w)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCurioNodeQueuedSends(t *testing.T) {
	db := testutil.NewHarmonyDB(t)
	node := &CurioNode{DB: db, Eth: nonceClient{nonce: 5}}
	w := common.HexToAddress("0x1111111111111111111111111111111111111111")
	other := common.HexToAddress("0x3333333333333333333333333333333333333333")
	const reason = "pdp-prove"

	rows := []sendRow{
		// Counted: not sent yet.
		{taskID: 1, from: w, reason: reason, unsigned: []byte{1}},
		// Counted: sent at a nonce the chain has not passed.
		{taskID: 2, from: w, reason: reason, unsigned: []byte{1}, nonce: ptr(int64(5)), signedHash: ptr(common.HexToHash("0x02")), success: ptr(true)},
		// Not counted: confirmed, below the chain's nonce.
		{taskID: 3, from: w, reason: reason, unsigned: []byte{1}, nonce: ptr(int64(4)), signedHash: ptr(common.HexToHash("0x03")), success: ptr(true)},
		// Not counted: failed to send.
		{taskID: 4, from: w, reason: reason, unsigned: []byte{1}, success: ptr(false)},
		// Not counted: the worker change itself.
		{taskID: 5, from: w, reason: ChangeWorkerReason, unsigned: []byte{1}, nonce: ptr(int64(6)), signedHash: ptr(common.HexToHash("0x05")), success: ptr(true)},
		// Not counted: another wallet.
		{taskID: 6, from: other, reason: reason, unsigned: []byte{1}},
	}
	for _, r := range rows {
		insertSend(t, db, r)
	}

	queued, err := node.QueuedSends(t.Context(), w)
	require.NoError(t, err)
	require.Equal(t, 2, queued)
}

func TestSupportsChangeWorker(t *testing.T) {
	for version, want := range map[string]bool{
		"1.0.0":   false,
		"1.2.9":   false,
		"1.3.0":   true,
		"1.10.0":  true,
		"2.0.0":   true,
		"unknown": true,
	} {
		require.Equal(t, want, supportsChangeWorker(version), version)
	}
}
