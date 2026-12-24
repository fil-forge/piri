-- NB(piri): with pdp.aggregation.commp.inline on, a blob's commP and its proof
-- cache layer are recorded when it is uploaded, before the piece is parked. A
-- blob removed before then never has a pdp_piecerefs row, so the trigger in
-- 00000011 never sees its layer. Drop the layer with the commP mapping
-- instead, unless a ref still needs it: that trigger drops it with the ref.
CREATE OR REPLACE FUNCTION pdp_proof_cache_layers_drop_unmapped() RETURNS trigger AS $$
BEGIN
    DELETE FROM pdp_proof_cache_layers c
    WHERE c.piece_cid = OLD.commp
      AND NOT EXISTS (SELECT 1 FROM pdp_piecerefs pr WHERE pr.piece_cid = OLD.commp);
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER pdp_proof_cache_layers_drop_unmapped
    AFTER DELETE ON pdp_piece_mh_to_commp
    FOR EACH ROW EXECUTE FUNCTION pdp_proof_cache_layers_drop_unmapped();
