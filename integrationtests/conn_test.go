package integrationtests

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
	"unger.software/go-fs"

	"github.com/domonda/go-docdb"
	"github.com/domonda/go-docdb/localfsdb"
	"github.com/domonda/go-docdb/storeconn"
	"github.com/domonda/go-docdb/storeconn/pgstore"
	"github.com/domonda/go-docdb/storeconn/pgstore/pgfixtures"
	"github.com/domonda/go-docdb/storeconn/s3store"
	"github.com/domonda/go-docdb/storeconn/s3store/s3fixtures"
	"github.com/domonda/go-sqldb/db"
	"github.com/domonda/go-types/uu"
)

func TestConn(t *testing.T) {
	t.Run("Test AddDocumentVersion with postgres and S3", func(t *testing.T) {
		t.Run("Adds new files to the new version", func(t *testing.T) {
			// given
			bucketName := s3fixtures.FixtureCleanBucket(t)
			documentStore := s3store.NewDocumentStore(bucketName, s3fixtures.FixtureGlobalS3Client(t))
			conn := storeconn.New(
				documentStore,
				pgstore.NewMetadataStore(),
			)
			populator := pgfixtures.FixturePopulator(t)
			documentVersionFile := populator.DocumentVersionFile()

			newFile := fs.NewMemFile("doc-a.pdf", []byte("a"))

			newVersion := &docdb.VersionInfo{}

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			// when
			err := conn.AddDocumentVersion(
				ctx,
				documentVersionFile.DocumentVersion.DocumentID,
				uu.IDv7(),
				"reason",
				func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    populator.NextVersion(),
						WriteFiles: []fs.FileReader{newFile},
					}, nil
				},
				docdb.CaptureNewVersionInfo(&newVersion),
			)

			// then
			require.NoError(t, err)
			require.Equal(t, 1, len(newVersion.AddedFiles))
			require.Equal(t, 0, len(newVersion.RemovedFiles))
			require.Equal(t, 0, len(newVersion.ModifiedFiles))

			objectExists := s3fixtures.FixtureObjectExists(t)
			require.True(t, objectExists(newVersion.DocID, newVersion.AddedFiles[0], docdb.ContentHash(newFile.FileData)))

			res, err := db.QueryRowAs[int](
				ctx,
				/* sql */ `
				select count(*) from docdb.document_version_file dvf
				join docdb.document_version dv
					on dv.id = dvf.document_version_id
					and dv.document_id = $1
					and dv.version = $2
					and dv.prev_version = $3
				`,
				newVersion.DocID,
				newVersion.Version,
				documentVersionFile.DocumentVersion.Version,
			)
			require.NoError(t, err)
			require.Equal(t, 2, res) // 1 unchanged file carried forward + 1 added file
		})

		t.Run("Adds modified files to the new version", func(t *testing.T) {
			// given
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(
				documentStore,
				pgstore.NewMetadataStore(),
			)
			populator := pgfixtures.FixturePopulator(t)
			content := []byte("a")
			documentVersionFile := populator.DocumentVersionFile(map[string]any{
				"Hash": docdb.ContentHash(content),
				"Size": int64(len(content)),
			})
			createDocument := s3fixtures.FixtureCreateDocument(t)

			createDocument(
				documentVersionFile.DocumentVersion.DocumentID,
				documentVersionFile.Name,
				content,
			)

			modifiedFile := fs.NewMemFile(documentVersionFile.Name, []byte("b"))

			newVersion := &docdb.VersionInfo{}

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			// when
			err := conn.AddDocumentVersion(
				ctx,
				documentVersionFile.DocumentVersion.DocumentID,
				uu.IDv7(),
				"reason",
				func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    populator.NextVersion(),
						WriteFiles: []fs.FileReader{modifiedFile},
					}, nil
				},
				docdb.CaptureNewVersionInfo(&newVersion),
			)

			// then
			require.NoError(t, err)
			require.Equal(t, 0, len(newVersion.AddedFiles))
			require.Equal(t, 0, len(newVersion.RemovedFiles))
			require.Equal(t, 1, len(newVersion.ModifiedFiles))

			objectExists := s3fixtures.FixtureObjectExists(t)
			require.True(t, objectExists(newVersion.DocID, newVersion.ModifiedFiles[0], docdb.ContentHash(modifiedFile.FileData)))

			res, err := db.QueryRowAs[int](
				ctx,
				/* sql */ `
				select count(*) from docdb.document_version_file dvf
				join docdb.document_version dv
					on dv.id = dvf.document_version_id
					and dv.document_id = $1
					and dv.version = $2
					and dv.prev_version = $3
				`,
				newVersion.DocID,
				newVersion.Version,
				documentVersionFile.DocumentVersion.Version,
			)
			require.NoError(t, err)
			require.Equal(t, 1, res)
		})

		t.Run("Adds removed files to the new version", func(t *testing.T) {
			// given
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(
				documentStore,
				pgstore.NewMetadataStore(),
			)
			populator := pgfixtures.FixturePopulator(t)
			content := []byte("a")
			documentVersionFile := populator.DocumentVersionFile(map[string]any{
				"Hash": docdb.ContentHash(content),
				"Size": int64(len(content)),
			})
			// A second file in the same version, so removing one still leaves a
			// file: every version must contain at least one file.
			populator.DocumentVersionFile(map[string]any{"DocumentVersion": documentVersionFile.DocumentVersion})
			createDocument := s3fixtures.FixtureCreateDocument(t)

			createDocument(
				documentVersionFile.DocumentVersion.DocumentID,
				documentVersionFile.Name,
				content,
			)

			newVersion := &docdb.VersionInfo{}

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			// when
			err := conn.AddDocumentVersion(
				ctx,
				documentVersionFile.DocumentVersion.DocumentID,
				uu.IDv7(),
				"reason",
				func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:     populator.NextVersion(),
						RemoveFiles: []string{documentVersionFile.Name},
					}, nil
				},
				docdb.CaptureNewVersionInfo(&newVersion),
			)

			// then
			require.NoError(t, err)
			require.Equal(t, 0, len(newVersion.AddedFiles))
			require.Equal(t, 1, len(newVersion.RemovedFiles))
			require.Equal(t, 0, len(newVersion.ModifiedFiles))
			objectExists := s3fixtures.FixtureObjectExists(t)
			require.True(t, objectExists(newVersion.DocID, newVersion.RemovedFiles[0], documentVersionFile.Hash))

			res, err := db.QueryRowAs[int](
				ctx,
				/* sql */ `
				select count(*) from docdb.document_version_file dvf
				join docdb.document_version dv
					on dv.id = dvf.document_version_id
					and dv.document_id = $1
					and dv.version = $2
					and dv.prev_version = $3
				`,
				newVersion.DocID,
				newVersion.Version,
				documentVersionFile.DocumentVersion.Version,
			)
			require.NoError(t, err)
			require.Equal(t, 1, res) // the removed file is gone; the second file is carried forward
		})

		t.Run("Basic document version data is correct", func(t *testing.T) {
			// given
			s3fixtures.FixtureCleanBucket(t) // the carried-forward file is looked up in S3
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(
				documentStore,
				pgstore.NewMetadataStore(),
			)
			populator := pgfixtures.FixturePopulator(t)
			// The document must have at least one file; a company-only change
			// carries it forward so the new version is non-empty.
			documentVersionFile := populator.DocumentVersionFile()
			newCompanyID := uu.IDv7()

			newVersion := &docdb.VersionInfo{}

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			// when
			err := conn.AddDocumentVersion(
				ctx,
				documentVersionFile.DocumentVersion.DocumentID,
				uu.IDv7(),
				"reason",
				func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:      populator.NextVersion(),
						NewCompanyID: uu.NullableID(newCompanyID),
					}, nil
				},
				docdb.CaptureNewVersionInfo(&newVersion),
			)
			require.NoError(t, err)

			// then
			savedNewVersion, err := db.QueryRowAs[pgstore.DocumentVersion](
				ctx,
				/* sql */ `
				select * from docdb.document_version
					where document_id = $1
					and version = $2`,
				newVersion.DocID,
				newVersion.Version,
			)
			require.NoError(t, err)
			require.Equal(t, newVersion.CommitUserID, savedNewVersion.CommitUserID)
			require.Equal(t, newVersion.CommitReason, savedNewVersion.CommitReason)
			require.Equal(t, newVersion.CompanyID, savedNewVersion.CompanyID)
			require.Equal(t, newVersion.PrevVersion, savedNewVersion.PrevVersion)
			require.Equal(t, newVersion.AddedFiles, savedNewVersion.AddedFiles)
			require.Equal(t, newVersion.RemovedFiles, savedNewVersion.RemovedFiles)
			require.Equal(t, newVersion.ModifiedFiles, savedNewVersion.ModifiedFiles)
			require.Equal(t, newVersion.CompanyID, savedNewVersion.CompanyID)
			require.Equal(t, newCompanyID, savedNewVersion.CompanyID)
		})

		t.Run("Rolls back changes if onNewVersion panics", func(t *testing.T) {
			// given
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			bucketName := s3fixtures.FixtureCleanBucket(t)
			conn := storeconn.New(
				documentStore,
				pgstore.NewMetadataStore(),
			)
			populator := pgfixtures.FixturePopulator(t)
			documentVersion := populator.DocumentVersion()
			newCompanyID := uu.IDv7()

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			// when
			err := conn.AddDocumentVersion(
				ctx,
				documentVersion.DocumentID,
				uu.IDv7(), // userID
				"reason",
				func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:      populator.NextVersion(),
						WriteFiles:   []fs.FileReader{fs.NewMemFile("doc-a.pdf", []byte("a"))},
						NewCompanyID: uu.NullableID(newCompanyID),
					}, nil
				},
				func(ctx context.Context, versionInfo *docdb.VersionInfo) error {
					panic("bug")
				},
			)

			// then
			require.ErrorContains(t, err, "bug")
			versions, err := db.QueryRowAs[int](
				ctx,
				/* sql */ `
				select count(*) from docdb.document_version where document_id = $1`,
				documentVersion.DocumentID,
			)

			require.NoError(t, err)
			require.Equal(t, 1, versions)

			s3client := s3fixtures.FixtureGlobalS3Client(t)

			response, err := s3client.ListObjectsV2(
				ctx,
				&s3.ListObjectsV2Input{
					Bucket: new(bucketName),
					Prefix: new(documentVersion.DocumentID.String() + "/"),
				},
			)

			require.Nil(t, err)
			require.Equal(t, 0, len(response.Contents))

		})
	})

	t.Run("Test RestoreDocument with postgres and S3", func(t *testing.T) {
		t.Run("recreate=true on a fresh docID restores all versions", func(t *testing.T) {
			// given: create a document with two versions to back up
			s3fixtures.FixtureCleanBucket(t)
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(documentStore, pgstore.NewMetadataStore())

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			companyID := uu.IDv7()
			srcDocID := uu.IDv7()
			userID := uu.IDv7()

			require.NoError(t, conn.CreateDocument(
				ctx, companyID, srcDocID, userID, "v0",
				docdb.MustVersionTimeFromString("2024-01-01_00-00-01.000"),
				[]fs.FileReader{fs.NewMemFile("a.txt", []byte("a"))},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))
			require.NoError(t, conn.AddDocumentVersion(
				ctx, srcDocID, userID, "v1",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    docdb.MustVersionTimeFromString("2024-01-01_00-00-02.000"),
						WriteFiles: []fs.FileReader{fs.NewMemFile("b.txt", []byte("b"))},
					}, nil
				},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))

			backup, err := docdb.ReadHashedDocument(ctx, conn, srcDocID)
			require.NoError(t, err)

			// when: rewrite the backup to a fresh docID and restore it
			restoredDocID := uu.IDv7()
			backup.ID = restoredDocID

			require.NoError(t, conn.RestoreDocument(ctx, backup, true))

			// then: re-reading the restored doc must yield the same backup contents
			restored, err := docdb.ReadHashedDocument(ctx, conn, restoredDocID)
			require.NoError(t, err)
			require.Equal(t, backup.ID, restored.ID)
			require.Equal(t, backup.CompanyID, restored.CompanyID)
			require.Equal(t, backup.HashedFiles, restored.HashedFiles)
			require.Equal(t, len(backup.Versions), len(restored.Versions))
			for v, hv := range backup.Versions {
				gotHV, ok := restored.Versions[v]
				require.True(t, ok, "version %s missing", v)
				require.Equal(t, hv.CommitReason, gotHV.CommitReason)
				require.Equal(t, hv.FileHashes, gotHV.FileHashes)
			}
		})

		t.Run("recreate=false fills in a deleted version on existing doc", func(t *testing.T) {
			// given: create a doc with three versions, snapshot the backup, then drop the middle version
			s3fixtures.FixtureCleanBucket(t)
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(documentStore, pgstore.NewMetadataStore())

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			companyID := uu.IDv7()
			docID := uu.IDv7()
			userID := uu.IDv7()

			require.NoError(t, conn.CreateDocument(
				ctx, companyID, docID, userID, "v0",
				docdb.MustVersionTimeFromString("2024-01-01_00-00-01.000"),
				[]fs.FileReader{fs.NewMemFile("a.txt", []byte("a"))},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))
			require.NoError(t, conn.AddDocumentVersion(
				ctx, docID, userID, "v1",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    docdb.MustVersionTimeFromString("2024-01-01_00-00-02.000"),
						WriteFiles: []fs.FileReader{fs.NewMemFile("b.txt", []byte("b"))},
					}, nil
				},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))
			require.NoError(t, conn.AddDocumentVersion(
				ctx, docID, userID, "v2",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:     docdb.MustVersionTimeFromString("2024-01-01_00-00-03.000"),
						RemoveFiles: []string{"a.txt"},
					}, nil
				},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))

			backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(backup.Versions))

			versions, err := conn.DocumentVersions(ctx, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(versions))
			middleVersion := versions[1]
			_, err = conn.DeleteDocumentVersion(ctx, docID, middleVersion)
			require.NoError(t, err)

			// when: merge-restore the original backup
			require.NoError(t, conn.RestoreDocument(ctx, backup, false))

			// then: the dropped version is back; all three versions are present
			restored, err := docdb.ReadHashedDocument(ctx, conn, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(restored.Versions))
			for v := range backup.Versions {
				_, ok := restored.Versions[v]
				require.True(t, ok, "version %s missing after merge restore", v)
			}
		})

		t.Run("recreate=false fills in a deleted earliest version on existing doc", func(t *testing.T) {
			// given: create a doc with three versions, snapshot the backup, then
			// drop the EARLIEST version. Merge-restoring it forces the loop to
			// re-insert a version that precedes the document's remaining versions
			// (loop index 0, no predecessor), which must store prev_version NULL.
			s3fixtures.FixtureCleanBucket(t)
			documentStore := s3fixtures.FixtureGlobalDocumentStore(t)
			conn := storeconn.New(documentStore, pgstore.NewMetadataStore())

			ctx := pgfixtures.FixtureCtxWithTestTx(t)

			companyID := uu.IDv7()
			docID := uu.IDv7()
			userID := uu.IDv7()

			require.NoError(t, conn.CreateDocument(
				ctx, companyID, docID, userID, "v0",
				docdb.MustVersionTimeFromString("2024-01-01_00-00-01.000"),
				[]fs.FileReader{fs.NewMemFile("a.txt", []byte("a"))},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))
			require.NoError(t, conn.AddDocumentVersion(
				ctx, docID, userID, "v1",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    docdb.MustVersionTimeFromString("2024-01-01_00-00-02.000"),
						WriteFiles: []fs.FileReader{fs.NewMemFile("b.txt", []byte("b"))},
					}, nil
				},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))
			require.NoError(t, conn.AddDocumentVersion(
				ctx, docID, userID, "v2",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    docdb.MustVersionTimeFromString("2024-01-01_00-00-03.000"),
						WriteFiles: []fs.FileReader{fs.NewMemFile("c.txt", []byte("c"))},
					}, nil
				},
				func(context.Context, *docdb.VersionInfo) error { return nil },
			))

			backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(backup.Versions))

			versions, err := conn.DocumentVersions(ctx, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(versions))
			earliestVersion := versions[0] // DocumentVersions is ordered ascending
			_, err = conn.DeleteDocumentVersion(ctx, docID, earliestVersion)
			require.NoError(t, err)

			// when: merge-restore the original backup. Without the nil-genesis
			// fix this fails with "invalid zero VersionTime" because the earliest
			// version is re-inserted with a pointer to the zero VersionTime.
			require.NoError(t, conn.RestoreDocument(ctx, backup, false))

			// then: all three versions are present again, and the restored
			// earliest version is stored as a genesis version (prev_version NULL).
			restored, err := docdb.ReadHashedDocument(ctx, conn, docID)
			require.NoError(t, err)
			require.Equal(t, 3, len(restored.Versions))
			for v := range backup.Versions {
				_, ok := restored.Versions[v]
				require.True(t, ok, "version %s missing after merge restore", v)
			}

			earliestInfo, err := conn.DocumentVersionInfo(ctx, docID, earliestVersion)
			require.NoError(t, err)
			require.Nil(t, earliestInfo.PrevVersion, "restored earliest version must have NULL prev_version")
		})
	})
}

