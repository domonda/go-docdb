package integrationtests

import (
	"context"
	"errors"
	"testing"
	"time"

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
//
// storeconn finds some of these conflicts only after it has inserted versions,
// so its rollback has to put every predecessor link back as well. The links are
// compared separately because a HashedDocument carries no predecessors.
func TestRestoreDocument_ConflictsAgreeAcrossImplementations(t *testing.T) {
	docID, versions, docWith := newRestoreTestBackup(t)
	v0, v1, v2, v3, v4, v5 := versions[0], versions[1], versions[2], versions[3], versions[4], versions[5]

	for _, tc := range []struct {
		name string
		// The destination is built by restoring dest, deleting the version
		// deleted if it is set, and then merging merged if it is set.
		dest    *docdb.HashedDocument
		deleted *docdb.VersionTime
		merged  *docdb.HashedDocument
		// wantLinks are the predecessors before and after the refused merge.
		wantLinks map[docdb.VersionTime]*docdb.VersionTime
		backup    *docdb.HashedDocument
		wantErr   error
	}{
		{
			name:      "second successor",
			dest:      docWith(v0, v2),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v2: &v0},
			backup:    docWith(v0, v1),
			wantErr:   docdb.NewErrDocumentChanged(docID, v0),
		},
		{
			name:      "second first version",
			dest:      docWith(v1),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v1: nil},
			backup:    docWith(v0),
			wantErr:   docdb.NewErrDocumentAlreadyExists(docID),
		},
		{
			name:      "first version before a shared one",
			dest:      docWith(v1),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v1: nil},
			backup:    docWith(v0, v1),
			wantErr:   docdb.NewErrDocumentAlreadyExists(docID),
		},
		{
			// v4 named v1 before the merge inserted v1.
			name:      "successor of a deleted first version",
			dest:      docWith(v1, v4),
			deleted:   &v1,
			merged:    docWith(v0),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v1},
			backup:    docWith(v0, v1, v5),
			wantErr:   docdb.NewErrDocumentChanged(docID, v1),
		},
		{
			// The merge itself hands v3 from v0 to v1 and then to v2.
			name:      "relinked over adjacent missing versions",
			dest:      docWith(v0, v3, v5),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v3: &v0, v5: &v3},
			backup:    docWith(v0, v1, v2, v3, v4),
			wantErr:   docdb.NewErrDocumentChanged(docID, v3),
		},
		{
			// v3 named v1 before the merge, which only hands it from v1 to v2.
			name:      "successor of a deleted first version relinked",
			dest:      docWith(v1, v3, v5),
			deleted:   &v1,
			merged:    docWith(v0),
			wantLinks: map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v3: &v1, v5: &v3},
			backup:    docWith(v0, v1, v2, v3, v4),
			wantErr:   docdb.NewErrDocumentChanged(docID, v3),
		},
	} {
		for _, backend := range syncBackends() {
			t.Run(tc.name+"/"+backend.name, func(t *testing.T) {
				ctx := syncTestContext(t, backend)
				conn := backend.newConn(t)
				require.NoError(t, conn.RestoreDocument(ctx, tc.dest, false))
				if tc.deleted != nil {
					_, err := conn.DeleteDocumentVersion(ctx, docID, *tc.deleted)
					require.NoError(t, err)
				}
				if tc.merged != nil {
					require.NoError(t, conn.RestoreDocument(ctx, tc.merged, false))
				}
				before, err := docdb.ReadHashedDocument(ctx, conn, docID)
				require.NoError(t, err)
				require.Equal(t, tc.wantLinks, predecessorsOf(t, ctx, conn, docID))

				require.ErrorIs(t, conn.RestoreDocument(ctx, tc.backup, false), tc.wantErr)

				after, err := docdb.ReadHashedDocument(ctx, conn, docID)
				require.NoError(t, err)
				require.Equal(t, before, after)
				require.Equal(t, tc.wantLinks, predecessorsOf(t, ctx, conn, docID))
			})
		}
	}
}

// newRestoreTestBackup returns the versions of a document with six versions and
// a function returning a backup of it that holds only the passed versions. Every
// version has one file that no other version has, so restoring a missing version
// always writes a file.
func newRestoreTestBackup(t *testing.T) (docID uu.ID, versions []docdb.VersionTime, docWith func(...docdb.VersionTime) *docdb.HashedDocument) {
	t.Helper()
	docID = uu.IDv7()
	source := localfsdb.NewTestConn(t)
	versions = createSyncTestDocVersions(t, t.Context(), source, uu.IDv7(), docID, uu.IDv7(),
		"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt")
	full, err := docdb.ReadHashedDocument(t.Context(), source, docID)
	require.NoError(t, err)
	for version, hashedVersion := range full.Versions {
		content := []byte("only in " + version.String())
		hash := docdb.ContentHash(content)
		hashedVersion.FileHashes["own.txt"] = hash
		full.HashedFiles[hash] = content
	}
	return docID, versions, func(versions ...docdb.VersionTime) *docdb.HashedDocument {
		doc := *full
		doc.Versions = make(map[docdb.VersionTime]*docdb.HashedVersion, len(versions))
		for _, version := range versions {
			doc.Versions[version] = full.Versions[version]
		}
		return &doc
	}
}

