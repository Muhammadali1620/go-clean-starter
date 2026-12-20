-- Test sample: a transactional numbered migration (a new table).
SET LOCAL lock_timeout = '5s';
CREATE TABLE IF NOT EXISTS sample_notes (
    id   BIGSERIAL PRIMARY KEY,
    note TEXT
);