// TestAddDocumentVersion_FileDeltasAgreeAcrossImplementations pins that every
// Conn derives a version's change lists the same way. The lists are not just
// reported to the caller, they are persisted and then compared across
// implementations: copying a document into a store that already holds its
// metadata verifies the VersionInfo a restore would insert against the stored
// one, so a divergence here fails no test at build time but a migration
// halfway through a company's documents.
//
// The scenario is the one the derivations used to disagree on. storeconn
// classified the files a CreateVersionFunc wrote by name and passed its
// RemoveFiles through verbatim, while localfsdb diffed the resulting file set
// against the previous one by content hash — so a rewrite with byte-identical
// content and a removal of a file that was never there were recorded as a
// modification and a removal by one implementation and by neither the other.
// TestDeleteDocumentVersion_ChainsAgreeAcrossImplementations holds both
// implementations to the same chain after a delete, which is what a restore of
// the deleted version has to be able to undo on either of them.
//
// Deleting a middle version hands its successor to the version before it, so no
// version names a predecessor the document no longer has. Deleting a genesis
// version does not: it has no predecessor to hand the successor to, and leaving
// the successor naming the removed version is what lets a merge-restore take
// that version back as the genesis it was, instead of finding a second version
// without a predecessor.
func TestDeleteDocumentVersion_ChainsAgreeAcrossImplementations(t *testing.T) {
	backends := syncBackends()
	ctx := syncTestContext(t, backends...)

	var (
		userID    = uu.IDv7()
		noopOnNew = func(context.Context, *docdb.VersionInfo) error { return nil }
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	for _, backend := range backends {
		conn := backend.newConn(t)
		docID := uu.IDv7()

		require.NoError(t, conn.CreateDocument(
			ctx, uu.IDv7(), docID, userID, "v0", v0,
			[]fs.FileReader{fs.NewMemFile("a.txt", []byte("a"))},
			noopOnNew,
		))
		for _, v := range []struct {
			version  docdb.VersionTime
			filename string
		}{{v1, "b.txt"}, {v2, "c.txt"}} {
			require.NoError(t, conn.AddDocumentVersion(
				ctx, docID, userID, v.filename,
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{
						Version:    v.version,
						WriteFiles: []fs.FileReader{fs.NewMemFile(v.filename, []byte(v.filename))},
					}, nil
				},
				noopOnNew,
			))
		}

		prevVersionOf := func(version docdb.VersionTime) *docdb.VersionTime {
			t.Helper()
			info, err := conn.DocumentVersionInfo(ctx, docID, version)
			require.NoError(t, err, backend.name)
			return info.PrevVersion
		}

		_, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err, backend.name)
		require.Equal(t, &v0, prevVersionOf(v2),
			"%s: the successor of a deleted middle version takes over its predecessor", backend.name)

		_, err = conn.DeleteDocumentVersion(ctx, docID, v0)
		require.NoError(t, err, backend.name)
		require.Equal(t, &v0, prevVersionOf(v2),
			"%s: the successor of a deleted genesis version keeps naming it", backend.name)
	}
}