// predecessorsOf returns the predecessor that every version of a document names.
func predecessorsOf(t *testing.T, ctx context.Context, conn docdb.Conn, docID uu.ID) map[docdb.VersionTime]*docdb.VersionTime {
	t.Helper()
	versions, err := conn.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	predecessors := make(map[docdb.VersionTime]*docdb.VersionTime, len(versions))
	for _, version := range versions {
		info, err := conn.DocumentVersionInfo(ctx, docID, version)
		require.NoError(t, err)
		predecessors[version] = info.PrevVersion
	}
	return predecessors
}

// appendTestVersion appends version to a document, adding one file.
func appendTestVersion(t *testing.T, ctx context.Context, conn docdb.Conn, docID uu.ID, version docdb.VersionTime) {
	t.Helper()
	require.NoError(t, conn.AddDocumentVersion(ctx, docID, uu.IDv7(), "appended",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{
				Version:    version,
				WriteFiles: []fs.FileReader{fs.NewMemFile("appended.txt", []byte("appended"))},
			}, nil
		},
		func(context.Context, *docdb.VersionInfo) error { return nil },
	))
}

// failingWriteStore fails the file write of one version after calling
// beforeFailing, if set.
type failingWriteStore struct {
	storeconn.DocumentStore

	failVersion   docdb.VersionTime
	beforeFailing func()
}

var errFailingWrite = errors.New("file write failed")

func (s *failingWriteStore) CreateDocumentVersion(ctx context.Context, docID uu.ID, version docdb.VersionTime, files []fs.FileReader) ([]*docdb.FileInfo, error) {
	if version.Equal(s.failVersion) {
		if s.beforeFailing != nil {
			s.beforeFailing()
		}
		return nil, errFailingWrite
	}
	return s.DocumentStore.CreateDocumentVersion(ctx, docID, version, files)
}

// interceptingMetadataStore calls afterListing once after a merge has listed the
// stored versions, and beforeInsert once before it inserts one.
type interceptingMetadataStore struct {
	storeconn.MetadataStore

	afterListing, beforeInsert func()
}

func (s *interceptingMetadataStore) DocumentCompanyID(ctx context.Context, docID uu.ID) (uu.ID, error) {
	if s.afterListing != nil {
		s.afterListing()
		s.afterListing = nil
	}
	return s.MetadataStore.DocumentCompanyID(ctx, docID)
}

func (s *interceptingMetadataStore) CreateDocumentVersion(ctx context.Context, in storeconn.CreateDocumentVersionInput) (*docdb.VersionInfo, error) {
	if s.beforeInsert != nil {
		s.beforeInsert()
		s.beforeInsert = nil
	}
	return s.MetadataStore.CreateDocumentVersion(ctx, in)
}

