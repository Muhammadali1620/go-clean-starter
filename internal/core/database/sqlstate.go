package database

// PostgreSQL SQLSTATE codes the application maps (MapDBError) or tests for.
const (
	SQLStateUniqueViolation     = "23505"
	SQLStateForeignKeyViolation = "23503"
	// SQLStateRestrictViolation is raised by an ON DELETE / ON UPDATE RESTRICT foreign key since
	// PostgreSQL 18 (before it, such a violation was 23503). Mapped like 23503.
	SQLStateRestrictViolation = "23001"
	SQLStateNotNullViolation  = "23502"
	SQLStateCheckViolation    = "23514"
	SQLStateUndefinedColumn   = "42703"
	SQLStateUndefinedTable    = "42P01"
	SQLStateStringTooLong     = "22001"
	SQLStateNumericOutOfRange = "22003"
	SQLStateInvalidTextRepr   = "22P02"
	// The retryable states: the transaction is aborted, the whole operation may succeed on a retry.
	SQLStateSerializationFailure = "40001"
	SQLStateDeadlock             = "40P01"
	SQLStateLockNotAvailable     = "55P03"
	SQLStateQueryCanceled        = "57014"
)
