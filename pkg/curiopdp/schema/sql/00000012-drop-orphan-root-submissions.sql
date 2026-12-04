-- NB(piri): a submission heal that ran while AddRoots retired a batch put back
-- the batch's submission rows after their pipeline rows were gone. A batch
-- claimed with such a root fails on every retry ("aggregate ... has no
-- pieces"), and so do the other roots in it. The heal now waits for the
-- retirement; drop the rows it left. A PDPAddRoots task whose claimed roots
-- were all of this kind finds none on its next run and completes.
DELETE FROM pdp_root_submissions s
WHERE NOT EXISTS (
    SELECT 1 FROM pdp_blob_pipeline p WHERE p.aggregate_root = s.root
);
