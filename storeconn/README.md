# storeconn - Split-Store `docdb.Conn`

`storeconn.New(DocumentStore, MetadataStore)` builds a `docdb.Conn` out of **two
independent stores** instead of one monolithic backend:

- a **`DocumentStore`** that holds raw file content, addressed by content hash, and
- a **`MetadataStore`** that holds version metadata (company, user, reason, the
  per-version file lists, version ordering).

```go
conn := storeconn.New(
    s3store.NewDocumentStore(bucketName, s3Client), // file blobs
    pgstore.NewMetadataStore(),                     // version metadata in Postgres
)
docdb.Configure(conn)
```

The returned value satisfies the full `docdb.Conn` interface (see the root
[README](../README.md)), so callers cannot tell it apart from the single-store
`localfsdb.Conn`. This document explains what `New` returns, how the two stores
divide the work, and — the interesting part — how the orchestration layer keeps
two separate backends consistent without distributed transactions.

## Why split the store?

`localfsdb` keeps content and metadata together on one filesystem, which is
simple but ties both to the same machine. The split-store design lets each half
use the backend it is best suited to:

- **File content** is large, immutable, and content-addressable → object storage
  (`s3store`), where identical bytes deduplicate to a single object and blobs are
  cheap to store and serve.
- **Version metadata** is small, relational, queried by company / version / order,
  and needs uniqueness and ordering guarantees → a relational database
  (`pgstore`), which enforces the one-genesis-per-document constraint, strict
  version ordering, and company indexing that object storage cannot.

The cost of splitting is that a logical operation ("create a version") now spans
two systems that have no shared transaction. The `conn` type in
[conn.go](conn.go) is the layer that pays that cost: it sequences the
two stores and rolls back across them on failure.

## What `New` returns

`New` wraps the two stores in an unexported `conn` struct and returns it as a
`docdb.Conn`:

```go
func New(documentStore DocumentStore, metadataStore MetadataStore) docdb.Conn {
    return &conn{documentStore: documentStore, metadataStore: metadataStore}
}

type conn struct {
    documentStore DocumentStore
    metadataStore MetadataStore
}

var _ docdb.Conn = (*conn)(nil)
```

`conn` holds no state of its own beyond the two stores — no caches, no locks, no
connections. All state lives in the backends. Every `docdb.Conn` method is one of
two kinds:

1. **Pass-through** — forwarded verbatim to whichever single store owns that
   concern.
2. **Orchestrated** — split into ordered calls against *both* stores, with
   rollback wiring.

## Division of labor

The two interfaces are defined in [documentstore.go](documentstore.go) and
[metadatastore.go](metadatastore.go).

| Concern                                   | Owner           |
| ----------------------------------------- | --------------- |
| Raw file bytes, keyed by content hash     | `DocumentStore` |
| Deduplication of identical content        | `DocumentStore` |
| Existence of a document's blobs           | `DocumentStore` |
| Per-file presence check (name + hash)     | `DocumentStore` |
| Company ownership + the company index     | `MetadataStore` |
| Version timestamps and their ordering     | `MetadataStore` |
| Per-version file list + added/mod/removed | `MetadataStore` |
| `CommitUserID`, `CommitReason`            | `MetadataStore` |
| One-genesis-per-document uniqueness       | `MetadataStore` |

The pass-through methods map directly onto this table:

```go
func (c *conn) CompanyIDs(ctx)                   { return c.metadataStore.CompanyIDs(...) }
func (c *conn) DocumentCompanyID(ctx, docID)     { return c.metadataStore.DocumentCompanyID(...) }
func (c *conn) DocumentVersions(ctx, docID)      { return c.metadataStore.DocumentVersions(...) }
func (c *conn) LatestDocumentVersionInfo(ctx, …) { return c.metadataStore.LatestDocumentVersionInfo(...) }
// …etc
```

