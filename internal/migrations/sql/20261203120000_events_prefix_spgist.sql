-- Replace the B-tree COLLATE "C" prefix index (and the narrower
-- agent_session-only SP-GiST index) with one SP-GiST index over all live
-- events so parameterized prefix queries (external_id ^@ $2 in
-- events.DeletePattern, events.Rescope, and sessioningest scope restamps)
-- use the index under pgx generic plans.
DROP INDEX IF EXISTS idx_events_source_external_id_prefix;
DROP INDEX IF EXISTS idx_events_agent_session_external_id_prefix;

CREATE INDEX idx_events_external_id_prefix
    ON events USING spgist (external_id)
    WHERE deleted = false;
