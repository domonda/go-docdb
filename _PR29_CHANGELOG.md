<!-- ship-request: {"bump": "patch", "reason": "keeps stored predecessor links when a merge restore rolls back"} -->
## Unreleased (ungerik/restore-rollback-links)

### Fixed
- **With `pgstore`, rolling back a refused or failed merge now preserves the link to a deleted first version.** If the merge restores that version and then fails, its successor keeps pointing to it. This applies to `RestoreDocument`, `SyncDocument` and `SyncAllCompanyDocuments` with `recreate=false`. Upgrading does not repair links changed by earlier releases.
- **In `pgstore`, `DeleteDocumentVersion` now deletes a version and relinks its successor in one transaction.** If relinking fails or is interrupted, the version stays in place.
