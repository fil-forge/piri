-- NB(piri): indexes for four lookups that otherwise read their whole table.
-- Each reads one row, or a few, by a column that had no index, so its cost
-- grew with the number of pieces the node stores.

-- AddRoots resolves every piece of a batch to its blob, one lookup a piece,
-- to issue the pieces' accept receipts.
CREATE INDEX IF NOT EXISTS idx_pdp_piece_mh_to_commp_commp
    ON pdp_piece_mh_to_commp (commp);

-- PDPCommP, PDPAggregate and PDPSettle find the row their task claimed.
CREATE INDEX IF NOT EXISTS idx_pdp_blob_pipeline_commp_task
    ON pdp_blob_pipeline (commp_task_id) WHERE commp_task_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_pdp_blob_pipeline_settle_task
    ON pdp_blob_pipeline (settle_task_id) WHERE settle_task_id IS NOT NULL;

-- Piece removal finds the roots that hold a piece.
CREATE INDEX IF NOT EXISTS idx_pdp_data_set_pieces_sub_piece
    ON pdp_data_set_pieces (sub_piece);
