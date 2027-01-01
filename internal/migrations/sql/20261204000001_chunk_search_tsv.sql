-- Identifier-aware full-text tsvector helper for event_chunks.
-- Splits camelCase ([a-z][A-Z]) and technical punctuation (/._:@-) into
-- constituent words alongside the raw text so both exact identifiers
-- (handleExpandChunk, /v1/ingest/agent-sessions, pcr.beyond.svc.cluster.local,
-- v1.20.4, 40P01) and stemmed/constituent terms match without English stopword
-- bloat.
CREATE OR REPLACE FUNCTION diderot_chunk_tsv(
    title text,
    context_prefix text,
    content text
) RETURNS tsvector
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT
        setweight(
            to_tsvector('english', COALESCE(title, '') || ' ' || COALESCE(context_prefix, '')) ||
            to_tsvector('english', regexp_replace(
                regexp_replace(COALESCE(title, '') || ' ' || COALESCE(context_prefix, ''), '([a-z])([A-Z])', '\1 \2', 'g'),
                '[/._:@-]+', ' ', 'g'
            )),
            'A'
        ) ||
        setweight(
            to_tsvector('english', COALESCE(content, '')) ||
            to_tsvector('english', regexp_replace(
                regexp_replace(COALESCE(content, ''), '([a-z])([A-Z])', '\1 \2', 'g'),
                '[/._:@-]+', ' ', 'g'
            )),
            'B'
        );
$$;

-- Instant metadata-only DDL (nullable column; avoids a table rewrite during
-- the startup migration window). Existing rows are populated incrementally by
-- the leader background backfill worker.
ALTER TABLE event_chunks ADD COLUMN search_tsv tsvector;

-- Partial GIN index over populated rows (instant on empty/NULL column at deploy;
-- grows incrementally as new inserts and background backfill populate rows).
CREATE INDEX idx_event_chunks_search_tsv
    ON event_chunks USING gin (search_tsv)
    WHERE search_tsv IS NOT NULL;

-- Queue index for the leader background backfill worker; shrinks to empty once
-- existing rows are populated.
CREATE INDEX idx_event_chunks_fts_pending
    ON event_chunks (id)
    WHERE search_tsv IS NULL;

-- Keep search_tsv populated automatically for every chunk insert and content
-- or prefix update unless the caller already supplied search_tsv inline.
CREATE OR REPLACE FUNCTION event_chunks_populate_search_tsv()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.search_tsv IS NULL THEN
            NEW.search_tsv := diderot_chunk_tsv(
                (SELECT e.title FROM events e WHERE e.id = NEW.event_id),
                NEW.context_prefix,
                NEW.content
            );
        END IF;
    ELSIF NEW.content IS DISTINCT FROM OLD.content
       OR NEW.context_prefix IS DISTINCT FROM OLD.context_prefix THEN
        NEW.search_tsv := diderot_chunk_tsv(
            (SELECT e.title FROM events e WHERE e.id = NEW.event_id),
            NEW.context_prefix,
            NEW.content
        );
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER event_chunks_search_tsv_trigger
    BEFORE INSERT OR UPDATE OF content, context_prefix ON event_chunks
    FOR EACH ROW
    EXECUTE FUNCTION event_chunks_populate_search_tsv();
