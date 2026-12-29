# go-docdb

Copyright (c) 2026 by DOMONDA GmbH

`go-docdb` is an immutable versioned document store. Documents are identified by a UUID and owned by a company UUID. Each document has one or more versions, identified by a `VersionTime` timestamp. Versions are immutable once committed — modifying a document always creates a new version.

## Architecture

The package provides two ways to create a `Conn`:

### 1. Single-store: `localfsdb.Conn`

`localfsdb.NewConn(documentsDir, companiesDir)` stores both file contents and metadata together as a directory hierarchy on the local filesystem. See [localfsdb/README.md](localfsdb/README.md) for full details.

### 2. Split-store: `storeconn.New(DocumentStore, MetadataStore)`

`storeconn.New` composes a separate `DocumentStore` (file contents) and `MetadataStore` (version metadata):

- **`DocumentStore`**: stores and retrieves file content by content hash. Implemented by the `storeconn/s3store` subpackage.
- **`MetadataStore`**: stores and queries version metadata (company, user, reason, file lists). Implemented by the `storeconn/pgstore` subpackage.

> **Note (external data assumption):** when a version's complete file set is not supplied explicitly, `pgstore` reconstructs it from the predecessor plus that version's added/modified/removed lists; the initial (genesis) version has no predecessor, so its full set comes entirely from `added_files`. That an initial version's `added_files` actually holds the document's complete initial file set is a fact of the deployed system that populated the `document_version` table — it is assumed here, and is neither enforced nor verifiable from this repository.

### Global connection

The package maintains a global `Conn` configured once at startup:

```go
docdb.Configure(conn)      // set the global connection
docdb.GetConn()            // retrieve it
```

All package-level functions (e.g. `docdb.CreateDocument(...)`) delegate to the global connection. `Configure` panics if `conn` is nil, and the global connection is guarded by an `RWMutex` so `Configure` and `GetConn` are safe to call concurrently.

## Core Types

### `VersionTime`

A UTC timestamp truncated to millisecond precision, used to identify a document version. Format: `2006-01-02_15-04-05.000`.

```go
v := docdb.NewVersionTime()                          // current time
v, err := docdb.VersionTimeFromString("2024-11-15_09-00-00.000")
err = v.Validate()  // returns error for zero value
v.After(other), v.Before(other), v.Equal(other)
```

Implements `database/sql.Scanner`, `driver.Valuer`, and `encoding.TextMarshaler`/`TextUnmarshaler`.

A version timestamp must only reach SQL as a `VersionTime`: it truncates to milliseconds, while a PostgreSQL `timestamp(3)` column rounds, so inserting the raw `time.Time` a version was derived from can store it one millisecond after the version everywhere else.

### `VersionInfo`

Metadata for a single document version:

```go
type VersionInfo struct {
    CompanyID    uu.ID
    DocID        uu.ID
    Version      VersionTime
    PrevVersion  *VersionTime  // nil if first version
    CommitUserID uu.ID
    CommitReason string

    Files         map[string]FileInfo  // all files and their hashes in this version
    AddedFiles    []string             // files new in this version
    RemovedFiles  []string             // files removed from previous version
    ModifiedFiles []string             // files changed from previous version
}
```

`vi.SetFileDeltas(prevFiles map[string]FileInfo)` derives the three change lists by comparing `vi.Files` against the previous version's files (pass `nil` for the first version). Every implementation uses it, so the lists of a document copied from one `Conn` to another match the ones already stored.

`vi.ChangesNothing(prev *VersionInfo, companyID uu.ID)` reports whether committing `vi` after `prev` would record no change at all — the same file set *and* the same company — which every implementation rejects with `ErrNoChanges`. A version with the same files as its predecessor is still a change when it names another company: that is how a document is moved between companies.

### `FileInfo`

```go
type FileInfo struct {
    Name string
    Size int64
    Hash string   // Dropbox-compatible content hash (64 hex characters)
}
```

