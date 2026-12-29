// Package rollbackctx lets pgstore undo the versions of a failed merge-restore
// without changing predecessor links that are older than them.
//
// MetadataStore.DeleteDocumentVersion relinks the successor of the version it
// deletes. RestoreDocument rolls an inserted version back with it, which undoes
// the relink that inserting the version caused. But the successor of a deleted
// first version keeps naming it, so a version can have a successor before it is
// inserted, and the rollback must not relink that one. Only pgstore can tell the
// two cases apart reliably, in the transaction that inserts the version, so it
// records there what its later delete has to know.
//
// The record travels in the context because MetadataStore is an exported
// interface: a new method or parameter would break its other implementations,
// which ignore the record and always relink. It is not in internal/ctxflag
// because that package cannot import docdb.
package rollbackctx

import (
	"context"

	"github.com/domonda/go-docdb"
)

type recordKey struct{}

type record struct {
	stored []docdb.VersionTime
	// hadSuccessor has the Unix milliseconds of the inserted versions that
	// already had a successor.
	hadSuccessor map[int64]bool
}

// ContextWithRecord returns a context with an empty record for one call of
// RestoreDocument. stored are the versions of the document that were stored
// before the call. The record must not be used concurrently.
func ContextWithRecord(parent context.Context, stored []docdb.VersionTime) context.Context {
	return context.WithValue(parent, recordKey{}, &record{stored: stored, hadSuccessor: make(map[int64]bool)})
}

// NeedsRecord reports whether SetHadSuccessor has to be called for a version
// that is inserted with ctx. Without stored versions there is no older link.
func NeedsRecord(ctx context.Context) bool {
	r, ok := ctx.Value(recordKey{}).(*record)
	return ok && len(r.stored) > 0
}

// SetHadSuccessor records that another version named the inserted one as its
// predecessor already before the insert. It must only be called if NeedsRecord
// returned true.
func SetHadSuccessor(ctx context.Context, inserted docdb.VersionTime) {
	ctx.Value(recordKey{}).(*record).hadSuccessor[inserted.Time.UnixMilli()] = true
}

// KeptSuccessors returns the versions that must keep naming the deleted version
// if they do. A version that is not among them was appended by another writer
// while the deleted one existed and has to be relinked. The result is nil for
// every delete that is not such a rollback.
func KeptSuccessors(ctx context.Context, deleted docdb.VersionTime) []docdb.VersionTime {
	r, ok := ctx.Value(recordKey{}).(*record)
	if !ok || !r.hadSuccessor[deleted.Time.UnixMilli()] {
		return nil
	}
	return r.stored
}
