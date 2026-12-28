# localfsdb - Local Filesystem Document Database

`localfsdb` is a file-based implementation of the `docdb.Conn` interface that stores documents and their versions as a structured directory hierarchy on the local filesystem.

## Directory Structure

The `localfsdb.Conn` manages two main directories:

```
<root>/
├── documents/       # Document storage with versions
└── companies/       # Company-to-document mappings
```

### Documents Directory

The documents directory uses a UUID-based hierarchical structure (via `uuiddir`) where each document is represented by a directory named after its UUID. Within each document directory, versions are stored as timestamped subdirectories.

```
documents/
└── {doc-uuid-path}/              # e.g., ab/cd/ef12/3456/...
    ├── company.id                # Plain text file containing company UUID
    ├── {version-timestamp}/      # e.g., 2024-01-15_10-30-45.123/
    │   ├── doc.json              # Document metadata
    │   ├── source.pdf            # Original source file(s)
    │   └── ...                   # Any additional version files
    ├── {version-timestamp}.json  # VersionInfo metadata for each version
    └── ...                       # Additional versions
```

#### Example: Document with Multiple Versions

Here's a concrete example showing a document that has been edited multiple times:

```
documents/
└── 12/34/56ab/cdef/0123/4567/89abcdef/         # Document: 12345678-90ab-cdef-0123-456789abcdef
    │
    ├── company.id                              # Contains: a1b2c3d4-e5f6-7890-abcd-ef1234567890
    │
    ├── 2024-11-15_09-00-00.123/                # Version 1 (initial upload)
    │   ├── doc.json
    │   ├── doc.pdf                             # Original invoice
    │   └── extractiondata.json
    │
    ├── 2024-11-15_09-00-00.123.json            # VersionInfo for version 1
    │                                           # { "AddedFiles": ["doc.json", "doc.pdf", "extractiondata.json"],
    │                                           #   "PrevVersion": null, ... }
    │
    ├── 2024-11-15_14-30-15.987/                # Version 2 (OCR data added)
    │   ├── doc.json                            # Updated with OCR results
    │   ├── doc.pdf                             # Unchanged from v1
    │   ├── extractiondata.json                 # Unchanged from v1
    │   └── ocr-data.json                       # New file
    │
    ├── 2024-11-15_14-30-15.987.json            # VersionInfo for version 2
    │                                           # { "AddedFiles": ["ocr-data.json"],
    │                                           #   "ModifiedFiles": ["doc.json"],
    │                                           #   "PrevVersion": "2024-11-15_09-00-00.123", ... }
    │
    ├── 2024-11-16_11-20-30.555/                # Version 3 (attachment removed)
    │   ├── doc.json                            # Updated
    │   ├── doc.pdf                             # Unchanged from v2
    │   └── ocr-data.json                       # Unchanged from v2
    │
    └── 2024-11-16_11-20-30.555.json            # VersionInfo for version 3
                                                # { "RemovedFiles": ["extractiondata.json"],
                                                #   "ModifiedFiles": ["doc.json"],
                                                #   "PrevVersion": "2024-11-15_14-30-15.987", ... }
```

**Version Timeline:**
- **V1** (2024-11-15 09:00): Initial document creation with 3 files
- **V2** (2024-11-15 14:30): OCR processing added `ocr-data.json`, modified `doc.json`
- **V3** (2024-11-16 11:20): Removed `extractiondata.json`, modified `doc.json`

Each version directory contains a complete snapshot of the document at that point in time. The corresponding `.json` file tracks what changed from the previous version.

#### Key Files

- **`company.id`**: Contains the UUID of the company that owns this document as plain text — the company of its latest version. Written when a document is created, when a new version names another company via `CreateVersionResult.NewCompanyID` (which is how a document is moved between companies), when the company is changed via `SetDocumentCompanyID()`, and when deleting the latest version or merging a restore hands the document to the company of the version that becomes the latest one.