File content is identified by a Dropbox-compatible content hash (see `ContentHash(data []byte) string`).

### `FileProvider`

Read-only interface for accessing files within a version:

```go
type FileProvider interface {
    HasFile(filename string) (bool, error)
    ListFiles(ctx context.Context) ([]string, error)
    ReadFile(ctx context.Context, filename string) ([]byte, error)
}
```

Helper constructors:
- `DirFileProvider(dir)` — backed by a filesystem directory, skipping hidden entries and sub-directories
- `NewFileProvider(files ...fs.FileReader)` — backed by in-memory file readers
- `ExtFileProvider(base, extFiles...)` — extends a base provider with additional files
- `RemoveFileProvider(base, filenames...)` — wraps a base provider and hides named files
- `SingleMemFileProvider(file)` — single in-memory file
- `ReadMemFile(ctx, provider, filename)` — reads a file from a provider as `fs.MemFile`
- `TempFileCopy(ctx, provider, filename)` — reads a file to a temp file on disk

## `Conn` Interface

```go
type Conn interface {
    DocumentExists(ctx, docID) (bool, error)
    CompanyIDs(ctx) (uu.IDSlice, error)
    CompanyDocumentIDs(ctx, companyID) (uu.IDSlice, error)

    DocumentCompanyID(ctx, docID) (companyID, error)
    SetDocumentCompanyID(ctx, docID, companyID) error

    DocumentVersions(ctx, docID) ([]VersionTime, error)
    LatestDocumentVersion(ctx, docID) (VersionTime, error)
    DocumentVersionInfo(ctx, docID, version) (*VersionInfo, error)
    LatestDocumentVersionInfo(ctx, docID) (*VersionInfo, error)
    DocumentVersionFileProvider(ctx, docID, version) (FileProvider, error)
    ReadDocumentVersionFile(ctx, docID, version, filename) ([]byte, error)

    CreateDocument(ctx, companyID, docID, userID, reason, version, files, onNewVersion) error
    AddDocumentVersion(ctx, docID, userID, reason, createVersion, onNewVersion) error
    AddMultiDocumentVersion(ctx, docIDs, userID, reason, createVersion, onNewVersion) error

    DeleteDocument(ctx, docID) error
    DeleteDocumentVersion(ctx, docID, version) (leftVersions []VersionTime, error)

    RestoreDocument(ctx, doc, recreate) error
}
```

### Read-only connections

`ReadonlyConn` wraps any `Conn` to hand out a read-only view. Read methods pass through to the wrapped connection; every write method returns the `ErrReadonly` sentinel without touching the underlying connection.

```go
ro := docdb.ReadonlyConn(conn)

info, err := ro.LatestDocumentVersionInfo(ctx, docID) // forwarded to conn
err = ro.DeleteDocument(ctx, docID)                   // returns ErrReadonly
```

The write methods (`SetDocumentCompanyID`, `CreateDocument`, `AddDocumentVersion`, `AddMultiDocumentVersion`, `DeleteDocument`, `DeleteDocumentVersion`, `RestoreDocument`) return an error that names the document they refused and wraps `ErrReadonly`. Test for it with `errors.Is(err, docdb.ErrReadonly)`.

## Creating and Versioning Documents

### Creating a document

```go
files := []fs.FileReader{fs.NewMemFile("invoice.pdf", pdfData)}

var versionInfo *docdb.VersionInfo
err := conn.CreateDocument(
    ctx,
    companyID,
    docID,
    userID,
    "initial upload",
    docdb.NewVersionTime(),
    files,
    docdb.CaptureNewVersionInfo(&versionInfo),
)
```

If `onNewVersion` returns an error or panics, the entire document creation is atomically rolled back.

### Adding a version

`AddDocumentVersion` uses a `CreateVersionFunc` callback that receives the previous version and its files, and returns a `CreateVersionResult`:

```go
type CreateVersionResult struct {
    Version      VersionTime     // must be after previous version
    WriteFiles   []fs.FileReader // files to add or overwrite
    RemoveFiles  []string        // filenames to remove
    NewCompanyID uu.NullableID   // optional: change the owning company
}
```

If `createVersion` or `onNewVersion` returns an error or panics, the version creation is rolled back. Returns `ErrNoChanges` if the resulting file set is identical to the previous version *and* the version does not change the company. A version that only changes the company is how a document is moved between companies and is not a change-less version.

**Convenience helpers for common cases:**

```go
// Add or overwrite files (no removals)
err := conn.AddDocumentVersion(ctx, docID, userID, "added OCR result",
    docdb.CreateVersionWriteFiles(fs.NewMemFile("ocr.json", data)),
    docdb.CaptureNewVersionInfo(&versionInfo))

// Remove files
err := conn.AddDocumentVersion(ctx, docID, userID, "removed attachment",
    docdb.CreateVersionRemoveFiles("attachment.pdf"),
    docdb.CaptureNewVersionInfo(&versionInfo))
```

### Moving a document between companies

A document belongs to the company of its **latest version**. Move it by committing a version that names the new company in `CreateVersionResult.NewCompanyID`:

```go
err := conn.AddDocumentVersion(ctx, docID, userID, "moved to acquiring company",
    func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
        return &docdb.CreateVersionResult{
            Version:      docdb.NewVersionTime(),
            NewCompanyID: newCompanyID.Nullable(), // no file changes needed
        }, nil
    },
    docdb.CaptureNewVersionInfo(&versionInfo))
```

The move is a version like any other, which is the point: it is recorded in the document's history, with a commit user and a reason, instead of changing the owner behind it. Four consequences follow.

**A move needs no file changes.** A version that changes nothing but the company is a change, so it does not return `ErrNoChanges` (see `VersionInfo.ChangesNothing`). Files can change in the same version if you want them to.

**Ownership follows the latest version.** `DocumentCompanyID` returns the company of the latest version, and `CompanyDocumentIDs` lists a moved document under its new company only — never under both, and no longer under the previous one, even though the versions committed before the move still name it. Deleting the latest version of a moved document hands it back to the company of the version that becomes the latest one.

**Backups carry the move.** Each `HashedVersion` has its own `CompanyID` (`uu.IDNil` means "inherit the document's"), so `ReadHashedDocument` → `RestoreDocument` and `SyncDocument` reproduce the move history rather than filing every version under the current company. Look a version's company up with `backup.VersionCompanyID(v)`. An additive restore compares companies with `CheckRestoreCompanyID`, which is what lets a backup whose newer versions move the document be restored *as* that move — see [Backup & Restore](#backup--restore).

**`SetDocumentCompanyID` is the other way, and the discouraged one.** It rewrites the owner without committing a version, leaving no record of who moved the document or why, and a company marker that no version names. Prefer the version route; reach for `SetDocumentCompanyID` only to repair an owner that is already wrong.

Under `routerconn`, a move to a company that resolves to a *different* backend is refused rather than committed on the backend the document is on — via `SetDocumentCompanyID`, via a version naming `NewCompanyID`, and via a restore. Carrying a document to another backend is a migration (copy every version, delete the original), not a company change.

### Adding a version to multiple documents atomically

```go
err := conn.AddMultiDocumentVersion(ctx, docIDs, userID, reason, createVersion, onNewVersion)
```

Documents with no file changes are silently skipped. Returns `ErrNoChanges` only if no document was changed at all. On any error, all already-created versions are rolled back via `DeleteDocumentVersion`.

## Error Types

