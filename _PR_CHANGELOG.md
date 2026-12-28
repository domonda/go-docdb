<!-- ship-request: {"bump": "patch", "reason": "keeps stored predecessor links when a merge restore rolls back"} -->
## Unreleased (ungerik/restore-rollback-links)

### Fixed
- **With `pgstore`, a refused or failed merge no longer changes an existing version's predecessor.** If the first version was deleted, its successor now keeps pointing to it after rollback. This applies to `RestoreDocument`, `SyncDocument` and `SyncAllCompanyDocuments` with `recreate=false`. Upgrading does not repair links changed by earlier releases.