`DocumentExists` is the one existence question that is **not** a pass-through: it
reports a document that *either* store holds. The two stores are written and
deleted one after the other, and a `MetadataStore` can be populated on its own by
a migration that has not copied the file content over yet, so a document can
exist as metadata without a single stored object. Every other method keyed by a
document already answers for such a document — `DocumentVersions`,
`DocumentCompanyID` and `LatestDocumentVersionInfo` return its metadata,
`DeleteDocument` deletes it, and `RestoreDocument` exists to repair it — so
reporting it as non-existent made a caller guarding on `DocumentExists` skip
exactly the half-written document it has to repair. The `MetadataStore` has no
existence method of its own, so `conn` asks `DocumentVersions` and reads
`ErrDocumentNotFound` as the negative answer.

`RestoreDocument` and `CreateDocument` keep asking
`documentStore.DocumentExists` directly, because what they decide from that
answer is whether any *file content* is there.

## How the two halves map together

The link between metadata and content is the **content hash**. The
`MetadataStore` records, per version, a `map[filename]FileInfo` where each
`FileInfo` carries the file's content hash. The `DocumentStore` stores the bytes
under that same hash. Neither store references the other directly — the hash is
the only join key.

```
MetadataStore (Postgres)                 DocumentStore (S3)
─────────────────────────                ──────────────────────────────
version 2024-11-15_09:00                 object  <docID>/invoice.pdf/<hashA>
  invoice.pdf → FileInfo{hash: A} ──────▶ object  <docID>/data.json/<hashB>
  data.json   → FileInfo{hash: B} ──────▶
                                          (bytes deduplicated by hash:
version 2024-11-15_14:30                   an unchanged file across two
  invoice.pdf → FileInfo{hash: A} ──────▶  versions points at one object)
  data.json   → FileInfo{hash: C} ──────▶ object  <docID>/data.json/<hashC>
```

Two consequences fall out of this:

- **The metadata is authoritative for "what files a version has."** To read a
  version, `conn` first asks the `MetadataStore` for the version's `FileInfo`
  set, extracts the hashes, then asks the `DocumentStore` for exactly those
  hashes. The content store is never enumerated to *discover* a version's files.
- **Content is shared across versions.** Because an unchanged file keeps the same
  hash, successive versions point at the same blob. This is why deleting a version
  can never blindly delete its files' blobs — a sibling version may still
  reference them (see *Deletion* below).

### Reading a version (orchestrated read)

`DocumentVersionFileProvider` and `ReadDocumentVersionFile` both follow the
metadata-first pattern:

```go
func (c *conn) DocumentVersionFileProvider(ctx, docID, version) (FileProvider, error) {
    versionInfo, err := c.metadataStore.DocumentVersionInfo(ctx, docID, version) // 1. authoritative file set
    // …collect hashes from versionInfo.Files…
    return c.documentStore.DocumentHashFileProvider(ctx, docID, hashes)          // 2. resolve hashes to blobs
}
```

`ReadDocumentVersionFile` is the single-file variant: look up the filename in
`versionInfo.Files` to get its hash, then `ReadDocumentHashFile(docID, filename,
hash)`. A filename absent from the metadata returns `ErrDocumentFileNotFound`
before the content store is touched.

## Writing: two stores, no shared transaction

There is no cross-store transaction, so `conn` enforces a strict **order plus
compensating rollback**. The ordering and the rollback are the whole reason this
design is correct; each write method below is built around them.

### `CreateDocument` (genesis version)

[conn.go](conn.go) `CreateDocument`:

1. **Validate** version, non-empty file set, non-nil callback.
2. **Existence guard:** `documentStore.DocumentExists(docID)`. If blobs already
   exist, return `ErrDocumentAlreadyExists` *before* registering any rollback.
   This guard is what later licenses the rollback to delete blobs — it proved the
   store held nothing for this `docID` beforehand. (The guard checks the
   *documentStore*, not the metadataStore, so copying into a fresh content store
   that reuses a populated metadata store is still allowed — see
   *versions-exist mode*.)