| Error                        | Description                                        |
| ---------------------------- | -------------------------------------------------- |
| `ErrNoChanges`               | New version has the same files and the same company as the previous version |
| `ErrNotImplemented`          | Operation not supported by this `Conn` implementation |
| `ErrReadonly`                | Write method called on a read-only `Conn`          |
| `ErrDocumentNotFound`        | No document with the given ID; also matches `os.ErrNotExist`, `sql.ErrNoRows`, `errs.ErrNotFound`. Only a document that is genuinely absent: a store that could not be read propagates the underlying error instead |
| `ErrDocumentFileNotFound`    | File not found in the version                      |
| `ErrDocumentVersionNotFound` | Version not found for the document                 |
| `ErrDocumentAlreadyExists`   | `CreateDocument` called for an existing document ID, or a `RestoreDocument` merge (`recreate=false`) whose missing first version would add a second version without a predecessor (retrying returns the same error; use `recreate=true` to replace) |
| `ErrVersionAlreadyExists`    | Version timestamp already in use                   |
| `ErrDocumentChanged`         | Another version already names the same predecessor: on `AddDocumentVersion`, an optimistic concurrency conflict where you can redo the work from the new latest version; on a `RestoreDocument` merge (`recreate=false`), a missing version would fork the chain (retrying does not help; use `recreate=true` to replace) |
| `ErrPathConflict`            | Filesystem path conflict in `localfsdb`            |

Use `errs.Has[ErrDocumentNotFound](err)` (from `github.com/domonda/go-errs`) to test for a specific error type.

A not-found error means the document is known not to be there. A backend that
could not be asked at all — a permission change, an I/O error, a stale NFS
handle — returns that failure instead, so a caller that treats not-found as
"nothing here, carry on" cannot act on an absence that was never established.
The same holds for `DocumentExists`: `(false, nil)` is a positive answer, and
an unreadable backend returns `(false, err)`.

The one failure this cannot distinguish is a cleanly unmounted volume: the
mount point is left behind as an empty directory, so paths under it are absent
rather than unreadable. A store that must survive that needs its own liveness
marker.

## Utility Functions

```go
// Copy all version files of a document to a backup directory
destDocDir, err := docdb.CopyDocumentFiles(ctx, conn, docID, backupDir, overwrite)

// Copy all documents of a company to a backup directory
docDirs, err := docdb.CopyAllCompanyDocumentFiles(ctx, conn, companyID, backupDir, overwrite)

// Resolve a deleted version to the next available version
validVersion, err := docdb.SubstituteDeletedDocumentVersion(ctx, docID, deletedVersion)
```

## Backup & Restore

`HashedDocument` is an in-memory snapshot of a complete document — every version, with file content keyed by content hash:

```go
// Snapshot a document (verifies every file's size and content hash against VersionInfo)
backup, err := docdb.ReadHashedDocument(ctx, conn, docID)

// Validate a HashedDocument before passing it on
err = backup.Validate()

// Restore a document from a HashedDocument backup
err = conn.RestoreDocument(ctx, backup, recreate)
```

`ReadHashedDocument` refuses a document whose file bytes disagree with the size or content hash recorded for them in the `VersionInfo`. `docdb.ContextWithFileContentWinsOverVersionInfo(ctx)` downgrades that refusal to a logged error and reads the file as it is in storage:

```go
// Migrate a store whose old version info records sizes its files no longer have
ctx = docdb.ContextWithFileContentWinsOverVersionInfo(ctx)
err := docdb.SyncDocument(ctx, srcConn, destConn, docID, recreate)
```

The bytes in storage are what the result is built from either way — a `HashedDocument` keys its content by the hash of what was actually read, and `RestoreDocument` derives the `FileInfo` it writes from those bytes — so the restored copy gets metadata that matches its files. Nothing is written back to the source store; the `Conn` interface has no operation for it. The mode covers only the recorded size and hash of a file that exists on both sides. A file in storage that the version info does not track, or a tracked file that is not in storage, is still an error: taking either side as the truth there invents or drops file content instead of correcting a record of it.

A destination store that keeps a record of the same files applies the mode to that record too, because reading the file is only half of a migration. `storeconn/pgstore` in versions-exist mode verifies a restored version against the `docdb.document_version` rows it holds, and for a document mirrored into Postgres from the source store those rows were written from the same stale version info — so without this the corrected read is refused one layer down instead. Under the mode it corrects the stored sizes, hashes and file deltas of that version. A stored version that differs in anything else, a different file set above all, is still refused.