// TestRestoreDocument_ConflictsAgreeAcrossImplementations holds both
// implementations to the same error and an unchanged destination when a merge
// would leave two versions naming the same predecessor, or two versions without
// one. storeconn refuses them through unique indexes, localfsdb has none and
// checks the stored predecessors itself.
func TestRestoreDocument_ConflictsAgreeAcrossImplementations(t *testing.T) {
	var (
		companyID = uu.IDv7()
		docID     = uu.IDv7()
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	source := localfsdb.NewTestConn(t)
	createSyncTestDocVersions(t, t.Context(), source, companyID, docID, uu.IDv7(), "a.txt", "b.txt", "c.txt")
	full, err := docdb.ReadHashedDocument(t.Context(), source, docID)
	require.NoError(t, err)
	docWith := func(versions ...docdb.VersionTime) *docdb.HashedDocument {
		doc := *full
		doc.Versions = make(map[docdb.VersionTime]*docdb.HashedVersion, len(versions))
		for _, version := range versions {
			doc.Versions[version] = full.Versions[version]
		}
		return &doc
	}

	for _, tc := range []struct {
		name         string
		backup, dest *docdb.HashedDocument
		wantErr      error
	}{
		{"second successor", docWith(v0, v1), docWith(v0, v2), docdb.NewErrDocumentChanged(docID, v0)},
		{"second first version", docWith(v0), docWith(v1), docdb.NewErrDocumentAlreadyExists(docID)},
		{"first version before a shared one", docWith(v0, v1), docWith(v1), docdb.NewErrDocumentAlreadyExists(docID)},
	} {
		for _, backend := range syncBackends() {
			t.Run(tc.name+"/"+backend.name, func(t *testing.T) {
				ctx := syncTestContext(t, backend)
				conn := backend.newConn(t)
				require.NoError(t, conn.RestoreDocument(ctx, tc.dest, false))
				before, err := docdb.ReadHashedDocument(ctx, conn, docID)
				require.NoError(t, err)

				require.ErrorIs(t, conn.RestoreDocument(ctx, tc.backup, false), tc.wantErr)

				after, err := docdb.ReadHashedDocument(ctx, conn, docID)
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	}
}

func TestAddDocumentVersion_FileDeltasAgreeAcrossImplementations(t *testing.T) {
	backends := syncBackends()
	ctx := syncTestContext(t, backends...)

	var (
		userID        = uu.IDv7()
		sameContent   = []byte("byte-identical across both versions")
		noopOnNew     = func(context.Context, *docdb.VersionInfo) error { return nil }
		firstVersion  = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		secondVersion = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
	)

	for _, backend := range backends {
		conn := backend.newConn(t)
		docID := uu.IDv7()

		err := conn.CreateDocument(
			ctx, uu.IDv7(), docID, userID, "initial version", firstVersion,
			[]fs.FileReader{fs.NewMemFile("unchanged.txt", sameContent)},
			noopOnNew,
		)
		require.NoError(t, err)

		var info *docdb.VersionInfo
		err = conn.AddDocumentVersion(
			ctx, docID, userID, "rewrite unchanged.txt with the same content",
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{
					Version: secondVersion,
					WriteFiles: []fs.FileReader{
						fs.NewMemFile("unchanged.txt", sameContent),
						fs.NewMemFile("added.txt", []byte("added content")),
					},
					RemoveFiles: []string{"never-there.txt"},
				}, nil
			},
			docdb.CaptureNewVersionInfo(&info),
		)
		require.NoError(t, err)

		// Every backend is held to the same literal lists, which is what makes
		// them identical to each other — the cross-implementation comparison a
		// restore actually requires. Nil rather than merely empty, because
		// VersionInfo.SetFileDeltas leaves a list without entries nil and every
		// implementation derives its change lists there.
		require.Equal(t, []string{"added.txt"}, info.AddedFiles, backend.name)
		require.Nil(t, info.ModifiedFiles,
			"%s: rewriting a file with byte-identical content does not change it", backend.name)
		require.Nil(t, info.RemovedFiles,
			"%s: removing a file the previous version never had removes nothing", backend.name)
	}
}
