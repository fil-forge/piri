package rotation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/lotus/chain/types"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/mod/semver"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/pdp/roles"
	pdpwallet "github.com/filecoin-project/curio/pdp/wallet"
	"github.com/filecoin-project/curio/tasks/message"
)

// CurioNode is the Node of a piri process running Curio's PDP module. Chain
// reads, key handling and sends go through Curio's roles, wallet and message
// packages; the queries here read Curio's message tables.
type CurioNode struct {
	DB     *harmonydb.DB
	Eth    ethchain.EthClient
	Sender *message.SenderETH
	// PollInterval is how often the node checks a queued message for its
	// signature and receipt.
	PollInterval time.Duration
}

var _ Node = (*CurioNode)(nil)

func (c *CurioNode) LocalKey(ctx context.Context) (common.Address, error) {
	status, err := pdpwallet.PDPKeyStatus(ctx, c.DB)
	if err != nil {
		return common.Address{}, err
	}
	if !status.Configured {
		return common.Address{}, errors.New("eth_keys has no pdp key; start the node once with its current config first")
	}
	return common.HexToAddress(status.Address), nil
}

func (c *CurioNode) Provider(ctx context.Context) (Provider, error) {
	info, err := roles.ProviderByLocalKey(ctx, c.DB, c.Eth)
	if err != nil {
		return Provider{}, err
	}
	return Provider{
		ID:     info.ProviderId,
		Worker: info.Info.ServiceProvider,
		Payee:  info.Info.Payee,
		Active: info.Info.IsActive,
	}, nil
}

func (c *CurioNode) Balance(ctx context.Context, addr common.Address) (*big.Int, error) {
	return c.Eth.BalanceAt(ctx, addr, nil)
}

// QueuedSends counts messages from addr that Curio has not sent, plus those it
// sent with a nonce the chain has not yet passed.
func (c *CurioNode) QueuedSends(ctx context.Context, addr common.Address) (int, error) {
	var unsent int
	if err := c.DB.QueryRow(ctx, `
		SELECT count(*) FROM message_sends_eth
		WHERE from_address = $1 AND send_reason <> $2 AND send_success IS NULL`,
		addr.Hex(), ChangeWorkerReason).Scan(&unsent); err != nil {
		return 0, fmt.Errorf("counting unsent messages: %w", err)
	}
	nonce, err := c.Eth.NonceAt(ctx, addr, nil)
	if err != nil {
		return 0, fmt.Errorf("reading the confirmed nonce: %w", err)
	}
	var unconfirmed int
	if err := c.DB.QueryRow(ctx, `
		SELECT count(*) FROM message_sends_eth
		WHERE from_address = $1 AND send_reason <> $2 AND send_success AND nonce >= $3`,
		addr.Hex(), ChangeWorkerReason, int64(nonce)).Scan(&unconfirmed); err != nil {
		return 0, fmt.Errorf("counting unconfirmed messages: %w", err)
	}
	return unsent + unconfirmed, nil
}

// ChangeWorkerSend finds the latest changeServiceProvider message from from
// that has not failed to send. If Curio has not signed it yet, it waits for the
// signature. A message that landed and reverted counts as failed.
func (c *CurioNode) ChangeWorkerSend(ctx context.Context, from common.Address) (ChangeWorkerSend, bool, error) {
	for {
		var (
			unsigned   []byte
			signedHash *string
			success    *bool
		)
		err := c.DB.QueryRow(ctx, `
			SELECT unsigned_tx, signed_hash, send_success FROM message_sends_eth
			WHERE from_address = $1 AND send_reason = $2 AND send_success IS NOT FALSE
			ORDER BY send_task_id DESC LIMIT 1`,
			from.Hex(), ChangeWorkerReason).Scan(&unsigned, &signedHash, &success)
		if errors.Is(err, pgx.ErrNoRows) {
			return ChangeWorkerSend{}, false, nil
		}
		if err != nil {
			return ChangeWorkerSend{}, false, err
		}
		if success == nil || signedHash == nil {
			if err := c.pause(ctx); err != nil {
				return ChangeWorkerSend{}, false, err
			}
			continue
		}

		newWorker, err := changeWorkerTarget(unsigned)
		if err != nil {
			return ChangeWorkerSend{}, false, err
		}
		hash := common.HexToHash(*signedHash)
		reverted, err := c.reverted(ctx, hash)
		if err != nil {
			return ChangeWorkerSend{}, false, err
		}
		if reverted {
			return ChangeWorkerSend{}, false, nil
		}
		return ChangeWorkerSend{Hash: hash, NewWorker: newWorker}, true, nil
	}
}