Four things an operator has to know before running a migration under this mode:

- **Each correction is committed when it is made**, not when the restore finishes. `RestoreDocument` opens no transaction of its own, and its rollback undoes a version through `DeleteDocumentVersion`, which deletes nothing in versions-exist mode. A restore that fails at a later version leaves the earlier corrections in place. That state is not worse than the one before them — the record they replaced named a content hash the blob store did not hold either — and a rerun repairs it. Wrap the restore in your own transaction if you need the corrections to be undone with it.
- **Repeat an interrupted run with `recreate=true`.** A merge-restore (`recreate=false`) skips a version whose files are all already present in the destination's `DocumentStore`, and a skipped version never reaches the metadata store, so its record is never corrected. After a partial run, a version whose files happen to have been written by a neighbouring version is skipped on every rerun and keeps its stale record while the sync reports success. What that leaves is worse than one stale row once the version after it was corrected: the two versions then record different hashes for the same unchanged file while the change lists still say it was not modified, so the history contradicts itself. Note what the remedy costs: `recreate=true` deletes the document from the destination `DocumentStore` before rewriting it, and not atomically, so a rerun that fails again leaves the document absent there until the next one.
- **The destination half applies in versions-exist mode only.** A destination `MetadataStore` that really inserts refuses a version it already holds whose stored files differ, whatever the context says. Set both `pgstore.ContextWithMetadataStoreVersionsExist` and `docdb.ContextWithFileContentWinsOverVersionInfo`, or the corrected read is refused by the destination instead.
- **Never point the mode at a source that resolves its own files through the `MetadataStore` being corrected.** A `storeconn` addresses a blob by the hash its `MetadataStore` records, so a source sharing that store with the destination — the very setup versions-exist mode is for — stops being able to read the file the moment its hash is corrected. The mode is for a source that keeps its own record of its files, `localfsdb` above all. Give the source its own `MetadataStore` otherwise.

`Validate` enforces two version invariants: every version has at least one file, and the latest version names the document's current `CompanyID`. It deliberately does **not** reject a version whose files and company are identical to its predecessor's. Creating one is refused where versions are created (`AddDocumentVersion` returns `ErrNoChanges`), but a stored document can end up holding one anyway — `DeleteDocumentVersion` removing the middle of `v0(F), v1(G), v2(F)` leaves two adjacent versions with the same files. Since every `RestoreDocument` starts by validating, rejecting such a document here would not undo it; it would only make it impossible to back up, sync or migrate. A backup has to be able to represent what a store actually holds.

Each version carries its own company, so a document that was moved between companies is restored with its move history instead of having every version filed under its current company:

```go
// The company that owned the document at that version: the version's own
// CompanyID, or the document's if the version does not name one.
companyID := backup.VersionCompanyID(versionTime)
```

`HashedVersion.CompanyID` may be left `uu.IDNil`, which means the version inherits `HashedDocument.CompanyID` — so a backup of a document that was never moved can leave it unset everywhere. `Validate` requires the latest version to name `HashedDocument.CompanyID`, because that is the company the document is owned by and listed under.

`recreate` controls how an existing document on the target conn is handled:

- `recreate=true` — replace: if the document already exists it is deleted first, then recreated entirely from the backup. The on-disk `CompanyID` after the call equals `backup.CompanyID`.
- `recreate=false` — additive merge: the document is created if missing; otherwise a backup version is kept as-is only when it is already stored **with all of its files**, and missing versions or files are written unless inserting them would break the version chain. A merge that would give any version a second successor returns `ErrDocumentChanged`, and one whose missing first version would add a second version without a predecessor returns `ErrDocumentAlreadyExists`, leaving the document unchanged (retrying returns the same error; use `recreate=true` to replace, which loses versions only the target has). An implementation split into a metadata and a file store must not decide this from the metadata alone — existing version metadata does not prove the files were ever written. Versions on the target that the backup does not have are kept as-is.

