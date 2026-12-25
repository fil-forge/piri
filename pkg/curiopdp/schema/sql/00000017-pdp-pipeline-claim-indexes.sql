-- NB(piri): indexes for the queries that look for the pipeline's next work.
-- Both read pdp_blob_pipeline_unaggregated_idx, which holds every blob not in
-- an aggregate yet, so with many blobs waiting for commP each query read all
-- of them to find a few rows, or none.

-- PDPAggregate reads the blobs that have a commP and no aggregate, and its
-- IAmBored looks among them for one without a task. Few blobs are in this
-- state at a time: a fold takes all it can.
CREATE INDEX IF NOT EXISTS pdp_blob_pipeline_unfolded_idx
    ON pdp_blob_pipeline (created_at, digest)
    WHERE commp IS NOT NULL AND aggregate_root IS NULL;

-- PDPCommP's IAmBored claims the oldest blob that has no commP task.
CREATE INDEX IF NOT EXISTS pdp_blob_pipeline_commp_unclaimed_idx
    ON pdp_blob_pipeline (created_at)
    WHERE commp_task_id IS NULL AND aggregate_root IS NULL AND NOT staged;
