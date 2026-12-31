-- Attachment queue gauges, health checks, and recent-completion counts.
CREATE INDEX event_images_not_captioned ON event_images (id)
    WHERE captioned_at IS NULL;

CREATE INDEX event_images_captioned_at ON event_images (captioned_at)
    WHERE captioned_at IS NOT NULL;

CREATE INDEX event_documents_not_extracted ON event_documents (id)
    WHERE extracted_at IS NULL;

CREATE INDEX event_documents_extracted_at ON event_documents (extracted_at)
    WHERE extracted_at IS NOT NULL;

-- Admin overview recent-conversations ordering without scanning every session.
CREATE INDEX ask_sessions_last_turn_desc ON ask_sessions (last_turn_at DESC, id DESC);

-- Time-filtered and multi-source retrieve.List ordering.
CREATE INDEX idx_events_occurred_at ON events (occurred_at DESC, id DESC)
    WHERE deleted = false;

-- Prefix scans for events.DeletePattern (LIKE) and events.Rescope (starts_with)
-- under non-C collations.
CREATE INDEX idx_events_source_external_id_prefix
    ON events (source, external_id COLLATE "C")
    WHERE deleted = false;

-- Admin Ask session listing lateral lookup for scheduled report runs.
CREATE INDEX scheduled_report_runs_ask_session
    ON scheduled_report_runs (ask_session_id, created_at DESC)
    WHERE ask_session_id IS NOT NULL;

-- Embedding collection migration checks and Models page progress counts.
CREATE INDEX event_chunks_embedded_collection
    ON event_chunks (embedded_collection)
    WHERE embedded_at IS NOT NULL;

-- Drop exact duplicate and strict-prefix redundant indexes.
DROP INDEX IF EXISTS session_ingest_candidates_identity;
DROP INDEX IF EXISTS session_ingest_summaries_identity;
DROP INDEX IF EXISTS idx_events_actor_canonical;
DROP INDEX IF EXISTS idx_slack_message_details_channel;