3. **Write blobs:** `documentStore.CreateDocumentVersion` returns a `FileInfo`
   (name, size, hash) per file. These are reused directly so the files are not
   re-read or re-hashed.
4. **Write metadata:** `metadataStore.CreateDocumentVersion` with
   `PreviousVersion == nil` (genesis) and every file recorded as added.
5. **Commit callback:** `onNewVersion(versionInfo)`. If it errors or panics, the
   whole create is rolled back.

The deferred rollback is deliberately asymmetric about the *already-exists* case:

- **Blobs:** delete the whole document's blobs (a partial blob write may have
  stored objects but returned no `FileInfo`s) — *except* when the metadata insert
  failed with `ErrDocumentAlreadyExists`. That error means a concurrent writer won
  the one-genesis-per-document race and the content-addressed objects now under
  `docID` are *identical bytes shared with that winner*; deleting them would
  corrupt the winner, so they are left in place.
- **Metadata:** delete only the single genesis version this call inserted, and
  only if `versionInfo != nil` (it was actually inserted). `DeleteDocument` would
  wipe unrelated pre-existing versions; deleting `version` after a failed insert
  would wipe a colliding pre-existing version. A not-found result is ignored so a
  spurious not-found is never joined onto the real cause.

### `AddDocumentVersion` (append to existing document)

[conn.go](conn.go) `AddDocumentVersion`:

1. **Validate** IDs and callbacks; fetch `LatestDocumentVersionInfo` from
   metadata.
2. Build a `FileProvider` over the previous version's hashes so the user callback
   can read the prior files.
3. **Run `createVersion`** (wrapped to recover panics) to get the new version's
   `WriteFiles` / `RemoveFiles` / optional new company ID. Enforce the returned
   version is strictly *after* the latest.
4. Compute the **resulting full file set** (previous − removed + written) and
   reject removing *all* files — every version must keep at least one. Derive
   the **added/modified/removed** lists from it with `VersionInfo.SetFileDeltas`
   against the previous version's file set, so they match every other
   implementation: a file rewritten with byte-identical content is not a
   modification, and removing a file the previous version did not have removes
   nothing. The full set is passed to the metadata store as `Files` so it does
   not re-derive the carry-forward set.
5. **Write metadata first**, then **write blobs**. (Note the order is the
   opposite of `CreateDocument`: here the document already exists, so the metadata
   row is the thing that defines the new version, and it is written first.)
6. **Commit callback.** If the blob write or the callback fails,
   `rollbackNewVersion` runs.

`rollbackNewVersion` is the subtle part. It does **not** delete the new version's
added/modified hashes directly — those may be shared with sibling versions.
Instead it calls `metadataStore.DeleteDocumentVersion`, which returns the precise
set of hashes referenced *only* by the version being removed, and deletes exactly
those blobs. If the metadata delete itself fails, the safe hash set is unknown, so
the blobs are intentionally left rather than risk deleting shared content.

### `RestoreDocument` (rebuild from a `HashedDocument` backup)

[conn.go](conn.go) `RestoreDocument` replays each version of an
in-memory backup. It supports two modes:

- **`recreate=true`** — delete any existing document first, then rebuild. This is
  **not atomic** with respect to the pre-existing document: the delete happens up
  front and the rollback only undoes what this call created, so a mid-restore
  failure leaves the document absent until retried. Safe for the `SyncDocument`
  flow where the source still holds the data.
- **`recreate=false`** — additive merge: create if missing; otherwise keep
  versions that are fully stored and write what is missing, refusing merges
  that would fork the chain (`docdb.ErrDocumentChanged`) or add a second
  version without a predecessor (`docdb.ErrDocumentAlreadyExists`). The company
  check is `docdb.CheckRestoreCompanyID`, which compares the stored company
  against the one the backup names for the destination's own latest version, so
  a backup whose newer versions move the document is restored as that move
  rather than refused as a mismatch. A real mismatch aborts without changes.

