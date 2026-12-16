package service

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/curio/harmony/harmonydb"
)

// sendPieceDeletionsFunc sends one schedulePieceDeletions transaction for
// the given pieces of a data set and returns its hash.
type sendPieceDeletionsFunc func(ctx context.Context, dataSetID uint64, pieceIDs []uint64) (common.Hash, error)

// removalChain is what the removal sweep needs from the chain. The sweep
// takes it as a parameter so tests can run without contracts or a node.
type removalChain struct {
	send sendPieceDeletionsFunc
	// head returns the current chain epoch.
	head func(ctx context.Context) (int64, error)
}

// removalChain returns the sweep's view of the chain backed by the
// service's own clients.
func (p *PDPService) removalChain() removalChain {
	return removalChain{
		send: p.sendPieceDeletions,
		head: func(ctx context.Context) (int64, error) {
			ts, err := p.chainClient.ChainHead(ctx)
			if err != nil {
				return 0, err
			}
			return int64(ts.Height()), nil
		},
	}
}

func (p *PDPService) RemoveRoot(ctx context.Context, proofSetID uint64, rootID uint64) (res common.Hash, retErr error) {
	log.Infow("removing root", "proofSetID", proofSetID, "rootID", rootID)
	defer func() {
		if retErr != nil {
			log.Errorw("failed to remove root", "proofSetID", proofSetID, "rootID", rootID, "err", retErr)
		} else {
			log.Infow("removed root", "proofSetID", proofSetID, "rootID", rootID, "response", res)
		}
	}()
	// TODO should probably check if we even have the proof set before scheduling a removal

	return p.schedulePieceDeletions(ctx, p.sendPieceDeletions, proofSetID, []uint64{rootID})
}

// schedulePieceDeletions schedules the removal of pieces from a data set in
// one schedulePieceDeletions transaction. It mirrors Curio's
// handleDeleteDataSetPiece: in one database transaction it inserts the
// message_waits_eth row and stamps rm_message_hash on every
// pdp_data_set_pieces row of the pieces.
func (p *PDPService) schedulePieceDeletions(ctx context.Context, send sendPieceDeletionsFunc, dataSetID uint64, pieceIDs []uint64) (common.Hash, error) {
	if len(pieceIDs) == 0 {
		return common.Hash{}, fmt.Errorf("scheduling piece deletions from data set %d: no pieces given", dataSetID)
	}
	txHash, err := send(ctx, dataSetID, pieceIDs)
	if err != nil {
		return common.Hash{}, err
	}

	ids := make([]int64, len(pieceIDs))
	for i, id := range pieceIDs {
		ids[i] = int64(id)
	}
	txHashLower := strings.ToLower(txHash.Hex())
	comm, err := p.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		if _, err := tx.Exec(`
			INSERT INTO message_waits_eth (signed_tx_hash, tx_status)
			VALUES ($1, $2)
		`, txHashLower, "pending"); err != nil {
			return false, err
		}

		if _, err := tx.Exec(`
			UPDATE pdp_data_set_pieces
			SET rm_message_hash = $1
			WHERE data_set = $2 AND piece_id = ANY($3)
		`, txHashLower, int64(dataSetID), ids); err != nil {
			return false, err
		}

		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return common.Hash{}, fmt.Errorf("recording deletion of %d pieces from data set %d: %w", len(pieceIDs), dataSetID, err)
	}
	if !comm {
		return common.Hash{}, fmt.Errorf("recording deletion of %d pieces from data set %d: transaction not committed", len(pieceIDs), dataSetID)
	}

	return txHash, nil
}

// sendPieceDeletions signs and sends one schedulePieceDeletions transaction.
func (p *PDPService) sendPieceDeletions(ctx context.Context, dataSetID uint64, pieceIDs []uint64) (common.Hash, error) {
	data, err := p.schedulePieceDeletionsCall(ctx, dataSetID, pieceIDs)
	if err != nil {
		return common.Hash{}, err
	}

	ethTx := types.NewTransaction(
		0, // nonce will be set by SenderETH
		p.cfg.Contracts.Verifier,
		big.NewInt(0), // value
		0,             // gas limit (will be estimated)
		nil,           // gas price (will be set by SenderETH)
		data,
	)

	txHash, err := p.sender.Send(ctx, p.address, ethTx, "pdp-delete-root")
	if err != nil {
		return common.Hash{}, fmt.Errorf("send transaction: %w", err)
	}
	return txHash, nil
}

// schedulePieceDeletionsCall packs schedulePieceDeletions for the given
// pieces, with the payer's signature as extraData: FWSS reverts the call
// with ExtraDataRequired without it.
func (p *PDPService) schedulePieceDeletionsCall(ctx context.Context, dataSetID uint64, pieceIDs []uint64) ([]byte, error) {
	setID := new(big.Int).SetUint64(dataSetID)
	ids := make([]*big.Int, len(pieceIDs))
	for i, id := range pieceIDs {
		ids[i] = new(big.Int).SetUint64(id)
	}

	dataSet, err := p.serviceContract.GetDataSet(ctx, setID)
	if err != nil {
		return nil, fmt.Errorf("get data set %d: %w", dataSetID, err)
	}
	// The payer signs FWSS's clientDataSetId, not the PDPVerifier set ID.
	signature, err := p.signingService.SignSchedulePieceRemovals(ctx,
		p.id,
		dataSet.ClientDataSetId,
		ids,
		nil, // proofs: signing service obtains its own access/grant
	)
	if err != nil {
		return nil, fmt.Errorf("sign SchedulePieceRemovals: %w", err)
	}
	extraData, err := p.edc.EncodeSchedulePieceRemovalsExtraData(signature)
	if err != nil {
		return nil, fmt.Errorf("encode extraData: %w", err)
	}

	abiData, err := p.verifierContract.GetABI()
	if err != nil {
		return nil, fmt.Errorf("get contract ABI: %w", err)
	}
	data, err := abiData.Pack("schedulePieceDeletions", setID, ids, extraData)
	if err != nil {
		return nil, fmt.Errorf("pack ABI method call: %w", err)
	}
	return data, nil
}