// changeWorkerTarget reads the new worker from a serialized unsigned
// changeServiceProvider(uint256 providerId, address newWorker) transaction.
func changeWorkerTarget(unsigned []byte) (common.Address, error) {
	var tx ethtypes.Transaction
	if err := tx.UnmarshalBinary(unsigned); err != nil {
		return common.Address{}, fmt.Errorf("decoding queued worker change: %w", err)
	}
	selector, err := contract.PackChangeServiceProvider(big.NewInt(0), common.Address{})
	if err != nil {
		return common.Address{}, err
	}
	data := tx.Data()
	if len(data) != 4+64 || !bytes.Equal(data[:4], selector[:4]) {
		return common.Address{}, errors.New("queued worker change is not a changeServiceProvider call")
	}
	return common.BytesToAddress(data[4+32:]), nil
}

func (c *CurioNode) reverted(ctx context.Context, hash common.Hash) (bool, error) {
	var (
		status  *string
		success *bool
	)
	err := c.DB.QueryRow(ctx, `SELECT tx_status, tx_success FROM message_waits_eth WHERE signed_tx_hash = $1`,
		strings.ToLower(hash.Hex())).Scan(&status, &success)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return finished(status, success) && !(success != nil && *success), nil
}

// SendChangeWorker packs the call with Curio's roles.BuildChangeWorker and
// queues it on Curio's sender, signed by from.
func (c *CurioNode) SendChangeWorker(ctx context.Context, from, newWorker common.Address) (common.Hash, error) {
	call, err := roles.BuildChangeWorker(ctx, c.DB, c.Eth, newWorker)
	if err != nil {
		return common.Hash{}, err
	}
	if call.AlreadyOnChain {
		return common.Hash{}, fmt.Errorf("the registry already names %s as worker", newWorker.Hex())
	}
	if call.Payee != from {
		return common.Hash{}, fmt.Errorf("the registry payee is %s, not %s", call.Payee.Hex(), from.Hex())
	}
	if err := c.checkRegistryVersion(ctx, call.To); err != nil {
		return common.Hash{}, err
	}
	if err := c.checkGas(ctx, from, call.To, call.Data); err != nil {
		return common.Hash{}, err
	}
	tx := ethtypes.NewTransaction(0, call.To, big.NewInt(0), 0, nil, call.Data)
	hash, err := c.Sender.Send(ctx, from, tx, ChangeWorkerReason)
	if err != nil {
		return common.Hash{}, fmt.Errorf("queuing changeServiceProvider from %s: %w", from.Hex(), err)
	}
	if err := c.watch(ctx, hash); err != nil {
		return common.Hash{}, err
	}
	return hash, nil
}

// changeWorkerVersion is the first ServiceProviderRegistry version with
// changeServiceProvider.
const changeWorkerVersion = "1.3.0"

// checkRegistryVersion refuses a registry whose VERSION is older than
// changeWorkerVersion. A registry whose VERSION cannot be read is let through,
// and the send reports what the chain says.
func (c *CurioNode) checkRegistryVersion(ctx context.Context, registryAddr common.Address) error {
	registry, err := contract.NewServiceProviderRegistry(registryAddr, c.Eth)
	if err != nil {
		return err
	}
	version, err := registry.VERSION(&bind.CallOpts{Context: ctx})
	if err != nil {
		return nil
	}
	if !supportsChangeWorker(version) {
		return fmt.Errorf("the provider registry at %s is version %s and has no changeServiceProvider, which arrived in %s; this network cannot rotate the worker", registryAddr.Hex(), version, changeWorkerVersion)
	}
	return nil
}