A version is only skipped when the `MetadataStore` holds it **and** the
`DocumentStore` holds every one of its files, which `versionsFullyStored` checks
with a single `DocumentHashFilesExist` call for all candidate files of the
document. Skipping on the `MetadataStore`'s version list alone is wrong whenever
the two stores were not populated together — copying into a fresh `DocumentStore`
that reuses a `MetadataStore` already holding every version (see
`pgstore.ContextWithMetadataStoreVersionsExist`) is exactly that case: an
interrupted copy leaves the document with some files written, and every version
would look like it had already been restored. A version whose metadata exists but
whose files do not gets its files written; the duplicate metadata insert that a
non-verifying store rejects is expected there and does not fail the restore, and
that version stays out of the rollback because this call did not create it.

Skipping is decided on a version's files being present, never on the stored
record of them being right, so a restore under
`docdb.ContextWithFileContentWinsOverVersionInfo` must not be resumed with
`recreate=false`. The correction that mode exists for runs per version in
`metadataStore.CreateDocumentVersion`, which a skipped version never reaches:
after a partial run, a version whose files were all written by a neighbouring
version is skipped on every rerun and keeps its stale record while the restore
reports success. Repeat such a run with `recreate=true`, which clears the
skipping — at the cost of deleting the document from the destination
`DocumentStore` first, and not atomically.

For middle versions it calls `metadataStore.CreateDocumentVersion` **directly**
(not `conn.AddDocumentVersion`) so the strictly-after ordering check is bypassed —
restoring versions out of "latest" order is expected. It diffs each version
against the *backup's* predecessor (not the DB's latest) to compute
added/modified/removed, and passes the version's authoritative full file set as
`Files`. A rollback drops the whole document if it was created fresh here;
otherwise it removes the versions created during the call (newest first) and the
file content this call uploaded, and nothing else.

Four rules make that "nothing else" true:

- **The versions go through `metadataStore.DeleteDocumentVersion`, not
  `conn.DeleteDocumentVersion`.** The composite one also deletes the hashes the
  removed version alone references, and a version this call created can reference
  content it never wrote — files the `DocumentStore` already held, which is
  exactly why nothing was uploaded for it.
- **`pgstore` preserves predecessor links that predate the merge.** Start
  with `v1 → v4`, delete `v1`, then merge a backup containing only `v0`.
  `v4` still names `v1` as its predecessor. A second merge of `v0 → v1 → v5`
  inserts `v1` but fails because `v4` and `v5` would both follow `v1`.
  An ordinary delete of `v1` would make `v4` point to `v0`. Rollback leaves
  it pointing to `v1`.

  When a merge inserts a version with a predecessor into a document that
  already has versions, `pgstore` checks whether the insert relinked a
  successor. If it did, rollback undoes that change. Otherwise, one indexed
  query in the same transaction checks whether a successor already points
  to the inserted version. If so, rollback skips relinking only versions
  listed at the start of the merge. It still relinks a version another
  writer appended in the meantime. The record travels in the context
  ([`internal/rollbackctx`](internal/rollbackctx/rollbackctx.go)), so other
  `MetadataStore` implementations keep their existing behavior.
- **The content is deleted by name *and* hash**, through
  `DocumentHashFilesExist`'s mirror `DeleteDocumentHashFiles`. A hash does not
  identify one object: a document holding the same bytes under two names holds
  two, so a restore that uploads `b.txt` with the content of an already-stored
  `a.txt` shares its hash, and a hash-only delete would take both.
- **A failed metadata delete stops the content delete.** A version that is still
  committed while its content is gone cannot be told apart from corruption by any
  reader. An orphaned object can: the presence check of the next restore finds
  it, and a content-addressed write of the same bytes overwrites it.

### Deletion

