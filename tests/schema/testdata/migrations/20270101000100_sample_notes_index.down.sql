-- Test sample: undoes the index.
SET lock_timeout = '5s';
--bun:split
DROP INDEX CONCURRENTLY IF EXISTS sample_notes_note_idx;
