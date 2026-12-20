-- Test sample: a transactional file after the non-transactional one.
SET LOCAL lock_timeout = '5s';
COMMENT ON COLUMN sample_notes.note IS 'a sample note';