```go
func (c *conn) DeleteDocument(ctx, docID) {
    c.metadataStore.DeleteDocument(...)   // metadata first
    c.documentStore.DeleteDocument(...)   // then all blobs under the docID prefix
}

func (c *conn) DeleteDocumentVersion(ctx, docID, version) {
    leftVersions, hashesToDelete, _ := c.metadataStore.DeleteDocumentVersion(...) // returns the safe-to-delete hashes
    c.documentStore.DeleteDocumentHashes(ctx, docID, hashesToDelete)              // delete only those
}
```

The metadata store is the authority on which hashes are safe to delete:
`DeleteDocumentVersion` removes the version row and returns the hashes that no
remaining version references. Only those blobs are deleted, so shared content
survives.

In `pgstore`, `DeleteDocumentVersion` removes the version and relinks its
successor in one transaction, using a savepoint if the caller already has a
transaction. If relinking fails or is interrupted, the version stays in place.
This applies to ordinary deletes and to rollback during a restore. Blob
deletion happens separately.

`DeleteDocumentHashes` matches on the hash alone and therefore removes every
file with that content, whatever its name — which is what removing a version's
content needs. `DeleteDocumentHashFiles` matches `Name` and `Hash` together, for
a caller undoing exactly the files it wrote. Picking the wrong one is how a
rollback deletes an object it never created.

## Ordering & rollback summary

The recurring rule across every orchestrated write:

- **Pick an order** — for genesis, blobs-then-metadata (metadata uniqueness is the
  commit point); for append, metadata-then-blobs (the metadata row defines the
  version).
- **Guard before you can clean up** — `CreateDocument`'s existence check is what
  makes deleting blobs on rollback safe.
- **Roll back only what you can prove is yours.** Two different questions, two
  different deletes. Removing a *version's* content is a hash question — ask the
  metadata store which hashes no remaining version references and delete those
  with `DeleteDocumentHashes`. Undoing your *own uploads* is a name-and-hash
  question — a document can hold the same bytes under two names, so record what
  you wrote as `(name, hash)` pairs and delete them with
  `DeleteDocumentHashFiles`. Using the first for the second deletes an object the
  caller never wrote.
- **Never let cleanup mask the cause** — rollback errors are `errors.Join`ed onto
  the original error, and expected not-found results are ignored.

Because content is deduplicated by hash, the dangerous mistake everywhere is
deleting a blob another version still points at; the rollback code is shaped
entirely around avoiding it.

## `versions-exist` copy mode (`pgstore`)

`pgstore.ContextWithMetadataStoreVersionsExist(ctx)` switches the metadata store
into a **check-only** mode that inserts and deletes nothing, for copying a
document's blobs into a *new* `DocumentStore` while *reusing* the shared Postgres
metadata:

- `CreateDocumentVersion` inserts nothing; it verifies the already-stored version
  matches what it would have inserted (error if missing or any field differs).
  The one thing it may still write is the record of an existing version's files,
  and only under `docdb.ContextWithFileContentWinsOverVersionInfo` — see below.
- `DeleteDocument` / `DeleteDocumentVersion` delete nothing; they verify existence
  and still report the `leftVersions` / hashes a real delete would, so the
  `conn` rollback can clean up the *content* store.

This is exactly why `CreateDocument`'s existence guard targets the
`documentStore` and not the `metadataStore`: with a fresh content store and a
populated metadata store, the document "exists" in metadata but not in blobs, and
the copy must be allowed to proceed.

### The one write: correcting a stale file record

A context that also carries `docdb.ContextWithFileContentWinsOverVersionInfo`
turns the check of a version's *file content record* into a correction.
`ReadHashedDocument` under that mode reads a file whose recorded size or hash
disagrees with its bytes and takes the bytes as the truth, and this store holds a
second record of those same files — written, for a document whose versions were
mirrored here from the source store, from the same stale version info. Without
the correction the read that was just fixed one layer up is refused here: the
same document, one layer down.

