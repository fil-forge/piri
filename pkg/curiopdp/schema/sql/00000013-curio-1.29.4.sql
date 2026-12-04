-- NB(piri): brings the closure up to Curio v1.29.4. These are Curio's
-- harmonydb migrations added since v1.29.3, each under the name of its Curio
-- file, keeping only the statements on tables the closure holds or that
-- Curio's code reads. Left out: 20261122-pdp-v0-income.sql (its tables serve
-- the income task, which Piri does not run) and
-- 20261130-ipni-legacy-encrypted-index.sql (Curio's ipni table, which Piri
-- does not hold).

-- 20261021-pdp-v0-dataset-acl.sql
-- The data set watcher names acl in its INSERT into pdp_data_sets.
ALTER TABLE pdp_data_sets ADD COLUMN IF NOT EXISTS acl SMALLINT;

COMMENT ON COLUMN pdp_data_sets.acl IS
    'read-restricted intent: 1 when metadata key read is "restricted", 0 once known otherwise, NULL until resolved from create extra_data or chain';

-- 20261120-pdp-upload-read.sql
ALTER TABLE pdp_piece_uploads
    ADD COLUMN IF NOT EXISTS read_restricted BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE pdp_piece_streaming_uploads
    ADD COLUMN IF NOT EXISTS read_restricted BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE pdp_piece_pulls
    ADD COLUMN IF NOT EXISTS read_restricted BOOLEAN NOT NULL DEFAULT FALSE;

-- 20261121-pdp-v0-blocking-delete.sql
-- A data set enters the deletion pipeline only when a client or the storage
-- provider operator asks for it.
ALTER TABLE pdp_delete_data_set
    ADD COLUMN IF NOT EXISTS operator_requested_deletion BOOLEAN NOT NULL DEFAULT FALSE;

-- A row stays until the data set is deleted, also after deletion is requested.
-- It starts nothing: the deletion pipeline reads pdp_delete_data_set only.
CREATE TABLE IF NOT EXISTS pdp_data_set_review (
    data_set BIGINT PRIMARY KEY REFERENCES pdp_data_sets(id) ON DELETE CASCADE,
    service_end_epoch BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE pdp_data_set_review IS
    'Data sets whose service was terminated on chain or whose proving stopped, recorded when nobody had requested their deletion. The operator decides what happens to them.';

COMMENT ON COLUMN pdp_data_set_review.service_end_epoch IS
    'FWSS pdpEndEpoch of the data set, NULL until Curio sees the service terminated on chain';

-- Rows nobody requested leave the pipeline unless they already reached the
-- deleteDataSet stage; a failed delete there is retried only after deletion is
-- requested.
DELETE FROM pdp_delete_data_set
WHERE client_requested_termination = FALSE
  AND operator_requested_deletion = FALSE
  AND after_delete_data_set = FALSE
  AND delete_data_set_task_id IS NULL;

INSERT INTO pdp_data_set_review (data_set)
SELECT ds.id
FROM pdp_data_sets ds
WHERE ds.unrecoverable_proving_failure_epoch IS NOT NULL
  AND NOT EXISTS (
      SELECT 1
      FROM pdp_delete_data_set dd
      WHERE dd.id = ds.id
        AND (dd.client_requested_termination
             OR dd.operator_requested_deletion
             OR dd.after_delete_data_set
             OR dd.delete_data_set_task_id IS NOT NULL)
  )
ON CONFLICT (data_set) DO NOTHING;

-- 20261123-pdp-v0-proving-retry-epoch.sql
-- Earliest epoch at which init/next proving-period scheduling may retry a
-- dataset after an unrecognized contract revert. NULL means not deferred.
ALTER TABLE pdp_data_sets
    ADD COLUMN IF NOT EXISTS proving_retry_epoch BIGINT;

COMMENT ON COLUMN pdp_data_sets.proving_retry_epoch IS
    'Epoch at which init/next proving-period scheduling may retry this dataset after an unrecognized contract revert; NULL if not deferred';

-- 20261202-ipni-wait-for-placement.sql
ALTER TABLE pdp_piecerefs ADD COLUMN IF NOT EXISTS ipni_not_before TIMESTAMPTZ DEFAULT NULL;