- **`{version-timestamp}/`**: Directory containing all files for a specific document version. The directory name is a UTC timestamp using `docdb.VersionTime` formatted with `VersionTimeFormat` (`2006-01-02_15-04-05.000`), e.g., `2024-01-15_10-30-45.123`.

  A version's files are exactly what `docdb.DirFileProvider` reports for this directory, which **skips hidden entries (dot-prefixed names, plus the hidden attribute on Windows) and sub-directories**. A stray `.DS_Store`, the temp file of an interrupted rsync, or an NFS silly-rename is therefore never tracked as a version file, on both the write and the read path. Because of that, `CreateDocument`, `AddDocumentVersion` and `RestoreDocument` reject a version whose files are all hidden: it would commit a version tracking nothing, which no version may be.

- **`{version-timestamp}.json`**: VersionInfo metadata file containing:
  - `CompanyID`: Company UUID
  - `DocID`: Document UUID
  - `Version`: Version timestamp
  - `PrevVersion`: Previous version timestamp
  - `CommitUserID`: User who committed this version
  - `CommitReason`: Reason for creating this version
  - `Files`: Map of filename to file info (size, hash)
  - `AddedFiles`: List of files added in this version
  - `RemovedFiles`: List of files removed in this version
  - `ModifiedFiles`: List of files modified in this version

  **Example VersionInfo JSON** (`2024-11-15_14-30-15.987.json`):
  ```json
  {
    "CompanyID": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
    "DocID": "12345678-90ab-cdef-0123-456789abcdef",
    "Version": "2024-11-15_14-30-15.987",
    "PrevVersion": "2024-11-15_09-00-00.123",
    "CommitUserID": "user9876-5432-1098-7654-321098765432",
    "CommitReason": "OCR processing completed",
    "Files": {
      "doc.json": {
        "Name": "doc.json",
        "Size": 2048,
        "Hash": "a3f5e8c9d1b2e4f6a7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9"
      },
      "doc.pdf": {
        "Name": "doc.pdf",
        "Size": 524288,
        "Hash": "b4a6f9d0e2c3f5a7b8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0"
      },
      "extractiondata.json": {
        "Name": "extractiondata.json",
        "Size": 512,
        "Hash": "c5b7a0e1f3d4a6b8c9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1"
      },
      "ocr-data.json": {
        "Name": "ocr-data.json",
        "Size": 4096,
        "Hash": "d6c8b1f2a4e5b7c9d0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2"
      }
    },
    "AddedFiles": [
      "ocr-data.json"
    ],
    "RemovedFiles": [],
    "ModifiedFiles": [
      "doc.json"
    ]
  }
  ```

  This example shows Version 2 from the timeline above, where:
  - `ocr-data.json` was newly added
  - `doc.json` was modified (hash differs from previous version)
  - `doc.pdf` and `extractiondata.json` remain unchanged (same hashes as previous version)

### Companies Directory

The companies directory maintains a mapping from company UUIDs to document UUIDs using marker directories. This provides a threadsafe, filesystem-level index for quick enumeration of all documents belonging to a company.

```
companies/
└── {company-uuid}/           # Company UUID (plain UUID, not hierarchical)
    └── {doc-uuid-path}/      # Document UUID (hierarchical via uuiddir)
        └── (empty)           # Empty marker directory
```

The existence of the directory `companies/{company-uuid}/{doc-uuid-path}/` indicates that document `{doc-uuid}` belongs to company `{company-uuid}`. A document has exactly one such marker at a time: moving it between companies removes the marker under the previous company and creates one under the new one, so `CompanyDocumentIDs` lists a moved document under its current company only, never under both.

## Document Version Creation Flow

### Creating a New Document

When `CreateDocument()` is called:

1. **Lock document**: Acquire per-document write mutex
2. **Create version directory**: `documents/{doc-uuid-path}/{version-timestamp}/` is created (along with the document directory)
3. **Write company ID**: `documents/{doc-uuid-path}/company.id` is written with the company UUID
4. **Create company mapping**: `companies/{company-uuid}/{doc-uuid-path}/` marker directory is created
5. **Copy files**: All provided files are copied into the version directory
6. **Generate VersionInfo**: File hashes and metadata are computed
7. **Write VersionInfo**: `documents/{doc-uuid-path}/{version-timestamp}.json` is written
8. **Call callback**: The required `OnNewVersionFunc` is invoked