So `CreateDocumentVersion` writes instead of erroring when what differs is only
that record — the files' sizes and hashes, and the added/modified/removed lists
derived from the hashes — and logs what it overwrote next to what replaced it.
Anything else is still refused, a different file set above all: a file only one
side has is content invented or dropped, not a stale record of content that is
there. The gate is derived from `docdb.VersionInfo.Equal` rather than restating
its field list, so a field added to `VersionInfo` later cannot silently stop
being compared.

A correction is committed when it is made, not when the restore that triggered it
finishes, and the rollback cannot take it back: it undoes a version through
`DeleteDocumentVersion`, which deletes nothing in this mode. Wrap the restore in
your own transaction if the corrections have to be undone with it. The root
[README](../README.md#blob-only-migration-versions-exist-mode) has the rest of
what an operator needs before running a migration this way.

## Concurrency

`conn` itself is stateless and adds no locking — concurrency safety is delegated
to the backends. The `MetadataStore`'s one-genesis-per-document unique constraint
is the serialization point for concurrent `CreateDocument` calls on the same
`docID`: the loser receives `ErrDocumentAlreadyExists`, and (as described above)
its rollback deliberately leaves the shared, content-addressed blobs in place
rather than corrupting the winner's document.

Concurrent `AddDocumentVersion` calls are serialized the same way, by the chain
itself. `AddDocumentVersion` reads the latest version, carries its file set
forward, applies its own changes and inserts — so two callers doing that at once
both build their result from the same predecessor, and whichever inserts second
writes a file set that never saw the first one's changes. Nothing about that
second insert looks wrong on its own: its version timestamp is unique and it is
not a genesis. A document's versions are a chain, so a version has at most one
successor, and a `MetadataStore` must refuse a second version naming an
already-used `PreviousVersion` with `docdb.ErrDocumentChanged` — the optimistic
concurrency conflict the type was declared for. The loser redoes its work from
the new latest version. `pgstore` enforces this with the unique index
`document_version_one_successor_per_version_idx` on `(document_id, prev_version)`;
for concurrent appends `localfsdb` needs no equivalent because it serializes
writers per document with a mutex, which `storeconn` cannot do — its writers are
separate processes sharing Postgres and S3 (for merge-restores, `localfsdb`
checks the stored predecessor links itself).

The one existing version that may be re-chained onto a new one is the successor
named by `CreateDocumentVersionInput.RelinkSuccessor`, and only `RestoreDocument`
names one, to undo the relink `DeleteDocumentVersion` performed when the version
being restored was removed. It is named rather than found because no property of
the stored rows identifies it: adopting whichever version chains off the same
predecessor and sorts later would capture exactly the concurrent append that has
to be refused, and version timestamps do not order the inserts either — a
`CreateVersionFunc` stamps its version when it starts, so a slower writer can
hold the earlier timestamp.

For `pgstore`, avoid overlapping restores and other writes to the same document.
The [transaction for a single deletion](#deletion) does not cover the whole
restore. Overlapping writes can still change predecessor links or leave versions
with missing files. In particular, rollback identifies versions by their
millisecond timestamps. If another writer replaces a successor with a different
version at the same timestamp, rollback can preserve the old link on the
replacement.

The rollback deletes by timestamp too. If another writer replaces a version
that the restore inserted with a different one at the same timestamp, the
rollback can delete the replacement.

`DeleteDocument`, `DeleteDocumentVersion` and `SetDocumentCompanyID` lock all
stored versions of the document in version order first, so these calls wait for
each other. Two cases can still deadlock, and Postgres then rolls back one of the
calls:

- `RestoreDocument` runs in a transaction of the caller and fails while another
  writer changes the same document.
- A deleted first version is restored while two other writers change the document.

If the call that Postgres rolls back was part of a restore's rollback, the
version the restore inserted stays stored, possibly without its files. Roll back
your own transaction if `RestoreDocument` returns an error in it.

## Read-only wrapping

Wrap the result of `New` with `docdb.ReadonlyConn` to get a connection whose write
methods return `docdb.ErrReadonly` without touching either store; reads pass
through. See the root [README](../README.md#read-only-connections).