// supportsChangeWorker reports whether a registry VERSION string is at least
// changeWorkerVersion. A version that does not parse counts as supported.
func supportsChangeWorker(version string) bool {
	v := "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
	if !semver.IsValid(v) {
		return true
	}
	return semver.Compare(v, "v"+changeWorkerVersion) >= 0
}

// checkGas estimates the change's gas and refuses when from cannot pay it at
// twice the current base fee plus the suggested tip, the fee cap Curio's
// sender sets. A failed estimate means the registry would revert the call.
func (c *CurioNode) checkGas(ctx context.Context, from, to common.Address, data []byte) error {
	gas, err := c.Eth.EstimateGas(ctx, ethereum.CallMsg{From: from, To: &to, Data: data})
	if err != nil {
		return fmt.Errorf("estimating gas for changeServiceProvider from %s: %w", from.Hex(), err)
	}
	header, err := c.Eth.HeaderByNumber(ctx, nil)
	if err != nil {
		return fmt.Errorf("reading the chain head: %w", err)
	}
	if header.BaseFee == nil {
		return errors.New("the chain head has no base fee")
	}
	tip, err := c.Eth.SuggestGasTipCap(ctx)
	if err != nil {
		return fmt.Errorf("estimating the gas premium: %w", err)
	}
	feeCap := new(big.Int).Add(new(big.Int).Mul(header.BaseFee, big.NewInt(2)), tip)
	cost := new(big.Int).Mul(feeCap, new(big.Int).SetUint64(gas))
	balance, err := c.Eth.BalanceAt(ctx, from, nil)
	if err != nil {
		return fmt.Errorf("reading the balance of %s: %w", from.Hex(), err)
	}
	if balance.Cmp(cost) < 0 {
		return fmt.Errorf("%s holds %s and changeServiceProvider needs up to %s for gas; fund it first", from.Hex(), types.FIL{Int: balance}, types.FIL{Int: cost})
	}
	return nil
}

// watch asks Curio's message watcher to record the receipt of hash.
func (c *CurioNode) watch(ctx context.Context, hash common.Hash) error {
	if _, err := c.DB.Exec(ctx, `
		INSERT INTO message_waits_eth (signed_tx_hash, tx_status) VALUES ($1, 'pending')
		ON CONFLICT (signed_tx_hash) DO NOTHING`, strings.ToLower(hash.Hex())); err != nil {
		return fmt.Errorf("watching %s: %w", hash.Hex(), err)
	}
	return nil
}

// WaitReceipt waits until Curio's message watcher records the receipt of hash.
func (c *CurioNode) WaitReceipt(ctx context.Context, hash common.Hash) (bool, error) {
	if err := c.watch(ctx, hash); err != nil {
		return false, err
	}
	for {
		var (
			status  *string
			success *bool
		)
		if err := c.DB.QueryRow(ctx, `SELECT tx_status, tx_success FROM message_waits_eth WHERE signed_tx_hash = $1`,
			strings.ToLower(hash.Hex())).Scan(&status, &success); err != nil {
			return false, err
		}
		if finished(status, success) {
			return success != nil && *success, nil
		}
		if err := c.pause(ctx); err != nil {
			return false, err
		}
	}
}

// finished reports whether a message_waits_eth row has its outcome.
func finished(status *string, success *bool) bool {
	if status == nil {
		return false
	}
	return *status == "failed" || (*status == "confirmed" && success != nil)
}

// ReplaceWorkerKey stores the key with Curio's roles.ReplaceWorkerKey, which
// refuses a key that is not the on-chain worker.
func (c *CurioNode) ReplaceWorkerKey(ctx context.Context, keyMaterial string) (common.Address, error) {
	addr, err := roles.ReplaceWorkerKey(ctx, c.DB, c.Eth, keyMaterial)
	if err != nil {
		return common.Address{}, err
	}
	return common.HexToAddress(addr), nil
}

func (c *CurioNode) pause(ctx context.Context) error {
	timer := time.NewTimer(c.PollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