If any step fails, cleanup logic removes all created directories. A panic from a file read or from `OnNewVersionFunc` is recovered into the returned error (`errs.RecoverPanicAsError`, deferred *after* the rollback so it runs first and the rollback sees a non-nil error), so a panicking callback no longer leaves a half-created document on disk.

### Adding a Version to an Existing Document

When `AddDocumentVersion()` is called:

1. **Lock document**: Acquire per-document write mutex
2. **Get previous version**: Read the latest `VersionInfo` and locate the previous version directory
3. **Call createVersion callback**: User-provided `CreateVersionFunc` determines which files to write/delete and may optionally return a new company ID
4. **Create new version directory**: `documents/{doc-uuid-path}/{new-version-timestamp}/` is created
5. **Copy unchanged files**: Files from previous version that aren't being modified or deleted are copied
6. **Write new files**: Files returned by the callback are copied into the new version directory
7. **Generate VersionInfo**: Compare with previous version to identify added/modified/removed files
8. **Check for changes**: If the files *and* the company are identical to the previous version, return `docdb.ErrNoChanges`. A version that changes nothing but the company is how a document is moved between companies, so it is a change
9. **Write VersionInfo**: `documents/{doc-uuid-path}/{new-version-timestamp}.json` is written
10. **Update company if changed**: If the callback returned a new company ID, update `company.id` and company mapping directories
11. **Call callback**: The required `OnNewVersionFunc` is invoked

If an error occurs, the new version directory and info file are removed during cleanup.

### Adding a Version to Multiple Documents

`AddMultiDocumentVersion()` delegates to `docdb.AddMultiDocumentVersionImpl`, which applies the same `CreateVersionFunc` across multiple document IDs.

### Deleting a Document or Version

- **`DeleteDocument()`**: Removes the document directory and the company mapping entry.
- **`DeleteDocumentVersion()`**: Removes a single version directory and its `.json` info file. If no versions remain after deletion, the document directory and company mapping are also removed — but only when the remaining versions were actually listed. A failed re-enumeration also reports no versions left, and deleting a whole document because its directory could not be read is the same mistake this store stopped making when it stopped reporting an unreadable directory as not found, so a failed listing leaves the document alone and comes back as an error.

  The deleted version's **successor is chained onto the deleted version's own predecessor**, so no version is left naming one the document no longer has. This is what `pgstore` does in the same call, and `RestoreDocument` on both implementations undoes exactly this relink when the version is restored (see `storeconn.CreateDocumentVersionInput.RelinkSuccessor`). Successors are found by the predecessor they name rather than by their place in the version order, and every match is relinked, because this store has no index to prevent forks and earlier releases could leave two versions naming the same predecessor. Deleting a *genesis* version relinks nothing, also as `pgstore` does: it has no predecessor to hand the successor to, which is what lets a merge-restore take the earliest version back as the genesis it was.

  The predecessor is read from the version's `.json` info file *before* the version is removed. A version whose info file is missing or unreadable, the state a crash mid-write leaves behind, is deleted anyway, with the relink skipped and the reason logged. That file is the only record of the predecessor, so the successor keeps naming the removed version: the same state a deleted genesis version leaves behind, and one a merge-restore of the deleted version undoes. A read that failed because the context was cancelled is the exception: the same cancellation stops the removal before anything is deleted.

  The document is re-assigned to the company of the version that becomes the latest one **only when the deleted version was the latest one**. A document belongs to the company of its latest version, so deleting the version that moved it must move it back — but re-deriving on every delete would overwrite a `company.id` that `SetDocumentCompanyID` moved without committing a version, a marker that deliberately names a company no version names.

### Restoring a Document

