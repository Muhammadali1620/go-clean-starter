-- Test sample: undoes the comment.
SET LOCAL lock_timeout = '5s';
COMMENT ON COLUMN sample_notes.note IS NULL;