// TestRestoreDocument_RollbackRestoresPredecessors covers merges into storeconn
// that no check of the chain can refuse up front, because they fail for another
// reason after the metadata of a version was inserted.
func TestRestoreDocument_RollbackRestoresPredecessors(t *testing.T) {
	docID, versions, docWith := newRestoreTestBackup(t)
	v0, v1, v2, v3, v4, v5 := versions[0], versions[1], versions[2], versions[3], versions[4], versions[5]

	// newConns returns a conn, and one on the same stores that fails to write
	// the files of failVersion.
	newConns := func(t *testing.T, failVersion docdb.VersionTime) (conn, failing docdb.Conn, failingStore *failingWriteStore) {
		t.Helper()
		s3fixtures.FixtureCleanBucket(t)
		failingStore = &failingWriteStore{
			DocumentStore: s3fixtures.FixtureGlobalDocumentStore(t),
			failVersion:   failVersion,
		}
		return storeconn.New(failingStore.DocumentStore, pgstore.NewMetadataStore()),
			storeconn.New(failingStore, pgstore.NewMetadataStore()),
			failingStore
	}

	t.Run("keeps a link stored before the merge", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, _ := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v1, v4), false))
		_, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0), false))
		want := map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v1}
		require.Equal(t, want, predecessorsOf(t, ctx, conn, docID))

		// v4 is once a version only the destination has and once the version of
		// the backup that follows the inserted one.
		for _, backup := range []*docdb.HashedDocument{docWith(v0, v1), docWith(v0, v1, v4)} {
			require.ErrorIs(t, failing.RestoreDocument(ctx, backup, false), errFailingWrite)
			require.Equal(t, want, predecessorsOf(t, ctx, conn, docID))
		}

		// The same merge still completes the chain once the write succeeds.
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0, v1), false))
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v1: &v0, v4: &v1},
			predecessorsOf(t, ctx, conn, docID))
	})

	t.Run("undoes the relinks of the merge", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, _ := newConns(t, v2)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0, v3), false))

		require.ErrorIs(t, failing.RestoreDocument(ctx, docWith(v0, v1, v2, v3), false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v3: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})

	// Another writer deletes v3 after the merge handed it from v0 to v1, which
	// makes v4 name v1. v4 did not do so before the merge.
	t.Run("relinks a version whose predecessor was deleted meanwhile", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, failingStore := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0, v3, v4), false))
		failingStore.beforeFailing = func() {
			_, err := conn.DeleteDocumentVersion(ctx, docID, v3)
			require.NoError(t, err)
			require.Equal(t, &v1, predecessorsOf(t, ctx, conn, docID)[v4])
		}

		require.ErrorIs(t, failing.RestoreDocument(ctx, docWith(v0, v1, v3), false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})

	// Two merges insert v1 and fail. The first one relinks v4 to v1 while the
	// second one is running, and undoes that before the second one inserts v1.
	t.Run("undoes its relink after another failed merge", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, failingStore := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0, v4), false))
		backup := docWith(v0, v1, v4)

		metadataStore := &interceptingMetadataStore{MetadataStore: pgstore.NewMetadataStore()}
		second := storeconn.New(failingStore, metadataStore)
		// The second merge has listed the versions when it looks up the company.
		// The first one gets as far as its failing write, where the second one
		// continues up to its insert of v1, before which the first one returns.
		firstWrites, secondInserts := make(chan struct{}), make(chan struct{})
		firstErr := make(chan error, 1)
		metadataStore.afterListing = func() {
			failingStore.beforeFailing = func() {
				failingStore.beforeFailing = nil
				close(firstWrites)
				<-secondInserts
			}
			go func() { firstErr <- failing.RestoreDocument(ctx, backup, false) }()
			select {
			case <-firstWrites:
			case err := <-firstErr:
				require.FailNow(t, "the first merge returned before writing files", "error: %v", err)
			}
		}
		metadataStore.beforeInsert = func() {
			close(secondInserts)
			require.ErrorIs(t, <-firstErr, errFailingWrite)
		}

		require.ErrorIs(t, second.RestoreDocument(ctx, backup, false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})

	// v3 named the deleted v1 before the merge. Another writer deletes v3, which
	// makes v4 name v1 instead, and the refused merge must not change that.
	t.Run("keeps a link another writer handed over", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, failingStore := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v1, v3, v4), false))
		_, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0), false))
		failingStore.beforeFailing = func() {
			_, err := conn.DeleteDocumentVersion(ctx, docID, v3)
			require.NoError(t, err)
		}

		require.ErrorIs(t, failing.RestoreDocument(ctx, docWith(v0, v1), false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v1},
			predecessorsOf(t, ctx, conn, docID))
	})

	// v4 named the deleted v1 before the merge. Another writer replaces it with
	// v5, which must not keep naming the removed version.
	t.Run("relinks a version that replaced the kept successor", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, failingStore := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v1, v4), false))
		_, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0), false))
		failingStore.beforeFailing = func() {
			_, err := conn.DeleteDocumentVersion(ctx, docID, v4)
			require.NoError(t, err)
			appendTestVersion(t, ctx, conn, docID, v5)
		}

		require.ErrorIs(t, failing.RestoreDocument(ctx, docWith(v0, v1), false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v5: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})

	// Validate accepts two versions that are the same once truncated to
	// milliseconds. The second one is refused, after the first one took v4 over.
	t.Run("undoes its relink after a refused duplicate", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, _, _ := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0, v4), false))
		backup := docWith(v0, v1, v4)
		backup.Versions[docdb.VersionTime{Time: v1.Time.Add(time.Microsecond)}] = backup.Versions[v1]

		require.ErrorAs(t, conn.RestoreDocument(ctx, backup, false), &docdb.ErrVersionAlreadyExists{})
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v4: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})

	// A version another writer appends to an inserted one before the merge fails
	// was not stored before the call, so it must not keep naming the removed
	// version.
	t.Run("relinks a version appended meanwhile", func(t *testing.T) {
		ctx := pgfixtures.FixtureCtxWithTestTx(t)
		conn, failing, failingStore := newConns(t, v1)
		require.NoError(t, conn.RestoreDocument(ctx, docWith(v0), false))
		failingStore.beforeFailing = func() { appendTestVersion(t, ctx, conn, docID, v2) }

		require.ErrorIs(t, failing.RestoreDocument(ctx, docWith(v0, v1), false), errFailingWrite)
		require.Equal(t,
			map[docdb.VersionTime]*docdb.VersionTime{v0: nil, v2: &v0},
			predecessorsOf(t, ctx, conn, docID))
	})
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