`RestoreDocument()` rebuilds a document from an in-memory `docdb.HashedDocument` backup (see the root README's Backup & Restore section). It holds the per-document write mutex and writes each version's files and `VersionInfo` JSON directly under the document directory, creating `company.id` and the company mapping when the document does not yet exist. The `recreate` flag controls how an existing document is handled:

- **`recreate=true` (replace)**: if the document directory already exists, it and its company mapping are removed first, then the document is recreated entirely from the backup. The on-disk `company.id` after the call equals the backup's `CompanyID`.
- **`recreate=false` (additive merge)**: the document is created if missing; otherwise existing versions are kept and only backup versions whose timestamp is not already on disk are added. The company check is `docdb.CheckRestoreCompanyID`, which compares the on-disk `company.id` against the company the backup names for the *document's own latest version on disk* — not against the backup's current `CompanyID`. That is what lets a backup whose newer versions move the document be restored as the move it is; a real mismatch fails the call without changing anything.

Every version is written with the company of *that* version (`HashedDocument.VersionCompanyID`), so a document moved between companies keeps its move history instead of having every version filed under its current company.

A version filled back into the middle of an existing chain **takes back the successor** that `DeleteDocumentVersion` relinked onto its predecessor, the same way `storeconn` does through `CreateDocumentVersionInput.RelinkSuccessor`. Only a version of the backup is ever taken over, and only while it still chains off that same predecessor, so a version the destination has but the backup does not is kept as-is. The successor handed over is the backup's next version that the destination actually holds, not simply the next one in the backup: a destination missing a run of adjacent versions would otherwise name one that is not there and relink nothing, forking the chain.

Before writing anything, the merge checks the stored predecessor links against all missing versions of the backup so a refused merge leaves the document untouched:

- Returns `docdb.ErrDocumentChanged` if a missing version would give any version a second successor — for example, restoring `v0 → v1` into `v0 → v2` cannot add `v1` without either forking the chain or moving `v2`, which the backup does not contain (and after a deleted first version followed by an unconnected merge, versions present in the backup can conflict too).
- Returns `docdb.ErrDocumentAlreadyExists` if the backup's first version is missing from a destination that already has a version without a predecessor — for example, restoring `v0 → v1` into a destination created with `v1` as its first version. A first version removed with `DeleteDocumentVersion` can still be restored, because its successor keeps naming it.

Retrying the same merge returns the same error; pass `recreate=true` to replace the destination with the backup instead (losing versions that only the destination has). A fork already stored by an earlier release does not block a restore that does not add to it.

After a merge, `company.id` is re-derived from the document's latest version **only when this call wrote the version that is now the latest one** — a merge that wrote nothing, or only versions below the latest one on disk, changed nothing about who owns the document, and re-deriving would undo a `SetDocumentCompanyID` move that was never committed as a version.

If an error occurs, the version directories and info files created during the call are removed during cleanup, and a relinked successor's info file is restored to its original bytes — it is a version this call did not create and must not remove.

## Existence Checks & Not-Found Errors

Whether a document or a version directory is there is decided with
`fs.File.CheckIsDir`, not `fs.File.IsDir`. `IsDir` collapses every `Stat` error
into `false`, so a directory that merely could not be read — a permission
change, an I/O error, a stale NFS handle — used to be reported as a document
that does not exist. Callers treat a not-found error as "nothing here, carry
on", which during a storage outage is exactly the wrong thing to do, so only
genuine absence may produce one.

The internal `checkDir` helper does that mapping once for every guard that
resolves a document or version directory:

| On disk                                | Result                                             |
| -------------------------------------- | -------------------------------------------------- |
| Directory is there                     | No error                                           |
| Directory is absent (`os.ErrNotExist`) | `ErrDocumentNotFound`/`ErrDocumentVersionNotFound` |
| Path is occupied by a non-directory    | An `fs.ErrIsNotDirectory` error                    |
| Anything else (permissions, I/O, …)    | The underlying error, unchanged                    |

A path that exists but is not a directory is a corrupt store, not a missing
document. `go-fs` reports a non-directory higher up the path, which fails the
stat with `ENOTDIR`, as the same typed error as a leaf that stats as a
non-directory, so there is a single thing to test for:
`errs.Has[fs.ErrIsNotDirectory](err)`. The error names the path that was looked
up, not the component that is actually not a directory — the OS does not
report which one it was.

An empty version list is treated the same way, because it is the answer a caller
acts on destructively. `enumVersionDirs` skips — logs, does not fail — any
version directory whose `<version>.json` is missing or unreadable, which is the
state a hard kill mid-`AddDocumentVersion` leaves behind, and a half-written
version is still data. It reports how many it had to skip, and a caller that
would decide something from an empty result refuses instead:
`DocumentVersions` and `LatestDocumentVersionInfo` return an error rather than
"this document has nothing", `DeleteDocumentVersion` keeps the emptied document,
and `RestoreDocument` refuses to merge into it. A sub-directory whose name does
not parse as a version is not counted: every version directory this store writes
is named by its version, so an unparseable name is not a version of the document
at all.

`DocumentExists` answers `(false, nil)` only for a document that is genuinely
absent; a store it could not read, or a path occupied by a non-directory, comes
back as `(false, err)`. The `NewConn` validation panics report the real reason
an unusable `documentsDir` or `companiesDir` could not be used, instead of
always naming it as missing.

**What this cannot see.** A cleanly unmounted volume leaves its mount point
behind as an empty directory, so every document path under it fails with
`ENOENT` and stays indistinguishable from a document that was never stored.
Telling those apart needs a liveness marker inside the store, not a better error
check.

**The write paths decide the same way.** `CreateDocument`, `DeleteDocument`,
`SetDocumentCompanyID` and `RestoreDocument` used to gate on `fs.File.Exists` or
`IsDir`, and failed in both directions: the first two reported an unreadable
document path as `ErrDocumentNotFound`, the last two read one as absent and
proceeded as if the path were free. All four go through the guard above now, so
only a genuinely absent path is absent, a non-directory is refused rather than
removed, and anything else propagates.

Two consequences worth knowing as a caller. `CreateDocument` and
`AddDocumentVersion` decide that the path they are about to write is free
*before* their rollback is given anything to remove, so a refused write never
deletes what it refused to overwrite. And `DeleteDocument` removes the document
only together with its company marker: a company it could not read stops the
delete instead of leaving `CompanyDocumentIDs` listing a document that is gone.

## Concurrency & Safety

- **Per-document mutex**: All write operations acquire a per-document mutex via `docWriteMtx.Lock(docID)` to prevent concurrent modifications to the same document
- **Atomic directory operations**: Directory existence is used as an atomic marker (e.g., for company-document mappings)
- **Error cleanup**: Defer functions clean up partially created structures on error
- **Cancellation**: Reads and listings stop on a cancelled context. A change made of several file operations runs its remaining steps on `context.WithoutCancel(ctx)`: `SetDocumentCompanyID` right after its first check of the context, the company move of `AddDocumentVersion` from its start, and the others once their first operation has changed the store: deleting a document or its last version, relinking the successor of a deleted version, the up-front delete of a recreating `RestoreDocument`, and every rollback. Stopping between two of those operations would leave a document listed under no company, a successor naming a removed version, a document without versions, or an empty document directory. A recreating `RestoreDocument` is still not atomic: a cancellation or any other failure while it writes the replacement leaves the document absent
- **Version ordering**: Timestamps ensure strict version ordering; `AddDocumentVersion` enforces that the new version is strictly after the previous one
- **Path-conflict diagnostics**: if a non-directory entry occupies a path needed for a document's directory tree (an out-of-band write, manual intervention, or backup tool), `CreateDocument` returns a `docdb.ErrPathConflict` carrying the offending on-disk path, entry type, size, and mtime instead of an opaque "file already exists" error. `ErrPathConflict` matches `os.ErrExist` via `errors.Is`.

## UUID Directory Structure

The implementation uses `unger.software/go-fs/uuiddir` for efficient UUID-based directory hierarchies:

- UUIDs are split into path segments to avoid excessive files in a single directory
- Example: UUID `abcdef12-3456-7890-abcd-ef1234567890` becomes path `ab/cd/ef12/3456/7890/abcd/ef1234567890/`
- Special functions (`uuiddir.Join`, `uuiddir.RemoveDir`, etc.) handle the hierarchical structure
