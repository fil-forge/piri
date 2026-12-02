-- NB(piri): the removal sweep stamps a pending removal, in a transaction of
-- its own, once it has found no claim on the blob, and deletes the bytes only
-- in a later transaction that finds the stamp still set. Under synchronous
-- replication the stamp's commit returns only once the standby holds every
-- earlier commit, so the bytes never go on the strength of a release that a
-- failover can lose. RemovePiece clears the stamp: a release between the two
-- transactions means the claims changed after the stamp was committed.
ALTER TABLE pdp_pending_piece_removals ADD COLUMN confirmed_at timestamptz;