With `pgstore`, avoid [concurrent writes to the same document](storeconn/README.md#concurrency) during a merge. Overlapping writes can still change predecessor links or leave files missing if the merge fails.

The company check for `recreate=false` is `docdb.CheckRestoreCompanyID(doc, destVersions, destCompanyID)`, which every implementation calls instead of repeating it. It compares the target's current company against the company the backup names *for the target's own latest version*, and against `backup.CompanyID` only when the backup does not have that version. Comparing the two current companies instead would refuse a backup whose newer versions move the document — which is the restore of a move — while accepting one that renames the company of versions the target already has. On mismatch the call fails without changing anything.

Backends without restore support return wrapped `ErrNotImplemented`.

To copy a document directly from one `Conn` to another, `SyncDocument` combines `ReadHashedDocument` and `Conn.RestoreDocument`:

```go
// Copy a document with all versions and file content from srcConn to destConn
err := docdb.SyncDocument(ctx, srcConn, destConn, docID, recreate)

// Copy all documents of a company from srcConn to destConn.
// Pass nil for the progress callback, or a func to log progress.
syncedDocIDs, err := docdb.SyncAllCompanyDocuments(ctx, srcConn, destConn, companyID, recreate, continueOnError,
	func(ctx context.Context, docID uu.ID, index, total int) {
		log.Printf("syncing document %d/%d: %s", index+1, total, docID)
	},
)
```

The `recreate` flag has the same meaning as for `RestoreDocument`. When `continueOnError` is true, `SyncAllCompanyDocuments` collects per-document errors and keeps going instead of stopping at the first failure; `syncedDocIDs` always lists the documents that synced successfully. `SyncAllCompanyDocuments` first fetches all document IDs via `srcConn.CompanyDocumentIDs`, then syncs them one after another; the optional `DocProgressCallback` is called before each document with its zero-based `index` and the `total` count so callers can log progress (pass `nil` to skip).

Sync works across any pair of `Conn` implementations, including `localfsdb` and split-store `storeconn` in either direction. Document and company IDs of any UUID version 1-8 are supported on both sides — in particular time-ordered v7 IDs (`uu.IDv7`) are correctly enumerated by `localfsdb`.

## Split-store backends (`storeconn`)

`storeconn.New(documentStore, metadataStore)` builds a `docdb.Conn` from two collaborating backends. The conn owns the orchestration — ordering the two stores' writes, enforcing the "every version keeps at least one file" rule, and rolling back on failure — so each backend only implements storage primitives.

```go
docStore := s3store.NewDocumentStore(bucketName, s3Client) // DocumentStore
metaStore := pgstore.NewMetadataStore()                   // MetadataStore
conn := storeconn.New(docStore, metaStore)
```

### `DocumentStore` — file content by hash

Stores and retrieves file content, keyed by content hash so identical content is deduplicated. The write method returns a `FileInfo` per stored file so the conn can reuse the hash the store computed while writing instead of re-reading the file:

```go
CreateDocumentVersion(ctx, docID, version, files) ([]*docdb.FileInfo, error)
```

It also implements `DocumentExists`, `DocumentHashFilesExist`, `DocumentHashFileProvider`, `ReadDocumentHashFile`, `DeleteDocument`, `DeleteDocumentHashes`, and `DeleteDocumentHashFiles`. `DocumentHashFilesExist(ctx, docID, files)` reports per file, as a map keyed by the passed `FileInfo`s, whether the store holds it under that name and content hash; because the store does not track versions, that batch check is how a caller finds out whether a whole version is present.

The two deletes answer two different questions, and picking the wrong one deletes an object the caller never wrote. `DeleteDocumentHashes(ctx, docID, hashes)` matches on the hash alone and removes every file with that content, whatever its name — which is what removing a whole *version's* content needs. `DeleteDocumentHashFiles(ctx, docID, files)` matches `Name` and `Hash` together, for a rollback undoing exactly the files it uploaded: a document can hold the same bytes under two names, so a hash does not identify one object.

`storeconn/s3store` is the reference implementation; uniqueness of the document ID is enforced by the `MetadataStore`, not here.

### `MetadataStore` — version metadata

Stores and queries version metadata (company, user, reason, file lists, previous version). One method writes a version; the rest are queries plus two deletes:

```go
CreateDocumentVersion(ctx, CreateDocumentVersionInput) (*docdb.VersionInfo, error)
```

`CreateDocumentVersionInput` describes the version to write:

```go
type CreateDocumentVersionInput struct {
    DocID, CompanyID, UserID  uu.ID
    Reason                    string
    NewVersion                docdb.VersionTime
    PreviousVersion           *docdb.VersionTime         // nil => genesis (prev_version NULL)
    AddedFiles, ModifiedFiles []*docdb.FileInfo
    RemovedFiles              []string
    Files                     map[string]docdb.FileInfo  // optional: pre-resolved full file set
    RelinkSuccessor           *docdb.VersionTime         // optional: version to chain onto NewVersion
}
```

- A nil `PreviousVersion` writes the first (genesis) version: `prev_version` is stored as NULL and every passed file is recorded as added.
- A non-nil `PreviousVersion` appends: the store carries that version's files forward, then applies the added/modified/removed deltas.
- `Files`, when set, is the complete resolved file set. The conn passes it from `AddDocumentVersion`/`RestoreDocument` (which already compute it) so the store skips the predecessor lookup and re-derivation. When nil, the store resolves the set itself from `PreviousVersion` plus the deltas.
- `RelinkSuccessor`, when set, names the one already stored version that must be re-chained onto `NewVersion` instead of `PreviousVersion`, because this version is being filled back into the middle of an existing chain rather than appended to its end. `DeleteDocumentVersion` chains a deleted version's successor onto the deleted version's own predecessor, so restoring the removed version has to undo exactly that. Only `RestoreDocument` sets it. A named successor that is not stored, or that no longer chains off `PreviousVersion`, relinks nothing and is not an error.

`CreateDocumentVersion` never reads file content — `AddedFiles`/`ModifiedFiles` already carry the `FileInfo` (name, size, hash) the `DocumentStore` computed. `storeconn/pgstore` is the reference implementation.

Deleting the first version leaves its successor pointing to it. If a merge restores that first version and then fails, [`pgstore` preserves the existing link during rollback](storeconn/README.md#restoredocument-rebuild-from-a-hasheddocument-backup). A custom `MetadataStore` that always relinks the successor on deletion can still change `VersionInfo.PrevVersion` in this case.

A document's versions form a chain, so a version has at most one successor. An implementation must refuse a second version naming an already-used `PreviousVersion` with `ErrDocumentChanged` rather than storing it: that is the optimistic concurrency conflict between two `AddDocumentVersion` calls that read the same latest version, and the loser has to redo its work instead of writing a file set that never saw the winner's change. The two cannot be told apart by their version timestamps — a `CreateVersionFunc` stamps its version when it starts, so the writer that inserts second may hold either one. `pgstore` enforces this with the unique index `document_version_one_successor_per_version_idx` on `(document_id, prev_version)`. An already stored version must be reported as `ErrVersionAlreadyExists`, a duplicate genesis as `ErrDocumentAlreadyExists`, which is how `RestoreDocument` resumes a copy whose metadata was written but whose file content was not.

### Blob-only migration (versions-exist mode)

`pgstore.ContextWithMetadataStoreVersionsExist(ctx)` switches the Postgres `MetadataStore` into versions-exist mode, where it is immutable: it verifies versions instead of inserting them and verifies existence instead of deleting. The one thing it may still write is the record of an existing version's files, and only when the context also carries `docdb.ContextWithFileContentWinsOverVersionInfo` — see the exception below. It exists for one job — copying a document's file blobs to a *different* `DocumentStore` while reusing a `MetadataStore` that already holds the versions (for example moving blobs to a new S3 bucket without rewriting Postgres):

```go
// Same shared Postgres metadata, new blob store.
dest := storeconn.New(newDocStore, sharedMetaStore)

// In versions-exist mode the metadata is read and verified, not inserted or
// deleted (the one exception is noted below).
ctx = pgstore.ContextWithMetadataStoreVersionsExist(ctx)

// Drives newDocStore to write the blobs; verifies each version against the
// shared metadata instead of re-inserting it.
err := docdb.SyncDocument(ctx, srcConn, dest, docID, false)
```

In this mode:

- `CreateDocumentVersion` inserts nothing; it errors if the stored version is missing or any field differs from what it would have written. Under `docdb.ContextWithFileContentWinsOverVersionInfo` a difference that is only the record of the files' content — their sizes and hashes, and the added/modified/removed lists derived from the hashes — is written rather than returned, because that record was written from the same stale version info the read side is correcting. A stored version that differs in anything else, a different file set above all, is still refused.
- `DeleteDocument` / `DeleteDocumentVersion` delete nothing; they verify existence (returning `ErrDocumentNotFound` if missing). `DeleteDocumentVersion` still reports the same leftover versions and blob hashes a real delete would, so the caller can clean up the `DocumentStore`.
- The shared metadata is not inserted into or deleted from, even when a copy fails and rolls back. The file-record correction above is the only write, and it is not undone by a rollback.

## Debugging

`DebugPrintDocument` and `DebugPrintCompanyDocuments` print a human-readable, indented tree of a document — or of all documents of a company — to standard output, useful for inspecting versions and files during development:

```go
// Print one document: a header, every version, and the files of each version
err := docdb.DebugPrintDocument(ctx, conn, docID, "", "  ")

// Print every document of a company (header + each document's tree)
err := docdb.DebugPrintCompanyDocuments(ctx, conn, companyID, "", "  ")
```

`linePrefix` is prepended to every line and `indent` is added once per tree level (document → version → file). Within each version, files are printed sorted by name. `DebugPrintCompanyDocuments` prints documents in `CompanyDocumentIDs` order, which is sorted by ID. Example layout:

```
Document: 0c4e8f2a-…  Company: 7b1d…  Versions: 2
  Version: 2024-11-15_09-00-00.000  User: 3f2a…  Reason: "initial upload"
    File: invoice.pdf  Size: 12345  Hash: 1f8ac…
  Version: 2024-11-16_10-30-00.000  User: 3f2a…  Reason: "added OCR result"
    File: invoice.pdf  Size: 12345  Hash: 1f8ac…
    File: ocr.json     Size: 678    Hash: 9b3de…
```

## Testing Helpers

- `localfsdb.NewTestConn(t)` — creates a `localfsdb.Conn` in a temp directory, cleaned up after the test
- `MockConn` — struct with function fields for each `Conn` method, for use in unit tests
- `NewConnWithError(err)` — returns a `Conn` that returns the given error from every method (used as the default global connection before `Configure` is called)

## Subpackages

| Package             | Description                                        |
| ------------------- | -------------------------------------------------- |
| `localfsdb`         | Filesystem-based `Conn` storing files and metadata together (see [localfsdb/README.md](localfsdb/README.md)) |
| `storeconn`         | Split-store `Conn` composing a `DocumentStore` and `MetadataStore` (see [storeconn/README.md](storeconn/README.md)) |
| `storeconn/s3store` | `DocumentStore` implementation backed by AWS S3    |
| `storeconn/pgstore` | `MetadataStore` backed by PostgreSQL; supports a versions-exist mode via `ContextWithMetadataStoreVersionsExist` that inserts and deletes nothing |
| `routerconn`        | Routing `Conn` selecting a backend per document via a callback; refuses a company change that would move a document to a company on another backend |
| `integrationtests`  | Shared integration test suite runnable against any `Conn` implementation |
