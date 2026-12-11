package entity

// Managed marks a record a provisioning file declares: the file's source
// name, the name the file declares the record by, and the revision and
// content hash of the apply that last wrote the record. Ownership follows
// Source, never Hash. It is written with the record, in the record's own
// value and transaction, on every kind a file may declare: User, Group,
// Share, ShareGrant, Quota, Namespace and Setting. The zero value, an empty
// Source, is a record no file manages. Only a provisioning apply writes a
// non-zero one: a write keeps the value it read, and a record that leaves
// its file is rewritten with the zero value. Every managed record also has
// its row in the source's index, written and deleted with the mark, which
// ControlPlaneTx.ManagedBy reads.
type Managed struct {
	Source   string
	Name     string // the declaring name: what an apply finds the record by
	Revision uint64
	Hash     [32]byte // SHA-256 of the file's canonical form
}

// IsZero reports a record no provisioning source manages.
func (m Managed) IsZero() bool { return m == Managed{} }

// ProvisionSource is what one provisioning source last applied, one record
// per source name: the revision and the content hash of that apply, written
// in its transaction. It is never deleted: a source whose file came to
// declare nothing keeps its revision, so an older copy of the file is still
// refused as stale.
type ProvisionSource struct {
	Name     string
	Revision uint64
	Hash     [32]byte
}
