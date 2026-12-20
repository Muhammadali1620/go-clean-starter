-- Test sample: CREATE INDEX CONCURRENTLY, alone in a non-transactional file, one statement per chunk.
-- The drop first: a failed CONCURRENTLY build leaves an INVALID index that IF NOT EXISTS would skip.
SET lock_timeout = '5s';
--bun:split
DROP INDEX CONCURRENTLY IF EXISTS sample_notes_note_idx;
--bun:split
CREATE INDEX CONCURRENTLY IF NOT EXISTS sample_notes_note_idx ON sample_notes (note);
