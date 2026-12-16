package repositories

// Explicit column lists for BaseRepository.UpdateColumns, one per flow that edits an existing row.
// A flow lists exactly what it edits plus the audit columns, never the whole struct: two flows
// editing different fields of one row must not undo each other (the lost update). Column names
// are the model's bun column names.

// AuditColumns is what every audited write adds (models.AuditModel.Touch sets both values).
var AuditColumns = []string{"updated_by", "updated_at"}

// WithAudit returns columns followed by AuditColumns.
func WithAudit(columns ...string) []string {
	out := make([]string, 0, len(columns)+len(AuditColumns))
	out = append(out, columns...)
	return append(out, AuditColumns...)
}
