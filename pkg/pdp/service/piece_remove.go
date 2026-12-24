package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/multiformats/go-multihash"
	"github.com/yugabyte/pgx/v5"

	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/database/harmonytx"
	"github.com/fil-forge/piri/pkg/store"
)

// RemovePiece records a request to release a blob's bytes. It never deletes
// anything inline: point-in-time state (acceptances, aggregation progress,
// on-chain piece rows) races against the concurrently-advancing pipeline,
// so classification is deferred to the removal machinery, which re-derives
// everything per pass and only acts when it can prove nothing references
// the bytes. Idempotent. The request joins the caller's transaction when the
// context carries one.
//
// A request for a blob already queued clears the sweep's confirmation (see
// finalizeRemoval): every path that drops a blob's last claim comes here in
// the same transaction, so a confirmation committed before that change is
// not taken for one after it.
func (p *PDPService) RemovePiece(ctx context.Context, blob multihash.Multihash) (retErr error) {
	log.Infow("queueing piece removal", "blob", blob.String())
	defer func() {
		if retErr != nil {
			log.Errorw("failed to queue piece removal", "blob", blob.String(), "err", retErr)
		}
	}()

	if err := harmonytx.Run(ctx, p.db, func(ctx context.Context, tx *harmonydb.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO pdp_pending_piece_removals (digest) VALUES ($1)
			ON CONFLICT (digest) DO UPDATE SET confirmed_at = NULL
		`, []byte(blob))
		return err
	}); err != nil {
		return fmt.Errorf("recording pending piece removal: %w", err)
	}
	return nil
}

// ProcessPendingRemovals advances queued blob removals. For each pending
// blob, each pass:
//
//  1. Re-checks claims: any acceptance or allocation (in any space) cancels
//     the removal — a racing accept or a re-upload revived the blob.
//  2. Cancels the blob's pipeline row if it hasn't been folded into an
//     aggregate (transactional delete, serialized against the fold's row
//     locks) and no settle or commp task is working on it. A commp task that is still
//     live is waited for: it records the mapping and parks the piece, which
//     finalization then cleans up.
//  3. Resolves the commp mapping. A blob with no mapping, or whose piece was
//     never parked, was never aggregated; once it has no pipeline row it
//     never will be, and its bytes are released.
//     Staged-but-unconfirmed piece adds park the removal until the chain
//     watcher settles them.
//  4. A blob whose piece is live on-chain rides the root lifecycle: roots
//     whose every sub-piece is pending removal are retired, a data set's
//     roots together in schedulePieceDeletions transactions that stamp
//     rm_message_hash (see scheduleRootRetirements for when they go and how
//     they are split). Curio then either confirms the deletion
//     (removed=TRUE) or clears the stamp on a failed transaction, which
//     reschedules it here.
//     Roots with any live sub-piece keep being proven — and the pending
//     blob's bytes retained — until the whole root is retirable.
//  5. Once nothing on-chain or in-pipeline references the piece, the blob
//     is finalized: bookkeeping rows (data-set pieces, piece refs, parked
//     pieces, commp mapping) are deleted and the bytes are released. Claims
//     are re-checked immediately before deletion, and the removal is
//     confirmed in a commit of its own before the bytes go (see
//     finalizeRemoval).
//
// Each sweep is incremental and safe to run repeatedly.
func (p *PDPService) ProcessPendingRemovals(ctx context.Context) error {
	return p.processPendingRemovals(ctx, p.removalChain())
}

// processPendingRemovals implements ProcessPendingRemovals with the chain
// injected so tests can exercise the sweep without contracts.
func (p *PDPService) processPendingRemovals(ctx context.Context, chain removalChain) error {
	var pending []struct {
		Blob []byte `db:"digest"`
	}
	if err := p.db.Select(ctx, &pending, `SELECT digest FROM pdp_pending_piece_removals`); err != nil {
		return fmt.Errorf("listing pending removals: %w", err)
	}
	if len(pending) == 0 {
		p.removals.recordRetained(ctx, 0)
		return nil
	}

	type rootKey struct {
		dataSet int64
		pieceID int64
	}
	pendingSubs := make(map[rootKey]map[string]struct{})

	var errs error
	for _, r := range pending {
		blob := multihash.Multihash(r.Blob)

		// Claims re-check: a racing accept or re-allocation of the same
		// content revives the blob; the removal request is obsolete.
		revived, err := p.blobHasClaims(ctx, blob)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if revived {
			if err := p.cancelPendingRemoval(ctx, blob); err != nil {
				errs = errors.Join(errs, err)
			}
			continue
		}

		// Cancel the pipeline row while it is still pre-aggregation; past
		// that point the piece must ride the root lifecycle.
		pipelineActive, err := p.cancelPipelineEntry(ctx, blob)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		var commp string
		err = p.db.QueryRow(ctx, `
			SELECT commp FROM pdp_piece_mh_to_commp WHERE mhash = $1
		`, r.Blob).Scan(&commp)
		if errors.Is(err, pgx.ErrNoRows) {
			if pipelineActive {
				// Mid-pipeline without a mapping: the commp stage hasn't
				// finished; wait for the next pass rather than guess.
				continue
			}
			// No mapping and no pipeline row: the bytes were never
			// aggregated and, with the row cancelled, never will be.
			if err := p.finalizeRemoval(ctx, blob, ""); err != nil {
				errs = errors.Join(errs, err)
			}
			continue
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("resolving commp for %s: %w", blob.String(), err))
			continue
		}

		// Every root names its pieces by their refs, so a piece with none is
		// in no root. It is not looked for by v1 CommP below, which another
		// blob that differs only in trailing zeros shares. Its pipeline row
		// may still be held by a settle or commp task, which would park the
		// piece after its bytes were gone.
		var refCount int
		if err := p.db.QueryRow(ctx, `
			SELECT count(*) FROM pdp_piecerefs WHERE piece_cid = $1
		`, commp).Scan(&refCount); err != nil {
			errs = errors.Join(errs, fmt.Errorf("counting piece refs for %s: %w", blob.String(), err))
			continue
		}
		if refCount == 0 {
			if !pipelineActive {
				if err := p.finalizeRemoval(ctx, blob, commp); err != nil {
					errs = errors.Join(errs, err)
				}
			}
			continue
		}
		// The pdpv0 tables queried below are keyed by the v1 CommP form.
		commpV1, err := pieceCIDv1String(commp)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("resolving commp for %s: %w", blob.String(), err))
			continue
		}

		// Staged-but-unconfirmed adds: wait for the chain watcher to settle
		// them into pdp_data_set_pieces (or fail the add) before classifying.
		var pendingAdds int
		if err := p.db.QueryRow(ctx, `
			SELECT count(*) FROM pdp_data_set_piece_adds
			WHERE sub_piece = $1 AND pieces_added = FALSE
			  AND (add_message_ok IS NULL OR add_message_ok = TRUE)
		`, commpV1).Scan(&pendingAdds); err != nil {
			errs = errors.Join(errs, fmt.Errorf("counting pending adds for %s: %w", blob.String(), err))
			continue
		}
		if pendingAdds > 0 {
			continue
		}

		var pieceRows []struct {
			DataSet int64   `db:"data_set"`
			PieceID int64   `db:"piece_id"`
			RmHash  *string `db:"rm_message_hash"`
			Removed bool    `db:"removed"`
		}
		if err := p.db.Select(ctx, &pieceRows, `
			SELECT data_set, piece_id, rm_message_hash, removed
			FROM pdp_data_set_pieces WHERE sub_piece = $1
		`, commpV1); err != nil {
			errs = errors.Join(errs, fmt.Errorf("finding piece rows for %s: %w", blob.String(), err))
			continue
		}

		var live []rootKey
		inFlight := false
		for _, pr := range pieceRows {
			if pr.Removed {
				continue
			}
			if pr.RmHash != nil {
				// Deletion tx in flight: NextProvingPeriod confirms it or
				// clears the stamp on failure, rescheduling it here.
				inFlight = true
				continue
			}
			live = append(live, rootKey{pr.DataSet, pr.PieceID})
		}
		if inFlight {
			continue
		}
		if len(live) == 0 {
			// Nothing proven (never staged, or every deletion confirmed).
			// Piece refs normally mean aggregation is in flight — but only
			// if the pipeline row still exists; refs orphaned by a cancelled
			// row are dead bookkeeping that finalization cleans up.
			if !pipelineActive {
				if err := p.finalizeRemoval(ctx, blob, commp); err != nil {
					errs = errors.Join(errs, err)
				}
			}
			continue
		}
		for _, k := range live {
			if pendingSubs[k] == nil {
				pendingSubs[k] = make(map[string]struct{})
			}
			pendingSubs[k][commpV1] = struct{}{}
		}
	}

	// Retire roots whose every live sub-piece belongs to a pending removal.
	retirable := make(map[int64][]int64)
	for k, subs := range pendingSubs {
		var total int
		if err := p.db.QueryRow(ctx, `
			SELECT count(DISTINCT sub_piece) FROM pdp_data_set_pieces
			WHERE data_set = $1 AND piece_id = $2 AND removed = FALSE
		`, k.dataSet, k.pieceID).Scan(&total); err != nil {
			errs = errors.Join(errs, fmt.Errorf("counting sub-pieces of piece %d: %w", k.pieceID, err))
			continue
		}
		if len(subs) < total {
			continue // Still has live sub-pieces; keep proving.
		}
		retirable[k.dataSet] = append(retirable[k.dataSet], k.pieceID)
	}
	if retained, err := p.retainedBytes(ctx); err != nil {
		errs = errors.Join(errs, err)
	} else {
		p.removals.recordRetained(ctx, retained)
	}
	if len(retirable) == 0 {
		return errs
	}
	head, err := chain.head(ctx)
	if err != nil {
		return errors.Join(errs, fmt.Errorf("getting chain head: %w", err))
	}
	for _, dataSet := range slices.Sorted(maps.Keys(retirable)) {
		if err := p.scheduleRootRetirements(ctx, chain.send, head, dataSet, retirable[dataSet]); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

// scheduleRootRetirements schedules the deletion of a data set's retirable
// roots, lowest piece ID first, in schedulePieceDeletions transactions of at
// most RemovalConfig.MaxBatchSize pieces each.
//
// PDPVerifier refuses nextProvingPeriod while deletions are queued, and
// Curio drains the queue only after the challenge window closes. Curio marks
// drained rows removed before it sends nextProvingPeriod, so nothing is
// scheduled for a data set between the close of its challenge window and the
// scheduling of its next proving period: a batch sent in that gap would
// block nextProvingPeriod again. The test is the one Curio uses to pick data
// sets for nextProvingPeriod. Roots held back wait for a later sweep, with
// their blobs' bytes still stored.
func (p *PDPService) scheduleRootRetirements(ctx context.Context, send sendPieceDeletionsFunc, head int64, dataSet int64, pieceIDs []int64) error {
	var proveAt, challengeWindow *int64
	if err := p.db.QueryRow(ctx, `
		SELECT prove_at_epoch, challenge_window FROM pdp_data_sets WHERE id = $1
	`, dataSet).Scan(&proveAt, &challengeWindow); err != nil {
		return fmt.Errorf("reading proving schedule of data set %d: %w", dataSet, err)
	}
	if proveAt == nil || challengeWindow == nil || *proveAt+*challengeWindow <= head {
		log.Infow("holding piece deletions until the data set's next proving period is scheduled",
			"dataSet", dataSet, "head", head, "proveAtEpoch", proveAt, "challengeWindow", challengeWindow, "waiting", len(pieceIDs))
		return nil
	}

	slices.Sort(pieceIDs)
	for batch := range slices.Chunk(pieceIDs, p.removalMaxBatchSize()) {
		ids := make([]uint64, len(batch))
		for i, id := range batch {
			ids[i] = uint64(id)
		}
		txHash, err := p.schedulePieceDeletions(ctx, send, uint64(dataSet), ids)
		if err != nil {
			// The roots not sent stay unstamped, and the next sweep retries
			// them.
			return fmt.Errorf("scheduling deletion of %d pieces from data set %d: %w", len(ids), dataSet, err)
		}
		p.removals.addScheduled(ctx, int64(len(ids)))
		log.Infow("scheduled on-chain piece deletions", "dataSet", dataSet, "pieces", len(ids), "tx", txHash)
	}
	return nil
}

// removalMaxBatchSize returns RemovalConfig.MaxBatchSize, or its default
// when the service was built without one.
func (p *PDPService) removalMaxBatchSize() int {
	if p.cfg.Removal.MaxBatchSize == 0 {
		return appconfig.DefaultRemovalMaxBatchSize
	}
	return int(p.cfg.Removal.MaxBatchSize)
}

// retainedBytes sums the padded sizes of the sub-pieces of blobs pending
// removal that a root still proves because it holds a live sub-piece. It
// counts each sub-piece once however many roots hold it, and leaves out roots
// whose deletion is in flight, which release their bytes on confirmation.
func (p *PDPService) retainedBytes(ctx context.Context) (int64, error) {
	var mappings []struct {
		Commp string `db:"commp"`
	}
	if err := p.db.Select(ctx, &mappings, `
		SELECT m.commp FROM pdp_pending_piece_removals r
		JOIN pdp_piece_mh_to_commp m ON m.mhash = r.digest
	`); err != nil {
		return 0, fmt.Errorf("listing commps of pending removals: %w", err)
	}
	if len(mappings) == 0 {
		return 0, nil
	}
	// The pdpv0 tables are keyed by the v1 CommP form, which only Go derives.
	released := make([]string, 0, len(mappings))
	for _, m := range mappings {
		v1, err := pieceCIDv1String(m.Commp)
		if err != nil {
			return 0, fmt.Errorf("sizing retained bytes: %w", err)
		}
		released = append(released, v1)
	}
	var size int64
	if err := p.db.QueryRow(ctx, `
		SELECT COALESCE(sum(sub_piece_size), 0) FROM (
			SELECT DISTINCT ON (s.sub_piece) s.sub_piece_size
			FROM pdp_data_set_pieces s
			WHERE s.sub_piece = ANY($1) AND s.removed = FALSE AND s.rm_message_hash IS NULL
			  AND EXISTS (
				SELECT 1 FROM pdp_data_set_pieces o
				WHERE o.data_set = s.data_set AND o.piece_id = s.piece_id
				  AND o.removed = FALSE AND o.sub_piece <> ALL($1)
			  )
		) retained
	`, released).Scan(&size); err != nil {
		return 0, fmt.Errorf("sizing retained bytes: %w", err)
	}
	return size, nil
}

// blobHasClaims reports whether any space holds an acceptance or allocation
// for the digest — the signal that a removal request has been overtaken by a
// racing accept or a fresh upload of the same content.
func (p *PDPService) blobHasClaims(ctx context.Context, blob multihash.Multihash) (bool, error) {
	accepted, err := p.acceptanceStore.Exists(ctx, blob)
	if err != nil {
		return false, fmt.Errorf("checking acceptances for %s: %w", blob.String(), err)
	}
	if accepted {
		return true, nil
	}
	allocated, err := p.allocationStore.Exists(ctx, blob)
	if err != nil {
		return false, fmt.Errorf("checking allocations for %s: %w", blob.String(), err)
	}
	return allocated, nil
}

// cancelPendingRemoval drops the removal request, keeping the bytes.
func (p *PDPService) cancelPendingRemoval(ctx context.Context, blob multihash.Multihash) error {
	if err := harmonytx.Run(ctx, p.db, func(ctx context.Context, tx *harmonydb.Tx) error {
		_, err := tx.Exec(`DELETE FROM pdp_pending_piece_removals WHERE digest = $1`, []byte(blob))
		return err
	}); err != nil {
		return fmt.Errorf("cancelling pending removal of %s: %w", blob.String(), err)
	}
	log.Infow("cancelled piece removal; blob has live claims", "blob", blob.String())
	return nil
}

// cancelPipelineEntry deletes the blob's pdp_blob_pipeline row if it has not
// been folded into an aggregate, and reports whether a row remains
// afterwards. The aggregation fold locks its candidate rows (FOR UPDATE), so
// this delete serializes against it: a row is either cancelled or folded —
// never both.
//
// A row whose commp is not yet recorded is left while its commp task is live,
// that is while the task's harmony_task row exists, between retries included.
// Such a task records the blob's mapping and parks its piece whether or not
// the row is still there, so cancelling it would let finalization run first
// and leave those rows behind. A task that gave up is gone from harmony_task,
// and its row is cancelled. A row cancelled before its task starts makes the
// task a noop.
//
// A staged row is left the same way while its settle task is live. The
// staging store serializes a settle against the blob's deletion within one
// process; waiting for the task keeps that true however the tasks are
// placed.
//
// A cancelled row is counted as hashed when its commp is recorded or the
// blob has a commp mapping: the commp task records the mapping before it
// parks the piece and stamps the row, so a task that gave up between the two
// still ran the hash, as did an on-demand calculation or an upload that
// calculated its commP.
func (p *PDPService) cancelPipelineEntry(ctx context.Context, blob multihash.Multihash) (active bool, err error) {
	var cancelled []struct {
		CreatedAt time.Time `db:"created_at"`
		Hashed    bool      `db:"hashed"`
	}
	if err := p.db.Select(ctx, &cancelled, `
		DELETE FROM pdp_blob_pipeline
		WHERE digest = $1 AND aggregate_root IS NULL
		  AND (commp IS NOT NULL OR commp_task_id IS NULL
		       OR NOT EXISTS (SELECT 1 FROM harmony_task WHERE id = pdp_blob_pipeline.commp_task_id))
		  AND NOT (staged AND settle_task_id IS NOT NULL
		       AND EXISTS (SELECT 1 FROM harmony_task WHERE id = pdp_blob_pipeline.settle_task_id))
		RETURNING created_at,
		          (commp IS NOT NULL OR EXISTS (
		              SELECT 1 FROM pdp_piece_mh_to_commp m WHERE m.mhash = pdp_blob_pipeline.digest
		          )) AS hashed
	`, []byte(blob)); err != nil {
		return false, fmt.Errorf("cancelling pipeline row for %s: %w", blob.String(), err)
	}
	for _, c := range cancelled {
		p.cancels.record(ctx, time.Since(c.CreatedAt), c.Hashed)
	}
	var remaining int
	if err := p.db.QueryRow(ctx, `
		SELECT count(*) FROM pdp_blob_pipeline WHERE digest = $1
	`, []byte(blob)).Scan(&remaining); err != nil {
		return false, fmt.Errorf("checking pipeline row for %s: %w", blob.String(), err)
	}
	return remaining > 0, nil
}

// finalizeRemoval deletes the blob's bytes and every bookkeeping row tied to
// its piece: confirmed-removed data-set piece rows, the pdp_piecerefs /
// parked_piece_refs / parked_pieces chain, the mhash→commp mapping, and the
// pending-removal row itself. commp is the v2 piece CID string, empty when
// the blob never had a mapping; the v1 form the pdpv0 tables key on is
// derived here.
//
// It runs two transactions, and each holds the blob's lock from its claim
// check to its commit: an accept or an allocate takes the same lock before it
// checks for the bytes and claims them, so a blob revived after this sweep
// pass classified it has its claim committed by the time a check runs, and
// the removal is cancelled instead.
//
// The first transaction finds no claim and stamps the pending row. The second
// finds no claim and the stamp still set, and deletes the bytes. Under
// synchronous replication a commit that changes a row returns only once the
// standby holds every earlier commit, including one whose own wait for the
// standby was cancelled. The stamp's commit therefore shows that the standby
// holds everything this pass read, the release behind the removal included,
// and the bytes never go on the strength of a row that a failover can lose. A
// release between the two transactions clears the stamp (RemovePiece), and
// the next pass confirms the removal again.
//
// It must not run in a caller's transaction, which the stamp would join
// instead of committing before the bytes go.
func (p *PDPService) finalizeRemoval(ctx context.Context, blob multihash.Multihash, commp string) error {
	if harmonytx.InTransaction(ctx) {
		return fmt.Errorf("finalizing removal of blob %s: called in a transaction, so its confirmation would not commit before the bytes go", blob.String())
	}
	confirmed, err := p.confirmRemoval(ctx, blob)
	if err != nil {
		return fmt.Errorf("confirming removal of blob %s: %w", blob.String(), err)
	}
	if !confirmed {
		return nil
	}
	return p.releaseConfirmedRemoval(ctx, blob, commp)
}

// confirmRemoval stamps the blob's pending removal once no space holds a
// claim on the blob, and reports whether it did. A blob with a claim has its
// removal cancelled instead. A removal no longer pending is not stamped: an
// UPDATE that changes no row does not wait for the standby either.
func (p *PDPService) confirmRemoval(ctx context.Context, blob multihash.Multihash) (bool, error) {
	var confirmed bool
	err := harmonytx.Run(ctx, p.db, func(ctx context.Context, tx *harmonydb.Tx) error {
		confirmed = false
		if err := p.allocationStore.LockBlob(ctx, blob); err != nil {
			return err
		}
		revived, err := p.blobHasClaims(ctx, blob)
		if err != nil {
			return err
		}
		if revived {
			return p.cancelPendingRemoval(ctx, blob)
		}
		stamped, err := tx.Exec(`
			UPDATE pdp_pending_piece_removals SET confirmed_at = now() WHERE digest = $1
		`, []byte(blob))
		if err != nil {
			return fmt.Errorf("stamping pending removal: %w", err)
		}
		confirmed = stamped == 1
		return nil
	})
	return confirmed, err
}

// releaseConfirmedRemoval deletes the bytes and the bookkeeping rows of a
// removal that confirmRemoval stamped, unless a claim or a release has come
// since, or the blob is in the pipeline: one accepted and released again
// since the sweep looked has a new row, which the next pass cancels first.
// The stamp is read after the claims: a release that dropped a claim
// cleared the stamp in the same commit, so one the claim check did not see
// was still uncommitted then, and the check saw the claim instead.
func (p *PDPService) releaseConfirmedRemoval(ctx context.Context, blob multihash.Multihash, commp string) error {
	var cancelled, unconfirmed, inPipeline bool
	err := harmonytx.Run(ctx, p.db, func(ctx context.Context, tx *harmonydb.Tx) error {
		cancelled, unconfirmed, inPipeline = false, false, false
		if err := p.allocationStore.LockBlob(ctx, blob); err != nil {
			return err
		}
		revived, err := p.blobHasClaims(ctx, blob)
		if err != nil {
			return err
		}
		if revived {
			cancelled = true
			return p.cancelPendingRemoval(ctx, blob)
		}
		var stamped bool
		if err := tx.QueryRow(`
			SELECT EXISTS (
				SELECT 1 FROM pdp_pending_piece_removals
				WHERE digest = $1 AND confirmed_at IS NOT NULL
			), EXISTS (SELECT 1 FROM pdp_blob_pipeline WHERE digest = $1)
		`, []byte(blob)).Scan(&stamped, &inPipeline); err != nil {
			return fmt.Errorf("checking removal confirmation: %w", err)
		}
		if inPipeline {
			return nil
		}
		if !stamped {
			unconfirmed = true
			return nil
		}

		// The bytes go while the lock is held. Should the rows below fail to
		// commit, the next pass finds them again and deletes bytes already
		// gone, which is not an error.
		if err := p.blobstore.Delete(ctx, blob); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("deleting blob bytes: %w", err)
		}
		if commp != "" {
			commpV1, err := pieceCIDv1String(commp)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`
				DELETE FROM pdp_data_set_pieces WHERE sub_piece = $1 AND removed = TRUE
			`, commpV1); err != nil {
				return fmt.Errorf("deleting removed piece rows: %w", err)
			}
			var refs []struct {
				RefID   int64 `db:"piece_ref"`
				PieceID int64 `db:"piece_id"`
			}
			if err := tx.Select(&refs, `
				SELECT pr.piece_ref, ppr.piece_id
				FROM pdp_piecerefs pr
				JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
				WHERE pr.piece_cid = $1
			`, commp); err != nil {
				return fmt.Errorf("finding piece refs: %w", err)
			}
			if _, err := tx.Exec(`
				DELETE FROM pdp_piecerefs WHERE piece_cid = $1
			`, commp); err != nil {
				return fmt.Errorf("deleting pdp piece refs: %w", err)
			}
			for _, ref := range refs {
				if _, err := tx.Exec(`
					DELETE FROM parked_piece_refs WHERE ref_id = $1
				`, ref.RefID); err != nil {
					return fmt.Errorf("deleting parked piece ref: %w", err)
				}
				// Release the parked piece only once no other refs share it.
				if _, err := tx.Exec(`
					DELETE FROM parked_pieces
					WHERE id = $1 AND NOT EXISTS (
						SELECT 1 FROM parked_piece_refs WHERE piece_id = $1
					)
				`, ref.PieceID); err != nil {
					return fmt.Errorf("deleting parked piece: %w", err)
				}
			}
		}
		if _, err := tx.Exec(`
			DELETE FROM pdp_piece_mh_to_commp WHERE mhash = $1
		`, []byte(blob)); err != nil {
			return fmt.Errorf("deleting mhash to commp mapping: %w", err)
		}
		if _, err := tx.Exec(`
			DELETE FROM pdp_pending_piece_removals WHERE digest = $1
		`, []byte(blob)); err != nil {
			return fmt.Errorf("deleting pending removal row: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("finalizing removal of blob %s: %w", blob.String(), err)
	}
	switch {
	case inPipeline:
		log.Infow("blob entered the pipeline since its removal was classified; removing it on the next pass", "blob", blob.String())
	case unconfirmed:
		log.Infow("piece removal requested again since its confirmation; confirming on the next pass", "blob", blob.String())
	case !cancelled:
		log.Infow("finalized piece removal", "blob", blob.String())
	}
	return nil
}
