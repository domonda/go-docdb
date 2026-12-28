package localfsdb_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"unger.software/go-fs"
	"unger.software/go-fs/uuiddir"

	"github.com/domonda/go-docdb"
	"github.com/domonda/go-docdb/localfsdb"
	"github.com/domonda/go-errs"
	"github.com/domonda/go-types/uu"
	"github.com/domonda/golog"
	rootlog "github.com/domonda/golog/log"
)

func TestCreateDocument(t *testing.T) {
	var (
		conn             = localfsdb.NewTestConn(t)
		versionTime0     = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		defaultCompanyID = uu.IDFrom("2fc110fd-ed66-4a8f-9498-4dcb8386d300")
		defaultUserID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		defaultReason    = "TestCreateDocument"
	)
	type args struct {
		companyID uu.ID
		docID     uu.ID
		userID    uu.ID
		reason    string
		version   docdb.VersionTime
		files     []fs.FileReader
	}
	tests := []struct {
		name            string
		args            args
		wantVersionInfo *docdb.VersionInfo
		wantFiles       []fs.FileReader
		wantFinalErr    bool
		wantFinalErrAs  error
	}{
		{
			name:         "invalid input",
			args:         args{},
			wantFinalErr: true,
		},
		{
			// A document's first version must contain at least one file:
			// creating a document with no files is rejected, because a document
			// cannot start with an empty, change-less version.
			name: "create document without files is rejected",
			args: args{
				companyID: defaultCompanyID,
				docID:     uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171"),
				userID:    defaultUserID,
				reason:    defaultReason,
				version:   versionTime0,
				files:     nil,
			},
			wantFinalErr: true,
		},
		{
			name: "create document with 1 file",
			args: args{
				companyID: defaultCompanyID,
				docID:     uu.IDFrom("a3bf09b6-d2e4-400d-bdf1-fa0a63f934d1"),
				userID:    defaultUserID,
				reason:    defaultReason,
				version:   versionTime0,
				files:     newTestMemFiles("a.txt"),
			},
			wantVersionInfo: &docdb.VersionInfo{
				CompanyID:    defaultCompanyID,
				DocID:        uu.IDFrom("a3bf09b6-d2e4-400d-bdf1-fa0a63f934d1"),
				Version:      versionTime0,
				CommitUserID: defaultUserID,
				CommitReason: defaultReason,
				Files:        newTestFileInfos("a.txt"),
				AddedFiles:   []string{"a.txt"},
			},
			wantFiles: newTestMemFiles("a.txt"),
		},
		{
			name: "create document with 2 files",
			args: args{
				companyID: defaultCompanyID,
				docID:     uu.IDFrom("ba4260f6-18c7-4213-8afc-7d041ed7df8d"),
				userID:    defaultUserID,
				reason:    defaultReason,
				version:   versionTime0,
				files:     newTestMemFiles("a.txt", "b.txt"),
			},
			wantVersionInfo: &docdb.VersionInfo{
				CompanyID:    defaultCompanyID,
				DocID:        uu.IDFrom("ba4260f6-18c7-4213-8afc-7d041ed7df8d"),
				Version:      versionTime0,
				CommitUserID: defaultUserID,
				CommitReason: defaultReason,
				Files:        newTestFileInfos("a.txt", "b.txt"),
				AddedFiles:   []string{"a.txt", "b.txt"},
			},
			wantFiles: newTestMemFiles("a.txt", "b.txt"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotVersionInfo *docdb.VersionInfo
			err := conn.CreateDocument(
				t.Context(),
				tt.args.companyID,
				tt.args.docID,
				tt.args.userID,
				tt.args.reason,
				tt.args.version,
				tt.args.files,
				func(ctx context.Context, versionInfo *docdb.VersionInfo) error {
					gotVersionInfo = versionInfo
					return nil
				},
			)
			require.True(t, gotVersionInfo != nil && err == nil || gotVersionInfo == nil && err != nil)
			require.Equal(t, tt.wantVersionInfo, gotVersionInfo)
			if gotVersionInfo != nil {
				require.NoError(t, docdb.CheckConnDocumentVersionFiles(t.Context(), conn, tt.args.docID, gotVersionInfo.Version, tt.wantFiles))
			}
			if tt.wantFinalErrAs != nil {
				require.ErrorAs(t, err, tt.wantFinalErrAs)
				return
			}
			if tt.wantFinalErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			gotCompanyID, err := conn.DocumentCompanyID(t.Context(), tt.args.docID)
			require.NoError(t, err)
			require.Equal(t, defaultCompanyID, gotCompanyID)
		})
	}
}

// TestAddDocumentVersion_RemoveAllFilesRejected verifies that a new version
// cannot remove every file of a document: at least one file must remain in
// every version.
func TestAddDocumentVersion_RemoveAllFilesRejected(t *testing.T) {
	conn := localfsdb.NewTestConn(t)
	companyID := uu.IDv4()
	docID := uu.IDv4()
	userID := uu.IDv4()
	v0 := docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")

	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "init", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// Removing the only file would leave the new version with zero files.
	err := conn.AddDocumentVersion(
		t.Context(), docID, userID, "remove all files",
		docdb.CreateVersionRemoveFiles("a.txt"),
		noopOnNew,
	)
	require.Error(t, err)
	require.NotErrorIs(t, err, docdb.ErrNoChanges) // a distinct error, not no-change
	require.ErrorContains(t, err, "at least one file")
}

func TestAddDocumentVersion(t *testing.T) {
	var (
		conn             = localfsdb.NewTestConn(t)
		versionTime0     = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		versionTime1     = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.001")
		versionTime2     = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.002")
		versionTime3     = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.003")
		defaultCompanyID = uu.IDFrom("a5739df8-5351-4d46-ac80-49ac41e058f4")
		defaultUserID    = uu.IDFrom("ae7d5785-0a20-4745-b179-ca48ec81b493")
		createReason     = "TestAddDocumentVersion->Create first version"
		testError1       = errors.New("testError1")
		testError2       = errors.New("testError2")
	)
	type args struct {
		docID         uu.ID
		userID        uu.ID
		reason        string
		createVersion docdb.CreateVersionFunc
	}
	type call struct {
		args                  args
		onNewVersionResultErr error
		wantVersionInfo       *docdb.VersionInfo
		wantFiles             []fs.FileReader
	}
	tests := []struct {
		name            string
		createCompanyID uu.ID
		createDocID     uu.ID
		createUserID    uu.ID
		createReason    string
		createVersion   docdb.VersionTime
		createFiles     []fs.FileReader
		calls           []call
		wantFinalErr    bool
		wantFinalErrIs  error
		wantFinalErrAs  error
	}{
		{
			name:            "invalid call",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("a920f1ab-f150-4455-96ec-af3747f0fa78"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls:           []call{{}},
			wantFinalErr:    true,
		},
		{
			name:            "createVersion returns error",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("142f465b-bc8b-4285-aed8-21917c924e47"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("142f465b-bc8b-4285-aed8-21917c924e47"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return nil, testError1
						},
					},
					onNewVersionResultErr: nil,
				},
			},
			wantFinalErrIs: testError1,
		},
		{
			name:            "no changes",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("cae28b7d-1b76-4fe3-b362-758f88396239"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("cae28b7d-1b76-4fe3-b362-758f88396239"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{Version: versionTime1}, nil
						},
					},
					onNewVersionResultErr: nil,
				},
			},
			wantFinalErrIs: docdb.ErrNoChanges,
		},
		{
			name:            "write identical file",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("21dc078a-b930-42ae-b4f6-6b8bea86050e"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("21dc078a-b930-42ae-b4f6-6b8bea86050e"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{Version: versionTime1, WriteFiles: newTestMemFiles("a.txt")}, nil
						},
					},
					onNewVersionResultErr: nil,
					wantVersionInfo:       nil,
					wantFiles:             nil,
				},
			},
			wantFinalErrIs: docdb.ErrNoChanges,
		},
		{
			name:            "change 1 file",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{
								Version:    versionTime1,
								WriteFiles: []fs.FileReader{fs.NewMemFile("a.txt", []byte("CHANGED"))},
							}, nil
						},
					},
					onNewVersionResultErr: nil,
					wantVersionInfo: &docdb.VersionInfo{
						CompanyID:     defaultCompanyID,
						DocID:         uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						Version:       versionTime1,
						PrevVersion:   &versionTime0,
						CommitUserID:  defaultUserID,
						CommitReason:  "second version",
						Files:         map[string]docdb.FileInfo{"a.txt": newFileInfo("a.txt", []byte("CHANGED"))},
						AddedFiles:    nil,
						RemovedFiles:  nil,
						ModifiedFiles: []string{"a.txt"},
					},
					wantFiles: []fs.FileReader{fs.NewMemFile("a.txt", []byte("CHANGED"))},
				},
				{
					args: args{
						docID:  uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						userID: defaultUserID,
						reason: "third version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{
								Version:    versionTime2,
								WriteFiles: []fs.FileReader{fs.NewMemFile("a.txt", []byte("CHANGED AGAIN"))},
							}, nil
						},
					},
					onNewVersionResultErr: nil,
					wantVersionInfo: &docdb.VersionInfo{
						CompanyID:     defaultCompanyID,
						DocID:         uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						Version:       versionTime2,
						PrevVersion:   &versionTime1,
						CommitUserID:  defaultUserID,
						CommitReason:  "third version",
						Files:         map[string]docdb.FileInfo{"a.txt": newFileInfo("a.txt", []byte("CHANGED AGAIN"))},
						AddedFiles:    nil,
						RemovedFiles:  nil,
						ModifiedFiles: []string{"a.txt"},
					},
					wantFiles: []fs.FileReader{fs.NewMemFile("a.txt", []byte("CHANGED AGAIN"))},
				},
				{
					args: args{
						docID:  uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						userID: defaultUserID,
						reason: "fourth version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							newCompanyID := uu.IDMust("32b72879-b489-4d5d-9187-eba8127cc168")
							return &docdb.CreateVersionResult{
								Version:      versionTime3,
								WriteFiles:   newTestMemFiles("b.txt"),
								RemoveFiles:  []string{"a.txt"},
								NewCompanyID: uu.NullableID(newCompanyID),
							}, nil
						},
					},
					onNewVersionResultErr: nil,
					wantVersionInfo: &docdb.VersionInfo{
						CompanyID:     uu.IDMust("32b72879-b489-4d5d-9187-eba8127cc168"),
						DocID:         uu.IDFrom("e48162a3-10b2-471b-8feb-adef5bffd279"),
						Version:       versionTime3,
						PrevVersion:   &versionTime2,
						CommitUserID:  defaultUserID,
						CommitReason:  "fourth version",
						Files:         newTestFileInfos("b.txt"),
						AddedFiles:    []string{"b.txt"},
						RemovedFiles:  []string{"a.txt"},
						ModifiedFiles: nil,
					},
					wantFiles: newTestMemFiles("b.txt"),
				},
			},
		},
		{
			name:            "file in both WriteFiles and RemoveFiles",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("d8c4e0a7-2f3b-4a91-b5d6-1e7f8c9a0b2d"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("d8c4e0a7-2f3b-4a91-b5d6-1e7f8c9a0b2d"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{
								Version:     versionTime1,
								WriteFiles:  []fs.FileReader{fs.NewMemFile("a.txt", []byte("CHANGED"))},
								RemoveFiles: []string{"a.txt"},
							}, nil
						},
					},
				},
			},
			wantFinalErr: true,
		},
		{
			name:            "onNewVersion returns error",
			createCompanyID: defaultCompanyID,
			createDocID:     uu.IDFrom("0a007614-c66c-4af5-97ba-337c32ae2bc2"),
			createUserID:    defaultUserID,
			createReason:    createReason,
			createVersion:   versionTime0,
			createFiles:     newTestMemFiles("a.txt"),
			calls: []call{
				{
					args: args{
						docID:  uu.IDFrom("0a007614-c66c-4af5-97ba-337c32ae2bc2"),
						userID: defaultUserID,
						reason: "second version",
						createVersion: func(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider) (*docdb.CreateVersionResult, error) {
							return &docdb.CreateVersionResult{
								Version:    versionTime1,
								WriteFiles: newTestMemFiles("b.txt"),
							}, nil
						},
					},
					onNewVersionResultErr: testError2,
					wantVersionInfo:       nil,
					wantFiles:             nil,
				},
			},
			wantFinalErrIs: testError2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lastVersionInfo *docdb.VersionInfo
			err := conn.CreateDocument(
				t.Context(),
				tt.createCompanyID,
				tt.createDocID,
				tt.createUserID,
				tt.createReason,
				tt.createVersion,
				tt.createFiles,
				func(ctx context.Context, versionInfo *docdb.VersionInfo) error {
					lastVersionInfo = versionInfo
					return nil
				},
			)
			require.NoError(t, err)
			require.Equal(t, versionTime0, lastVersionInfo.Version)

			for i, call := range tt.calls {
				var gotVersionInfo *docdb.VersionInfo
				err = conn.AddDocumentVersion(
					t.Context(),
					call.args.docID,
					call.args.userID,
					call.args.reason,
					call.args.createVersion,
					func(ctx context.Context, versionInfo *docdb.VersionInfo) error {
						gotVersionInfo = versionInfo
						return call.onNewVersionResultErr
					},
				)
				// Only last call error is compared with wantFinalErrAs
				// all calls before that must not return an error
				if i < len(tt.calls)-1 {
					require.NoError(t, err)
				}
				if err != nil {
					continue // No further checks after error because other results are undefined
				}
				require.NotNil(t, gotVersionInfo, "version info must not be nil when error is nil")
				require.Equal(t, call.wantVersionInfo, gotVersionInfo)
				if gotVersionInfo != nil {
					require.NoError(t, docdb.CheckConnDocumentVersionFiles(t.Context(), conn, call.args.docID, gotVersionInfo.Version, call.wantFiles))
				}
			}
			if tt.wantFinalErrIs != nil {
				require.ErrorIs(t, err, tt.wantFinalErrIs)
				return
			}
			if tt.wantFinalErrAs != nil {
				require.ErrorAs(t, err, tt.wantFinalErrAs)
				return
			}
			if tt.wantFinalErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRestoreDocument(t *testing.T) {
	var (
		ctx         = t.Context()
		companyID   = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		otherCompID = uu.IDFrom("9f8e7d6c-5b4a-4210-bedc-ba9876543210")
		docID       = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID      = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		version0    = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		version1    = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		version2    = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	setup := func(t *testing.T) (*localfsdb.Conn, *docdb.HashedDocument) {
		t.Helper()
		conn := localfsdb.NewTestConn(t)
		require.NoError(t, conn.CreateDocument(
			ctx, companyID, docID, userID, "v0",
			version0, newTestMemFiles("a.txt"),
			noopOnNew,
		))
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, "v1",
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{
					Version:    version1,
					WriteFiles: newTestMemFiles("b.txt"),
				}, nil
			},
			noopOnNew,
		))
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, "v2",
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{
					Version:     version2,
					RemoveFiles: []string{"a.txt"},
				}, nil
			},
			noopOnNew,
		))
		backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
		require.NoError(t, err)
		return conn, backup
	}

	assertMatches := func(t *testing.T, target docdb.Conn, backup *docdb.HashedDocument) {
		t.Helper()
		got, err := docdb.ReadHashedDocument(ctx, target, backup.ID)
		require.NoError(t, err)
		require.Equal(t, backup.ID, got.ID)
		require.Equal(t, backup.CompanyID, got.CompanyID)
		require.Equal(t, backup.HashedFiles, got.HashedFiles)
		require.Equal(t, len(backup.Versions), len(got.Versions))
		for v, hv := range backup.Versions {
			gotHV, ok := got.Versions[v]
			require.True(t, ok, "version %s missing", v)
			require.Equal(t, hv.CommitUserID, gotHV.CommitUserID)
			require.Equal(t, hv.CommitReason, gotHV.CommitReason)
			require.Equal(t, hv.FileHashes, gotHV.FileHashes)
		}
	}

	t.Run("recreate=true on fresh conn", func(t *testing.T) {
		_, backup := setup(t)
		target := localfsdb.NewTestConn(t)
		require.NoError(t, target.RestoreDocument(ctx, backup, true))
		assertMatches(t, target, backup)
	})

	t.Run("recreate=false on fresh conn", func(t *testing.T) {
		_, backup := setup(t)
		target := localfsdb.NewTestConn(t)
		require.NoError(t, target.RestoreDocument(ctx, backup, false))
		assertMatches(t, target, backup)
	})

	t.Run("recreate=true replaces modified existing", func(t *testing.T) {
		target, backup := setup(t)
		_, err := target.DeleteDocumentVersion(ctx, docID, version1)
		require.NoError(t, err)
		require.NoError(t, target.RestoreDocument(ctx, backup, true))
		assertMatches(t, target, backup)
	})

	t.Run("recreate=false fills in missing version, keeps existing", func(t *testing.T) {
		target, backup := setup(t)
		_, err := target.DeleteDocumentVersion(ctx, docID, version1)
		require.NoError(t, err)
		require.NoError(t, target.RestoreDocument(ctx, backup, false))
		assertMatches(t, target, backup)
	})

	t.Run("recreate=false fills in missing earliest version with correct metadata", func(t *testing.T) {
		target, backup := setup(t)
		// Delete the earliest version so restore must re-add it as the first
		// version of the document, with no predecessor.
		_, err := target.DeleteDocumentVersion(ctx, docID, version0)
		require.NoError(t, err)
		require.NoError(t, target.RestoreDocument(ctx, backup, false))
		assertMatches(t, target, backup)

		// The restored earliest version must be diffed against nothing, not
		// against a later on-disk version. assertMatches recomputes diffs, so
		// it cannot catch a corrupt stored VersionInfo — check it directly.
		info, err := target.DocumentVersionInfo(ctx, docID, version0)
		require.NoError(t, err)
		require.Nil(t, info.PrevVersion)
		require.Equal(t, []string{"a.txt"}, info.AddedFiles)
		require.Empty(t, info.ModifiedFiles)
		require.Empty(t, info.RemovedFiles)
	})

	t.Run("recreate=false skips already-present versions", func(t *testing.T) {
		target, backup := setup(t)
		// All versions present — restore should be a no-op.
		require.NoError(t, target.RestoreDocument(ctx, backup, false))
		assertMatches(t, target, backup)
	})

	t.Run("recreate=false errors on companyID mismatch", func(t *testing.T) {
		target, backup := setup(t)
		backup.CompanyID = otherCompID
		err := target.RestoreDocument(ctx, backup, false)
		require.Error(t, err)
	})

	t.Run("rejects invalid HashedDocument", func(t *testing.T) {
		target := localfsdb.NewTestConn(t)
		err := target.RestoreDocument(ctx, &docdb.HashedDocument{}, true)
		require.Error(t, err)
	})
}

func TestCompanyIDs(t *testing.T) {
	ctx := t.Context()
	conn := localfsdb.NewTestConn(t)
	userID := uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
	version := docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")

	t.Run("returns nil when no documents exist", func(t *testing.T) {
		companyIDs, err := conn.CompanyIDs(ctx)
		require.NoError(t, err)
		require.Nil(t, companyIDs)
	})

	t.Run("returns all companies sorted by ID", func(t *testing.T) {
		companyA := uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyB := uu.IDFrom("22222222-2222-4222-8222-222222222222")
		companyC := uu.IDFrom("33333333-3333-4333-8333-333333333333")
		// Create companies out of sorted order; companyB gets two documents to
		// prove each company is reported once regardless of document count.
		create := func(companyID uu.ID) {
			require.NoError(t, conn.CreateDocument(
				ctx, companyID, uu.IDv7(), userID, "init", version,
				newTestMemFiles("a.txt"), noopOnNew,
			))
		}
		create(companyC)
		create(companyA)
		create(companyB)
		create(companyB)

		companyIDs, err := conn.CompanyIDs(ctx)
		require.NoError(t, err)
		require.Equal(t, uu.IDSlice{companyA, companyB, companyC}, companyIDs)
	})
}

func TestCompanyDocumentIDs(t *testing.T) {
	ctx := t.Context()
	conn := localfsdb.NewTestConn(t)
	userID := uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
	version := docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")

	t.Run("returns nil for company without documents", func(t *testing.T) {
		// The company directory never existed, so enumeration must not error.
		docIDs, err := conn.CompanyDocumentIDs(ctx, uu.IDv7())
		require.NoError(t, err)
		require.Nil(t, docIDs)
	})

	t.Run("returns all documents sorted by ID", func(t *testing.T) {
		companyID := uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		idA := uu.IDFrom("11111111-1111-4111-8111-111111111111")
		idB := uu.IDFrom("22222222-2222-4222-8222-222222222222")
		idC := uu.IDFrom("33333333-3333-4333-8333-333333333333")
		// Create out of sorted order to prove the result is sorted by ID.
		for _, docID := range []uu.ID{idC, idA, idB} {
			require.NoError(t, conn.CreateDocument(
				ctx, companyID, docID, userID, "init", version,
				newTestMemFiles("a.txt"), noopOnNew,
			))
		}
		// A document of a different company must not be included.
		otherCompanyID := uu.IDFrom("9f8e7d6c-5b4a-4210-bedc-ba9876543210")
		require.NoError(t, conn.CreateDocument(
			ctx, otherCompanyID, uu.IDv7(), userID, "init", version,
			newTestMemFiles("a.txt"), noopOnNew,
		))

		docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
		require.NoError(t, err)
		require.Equal(t, uu.IDSlice{idA, idB, idC}, docIDs)
	})
}

// newTestConnDirs returns a conn over a fresh temp dir together with its two
// top-level directories, which localfsdb.NewTestConn does not expose. Tests that
// assert on the on-disk layout need them to build uuiddir paths.
func newTestConnDirs(t *testing.T) (conn *localfsdb.Conn, documentsDir, companiesDir fs.File) {
	t.Helper()
	tmp := fs.File(t.TempDir())
	documentsDir = tmp.Join("documents")
	companiesDir = tmp.Join("companies")
	require.NoError(t, documentsDir.MakeDir())
	require.NoError(t, companiesDir.MakeDir())
	return localfsdb.NewConn(documentsDir, companiesDir), documentsDir, companiesDir
}

// noopOnNew is the docdb.OnNewVersionFunc for a test that does not care about
// the callback.
func noopOnNew(context.Context, *docdb.VersionInfo) error { return nil }

func newTestMemFiles(filenames ...string) []fs.FileReader {
	files := make([]fs.FileReader, len(filenames))
	for i, filename := range filenames {
		files[i] = fs.NewMemFile(filename, []byte(filename)) // Use filename as content
	}
	return files
}

func newTestFileInfos(filenames ...string) map[string]docdb.FileInfo {
	infos := make(map[string]docdb.FileInfo, len(filenames))
	for _, filename := range filenames {
		// Use filename as content
		infos[filename] = docdb.FileInfo{
			Name: filename,
			Size: int64(len(filename)),
			Hash: docdb.ContentHash([]byte(filename)),
		}
	}
	return infos
}

func newFileInfo(filename string, data []byte) docdb.FileInfo {
	return docdb.FileInfo{
		Name: filename,
		Size: int64(len(data)),
		Hash: docdb.ContentHash(data),
	}
}

// func equalInfoWithoutVersionTime(a, b *docdb.VersionInfo) bool {
// 	if a == b {
// 		return true
// 	}
// 	if a == nil || b == nil {
// 		return false
// 	}
// 	return a.DocID == b.DocID &&
// 		a.CommitUserID == b.CommitUserID &&
// 		a.CommitReason == b.CommitReason &&
// 		maps.Equal(a.Files, b.Files) &&
// 		slices.Equal(a.AddedFiles, b.AddedFiles) &&
// 		slices.Equal(a.RemovedFiles, b.RemovedFiles) &&
// 		slices.Equal(a.ModifiedFiles, b.ModifiedFiles)
// }

func TestCreateDocument_PathConflict(t *testing.T) {
	// given a fresh localfsdb conn and an orphan regular file planted at one
	// of the UUID-split path components under companies/{companyID}/
	conn, _, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		version   = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// Plant a regular file at companies/{companyID}/c5/38a/c93/2cf049a9
	// (the 4th UUID-split level of docID c538ac93-2cf0-49a9-8378-22cd48b5ab84,
	// which would normally be a directory). This mirrors the on-disk state
	// that produces "file already exists" errors in production.
	orphanParent := companiesDir.Join(companyID.String(), "c5", "38a", "c93")
	require.NoError(t, orphanParent.MakeAllDirs())
	orphanContent := []byte("orphan regular file")
	require.NoError(t, orphanParent.Join("2cf049a9").WriteAll(t.Context(), orphanContent))

	// when CreateDocument runs against that state
	err := conn.CreateDocument(
		t.Context(),
		companyID,
		docID,
		userID,
		"TestCreateDocument_PathConflict",
		version,
		newTestMemFiles("a.txt"),
		func(ctx context.Context, vi *docdb.VersionInfo) error { return nil },
	)

	// then the returned error matches os.ErrExist and is unwrappable as
	// docdb.ErrPathConflict carrying the offending path's details
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrExist)

	var conflict docdb.ErrPathConflict
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, docID, conflict.DocID())
	require.Equal(t, companyID, conflict.CompanyID())
	require.Equal(t, "regular file", conflict.EntryType())
	require.Equal(t, int64(len(orphanContent)), conflict.Size())
	require.Contains(t, conflict.ConflictPath(), "/c5/38a/c93/2cf049a9")
}

// TestCreateDocument_PathConflictSymbolicLink is the symbolic link case of
// TestCreateDocument_PathConflict. The conflict is stat'ed through the link, so
// a link to a regular file reports as one; only a link to an entry that is
// neither a regular file nor a directory, like a socket, is named as a link.
func TestCreateDocument_PathConflictSymbolicLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping because creating symbolic links needs a privilege on windows")
	}

	// given a symbolic link to a socket at one of the UUID-split path
	// components of the document under companies/{companyID}/
	conn, _, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		version   = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// A socket path must stay below about 100 bytes, which t.TempDir does not
	// on macOS, so the socket gets a short temp dir of its own.
	socketDir, err := os.MkdirTemp("", "sock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "s")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	orphanParent := companiesDir.Join(companyID.String(), "c5", "38a", "c93")
	require.NoError(t, orphanParent.MakeAllDirs())
	require.NoError(t, os.Symlink(socketPath, orphanParent.Join("2cf049a9").LocalPath()))

	// when CreateDocument runs against that state
	err = conn.CreateDocument(
		t.Context(), companyID, docID, userID, "TestCreateDocument_PathConflictSymbolicLink", version,
		newTestMemFiles("a.txt"), noopOnNew,
	)

	// then the conflict names the link
	var conflict docdb.ErrPathConflict
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "symbolic link", conflict.EntryType())
	require.Contains(t, conflict.ConflictPath(), "/c5/38a/c93/2cf049a9")
}

// TestCreateDocument_ConcurrentSharedPathPrefix exercises the TOCTOU race
// inside [fs.File.MakeAllDirs] that surfaces in production as a "file
// already exists" error on what's actually a valid (empty) directory.
//
// Scenario: many email-import attachments processed in parallel against
// the same company. Each gets a fresh UUIDv7 docID, but adjacent IDs
// share the time-prefix bits, so their uuiddir paths overlap at multiple
// upper levels. Two goroutines concurrently calling MakeAllDirs on
// sibling leaf paths race on creating the shared intermediate
// directories; the loser sees os.Mkdir EEXIST and (pre-fix) returns
// [fs.ErrAlreadyExists] even though the path is now a valid directory.
//
// The fix in [fs.File.MakeDir] re-stats the path on EEXIST and treats
// "exists as a directory" as success (compatible with os.MkdirAll). This
// test runs N concurrent CreateDocument calls with manually-constructed
// docIDs that share the first 16 hex chars (= the first 4 uuiddir levels)
// and asserts that all succeed.
func TestCreateDocument_ConcurrentSharedPathPrefix(t *testing.T) {
	const (
		concurrency = 32
		// All docIDs share these first 16 hex chars (the 4-level uuiddir
		// prefix); the last 16 hex chars vary per goroutine.
		sharedPrefix = "c538ac932cf049a9"
	)

	conn := localfsdb.NewTestConn(t)
	companyID := uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
	userID := uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
	version := docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")

	// given a set of docIDs sharing the first 4 uuiddir levels
	docIDs := make([]uu.ID, concurrency)
	for i := range docIDs {
		suffix := fmt.Sprintf("%016x", uint64(i+1)<<48|0xab)
		raw := sharedPrefix + suffix
		var b [16]byte
		for j := range b {
			_, err := fmt.Sscanf(raw[2*j:2*j+2], "%x", &b[j])
			require.NoError(t, err)
		}
		id, err := uu.IDFromBytes(b[:])
		require.NoError(t, err)
		docIDs[i] = id
	}

	// when each docID is created concurrently for the same company
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		errs  []error
		ready = make(chan struct{})
	)
	wg.Add(concurrency)
	for _, id := range docIDs {
		go func(docID uu.ID) {
			defer wg.Done()
			<-ready
			err := conn.CreateDocument(
				t.Context(),
				companyID,
				docID,
				userID,
				"TestCreateDocument_ConcurrentSharedPathPrefix",
				version,
				newTestMemFiles("a.txt"),
				func(ctx context.Context, vi *docdb.VersionInfo) error { return nil },
			)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("docID %s: %w", docID, err))
				mu.Unlock()
			}
		}(id)
	}
	close(ready)
	wg.Wait()

	// then every CreateDocument call must succeed; without the race fix,
	// some goroutines hit "file already exists" on a shared intermediate dir
	require.Empty(t, errs, "concurrent CreateDocument with shared path prefix produced errors")

	// and every doc must be readable back through the conn
	for _, id := range docIDs {
		gotCompanyID, err := conn.DocumentCompanyID(t.Context(), id)
		require.NoError(t, err, "doc %s not readable after create", id)
		require.Equal(t, companyID, gotCompanyID, "doc %s mapped to wrong company", id)
	}
}

// TestVersionDirWithHiddenFiles covers a version directory polluted with files
// that no version info tracks: a .DS_Store left by a Finder visit, the temp
// file of an interrupted rsync, an NFS silly-rename. Such a file must not be
// reported as a file of the version — otherwise every reader of the document
// fails, and a bulk operation over a whole company aborts on it.
func TestVersionDirWithHiddenFiles(t *testing.T) {
	// given a document with one version
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID  = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID      = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID     = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0         = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		newVersion *docdb.VersionInfo
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "TestVersionDirWithHiddenFiles", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when hidden files and a sub-directory appear in the version directory
	versionDir := uuiddir.Join(documentsDir, docID).Join(v0.String())
	require.True(t, versionDir.IsDir())
	require.NoError(t, versionDir.Join(".DS_Store").WriteAllString(t.Context(), "Finder cruft"))
	require.NoError(t, versionDir.Join(".a.txt.4Xk9pQ").WriteAllString(t.Context(), "interrupted rsync"))
	require.NoError(t, versionDir.Join("subdir").MakeDir())

	// then they are not files of the version
	fileProvider, err := conn.DocumentVersionFileProvider(t.Context(), docID, v0)
	require.NoError(t, err)
	filenames, err := fileProvider.ListFiles(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"a.txt"}, filenames)

	// and the document is still readable as a whole
	doc, err := docdb.ReadHashedDocument(t.Context(), conn, docID)
	require.NoError(t, err)
	versions := doc.VersionTimes()
	require.Len(t, versions, 1)
	require.Equal(t, []string{"a.txt"}, slices.Sorted(maps.Keys(doc.Versions[versions[0]].FileHashes)))

	// and a new version neither adopts them nor reports them as removed
	require.NoError(t, conn.AddDocumentVersion(
		t.Context(), docID, userID, "add b.txt",
		docdb.CreateVersionWriteFiles(newTestMemFiles("b.txt")...),
		docdb.CaptureNewVersionInfo(&newVersion),
	))
	require.Equal(t, []string{"a.txt", "b.txt"}, slices.Sorted(maps.Keys(newVersion.Files)))
	require.Equal(t, []string{"b.txt"}, newVersion.AddedFiles)
	require.Empty(t, newVersion.ModifiedFiles)
	require.Empty(t, newVersion.RemovedFiles)
}

// panicFileReader is an fs.FileReader whose content cannot be read: every read
// path panics. Copying it into the new version directory is the last thing
// CreateDocument and AddDocumentVersion do before they have a complete version
// on disk, so it panics them at the point where the document or version
// directory exists but nothing that makes it valid has been written yet.
type panicFileReader struct {
	fs.FileReader
}

func newPanicFileReader(name string) fs.FileReader {
	return panicFileReader{FileReader: fs.NewMemFile(name, []byte(name))}
}

func (panicFileReader) ReadAll(context.Context) ([]byte, error) { panic("file reader blew up") }

func (panicFileReader) ReadAllContentHash(context.Context) ([]byte, string, error) {
	panic("file reader blew up")
}

func (panicFileReader) WriteTo(io.Writer) (int64, error) { panic("file reader blew up") }

func (panicFileReader) OpenReader() (fs.ReadCloser, error) { panic("file reader blew up") }

// TestCreateDocument_RollsBackOnPanic and TestAddDocumentVersion_RollsBackOnPanic
// are regression tests for the rollback defers keying on the named error result,
// which a panic never sets.
//
// A panic that escapes leaves the half-created document or version on disk: a
// document directory with no version info JSON, or a version directory the
// document's version list does not know about. Both make every later reader of
// that document fail, and neither is repaired by retrying the call — the
// document then already exists. The panic has to reach the rollback as an
// error, which is what deferring errs.RecoverPanicAsError after the rollback
// (so it runs before it) does. Calling recover from inside the rollback closure
// would not: recover only recovers when the deferred function calls it itself.
func TestCreateDocument_RollsBackOnPanic(t *testing.T) {
	// given a conn with no document
	conn, documentsDir, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// when creating it panics while writing the version's files
	err := conn.CreateDocument(
		t.Context(), companyID, docID, userID, "TestCreateDocument_RollsBackOnPanic", v0,
		[]fs.FileReader{newPanicFileReader("a.txt")}, noopOnNew,
	)

	// then the panic is returned as an error rather than escaping
	require.ErrorContains(t, err, "file reader blew up")

	// and nothing of the half-created document is left behind: neither the
	// document directory nor the company's reference to it.
	require.False(t, uuiddir.Join(documentsDir, docID).Exists(),
		"the document directory created before the panic must be rolled back")
	require.False(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).Exists(),
		"the company document directory created before the panic must be rolled back")

	// and the document can still be created afterwards, which a leftover
	// directory would refuse as ErrDocumentAlreadyExists.
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "retry after panic", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
}

func TestAddDocumentVersion_RollsBackOnPanic(t *testing.T) {
	// given a document with one version
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "TestAddDocumentVersion_RollsBackOnPanic", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when adding a version panics while writing its files
	err := conn.AddDocumentVersion(
		t.Context(), docID, userID, "add b.txt",
		docdb.CreateVersionWriteFiles(newPanicFileReader("b.txt")),
		noopOnNew,
	)

	// then the panic is returned as an error rather than escaping
	require.ErrorContains(t, err, "file reader blew up")

	// and the document is left at the version it had before the call: the
	// half-written version directory is gone, so no reader sees a version the
	// document's version list does not know about.
	versions, err := conn.DocumentVersions(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, versions)
	// DocumentVersions skips a version directory without an info file, so it
	// reports a version directory left behind the same as a removed one. Only
	// the document directory itself tells them apart.
	requireDocumentDirEntries(t, uuiddir.Join(documentsDir, docID), v0)

	doc, err := docdb.ReadHashedDocument(t.Context(), conn, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, doc.VersionTimes())
	require.Equal(t, []string{"a.txt"}, slices.Sorted(maps.Keys(doc.Versions[v0].FileHashes)))

	// and a later version can still be added on top of v0
	var newVersion *docdb.VersionInfo
	require.NoError(t, conn.AddDocumentVersion(
		t.Context(), docID, userID, "add b.txt after panic",
		docdb.CreateVersionWriteFiles(newTestMemFiles("b.txt")...),
		docdb.CaptureNewVersionInfo(&newVersion),
	))
	require.Equal(t, []string{"a.txt", "b.txt"}, slices.Sorted(maps.Keys(newVersion.Files)))
}

// requireDocumentDirEntries requires docDir to hold exactly the company.id
// file and the directory and info file of each of versions.
func requireDocumentDirEntries(t *testing.T, docDir fs.File, versions ...docdb.VersionTime) {
	t.Helper()

	want := []string{"company.id"}
	for _, v := range versions {
		want = append(want, v.String(), v.String()+".json")
	}
	entries, err := os.ReadDir(docDir.LocalPath())
	require.NoError(t, err)
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	require.ElementsMatch(t, want, got, "entries of the document directory %s", docDir.Path())
}

// cancelWhen is a context that reports itself cancelled as soon as cancelled
// returns true, so a test can cancel a call between two of its file system
// operations, where a real cancellation only arrives by chance.
type cancelWhen struct {
	context.Context
	cancelled func() bool
}

func (c cancelWhen) Err() error {
	if c.cancelled() {
		return context.Canceled
	}
	return c.Context.Err()
}

// The RollsBackOnCancel tests pin that a call whose context is cancelled part
// way through is rolled back like any other failure.
//
// Cancellation is the most common way these calls fail, since onNewVersion is
// typically a database write under the caller's request context. go-fs takes
// that context for its reads and writes and refuses to start one once it is
// cancelled, so a rollback running on it would fail every removal and leave
// the half-written document or version behind. The rollbacks therefore run on
// context.WithoutCancel(ctx).
func TestCreateDocument_RollsBackOnCancel(t *testing.T) {
	// given a conn with no document
	conn, documentsDir, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// when the request is cancelled while onNewVersion runs
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := conn.CreateDocument(
		ctx, companyID, docID, userID, "TestCreateDocument_RollsBackOnCancel", v0,
		newTestMemFiles("a.txt"),
		func(ctx context.Context, _ *docdb.VersionInfo) error {
			cancel()
			return ctx.Err()
		},
	)

	// then the cancellation is returned and nothing of the document is left
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, uuiddir.Join(documentsDir, docID).Exists(),
		"the document directory must be rolled back")
	require.False(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).Exists(),
		"the company document directory must be rolled back")

	// and the document can be created again
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "retry after cancel", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
}

func TestAddDocumentVersion_RollsBackOnCancel(t *testing.T) {
	// given a document with one version
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2023-01-02_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "TestAddDocumentVersion_RollsBackOnCancel", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when the request is cancelled while onNewVersion runs
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := conn.AddDocumentVersion(
		ctx, docID, userID, "add b.txt",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("b.txt")}, nil
		},
		func(ctx context.Context, _ *docdb.VersionInfo) error {
			cancel()
			return ctx.Err()
		},
	)

	// then the cancellation is returned and the version directory and info
	// file written before onNewVersion are removed again
	require.ErrorIs(t, err, context.Canceled)
	requireDocumentDirEntries(t, uuiddir.Join(documentsDir, docID), v0)
	versions, err := conn.DocumentVersions(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, versions)
}

// TestAddDocumentVersion_CancelUndoesCompanyMove pins that a version moving the
// document to another company, whose onNewVersion fails on a cancelled
// context, leaves the document with its previous company. The version is
// rolled back, so a document left under the new company would belong to a
// company that none of its versions names.
func TestAddDocumentVersion_CancelUndoesCompanyMove(t *testing.T) {
	// given a document of company A
	conn := localfsdb.NewTestConn(t)

	var (
		companyA = uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyB = uu.IDFrom("22222222-2222-4222-8222-222222222222")
		docID    = uu.IDFrom("33333333-3333-4333-8333-333333333333")
		userID   = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0       = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1       = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyA, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when a version moving it to company B is cancelled while onNewVersion runs
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := conn.AddDocumentVersion(
		ctx, docID, userID, "move to B",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, NewCompanyID: companyB.Nullable()}, nil
		},
		func(ctx context.Context, _ *docdb.VersionInfo) error {
			cancel()
			return ctx.Err()
		},
	)
	require.ErrorIs(t, err, context.Canceled)

	// then the version is rolled back and the document still belongs to A
	versions, err := conn.DocumentVersions(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, versions)
	companyID, err := conn.DocumentCompanyID(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, companyA, companyID, "the undone move must give the document its company back")
	docIDsA, err := conn.CompanyDocumentIDs(t.Context(), companyA)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDsA)
	docIDsB, err := conn.CompanyDocumentIDs(t.Context(), companyB)
	require.NoError(t, err)
	require.Empty(t, docIDsB)
}

// TestAddDocumentVersion_CancelDuringCompanyMove pins that a company move is
// not interrupted between its steps. It removes the old company's marker
// before it writes company.id and the new marker, so a cancellation in between
// left the document listed under no company at all.
func TestAddDocumentVersion_CancelDuringCompanyMove(t *testing.T) {
	// given a document of company A
	conn, _, companiesDir := newTestConnDirs(t)

	var (
		companyA = uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyB = uu.IDFrom("22222222-2222-4222-8222-222222222222")
		docID    = uu.IDFrom("33333333-3333-4333-8333-333333333333")
		userID   = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0       = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1       = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyA, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when a version moving it to company B is cancelled as soon as company
	// A's marker is removed
	markerA := uuiddir.Join(companiesDir.Join(companyA.String()), docID)
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool { return !markerA.Exists() }}
	addErr := conn.AddDocumentVersion(
		ctx, docID, userID, "move to B",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, NewCompanyID: companyB.Nullable()}, nil
		},
		noopOnNew,
	)

	// then the document belongs to the company its latest version names,
	// whether the move was completed or undone, and is listed under it
	versions, err := conn.DocumentVersions(t.Context(), docID)
	require.NoError(t, err)
	latest, err := conn.DocumentVersionInfo(t.Context(), docID, versions[len(versions)-1])
	require.NoError(t, err)
	companyID, err := conn.DocumentCompanyID(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, latest.CompanyID, companyID,
		"the document must belong to the company of its latest version (AddDocumentVersion error: %v)", addErr)
	docIDs, err := conn.CompanyDocumentIDs(t.Context(), companyID)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDs,
		"the document must be listed under its company %s", companyID)
}

func TestRestoreDocument_RollsBackOnCancel(t *testing.T) {
	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)
	source := localfsdb.NewTestConn(t)
	require.NoError(t, source.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
	backup, err := docdb.ReadHashedDocument(t.Context(), source, docID)
	require.NoError(t, err)

	tests := []struct {
		name string
		// cancelAt returns the path whose creation cancels the restore
		cancelAt func(docDir fs.File) fs.File
	}{
		{
			// before the rollback is registered, where a cancelled write left
			// an empty document directory that every later restore refused
			name:     "while creating the document",
			cancelAt: func(docDir fs.File) fs.File { return docDir },
		},
		{
			name:     "while writing a version",
			cancelAt: func(docDir fs.File) fs.File { return docDir.Join(v0.String()) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given a conn without the document
			conn, documentsDir, companiesDir := newTestConnDirs(t)
			docDir := uuiddir.Join(documentsDir, docID)

			// when the restore is cancelled part way through
			cancelAt := tt.cancelAt(docDir)
			ctx := cancelWhen{Context: t.Context(), cancelled: cancelAt.Exists}
			err := conn.RestoreDocument(ctx, backup, false)

			// then the cancellation is returned and nothing of the document is left
			require.ErrorIs(t, err, context.Canceled)
			require.False(t, docDir.Exists(), "the document directory must be rolled back")
			require.False(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).Exists(),
				"the company document directory must be rolled back")

			// and the document can be restored again
			require.NoError(t, conn.RestoreDocument(t.Context(), backup, false))
			restored, err := docdb.ReadHashedDocument(t.Context(), conn, docID)
			require.NoError(t, err)
			require.Equal(t, backup, restored)
		})
	}
}

// requireListedIfExists requires the document to be listed under companyID if
// it is still on disk, and under no company if it is gone.
func requireListedIfExists(t *testing.T, conn *localfsdb.Conn, companyID, docID uu.ID) {
	t.Helper()

	exists, err := conn.DocumentExists(t.Context(), docID)
	require.NoError(t, err)
	docIDs, err := conn.CompanyDocumentIDs(t.Context(), companyID)
	require.NoError(t, err)
	if exists {
		require.Equal(t, uu.IDSlice{docID}, docIDs, "a document on disk must stay listed under its company")
	} else {
		require.Empty(t, docIDs, "a removed document must not stay listed under its company")
	}
}

// TestDeleteDocument_CancelBetweenRemovals pins that DeleteDocument is not
// interrupted between removing the company marker and removing the document,
// which left the document on disk but listed under no company.
func TestDeleteDocument_CancelBetweenRemovals(t *testing.T) {
	// given a document of a company
	conn, documentsDir, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when the delete is cancelled as soon as the company marker is removed
	marker := uuiddir.Join(companiesDir.Join(companyID.String()), docID)
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool { return !marker.Exists() }}
	err := conn.DeleteDocument(ctx, docID)

	// then the delete completes
	require.NoError(t, err)
	require.False(t, uuiddir.Join(documentsDir, docID).Exists())
	requireListedIfExists(t, conn, companyID, docID)
}

// TestDeleteDocumentVersion_CancelAfterRemovingLastVersion pins that deleting
// the last version is not interrupted between removing the version and removing
// the document, which left a document without any versions that only
// DeleteDocument could clear.
func TestDeleteDocumentVersion_CancelAfterRemovingLastVersion(t *testing.T) {
	// given a document with one version
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))

	// when deleting that version is cancelled as soon as its directory is removed
	docDir := uuiddir.Join(documentsDir, docID)
	versionDir := docDir.Join(v0.String())
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool { return !versionDir.Exists() }}
	leftVersions, err := conn.DeleteDocumentVersion(ctx, docID, v0)

	// then the document is removed with its last version
	require.NoError(t, err)
	require.Empty(t, leftVersions)
	require.False(t, docDir.Exists(), "deleting the last version must not leave a document without versions")
	requireListedIfExists(t, conn, companyID, docID)
}

// TestDeleteDocumentVersion_CancelBeforeRelink pins that deleting a version in
// the middle of the chain is not interrupted between removing the version and
// relinking its successor onto its predecessor, which left the successor
// naming a version the document no longer has.
//
// Value: protects=the successor of a deleted middle version is relinked even
// when the context is cancelled once the version directory is gone;
// fails_when=the relink runs on the cancelled context; why_new=only the
// last-version branch had a cancel test; seam=none (test-only ctx double);
// no_claim=race window only in production
func TestDeleteDocumentVersion_CancelBeforeRelink(t *testing.T) {
	// given a document with the versions v0, v1 and v2, where v2 names v1 as
	// its predecessor
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.002")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	for _, version := range []docdb.VersionTime{v1, v2} {
		filename := "f" + version.String() + ".txt"
		require.NoError(t, conn.AddDocumentVersion(
			t.Context(), docID, userID, "add "+filename,
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{Version: version, WriteFiles: newTestMemFiles(filename)}, nil
			},
			noopOnNew,
		))
	}

	// when deleting v1 is cancelled as soon as its directory is removed
	versionDir := uuiddir.Join(documentsDir, docID).Join(v1.String())
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool { return !versionDir.Exists() }}
	leftVersions, err := conn.DeleteDocumentVersion(ctx, docID, v1)

	// then the delete completes and v2 is chained onto v0
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v2}, leftVersions)
	v2Info, err := conn.DocumentVersionInfo(t.Context(), docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v0, v2Info.PrevVersion, "v2 must be relinked onto v0, not keep naming the deleted v1")
}

// TestDeleteDocumentVersion_CancelWhileReadingInfo pins that a delete whose
// context is cancelled while it reads the version's info file stops there,
// before anything is removed, and does not report the read as an unreadable
// info file. Treated like one, the delete was logged as going ahead without
// relinking the successor, and only the context check of the removal after it
// kept the version from being deleted with its successor left naming it.
func TestDeleteDocumentVersion_CancelWhileReadingInfo(t *testing.T) {
	// given a document with the versions v0, v1 and v2, where v2 names v1 as
	// its predecessor
	conn, documentsDir, _ := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.002")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	for _, version := range []docdb.VersionTime{v1, v2} {
		filename := "f" + version.String() + ".txt"
		require.NoError(t, conn.AddDocumentVersion(
			t.Context(), docID, userID, "add "+filename,
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{Version: version, WriteFiles: newTestMemFiles(filename)}, nil
			},
			noopOnNew,
		))
	}

	// and every message localfsdb logs is recorded
	var logged []string
	prevConfig := rootlog.Config
	rootlog.Config = golog.NewConfig(
		rootlog.Levels,
		golog.AllLevelsActive,
		golog.NewCallbackWriterConfig(func(_ time.Time, _ golog.Level, _, text string, _ golog.Attribs) {
			logged = append(logged, text)
		}),
	)
	t.Cleanup(func() { rootlog.Config = prevConfig })

	// when deleting v1 is cancelled after the entry check, so the first thing
	// to see the cancellation is the read of v1's info file
	var errCalls int
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool {
		errCalls++
		return errCalls > 1
	}}
	_, err := conn.DeleteDocumentVersion(ctx, docID, v1)

	// then the delete stops with the cancellation and removes nothing
	require.ErrorIs(t, err, context.Canceled)
	docDir := uuiddir.Join(documentsDir, docID)
	require.True(t, docDir.Join(v1.String()).Exists(), "the version directory must not be removed")
	require.True(t, docDir.Joinf("%s.json", v1).Exists(), "the version info file must not be removed")
	versions, err := conn.DocumentVersions(t.Context(), docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v1, v2}, versions)
	v2Info, err := conn.DocumentVersionInfo(t.Context(), docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v1, v2Info.PrevVersion, "v2 must keep naming v1, which is still there")

	// and the cancelled read is not reported as an unreadable info file
	for _, text := range logged {
		require.NotContains(t, text, "Can't read version info JSON file", "a cancelled read must not be logged as an unreadable info file")
	}
}

// TestRestoreDocumentRecreate_CancelBetweenRemovals pins that the up-front
// delete of a recreating restore is not interrupted between the company marker
// and the document, which left the old document on disk but listed under no
// company.
func TestRestoreDocumentRecreate_CancelBetweenRemovals(t *testing.T) {
	// given a document of a company and a backup of it
	conn, _, companiesDir := newTestConnDirs(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
	backup, err := docdb.ReadHashedDocument(t.Context(), conn, docID)
	require.NoError(t, err)

	// when recreating it is cancelled as soon as the company marker is removed
	marker := uuiddir.Join(companiesDir.Join(companyID.String()), docID)
	ctx := cancelWhen{Context: t.Context(), cancelled: func() bool { return !marker.Exists() }}
	_ = conn.RestoreDocument(ctx, backup, true)

	// then the document is listed under its company if it is still there
	requireListedIfExists(t, conn, companyID, docID)
}

// TestCreateDocumentHiddenFilesOnlyRejected covers the gap between the files a
// caller passes and the files the created version actually tracks.
//
// CreateDocument rejects a call with no files, because a document cannot start
// with an empty, change-less version. But the version's file list is built by
// enumerating the written directory through docdb.DirFileProvider, which does
// not report hidden entries as files of a version — so a caller passing only
// hidden files passed the len(files) check and produced exactly the version
// that check exists to reject: created without error, tracking nothing, and
// reading back empty through every reader of the document. The check has to be
// on the resulting file set, as it already is in AddDocumentVersion.
func TestCreateDocumentHiddenFilesOnlyRejected(t *testing.T) {
	conn := localfsdb.NewTestConn(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// given a document whose files are all hidden
	err := conn.CreateDocument(
		t.Context(), companyID, docID, userID, "hidden files only", v0,
		[]fs.FileReader{
			fs.NewMemFile(".env", []byte("SECRET=1")),
			fs.NewMemFile(".DS_Store", []byte("Finder cruft")),
		},
		noopOnNew,
	)

	// then the document is not created
	require.ErrorContains(t, err, "has no files")
	exists, existsErr := conn.DocumentExists(t.Context(), docID)
	require.NoError(t, existsErr)
	require.False(t, exists, "a rejected CreateDocument must leave no document behind")

	// and a document with one tracked file among hidden ones is still created,
	// tracking only the file the version has
	var newVersion *docdb.VersionInfo
	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "one tracked file", v0,
		[]fs.FileReader{
			fs.NewMemFile(".env", []byte("SECRET=1")),
			fs.NewMemFile("invoice.pdf", []byte("invoice")),
		},
		docdb.CaptureNewVersionInfo(&newVersion),
	))
	require.Equal(t, []string{"invoice.pdf"}, slices.Sorted(maps.Keys(newVersion.Files)))
	require.Equal(t, []string{"invoice.pdf"}, newVersion.AddedFiles)
}

// TestRestoreDocumentHiddenFilesOnlyRejected covers the third path that builds a
// version's file set by enumerating a directory it just wrote. CreateDocument
// and AddDocumentVersion both refuse a version that ends up tracking nothing,
// and RestoreDocument is the path most likely to be handed such a version: the
// filenames come from a backup taken somewhere else, and storeconn addresses
// files by name and content hash, so it stores a dot-prefixed name like any
// other. Restoring one used to write the file, record a version with no files
// at all and report success — a document that every later reader, including
// ReadHashedDocument and the next backup, rejects.
//
// The check therefore lives in newVersionInfo, where a version's file set is
// established, so all three paths get it from the same place.
func TestRestoreDocumentHiddenFilesOnlyRejected(t *testing.T) {
	conn := localfsdb.NewTestConn(t)

	var (
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
		data      = []byte("SECRET=1")
		hash      = docdb.ContentHash(data)
	)

	// A structurally valid backup: the version has a file, it is just not one
	// that a version directory reports as its own.
	backup := &docdb.HashedDocument{
		ID:          docID,
		CompanyID:   companyID,
		HashedFiles: map[string][]byte{hash: data},
		Versions: map[docdb.VersionTime]*docdb.HashedVersion{
			v0: {
				CommitUserID: userID,
				CommitReason: "hidden files only",
				FileHashes:   map[string]string{".env": hash},
			},
		},
	}
	require.NoError(t, backup.Validate())

	err := conn.RestoreDocument(t.Context(), backup, false)
	require.ErrorContains(t, err, "has no files")

	exists, existsErr := conn.DocumentExists(t.Context(), docID)
	require.NoError(t, existsErr)
	require.False(t, exists, "a rejected restore must leave no document behind")
	companyDocIDs, err := conn.CompanyDocumentIDs(t.Context(), companyID)
	require.NoError(t, err)
	require.Empty(t, companyDocIDs, "a rejected restore must not leave the document listed under its company")
}

// TestMoveDocumentBetweenCompanies covers moving a document between companies
// with a new version, which is what records the move in the document's history:
// the versions before it keep naming the previous company, and only the latest
// version decides which company the document belongs to and is listed under.
func TestMoveDocumentBetweenCompanies(t *testing.T) {
	var (
		ctx           = t.Context()
		prevCompanyID = uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyID     = uu.IDFrom("22222222-2222-4222-8222-222222222222")
		docID         = uu.IDFrom("33333333-3333-4333-8333-333333333333")
		userID        = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0            = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1            = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)

	// A move changes nothing but the company: no file is written or removed.
	moveToCompany := func(companyID uu.ID, version docdb.VersionTime) docdb.CreateVersionFunc {
		return func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: version, NewCompanyID: companyID.Nullable()}, nil
		}
	}

	// newDoc returns a store holding the document at v0 alone, owned by
	// prevCompanyID; movedDoc returns one where v1 has moved it to companyID.
	//
	// Each subtest builds its own rather than sharing one store, so every one of
	// them states the state it asserts on and runs on its own under -run. Shared
	// across the subtests these fixtures made the last one delete the version the
	// earlier ones asserted on, which made all but the first pass only as long as
	// go test happened to run them in source order.
	newDoc := func(t *testing.T) *localfsdb.Conn {
		t.Helper()
		conn := localfsdb.NewTestConn(t)
		require.NoError(t, conn.CreateDocument(
			ctx, prevCompanyID, docID, userID, "init", v0,
			newTestMemFiles("a.txt"), noopOnNew,
		))
		return conn
	}
	movedDoc := func(t *testing.T) *localfsdb.Conn {
		t.Helper()
		conn := newDoc(t)
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, "USER_DOCUMENT_MOVE", moveToCompany(companyID, v1), noopOnNew,
		))
		return conn
	}

	t.Run("a version that only changes the company is not a change-less version", func(t *testing.T) {
		conn := newDoc(t)

		err := conn.AddDocumentVersion(ctx, docID, userID, "USER_DOCUMENT_MOVE", moveToCompany(companyID, v1), noopOnNew)
		require.NoError(t, err, "a move must not be rejected as ErrNoChanges")

		versions, err := conn.DocumentVersions(ctx, docID)
		require.NoError(t, err)
		require.Equal(t, []docdb.VersionTime{v0, v1}, versions)
	})

	t.Run("the versions before the move keep the previous company", func(t *testing.T) {
		conn := movedDoc(t)

		v0Info, err := conn.DocumentVersionInfo(ctx, docID, v0)
		require.NoError(t, err)
		require.Equal(t, prevCompanyID, v0Info.CompanyID)

		v1Info, err := conn.DocumentVersionInfo(ctx, docID, v1)
		require.NoError(t, err)
		require.Equal(t, companyID, v1Info.CompanyID)
	})

	t.Run("the document belongs to and is listed under the company of its latest version", func(t *testing.T) {
		conn := movedDoc(t)

		docCompanyID, err := conn.DocumentCompanyID(ctx, docID)
		require.NoError(t, err)
		require.Equal(t, companyID, docCompanyID)

		docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
		require.NoError(t, err)
		require.Equal(t, uu.IDSlice{docID}, docIDs)

		// The company the document was moved away from must not list it any
		// more, even though the version before the move still names it.
		docIDs, err = conn.CompanyDocumentIDs(ctx, prevCompanyID)
		require.NoError(t, err)
		require.Nil(t, docIDs)
	})

	t.Run("deleting the move re-assigns the document to the previous company", func(t *testing.T) {
		conn := movedDoc(t)

		leftVersions, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.Equal(t, []docdb.VersionTime{v0}, leftVersions)

		docCompanyID, err := conn.DocumentCompanyID(ctx, docID)
		require.NoError(t, err)
		require.Equal(t, prevCompanyID, docCompanyID, "the document must follow the company of its new latest version")

		docIDs, err := conn.CompanyDocumentIDs(ctx, prevCompanyID)
		require.NoError(t, err)
		require.Equal(t, uu.IDSlice{docID}, docIDs)

		docIDs, err = conn.CompanyDocumentIDs(ctx, companyID)
		require.NoError(t, err)
		require.Nil(t, docIDs, "the document must no longer be listed under the company of the deleted version")
	})
}

// TestSetDocumentCompanyIDSurvives covers the operations that re-derive a
// document's company from its latest version. Each of them must do so only when
// it actually changed which version is the latest one: SetDocumentCompanyID
// moves the company marker without committing a version, so the marker names a
// company that no version of the document names, on purpose. An operation that
// re-derives unconditionally silently undoes that move.
func TestSetDocumentCompanyIDSurvives(t *testing.T) {
	var (
		ctx      = t.Context()
		companyA = uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyB = uu.IDFrom("22222222-2222-4222-8222-222222222222")
		docID    = uu.IDFrom("33333333-3333-4333-8333-333333333333")
		userID   = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0       = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1       = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)

	// movedDoc returns a document owned by companyB through the marker alone:
	// every version of it still names companyA.
	movedDoc := func(t *testing.T) *localfsdb.Conn {
		t.Helper()
		conn := localfsdb.NewTestConn(t)
		require.NoError(t, conn.CreateDocument(
			ctx, companyA, docID, userID, "v0", v0,
			newTestMemFiles("a.txt"), noopOnNew,
		))
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, "v1",
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("b.txt")}, nil
			},
			noopOnNew,
		))
		require.NoError(t, conn.SetDocumentCompanyID(ctx, docID, companyB))
		return conn
	}

	requireOwnedBy := func(t *testing.T, conn *localfsdb.Conn, companyID uu.ID, msgAndArgs ...any) {
		t.Helper()
		docCompanyID, err := conn.DocumentCompanyID(ctx, docID)
		require.NoError(t, err)
		require.Equal(t, companyID, docCompanyID, msgAndArgs...)
		docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
		require.NoError(t, err)
		require.Equal(t, uu.IDSlice{docID}, docIDs, msgAndArgs...)
	}

	t.Run("deleting a version that is not the latest keeps the moved company", func(t *testing.T) {
		conn := movedDoc(t)

		// v0 is the oldest version and cannot decide who owns the document, so
		// deleting it must not touch the company marker.
		leftVersions, err := conn.DeleteDocumentVersion(ctx, docID, v0)
		require.NoError(t, err)
		require.Equal(t, []docdb.VersionTime{v1}, leftVersions)

		requireOwnedBy(t, conn, companyB, "deleting an older version must not undo SetDocumentCompanyID")
	})

	t.Run("deleting the latest version re-derives the company from the new latest one", func(t *testing.T) {
		conn := movedDoc(t)

		// The counterpart: v1 is the latest version, so deleting it does change
		// which version the document's company has to come from.
		leftVersions, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.Equal(t, []docdb.VersionTime{v0}, leftVersions)

		requireOwnedBy(t, conn, companyA, "the document must follow the company of its new latest version")
	})

	t.Run("a merge restore that writes nothing keeps the moved company", func(t *testing.T) {
		conn := movedDoc(t)
		backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
		require.NoError(t, err)
		require.Equal(t, companyB, backup.CompanyID)

		// Re-syncing the document into itself: every version is already there,
		// so this restore has nothing to write and must change nothing.
		require.NoError(t, conn.RestoreDocument(ctx, backup, false))

		requireOwnedBy(t, conn, companyB, "an incremental sync must not undo SetDocumentCompanyID")
	})

	t.Run("a merge restore that writes a new latest version takes its company", func(t *testing.T) {
		conn := movedDoc(t)
		backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
		require.NoError(t, err)

		// The counterpart: a restore into a destination missing the latest
		// version does establish who owns the document.
		target := localfsdb.NewTestConn(t)
		require.NoError(t, target.CreateDocument(
			ctx, companyA, docID, userID, "v0", v0,
			newTestMemFiles("a.txt"), noopOnNew,
		))
		require.NoError(t, target.RestoreDocument(ctx, backup, false))

		requireOwnedBy(t, target, companyB, "the restored latest version decides the company")
	})
}

// TestRestoreDocumentRelinksSuccessor covers a merge restore that fills a
// version back into the middle of an existing chain: the successor was relinked
// to the deleted version's own predecessor when it was deleted, and the restore
// has to take that back. Otherwise the successor keeps naming a predecessor
// that is no longer the version before it and the chain forks.
func TestRestoreDocumentRelinksSuccessor(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	conn := localfsdb.NewTestConn(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
	require.NoError(t, conn.AddDocumentVersion(
		ctx, docID, userID, "v1",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("b.txt")}, nil
		},
		noopOnNew,
	))
	require.NoError(t, conn.AddDocumentVersion(
		ctx, docID, userID, "v2",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v2, WriteFiles: newTestMemFiles("c.txt")}, nil
		},
		noopOnNew,
	))

	backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
	require.NoError(t, err)

	// A destination that has v0 and v2 but not v1, with v2 chained off v0
	// because that is the version it was restored after. Built by restoring a
	// backup with the middle version taken out, which is what a destination
	// looks like after v1 was deleted from it and it was re-synced.
	partial := &docdb.HashedDocument{
		ID:          backup.ID,
		CompanyID:   backup.CompanyID,
		HashedFiles: backup.HashedFiles,
		Versions:    maps.Clone(backup.Versions),
	}
	delete(partial.Versions, v1)

	target := localfsdb.NewTestConn(t)
	require.NoError(t, target.RestoreDocument(ctx, partial, false))
	v2Info, err := target.DocumentVersionInfo(ctx, docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v0, v2Info.PrevVersion, "without v1 the destination chains v2 off v0")

	// Restoring the full backup fills v1 back in between them. Leaving v2
	// chained off v0 would fork the chain: two versions naming the same
	// predecessor, and v2 naming one that is no longer the version before it.
	require.NoError(t, target.RestoreDocument(ctx, backup, false))

	versions, err := target.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v1, v2}, versions)

	v1Info, err := target.DocumentVersionInfo(ctx, docID, v1)
	require.NoError(t, err)
	require.Equal(t, &v0, v1Info.PrevVersion)

	v2Info, err = target.DocumentVersionInfo(ctx, docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v1, v2Info.PrevVersion, "the restored v1 must take v2 back as its successor")
}

// newTestDocVersions creates docID with the passed versions on a fresh conn —
// a genesis version plus one file-adding version each — and returns the conn
// together with a backup of the document. The versions are the chain a
// destination is expected to end up with after the missing ones are restored
// into it.
func newTestDocVersions(t *testing.T, companyID, docID, userID uu.ID, versions ...docdb.VersionTime) (*localfsdb.Conn, *docdb.HashedDocument) {
	t.Helper()
	ctx := t.Context()
	conn := localfsdb.NewTestConn(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", versions[0],
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	for i, version := range versions[1:] {
		filename := fmt.Sprintf("f%d.txt", i+1)
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, filename,
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{Version: version, WriteFiles: newTestMemFiles(filename)}, nil
			},
			noopOnNew,
		))
	}
	backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
	require.NoError(t, err)
	return conn, backup
}

// withoutVersions returns a copy of doc with the passed versions taken out,
// which is the backup a destination that lost them was last synced from.
func withoutVersions(doc *docdb.HashedDocument, versions ...docdb.VersionTime) *docdb.HashedDocument {
	partial := &docdb.HashedDocument{
		ID:          doc.ID,
		CompanyID:   doc.CompanyID,
		HashedFiles: doc.HashedFiles,
		Versions:    maps.Clone(doc.Versions),
	}
	for _, version := range versions {
		delete(partial.Versions, version)
	}
	return partial
}

// TestDeleteDocumentVersionRelinksSuccessor asserts that deleting a version
// hands its successor over to the version before it, so no version is left
// naming a predecessor the document no longer has.
//
// pgstore relinks in the same call, and RestoreDocument on both implementations
// undoes exactly this relink when the deleted version is restored (see
// storeconn.CreateDocumentVersionInput.RelinkSuccessor). Leaving the successor
// on the removed version instead made the two implementations answer
// differently for the same delete, and left a chain a caller cannot walk
// backwards: DocumentVersions no longer lists the predecessor it names.
func TestDeleteDocumentVersionRelinksSuccessor(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
		v3        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.003")
	)

	prevVersionOf := func(t *testing.T, conn *localfsdb.Conn, version docdb.VersionTime) *docdb.VersionTime {
		t.Helper()
		info, err := conn.DocumentVersionInfo(ctx, docID, version)
		require.NoError(t, err)
		return info.PrevVersion
	}

	t.Run("middle version", func(t *testing.T) {
		conn, _ := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2, v3)

		left, err := conn.DeleteDocumentVersion(ctx, docID, v1)
		require.NoError(t, err)
		require.Equal(t, []docdb.VersionTime{v0, v2, v3}, left)
		require.Equal(t, &v0, prevVersionOf(t, conn, v2), "v2 must take over v1's predecessor")
		require.Equal(t, &v2, prevVersionOf(t, conn, v3), "v3 never named v1 and must be left alone")

		// Deleting the version that just took the successor over hands it on
		// again, so a run of deletes leaves the remaining versions chained.
		_, err = conn.DeleteDocumentVersion(ctx, docID, v2)
		require.NoError(t, err)
		require.Equal(t, &v0, prevVersionOf(t, conn, v3))
	})

	t.Run("genesis version keeps its successor", func(t *testing.T) {
		conn, backup := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2)

		// A deleted genesis version has no predecessor to hand the successor
		// to, and pgstore deliberately leaves the successor naming it rather
		// than making it a genesis of its own.
		_, err := conn.DeleteDocumentVersion(ctx, docID, v0)
		require.NoError(t, err)
		require.Equal(t, &v0, prevVersionOf(t, conn, v1), "the successor of a deleted genesis version keeps naming it")

		// Which is what lets the merge-restore take the earliest version back:
		// it is written as the genesis it was, and v1 chains off it again
		// instead of the document holding two versions without a predecessor.
		require.NoError(t, conn.RestoreDocument(ctx, backup, false))
		require.Nil(t, prevVersionOf(t, conn, v0))
		require.Equal(t, &v0, prevVersionOf(t, conn, v1))
		require.Equal(t, &v1, prevVersionOf(t, conn, v2))
	})
}

// TestRestoreDocumentRelinksSuccessorAcrossAdjacentMissingVersions covers a
// destination missing a run of consecutive versions, which is what deleting
// them one after another leaves behind: every DeleteDocumentVersion relinks the
// deleted version's successor onto its predecessor, so the version after the
// run ends up chained off the version before it.
//
// Filling the run back in has to hand that successor from one restored version
// to the next. Relinking only the version that follows in the backup names one
// the destination does not have yet, which relinks nothing and leaves the
// successor on the version before the run: two versions naming the same
// predecessor — the fork storeconn's one-successor-per-version index refuses
// and HashedDocument.Validate rejects at the next backup of this document.
func TestRestoreDocumentRelinksSuccessorAcrossAdjacentMissingVersions(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
		v3        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.003")
	)

	_, backup := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2, v3)

	// A destination that lost v1 and v2, with v3 chained off v0 the way two
	// deletes leave it.
	target := localfsdb.NewTestConn(t)
	require.NoError(t, target.RestoreDocument(ctx, withoutVersions(backup, v1, v2), false))
	v3Info, err := target.DocumentVersionInfo(ctx, docID, v3)
	require.NoError(t, err)
	require.Equal(t, &v0, v3Info.PrevVersion, "without v1 and v2 the destination chains v3 off v0")

	require.NoError(t, target.RestoreDocument(ctx, backup, false))

	versions, err := target.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v1, v2, v3}, versions)

	// v3 is taken over twice: v1 takes it back from v0 when it is filled in,
	// and v2 takes it from v1 in turn, which ends the chain at v0→v1→v2→v3
	// instead of forking it.
	v1Info, err := target.DocumentVersionInfo(ctx, docID, v1)
	require.NoError(t, err)
	require.Equal(t, &v0, v1Info.PrevVersion)

	v2Info, err := target.DocumentVersionInfo(ctx, docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v1, v2Info.PrevVersion)

	v3Info, err = target.DocumentVersionInfo(ctx, docID, v3)
	require.NoError(t, err)
	require.Equal(t, &v2, v3Info.PrevVersion, "the last restored version of the run must end up with the successor")

	// The restored document is backupable again, which a forked chain is not.
	restored, err := docdb.ReadHashedDocument(ctx, target, docID)
	require.NoError(t, err)
	require.NoError(t, restored.Validate())
}

func TestRestoreDocumentDestinationOnlySuccessor(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
		v3        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.003")
		v4        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.004")
	)

	for _, tc := range []struct {
		name   string
		source []docdb.VersionTime
		dest   []docdb.VersionTime
		base   docdb.VersionTime
	}{
		{"destination ends with its own successor", []docdb.VersionTime{v0, v1}, []docdb.VersionTime{v0, v2}, v0},
		{"a later shared version follows the conflict", []docdb.VersionTime{v0, v2, v3}, []docdb.VersionTime{v0, v1, v3}, v0},
		{"a conflict rolls back an earlier relink", []docdb.VersionTime{v0, v1, v2, v4}, []docdb.VersionTime{v0, v2, v3}, v2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, backup := newTestDocVersions(t, companyID, docID, userID, tc.source...)
			target, before := newTestDocVersions(t, companyID, docID, userID, tc.dest...)

			// Both histories continue from the same base. The destination's
			// successor cannot be relinked because it is absent from the backup.
			err := target.RestoreDocument(ctx, backup, false)
			require.ErrorIs(t, err, docdb.NewErrDocumentChanged(docID, tc.base))

			after, err := docdb.ReadHashedDocument(ctx, target, docID)
			require.NoError(t, err)
			require.Equal(t, before, after)
			for i, version := range tc.dest[1:] {
				info, err := target.DocumentVersionInfo(ctx, docID, version)
				require.NoError(t, err)
				require.Equal(t, &tc.dest[i], info.PrevVersion)
			}
		})
	}

	t.Run("a destination-only tail does not block filling an earlier gap", func(t *testing.T) {
		_, full := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2, v3)
		target := localfsdb.NewTestConn(t)
		require.NoError(t, target.RestoreDocument(ctx, withoutVersions(full, v1), false))
		require.NoError(t, target.RestoreDocument(ctx, withoutVersions(full, v3), false))

		restored, err := docdb.ReadHashedDocument(ctx, target, docID)
		require.NoError(t, err)
		require.Equal(t, full, restored)
	})
}

// TestRestoreDocumentForkAfterDeletedFirstVersion covers the forks that need a
// version naming a predecessor the document no longer has: the successor of a
// deleted first version keeps naming it. Merging a backup that starts elsewhere
// then puts a second, unconnected chain next to it, and a later merge that
// connects the two can fork the result although no version found only on the
// destination follows the one it is filled in after.
func TestRestoreDocumentForkAfterDeletedFirstVersion(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		versions  = make([]docdb.VersionTime, 5)
	)
	for i := range versions {
		versions[i] = docdb.MustVersionTimeFromString(fmt.Sprintf("2024-01-01_00-00-00.%03d", i))
	}
	v0, v1, v2, v3, v4 := versions[0], versions[1], versions[2], versions[3], versions[4]
	_, full := newTestDocVersions(t, companyID, docID, userID, versions...)

	for _, tc := range []struct {
		name string
		// dest is left with its second version naming the deleted first one.
		dest, otherChain, backup []docdb.VersionTime
	}{
		// v4 already names v1, and v2 would be relinked to it as well.
		{"the restored version already has a successor", []docdb.VersionTime{v1, v4}, []docdb.VersionTime{v0, v2}, []docdb.VersionTime{v0, v1, v2}},
		// v4 is in the backup and names v0, but the version handed over is the
		// next stored one, v3, which names the deleted v2.
		{"another version of the backup keeps the predecessor", []docdb.VersionTime{v2, v3}, []docdb.VersionTime{v0, v4}, []docdb.VersionTime{v0, v1, v3, v4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			only := func(keep []docdb.VersionTime) *docdb.HashedDocument {
				return withoutVersions(full, slices.DeleteFunc(slices.Clone(versions), func(v docdb.VersionTime) bool {
					return slices.Contains(keep, v)
				})...)
			}
			target := localfsdb.NewTestConn(t)
			require.NoError(t, target.RestoreDocument(ctx, only(tc.dest), false))
			_, err := target.DeleteDocumentVersion(ctx, docID, tc.dest[0])
			require.NoError(t, err)
			require.NoError(t, target.RestoreDocument(ctx, only(tc.otherChain), false))
			before, err := docdb.ReadHashedDocument(ctx, target, docID)
			require.NoError(t, err)

			err = target.RestoreDocument(ctx, only(tc.backup), false)
			require.ErrorIs(t, err, docdb.NewErrDocumentChanged(docID, v0))

			after, err := docdb.ReadHashedDocument(ctx, target, docID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// TestRestoreDocumentIntoStoredFork asserts that a fork left behind by a release
// that did not refuse it yet does not keep a version from being restored, as
// long as the restore does not add to the fork.
func TestRestoreDocumentIntoStoredFork(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
		v3        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.003")
	)
	_, full := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2, v3)
	target, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, target.RestoreDocument(ctx, full, false))
	_, err := target.DeleteDocumentVersion(ctx, docID, v1)
	require.NoError(t, err)

	// Make v3 name v0, which v2 names too.
	info, err := target.DocumentVersionInfo(ctx, docID, v3)
	require.NoError(t, err)
	info.PrevVersion = &v0
	require.NoError(t, info.WriteJSON(uuiddir.Join(documentsDir, docID).Joinf("%s.json", v3)))

	require.NoError(t, target.RestoreDocument(ctx, full, false))
	for version, prev := range map[docdb.VersionTime]docdb.VersionTime{v1: v0, v2: v1, v3: v0} {
		info, err := target.DocumentVersionInfo(ctx, docID, version)
		require.NoError(t, err)
		require.Equal(t, &prev, info.PrevVersion)
	}
}

// TestRestoreDocumentSecondFirstVersion asserts that a merge never leaves two
// versions without a predecessor, which storeconn refuses through its
// one-genesis-per-document index.
func TestRestoreDocumentSecondFirstVersion(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	for _, tc := range []struct {
		name   string
		source []docdb.VersionTime
		dest   []docdb.VersionTime
	}{
		{"backup starts before the destination", []docdb.VersionTime{v0}, []docdb.VersionTime{v1}},
		{"backup starts after the destination", []docdb.VersionTime{v1, v2}, []docdb.VersionTime{v0}},
		{"both share a later version", []docdb.VersionTime{v0, v2}, []docdb.VersionTime{v1, v2}},
		{"the destination's first version is in the backup", []docdb.VersionTime{v0, v1}, []docdb.VersionTime{v1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, backup := newTestDocVersions(t, companyID, docID, userID, tc.source...)
			target, before := newTestDocVersions(t, companyID, docID, userID, tc.dest...)

			err := target.RestoreDocument(ctx, backup, false)
			require.ErrorIs(t, err, docdb.NewErrDocumentAlreadyExists(docID))

			after, err := docdb.ReadHashedDocument(ctx, target, docID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}

	t.Run("a deleted first version can be restored", func(t *testing.T) {
		// Its successor keeps naming it, so the destination has no version
		// without a predecessor.
		target, full := newTestDocVersions(t, companyID, docID, userID, v0, v1)
		_, err := target.DeleteDocumentVersion(ctx, docID, v0)
		require.NoError(t, err)
		require.NoError(t, target.RestoreDocument(ctx, full, false))

		restored, err := docdb.ReadHashedDocument(ctx, target, docID)
		require.NoError(t, err)
		require.Equal(t, full, restored)
	})
}

// TestRestoreDocumentRollbackRestoresRelinkedSuccessor asserts that a failed
// restore puts a relinked successor back the way it was before the call, not
// the way an earlier version of the same call left it.
//
// The successor of a run of restored versions is rewritten once per version of
// the run, so only the content from before the first rewrite undoes all of
// them. Saving it again on every rewrite would restore what this call wrote.
func TestRestoreDocumentRollbackRestoresRelinkedSuccessor(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
		v3        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.003")
		v4        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.004")
	)

	_, backup := newTestDocVersions(t, companyID, docID, userID, v0, v1, v2, v3, v4)

	target, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, target.RestoreDocument(ctx, withoutVersions(backup, v1, v2, v3), false))

	// A regular file where v3's version directory has to be created, so the
	// restore fails after v1 and v2 were written and both relinked v4.
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Join(v3.String()).WriteAll(ctx, []byte("not a version directory")))

	require.Error(t, target.RestoreDocument(ctx, backup, false))

	versions, err := target.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v4}, versions, "the rollback must remove every version this call wrote")

	v4Info, err := target.DocumentVersionInfo(ctx, docID, v4)
	require.NoError(t, err)
	require.Equal(t, &v0, v4Info.PrevVersion, "the rollback must chain v4 off v0 again, not off a version it removed")
}

// TestSyncDocumentMovedBackToPreviousCompany covers a document whose latest
// version is a company move that was later undone with SetDocumentCompanyID.
//
// Reading it back collapses that version into its predecessor: the move version
// changed nothing but the company, and the marker move renamed it to the
// company the predecessor already names, so the two versions become
// indistinguishable. That is a state the public API produces, and the document
// has to stay backupable and syncable in it — rejecting the backup would not
// undo the collapse, only make the document impossible to copy for good.
func TestSyncDocumentMovedBackToPreviousCompany(t *testing.T) {
	var (
		ctx      = t.Context()
		companyA = uu.IDFrom("11111111-1111-4111-8111-111111111111")
		companyB = uu.IDFrom("22222222-2222-4222-8222-222222222222")
		docID    = uu.IDFrom("33333333-3333-4333-8333-333333333333")
		userID   = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0       = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1       = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)

	src := localfsdb.NewTestConn(t)
	require.NoError(t, src.CreateDocument(
		ctx, companyA, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
	// A pure company move: no file is written or removed.
	require.NoError(t, src.AddDocumentVersion(
		ctx, docID, userID, "USER_DOCUMENT_MOVE",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, NewCompanyID: companyB.Nullable()}, nil
		},
		noopOnNew,
	))
	// Moved back, marker only. v1 now names the company v0 already names.
	require.NoError(t, src.SetDocumentCompanyID(ctx, docID, companyA))

	backup, err := docdb.ReadHashedDocument(ctx, src, docID)
	require.NoError(t, err)
	require.NoError(t, backup.Validate(),
		"a document the public API can produce must be backupable")
	require.Equal(t, companyA, backup.CompanyID)

	dest := localfsdb.NewTestConn(t)
	require.NoError(t, docdb.SyncDocument(ctx, src, dest, docID, false))

	destCompanyID, err := dest.DocumentCompanyID(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, companyA, destCompanyID)

	versions, err := dest.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0, v1}, versions,
		"both versions must survive the copy, collapsed or not")
}

// TestDeleteDocumentVersionWithUnreadableInfoFile asserts that a version whose
// info JSON cannot be read is still deleted.
//
// A crash between writing a version's directory and writing its info file
// leaves exactly this state, and DeleteDocumentVersion is what cleans it up.
// Refusing the delete because the file cannot be parsed made those versions the
// ones that could not be removed: the only way out was deleting the file by
// hand, and until then every read of the document reported it. The successor is
// left naming the deleted version, because the predecessor to hand it to was
// only recorded in the file that is unreadable — the same state a deleted
// genesis version leaves behind, and one a merge-restore undoes.
func TestDeleteDocumentVersionWithUnreadableInfoFile(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
		v2        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.002")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	for _, version := range []docdb.VersionTime{v1, v2} {
		filename := "f" + version.String() + ".txt"
		require.NoError(t, conn.AddDocumentVersion(
			ctx, docID, userID, "add "+filename,
			func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
				return &docdb.CreateVersionResult{Version: version, WriteFiles: newTestMemFiles(filename)}, nil
			},
			noopOnNew,
		))
	}

	// Truncated the way an interrupted write leaves it: the file is there, so
	// the version is not simply treated as info-less, but it does not parse.
	docDir := uuiddir.Join(documentsDir, docID)
	infoFile := docDir.Joinf("%s.json", v1)
	require.True(t, infoFile.Exists(), "the version info file must exist for this test to mean anything")
	require.NoError(t, infoFile.WriteAll(ctx, []byte(`{"DocID":"`)))

	left, err := conn.DeleteDocumentVersion(ctx, docID, v1)
	require.NoError(t, err, "a version with an unreadable info file must still be deletable")
	require.Equal(t, []docdb.VersionTime{v0, v2}, left)
	require.False(t, infoFile.Exists(), "the unreadable info file must be removed with its version")

	_, err = conn.DocumentVersionInfo(ctx, docID, v1)
	require.Error(t, err, "the deleted version must be gone")

	// The predecessor was lost with the file, so v2 keeps naming v1 rather than
	// being chained onto v0 — stated here so the limitation is pinned rather
	// than discovered.
	v2Info, err := conn.DocumentVersionInfo(ctx, docID, v2)
	require.NoError(t, err)
	require.Equal(t, &v1, v2Info.PrevVersion,
		"without a readable info file there is no predecessor to relink the successor onto")
}

// documentDirCall is one Conn entry point that resolves a document directory
// before doing anything else, named after the method under test.
type documentDirCall struct {
	name string
	call func(conn *localfsdb.Conn, docID uu.ID) error
}

// documentDirCalls returns the exported entry points that turn a missing
// document directory into docdb.ErrDocumentNotFound, one per guard plus every
// method that shares one, so a reintroduced collapse is caught at every method
// a caller can reach it through. It spans reads and writes: SetDocumentCompanyID
// and DeleteDocument decide the same thing about the same directory.
// Conn.DocumentExists resolves the same directory but answers with a bool
// rather than that error, so it is asserted separately by each test using
// this table.
func documentDirCalls(ctx context.Context, version docdb.VersionTime) []documentDirCall {
	return []documentDirCall{
		{"DocumentVersions", func(conn *localfsdb.Conn, docID uu.ID) error {
			_, err := conn.DocumentVersions(ctx, docID)
			return err
		}},
		{"LatestDocumentVersionInfo", func(conn *localfsdb.Conn, docID uu.ID) error {
			_, err := conn.LatestDocumentVersionInfo(ctx, docID)
			return err
		}},
		{"DocumentVersionInfo", func(conn *localfsdb.Conn, docID uu.ID) error {
			_, err := conn.DocumentVersionInfo(ctx, docID, version)
			return err
		}},
		{"ReadDocumentVersionFile", func(conn *localfsdb.Conn, docID uu.ID) error {
			_, err := conn.ReadDocumentVersionFile(ctx, docID, version, "f0.txt")
			return err
		}},
		{"DocumentVersionFileProvider", func(conn *localfsdb.Conn, docID uu.ID) error {
			_, err := conn.DocumentVersionFileProvider(ctx, docID, version)
			return err
		}},
		{"SetDocumentCompanyID", func(conn *localfsdb.Conn, docID uu.ID) error {
			return conn.SetDocumentCompanyID(ctx, docID, uu.IDFrom("9f8e7d6c-5b4a-4210-bedc-ba9876543210"))
		}},
		// Last in the table on purpose: the tests below share one conn across
		// their subtests, and a delete that did go through would change what
		// the entries after it see.
		{"DeleteDocument", func(conn *localfsdb.Conn, docID uu.ID) error {
			return conn.DeleteDocument(ctx, docID)
		}},
	}
}

// requirePermissionBitsEnforced skips a test that makes a directory unreadable
// where doing so has no effect, so the test cannot pass for the wrong reason by
// never producing the failure it asserts on.
func requirePermissionBitsEnforced(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("skipping because directory permission bits are not enforced on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("skipping because running as root bypasses directory permission bits")
	}
}

// restoreDirPermissions makes dir usable again after a test made it
// unreadable, so the temp dir it lives in can still be removed.
func restoreDirPermissions(t *testing.T, dir fs.File) {
	t.Helper()
	if err := os.Chmod(dir.LocalPath(), 0o700); err != nil {
		t.Errorf("can't restore permissions of %s because of: %s", dir.LocalPath(), err)
	}
}

// TestDocumentNotFoundForAbsentDocument is the regression guard for the
// existing contract: a document that was never stored is still reported as
// docdb.ErrDocumentNotFound, and DocumentExists still answers (false, nil)
// for it.
func TestDocumentNotFoundForAbsentDocument(t *testing.T) {
	var (
		ctx      = t.Context()
		absentID = uu.IDFrom("dddddddd-eeee-4fff-8aaa-bbbbbbbbbbbb")
		v0       = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		conn     = localfsdb.NewTestConn(t)
	)

	for _, c := range documentDirCalls(ctx, v0) {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(conn, absentID)
			require.ErrorIs(t, err, docdb.NewErrDocumentNotFound(absentID))
		})
	}

	t.Run("DocumentExists", func(t *testing.T) {
		exists, err := conn.DocumentExists(ctx, absentID)
		require.NoError(t, err, "a document that is genuinely absent is not an error")
		require.False(t, exists)
	})
}

// TestUnreadableDocumentDirIsNotDocumentNotFound pins the distinction the
// ErrDocumentNotFound contract rests on. Callers treat it as "nothing here,
// carry on" — one of them rebuilds a document's version chain from a source its
// own documentation calls non-authoritative — so a document store that merely
// could not be read must never produce it. A directory whose stat failed is not
// a directory known to be absent.
func TestUnreadableDocumentDirIsNotDocumentNotFound(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// The document itself is intact on disk; only the directory above it is
	// made unreadable, the way an unmounted volume or a changed permission
	// makes a present document impossible to look at.
	parentDir := uuiddir.Join(documentsDir, docID).Dir()
	t.Cleanup(func() { restoreDirPermissions(t, parentDir) })
	require.NoError(t, os.Chmod(parentDir.LocalPath(), 0o000))

	for _, c := range documentDirCalls(ctx, v0) {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(conn, docID)
			require.ErrorIs(t, err, os.ErrPermission,
				"the directory that could not be read must surface as the permission error it is")
			require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
				"a document that could not be looked at must not be reported as absent: %v", err)
			require.NotErrorIs(t, err, os.ErrNotExist,
				"callers swallow os.ErrNotExist as 'nothing here', which an unreadable store is not: %v", err)
		})
	}

	t.Run("DocumentExists", func(t *testing.T) {
		exists, err := conn.DocumentExists(ctx, docID)
		require.Error(t, err, "DocumentExists must not answer a clean (false, nil) for a store it cannot read")
		require.ErrorIs(t, err, os.ErrPermission)
		require.False(t, exists)
	})
}

// TestUnreadableVersionDirIsNotVersionNotFound is the same distinction one
// level down: an unreadable version directory is not a version that does not
// exist.
func TestUnreadableVersionDirIsNotVersionNotFound(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// Readable but not traversable: the document directory can still be stat'ed
	// as a directory, so the lookup that fails is the one for the version
	// inside it rather than the one for the document.
	docDir := uuiddir.Join(documentsDir, docID)
	t.Cleanup(func() { restoreDirPermissions(t, docDir) })
	require.NoError(t, os.Chmod(docDir.LocalPath(), 0o600))

	_, err := conn.ReadDocumentVersionFile(ctx, docID, v0, "f0.txt")
	require.ErrorIs(t, err, os.ErrPermission)
	require.False(t, errs.Has[docdb.ErrDocumentVersionNotFound](err),
		"a version directory that could not be looked at must not be reported as absent: %v", err)
}

// TestDocumentExistsReportsStoredDocument pins the arm of Conn.DocumentExists
// that nothing else asserts: a document that is actually stored must be
// reported as (true, nil). Every other existence assertion in this package is
// about a document that is absent, so the guard could answer false for every
// document — the unreadable-store bug turned inside out, and a far more
// destructive one, because a caller that asks before writing would recreate a
// document that is already there — without a single test failing.
func TestDocumentExistsReportsStoredDocument(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		conn      = localfsdb.NewTestConn(t)
	)

	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	exists, err := conn.DocumentExists(ctx, docID)
	require.NoError(t, err)
	require.True(t, exists, "a document that was stored must be reported as existing")
}

// TestNonDirectoryDocumentPathIsNotDocumentNotFound covers the third answer
// checkDir can give: a document path occupied by something that is not a
// directory. It is neither a document that is absent nor a store that could not
// be read, but a store whose layout is corrupt, and reporting it as
// docdb.ErrDocumentNotFound would let a caller "repair" it by writing a new
// document over whatever is sitting in the document's place. fs.ErrIsNotDirectory
// is propagated so the corruption is named instead.
func TestNonDirectoryDocumentPathIsNotDocumentNotFound(t *testing.T) {
	var (
		ctx   = t.Context()
		docID = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		v0    = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)

	// A regular file where the document directory belongs, the way a truncated
	// restore or a bad manual fix leaves the store.
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Dir().MakeAllDirs())
	require.NoError(t, docDir.WriteAllString(ctx, "not a directory"))

	for _, c := range documentDirCalls(ctx, v0) {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(conn, docID)
			require.ErrorAs(t, err, &fs.ErrIsNotDirectory{},
				"a corrupt document path must surface as the layout error it is")
			require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
				"a document path occupied by a non-directory is not a document that was never stored: %v", err)
			require.NotErrorIs(t, err, os.ErrNotExist,
				"callers swallow os.ErrNotExist as 'nothing here', which a corrupt store is not: %v", err)
		})
	}

	t.Run("DocumentExists", func(t *testing.T) {
		exists, err := conn.DocumentExists(ctx, docID)
		require.ErrorAs(t, err, &fs.ErrIsNotDirectory{},
			"DocumentExists must not answer a clean (false, nil) for a corrupt document path")
		require.False(t, exists)
	})
}

// TestDocumentVersionNotFoundForAbsentVersion is the regression guard for the
// version-level half of the same contract: a version directory that is
// genuinely absent from a document that does exist must still be
// docdb.ErrDocumentVersionNotFound, and must not be reported as the whole
// document being missing.
func TestDocumentVersionNotFoundForAbsentVersion(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		absentV   = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
		conn      = localfsdb.NewTestConn(t)
	)

	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	t.Run("ReadDocumentVersionFile", func(t *testing.T) {
		_, err := conn.ReadDocumentVersionFile(ctx, docID, absentV, "f0.txt")
		require.ErrorIs(t, err, docdb.NewErrDocumentVersionNotFound(docID, absentV))
		require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
			"the document exists, only the version does not: %v", err)
	})

	t.Run("DocumentVersionFileProvider", func(t *testing.T) {
		_, err := conn.DocumentVersionFileProvider(ctx, docID, absentV)
		require.ErrorIs(t, err, docdb.NewErrDocumentVersionNotFound(docID, absentV))
		require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
			"the document exists, only the version does not: %v", err)
	})
}

// TestDocumentExistsCancelledContext asserts that a cancelled context is
// reported as a cancellation rather than as an absent document. DocumentExists
// answers with a bool, so a caller that ignored the error of a cancelled call
// would read the zero value false — the same "document is not there" it must
// never invent — and the cancellation has to reach the caller as
// context.Canceled to be recognizable as one.
func TestDocumentExistsCancelledContext(t *testing.T) {
	var (
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		conn      = localfsdb.NewTestConn(t)
	)

	require.NoError(t, conn.CreateDocument(
		t.Context(), companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	exists, err := conn.DocumentExists(ctx, docID)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, exists, "a cancelled call answers nothing about the document")
}

// requirePanicMessage runs f, requires that it panics, and returns the panic
// value as a string so the message itself can be asserted on.
func requirePanicMessage(t *testing.T, f func()) string {
	t.Helper()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		f()
	}()
	require.NotNil(t, recovered, "expected a panic")
	return fmt.Sprint(recovered)
}

// TestNewConnPanicMessagesNameTheRealProblem covers the validation panics of
// NewConn. They are the first thing an operator sees when a store does not come
// up, and they used to blame a missing directory for every directory that could
// not be checked: a documents directory behind an unmounted volume or a changed
// permission was reported as one that does not exist, sending the search for
// the cause in the wrong direction. Each panic must now name what is actually
// wrong, and which of the two directories it is about.
func TestNewConnPanicMessagesNameTheRealProblem(t *testing.T) {
	// The store lives one level below the temp dir so the unreadable subtest
	// can chmod that level instead of the temp dir itself: a run killed
	// between the chmod and its restore (go test -timeout, SIGINT) skips
	// t.Cleanup, and a 0o000 temp-dir root is one a CI workspace cannot
	// delete afterwards.
	newDirs := func(t *testing.T) (storeDir, documentsDir, companiesDir fs.File) {
		t.Helper()
		storeDir = fs.File(t.TempDir()).Join("store")
		require.NoError(t, storeDir.MakeDir())
		documentsDir = storeDir.Join("documents")
		companiesDir = storeDir.Join("companies")
		require.NoError(t, documentsDir.MakeDir())
		require.NoError(t, companiesDir.MakeDir())
		return storeDir, documentsDir, companiesDir
	}

	t.Run("absent documentsDir", func(t *testing.T) {
		_, _, companiesDir := newDirs(t)
		msg := requirePanicMessage(t, func() {
			localfsdb.NewConn(fs.File(t.TempDir()).Join("absent"), companiesDir)
		})
		require.Contains(t, msg, "documentsDir")
		require.Contains(t, msg, "does not exist")
	})

	t.Run("absent companiesDir", func(t *testing.T) {
		_, documentsDir, _ := newDirs(t)
		msg := requirePanicMessage(t, func() {
			localfsdb.NewConn(documentsDir, fs.File(t.TempDir()).Join("absent"))
		})
		require.Contains(t, msg, "companiesDir",
			"the panic must name the directory it is about, not the other one")
		require.Contains(t, msg, "does not exist")
	})

	t.Run("documentsDir is not a directory", func(t *testing.T) {
		_, documentsDir, companiesDir := newDirs(t)
		notADir := documentsDir.Dir().Join("file-in-the-way")
		require.NoError(t, notADir.WriteAllString(t.Context(), "not a directory"))
		msg := requirePanicMessage(t, func() {
			localfsdb.NewConn(notADir, companiesDir)
		})
		require.Contains(t, msg, "documentsDir")
		require.Contains(t, msg, "not a directory")
		require.NotContains(t, msg, "does not exist",
			"a path occupied by a file is not a path that does not exist")
	})

	t.Run("unreadable documentsDir", func(t *testing.T) {
		requirePermissionBitsEnforced(t)

		storeDir, documentsDir, companiesDir := newDirs(t)
		// The documents directory is intact; only the directory above it is
		// made unreadable, the way a changed permission makes a present store
		// impossible to look at. Restored right after the call rather than
		// only in the cleanup, so the window in which the tree cannot be
		// deleted is as short as the assertion itself.
		t.Cleanup(func() { restoreDirPermissions(t, storeDir) })
		require.NoError(t, os.Chmod(storeDir.LocalPath(), 0o000))

		msg := requirePanicMessage(t, func() {
			localfsdb.NewConn(documentsDir, companiesDir)
		})
		restoreDirPermissions(t, storeDir)
		require.Contains(t, msg, "documentsDir")
		require.Contains(t, msg, "permission")
		require.NotContains(t, msg, "does not exist",
			"a store that could not be read must not send the operator looking for a missing directory")
	})
}

// TestNonDirectoryVersionPathIsNotVersionNotFound is the version-level half of
// TestNonDirectoryDocumentPathIsNotDocumentNotFound. A version directory
// replaced by a regular file is as plausible as the document-level case,
// because a version directory and its <version>.json info file are siblings in
// the same directory, and it must not be reported as a version that was never
// written.
func TestNonDirectoryVersionPathIsNotVersionNotFound(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		vFile     = docdb.MustVersionTimeFromString("2024-02-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// A regular file where a version directory belongs.
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Join(vFile.String()).WriteAllString(ctx, "not a directory"))

	_, err := conn.ReadDocumentVersionFile(ctx, docID, vFile, "f0.txt")
	require.ErrorAs(t, err, &fs.ErrIsNotDirectory{},
		"a corrupt version path must surface as the layout error it is")
	require.False(t, errs.Has[docdb.ErrDocumentVersionNotFound](err),
		"a version path occupied by a non-directory is not a version that was never written: %v", err)
}

// TestNonDirectoryAboveDocumentPathIsNotDocumentNotFound covers the other shape
// of the same corrupt store: a regular file at one of the four uuiddir levels
// above the leaf, which fails the stat with ENOTDIR instead of naming the leaf
// as a non-directory. Callers are told to branch on one error type, so both
// shapes have to answer to it.
func TestNonDirectoryAboveDocumentPathIsNotDocumentNotFound(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows aliases ENOTDIR onto ERROR_PATH_NOT_FOUND, which also reports
		// as os.ErrNotExist, so checkDir cannot tell this case from absence
		// there. See its doc comment.
		t.Skip("skipping because windows reports ENOTDIR as os.ErrNotExist")
	}

	var (
		ctx   = t.Context()
		docID = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		v0    = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)

	// documents/11/111/111 is the third of the five uuiddir levels of docID,
	// two above the document directory itself.
	midDir := documentsDir.Join("11", "111")
	require.NoError(t, midDir.MakeAllDirs())
	require.NoError(t, midDir.Join("111").WriteAllString(ctx, "not a directory"))

	for _, c := range documentDirCalls(ctx, v0) {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(conn, docID)
			require.True(t, errs.Has[fs.ErrIsNotDirectory](err),
				"a non-directory above the document path must answer to the same check as one at it: %v", err)
			require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
				"a corrupt store is not a document that was never stored: %v", err)
			require.NotErrorIs(t, err, os.ErrNotExist,
				"callers swallow os.ErrNotExist as 'nothing here', which a corrupt store is not: %v", err)
		})
	}
}

// TestDeleteDocumentVersionKeepsDocumentWhenVersionsCannotBeListed pins the
// branch that decides, after a version is deleted, whether the document has
// any versions left. A listing that failed reports no versions just like a
// document that has none, and deleting the document on that basis would act on
// an absence that was never established. Mode 0o300 is what makes the two
// separable: the delete itself needs write and execute on the document
// directory, the re-listing needs read.
func TestDeleteDocumentVersionKeepsDocumentWhenVersionsCannotBeListed(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	companyDocDir := uuiddir.Join(companiesDir.Join(companyID.String()), docID)
	require.True(t, companyDocDir.IsDir(), "the company marker must exist for this test to mean anything")

	t.Cleanup(func() { restoreDirPermissions(t, docDir) })
	require.NoError(t, os.Chmod(docDir.LocalPath(), 0o300)) // writable, not listable

	_, err := conn.DeleteDocumentVersion(ctx, docID, v0)
	restoreDirPermissions(t, docDir)
	require.Error(t, err, "a delete whose re-enumeration failed must report the failure")
	require.ErrorIs(t, err, os.ErrPermission)

	// The company marker is the observable that tells the two apart. It lives
	// outside the unreadable document directory, so if the empty-document
	// branch were entered it would be removed even though the document
	// directory's own removal fails on the same missing read permission.
	require.True(t, companyDocDir.IsDir(),
		"the company marker must survive a listing that failed: %s", companyDocDir.Path())
	require.True(t, docDir.IsDir(),
		"the document must survive a listing that failed rather than be deleted as empty: %s", docDir.Path())
}

// TestDeleteLastDocumentVersionRemovesDocument is the other side of that
// branch, which had no localfsdb test: when the versions really were listed
// and really are gone, the document directory and the company marker go with
// them.
func TestDeleteLastDocumentVersionRemovesDocument(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	left, err := conn.DeleteDocumentVersion(ctx, docID, v0)
	require.NoError(t, err)
	require.Empty(t, left)

	require.False(t, uuiddir.Join(documentsDir, docID).Exists(),
		"the document directory must go with its last version")
	require.False(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).Exists(),
		"the company marker must go with the document")

	exists, err := conn.DocumentExists(ctx, docID)
	require.NoError(t, err)
	require.False(t, exists)
}

// TestDeleteDocumentVersionKeepsDocumentWithUnaccountableVersions is the other
// way an empty version list fails to establish that a document is empty. The
// enumeration skips any version directory it cannot account for — a name that
// does not parse, or a missing or unreadable info JSON file — and only logs it,
// so a document whose one remaining version was interrupted mid-write listed as
// having no versions at all. Deleting it took that version's file content with
// it and reported success.
func TestDeleteDocumentVersionKeepsDocumentWithUnaccountableVersions(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	require.NoError(t, conn.AddDocumentVersion(
		ctx, docID, userID, "v1",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("f1.txt")}, nil
		},
		noopOnNew,
	))

	// v1 as a hard kill mid-AddDocumentVersion leaves it: directory and files
	// on disk, info JSON never written, so nothing rolled it back.
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Joinf("%s.json", v1).Remove())
	require.True(t, docDir.Join(v1.String(), "f1.txt").Exists(),
		"v1 file content must be on disk for this test to mean anything")

	left, err := conn.DeleteDocumentVersion(ctx, docID, v0)
	require.Error(t, err, "a delete that cannot account for every version must not report success")
	require.Nil(t, left,
		"a caller that logs leftVersions must not read 'no versions left' off the branch that refused to establish it")

	require.True(t, docDir.IsDir(),
		"the document must survive: its remaining version is unreadable, not absent")
	require.True(t, docDir.Join(v1.String(), "f1.txt").Exists(),
		"the unaccountable version's file content must survive")
	require.True(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).IsDir(),
		"the company marker must survive with the document")
}

// TestLatestDocumentVersionInfoUnaccountableVersionsIsNotNotFound is the read
// side of the same skip. A document whose every version directory is
// unaccountable has versions that could not be read, not no versions, and must
// not be reported as a document that does not exist.
func TestLatestDocumentVersionInfoUnaccountableVersionsIsNotNotFound(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Joinf("%s.json", v0).Remove())

	_, err := conn.LatestDocumentVersionInfo(ctx, docID)
	require.Error(t, err)
	require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
		"a document whose versions could not be read is not a document that was never stored: %v", err)
	require.NotErrorIs(t, err, os.ErrNotExist,
		"callers swallow os.ErrNotExist as 'nothing here', which a half-written document is not: %v", err)
}

// TestCompanyDocumentIDsUnreadableCompanyDir pins the enumeration primitive
// that backup, sync and cleanup callers drive off. It used to decide existence
// with fs.File.Info, which turns every stat error into a non-existing FileInfo,
// so a company directory that could not be read answered (nil, nil) — and "this
// company has no documents" is the answer that authorizes a caller to skip or
// delete it. CompanyIDs already failed loud on the identical fault.
func TestCompanyDocumentIDsUnreadableCompanyDir(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, _, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDs, "the company must have its document for this test to mean anything")

	// Only companiesDir is made untraversable, so the company directory below
	// it cannot be stat'ed while everything about it is otherwise intact.
	t.Cleanup(func() { restoreDirPermissions(t, companiesDir) })
	require.NoError(t, os.Chmod(companiesDir.LocalPath(), 0o000))

	docIDs, err = conn.CompanyDocumentIDs(ctx, companyID)
	restoreDirPermissions(t, companiesDir)
	require.Error(t, err, "a company directory that could not be read must not answer (nil, nil)")
	require.ErrorIs(t, err, os.ErrPermission)
	require.Empty(t, docIDs)
}

// TestCompanyDocumentIDsNonDirectoryCompanyPath keeps the corrupt-store case
// loud now that the existence check goes through CheckIsDir.
func TestCompanyDocumentIDsNonDirectoryCompanyPath(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
	)

	conn, _, companiesDir := newTestConnDirs(t)
	require.NoError(t, companiesDir.Join(companyID.String()).WriteAllString(ctx, "not a directory"))

	docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
	require.True(t, errs.Has[fs.ErrIsNotDirectory](err),
		"a company path occupied by a non-directory must surface as the layout error it is: %v", err)
	require.Empty(t, docIDs)
}

// TestDeleteDocumentKeepsNonDirectoryDocumentPath pins that a delete refuses a
// document path occupied by something that is not a document. The removal is
// recursive, so the old behavior destroyed whatever was sitting there — while
// still returning an error, which left the caller believing nothing happened.
func TestDeleteDocumentKeepsNonDirectoryDocumentPath(t *testing.T) {
	var (
		ctx   = t.Context()
		docID = uu.IDFrom("11111111-2222-4333-8444-555555555555")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Dir().MakeAllDirs())
	require.NoError(t, docDir.WriteAllString(ctx, "not a document"))

	err := conn.DeleteDocument(ctx, docID)
	require.True(t, errs.Has[fs.ErrIsNotDirectory](err),
		"a corrupt document path must surface as the layout error it is: %v", err)
	require.True(t, docDir.Exists(),
		"a delete that could not identify a document must not destroy what is in its place")
	content, readErr := docDir.ReadAllString(ctx)
	require.NoError(t, readErr)
	require.Equal(t, "not a document", content)
}

// TestCreateDocumentKeepsNonDirectoryDocumentPath is the same case on the
// create side, and the worse one: CreateDocument decided the path was free
// because it could not stat it as a directory, proceeded, failed on
// MakeAllDirs, and its rollback then removed the path — a create destroying
// data that was there before the call.
func TestCreateDocumentKeepsNonDirectoryDocumentPath(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Dir().MakeAllDirs())
	require.NoError(t, docDir.WriteAllString(ctx, "PRECIOUS"))

	err := conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	)
	require.True(t, errs.Has[fs.ErrIsNotDirectory](err),
		"a corrupt document path must surface as the layout error it is: %v", err)
	require.True(t, docDir.Exists(), "a create must never delete what was already at the path")
	content, readErr := docDir.ReadAllString(ctx)
	require.NoError(t, readErr)
	require.Equal(t, "PRECIOUS", content)
}

// TestCreateDocumentUnreadableDocumentPathIsNotFree pins that a document path
// that could not be stat'ed is not treated as free to create. The call failed
// before this fix too, but only later and for the wrong reason: the guard that
// is supposed to establish absence had already let it through.
func TestCreateDocumentUnreadableDocumentPathIsNotFree(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	parentDir := uuiddir.Join(documentsDir, docID).Dir()
	t.Cleanup(func() { restoreDirPermissions(t, parentDir) })
	require.NoError(t, os.Chmod(parentDir.LocalPath(), 0o000))

	err := conn.CreateDocument(
		ctx, companyID, docID, userID, "again", v0,
		newTestMemFiles("f1.txt"), noopOnNew,
	)
	restoreDirPermissions(t, parentDir)
	require.ErrorIs(t, err, os.ErrPermission)
	require.False(t, errs.Has[docdb.ErrDocumentNotFound](err), "%v", err)

	// The document is untouched: the create never got far enough to write or
	// to roll anything back.
	versions, err := conn.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, versions)
}

// TestRestoreDocumentUnreadableDocumentPathIsNotAbsent locks the outcome of a
// restore against a document it cannot stat: an error, and nothing modified.
//
// This is a behavior lock, not a regression guard — it passes against the
// pre-fix code too, and deliberately so. Reading an unreadable document as
// absent sent the restore down the create-fresh branch, which skips the
// company-mismatch check and the comparison against the versions already on
// disk; that branch then failed on MakeAllDirs before its rollback was even
// registered, so the wrong path happened to reach the right outcome. The
// failure it actually opens is a race — the stat fails, the condition clears,
// and MakeAllDirs succeeds on the existing directory because mkdir -p is
// idempotent, merging a backup into a document the call believes it created —
// which no local test can drive. Deciding it once with dirState removes the
// check-then-act; this test makes sure the outcome stays put while someone
// changes that branch.
func TestRestoreDocumentUnreadableDocumentPathIsNotAbsent(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
	require.NoError(t, err)

	companyDocDir := uuiddir.Join(companiesDir.Join(companyID.String()), docID)
	require.True(t, companyDocDir.IsDir(), "the company marker must exist for this test to mean anything")

	parentDir := uuiddir.Join(documentsDir, docID).Dir()
	t.Cleanup(func() { restoreDirPermissions(t, parentDir) })
	require.NoError(t, os.Chmod(parentDir.LocalPath(), 0o000))

	for _, recreate := range []bool{false, true} {
		err = conn.RestoreDocument(ctx, backup, recreate)
		require.ErrorIs(t, err, os.ErrPermission,
			"recreate=%v: a document that could not be looked at must not be restored over", recreate)
		require.False(t, errs.Has[docdb.ErrDocumentNotFound](err), "recreate=%v: %v", recreate, err)

		// The company marker lives outside the unreadable tree, so it is the
		// thing a restore that got far enough to roll back would take with it.
		require.True(t, companyDocDir.IsDir(),
			"recreate=%v: the company marker must survive a restore that could not read the document", recreate)
	}

	restoreDirPermissions(t, parentDir)
	versions, err := conn.DocumentVersions(ctx, docID)
	require.NoError(t, err)
	require.Equal(t, []docdb.VersionTime{v0}, versions, "the document must be untouched")
}

// TestDocumentCompanyIDUnreadableCompanyFileIsNotAFallback locks the outcome of
// reading a company.id that cannot be read: an error, not the company some
// older version's doc.json names.
//
// This is a behavior lock, not a regression guard — it passes against the
// check-then-read code too. Reading the file straight through removes a
// TOCTOU, but the window cannot be opened from a test on a local filesystem:
// the existence check only collapses when the document directory is
// untraversable, and then the backward-compatible path it would fall through
// to cannot enumerate that directory either, so both spellings error. The
// stale-company answer needs the two to fail independently, which a networked
// filesystem can do and a temp dir cannot.
func TestDocumentCompanyIDUnreadableCompanyFileIsNotAFallback(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	companyFile := uuiddir.Join(documentsDir, docID).Join("company.id")
	require.True(t, companyFile.Exists(), "company.id must exist for this test to mean anything")
	t.Cleanup(func() {
		if err := os.Chmod(companyFile.LocalPath(), 0o600); err != nil {
			t.Errorf("can't restore permissions of %s because of: %s", companyFile.LocalPath(), err)
		}
	})
	require.NoError(t, os.Chmod(companyFile.LocalPath(), 0o000))

	_, err := conn.DocumentCompanyID(ctx, docID)
	require.ErrorIs(t, err, os.ErrPermission,
		"a company.id that could not be read must not fall through to the legacy path")
}

// TestReadDocumentVersionFileUnreadableFileIsNotFileNotFound pins the
// file-level guard. ErrDocumentFileNotFound matches os.ErrNotExist, so a file
// the store could not read was handed to callers as one the version simply
// does not contain — the same collapse as the directory guards, one level
// further in.
func TestReadDocumentVersionFileUnreadableFileIsNotFileNotFound(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// The version directory, not the file: a file stats fine at mode 0o000, so
	// only an untraversable directory makes the existence check collapse. The
	// directory itself still stats as a directory from its parent, so
	// documentAndVersionDir passes and the file lookup inside it is what fails.
	versionDir := uuiddir.Join(documentsDir, docID).Join(v0.String())
	require.True(t, versionDir.Join("f0.txt").Exists(), "the version file must exist for this test to mean anything")
	t.Cleanup(func() { restoreDirPermissions(t, versionDir) })
	require.NoError(t, os.Chmod(versionDir.LocalPath(), 0o000))

	_, err := conn.ReadDocumentVersionFile(ctx, docID, v0, "f0.txt")
	require.ErrorIs(t, err, os.ErrPermission)
	require.False(t, errs.Has[docdb.ErrDocumentFileNotFound](err),
		"a file that could not be read is not a file the version does not have: %v", err)
	require.NotErrorIs(t, err, os.ErrNotExist,
		"callers swallow os.ErrNotExist as 'nothing here', which an unreadable file is not: %v", err)

	// A file the version genuinely does not have is still ErrDocumentFileNotFound.
	restoreDirPermissions(t, versionDir)
	_, err = conn.ReadDocumentVersionFile(ctx, docID, v0, "absent.txt")
	require.True(t, errs.Has[docdb.ErrDocumentFileNotFound](err), "%v", err)
}

// TestSetDocumentCompanyIDUnreadableCompanyMarkerIsNotAbsent pins the marker
// side of a company move. The old marker is removed only if it is there, and a
// marker that could not be stat'ed read as not there — so the move wrote the
// new mapping and left the old one behind, listing the document under two
// companies with nothing said about it.
func TestSetDocumentCompanyIDUnreadableCompanyMarkerIsNotAbsent(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		newCompID = uu.IDFrom("9f8e7d6c-5b4a-4210-bedc-ba9876543210")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, _, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	currCompanyDir := companiesDir.Join(companyID.String())
	require.True(t, uuiddir.Join(currCompanyDir, docID).IsDir(),
		"the current company marker must exist for this test to mean anything")

	t.Cleanup(func() { restoreDirPermissions(t, currCompanyDir) })
	require.NoError(t, os.Chmod(currCompanyDir.LocalPath(), 0o000))

	err := conn.SetDocumentCompanyID(ctx, docID, newCompID)
	restoreDirPermissions(t, currCompanyDir)
	require.ErrorIs(t, err, os.ErrPermission,
		"a company marker that could not be looked at must not be treated as one that is not there")

	// The move did not happen, so the document is still under its old company
	// and under it only.
	docIDs, err := conn.CompanyDocumentIDs(ctx, newCompID)
	require.NoError(t, err)
	require.Empty(t, docIDs, "the new company must not have gained the document")
	docIDs, err = conn.CompanyDocumentIDs(ctx, companyID)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDs)
}

// TestAddDocumentVersionRefusalKeepsExistingVersionDir pins that refusing to
// write a version directory that is already there does not delete it. The
// rollback was handed the new version's paths before the guard ran, so the
// refusal fired it and removed exactly the half-written version the guard
// exists to protect — a refused write destroying the data it refused to touch.
func TestAddDocumentVersionRefusalKeepsExistingVersionDir(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// v1 as a hard kill mid-AddDocumentVersion leaves it: directory and files
	// on disk, info JSON never written, so enumVersionDirs skips it and v0 is
	// still the latest version this call chains off.
	docDir := uuiddir.Join(documentsDir, docID)
	v1Dir := docDir.Join(v1.String())
	require.NoError(t, v1Dir.MakeDir())
	require.NoError(t, v1Dir.Join("f1.txt").WriteAllString(ctx, "half written"))

	err := conn.AddDocumentVersion(
		ctx, docID, userID, "v1",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("f1.txt")}, nil
		},
		noopOnNew,
	)
	require.ErrorContains(t, err, "already exists")
	// The rollback runs before the version paths are named, and go-fs
	// reports removing an empty path as ErrEmptyPath, so it must skip them
	// rather than add that error to the refusal.
	require.NotErrorIs(t, err, fs.ErrEmptyPath)

	require.True(t, v1Dir.IsDir(),
		"the version directory the call refused to overwrite must survive the refusal: %s", v1Dir.Path())
	content, readErr := v1Dir.Join("f1.txt").ReadAllString(ctx)
	require.NoError(t, readErr)
	require.Equal(t, "half written", content,
		"a refused write must not take the file content it refused to touch with it")
}

// TestRestoreDocumentRefusesUnaccountableVersionDir pins that a merge-restore
// refuses a destination holding a version directory the enumeration could not
// account for. Such a directory is missing from the existing-version list, so
// the backup's version of the same name took the create branch: MakeDir is
// idempotent on a directory that is already there, the backup's files landed
// next to whatever it held, and the info file this call then wrote recorded
// those strays as files of the version.
func TestRestoreDocumentRefusesUnaccountableVersionDir(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.001")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))
	require.NoError(t, conn.AddDocumentVersion(
		ctx, docID, userID, "v1",
		func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
			return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("f1.txt")}, nil
		},
		noopOnNew,
	))
	backup, err := docdb.ReadHashedDocument(ctx, conn, docID)
	require.NoError(t, err)

	// v1 left as a hard kill mid-write leaves it, holding a file no version of
	// the backup has.
	docDir := uuiddir.Join(documentsDir, docID)
	v1Dir := docDir.Join(v1.String())
	v1InfoFile := docDir.Joinf("%s.json", v1)
	require.NoError(t, v1InfoFile.Remove())
	require.NoError(t, v1Dir.Join("STRAY.txt").WriteAllString(ctx, "stray"))

	err = conn.RestoreDocument(ctx, backup, false)
	require.ErrorContains(t, err, "could not be accounted for",
		"a restore that cannot establish which versions the destination holds must not merge into it")

	require.False(t, v1InfoFile.Exists(),
		"the refused restore must not write an info file recording the stray content as a file of v1")
	require.True(t, v1Dir.Join("STRAY.txt").Exists(),
		"the refused restore must leave the unaccountable version directory as it found it")
}

// TestDeleteDocumentUnreadableCompanyKeepsDocumentAndMarker pins that the
// document and its company marker go together. The document directory was
// removed even when the company could not be read, so the marker stayed behind
// with nothing to point at and CompanyDocumentIDs kept listing a document that
// is gone — a stale mapping no operation removes.
func TestDeleteDocumentUnreadableCompanyKeepsDocumentAndMarker(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	var (
		docDir        = uuiddir.Join(documentsDir, docID)
		companyDocDir = uuiddir.Join(companiesDir.Join(companyID.String()), docID)
		companyIDFile = docDir.Join("company.id")
	)
	require.True(t, companyDocDir.IsDir(), "the company marker must exist for this test to mean anything")

	// Tolerates absence so it can also run as the cleanup after the retried
	// delete below removed the file.
	restoreCompanyIDFile := func() {
		if err := os.Chmod(companyIDFile.LocalPath(), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("can't restore permissions of %s because of: %s", companyIDFile.LocalPath(), err)
		}
	}
	t.Cleanup(restoreCompanyIDFile)
	require.NoError(t, os.Chmod(companyIDFile.LocalPath(), 0o000))

	err := conn.DeleteDocument(ctx, docID)
	restoreCompanyIDFile()
	require.ErrorIs(t, err, os.ErrPermission,
		"a company that could not be read must stop the delete rather than be worked around")

	require.True(t, docDir.IsDir(),
		"the document must survive a delete that could not remove its company marker: %s", docDir.Path())
	require.True(t, companyDocDir.IsDir(),
		"the company marker must survive with the document: %s", companyDocDir.Path())

	// The two are still consistent, so the delete is simply retried once the
	// store is readable again.
	docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDs,
		"the company must not be left listing a document that no longer exists")
	require.NoError(t, conn.DeleteDocument(ctx, docID))
}

// TestDeleteDocumentWithAlreadyRemovedCompanyMarker is the other side of that
// pairing: a marker that is already gone leaves nothing inconsistent behind, so
// it must not refuse the delete. Treating it as a failure would make a delete
// interrupted after removing the marker unrepeatable — the document could never
// be deleted through the API again.
func TestDeleteDocumentWithAlreadyRemovedCompanyMarker(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	companyDir := companiesDir.Join(companyID.String())
	require.NoError(t, uuiddir.Remove(ctx, companyDir, docID))

	require.NoError(t, conn.DeleteDocument(ctx, docID),
		"a company marker that is already gone must not refuse the delete")
	require.False(t, uuiddir.Join(documentsDir, docID).Exists(),
		"the document must be gone")
}

// TestDocumentVersionsUnaccountableVersionsIsNotEmpty is the public read-side
// half of what DeleteDocumentVersion refuses to act on. A document whose every
// version directory was unaccountable has versions that could not be read, not
// no versions, and answering ([], nil) hands external callers the emptiness the
// enumeration itself refused to act on internally.
func TestDocumentVersionsUnaccountableVersionsIsNotEmpty(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Joinf("%s.json", v0).Remove())
	require.True(t, docDir.Join(v0.String(), "f0.txt").Exists(),
		"v0's file content must be on disk for this test to mean anything")

	versions, err := conn.DocumentVersions(ctx, docID)
	require.Error(t, err, "a listing that could not account for a single version directory must not report an empty document")
	require.Empty(t, versions)
	require.False(t, errs.Has[docdb.ErrDocumentNotFound](err),
		"a document whose versions could not be read is not a document that does not exist: %v", err)

	exists, err := conn.DocumentExists(ctx, docID)
	require.NoError(t, err)
	require.True(t, exists, "the document is there; only its versions could not be read")
}

// TestDeleteLastDocumentVersionWithStrayDirRemovesDocument pins that a
// sub-directory which is not a version at all does not keep an emptied document
// alive. Every version directory this store writes is named by its version, so
// an unparseable name is an interrupted copy or a manual backup rather than a
// half-written version — and counting it as one left a document with no
// versions in a state newVersionInfo rejects, so it could never be backed up,
// synced or restored again, and only DeleteDocument could clear it.
func TestDeleteLastDocumentVersionWithStrayDirRemovesDocument(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	conn, documentsDir, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	require.NoError(t, docDir.Join("interrupted-copy").MakeDir())

	left, err := conn.DeleteDocumentVersion(ctx, docID, v0)
	require.NoError(t, err,
		"a sub-directory that is not a version of the document must not keep the document alive")
	require.Empty(t, left)

	require.False(t, docDir.Exists(),
		"the document directory must go with its last version: %s", docDir.Path())
	require.False(t, uuiddir.Join(companiesDir.Join(companyID.String()), docID).Exists(),
		"the company marker must go with the document")
}

// TestCompanyDocumentIDsNonDirectoryAboveCompanyPath is the company-side half of
// TestNonDirectoryAboveDocumentPathIsNotDocumentNotFound. CompanyDocumentIDs
// classified the directory stat itself instead of going through the one place
// this package does, so a non-directory above the company directory surfaced as
// a raw ENOTDIR that errs.Has[fs.ErrIsNotDirectory] does not match — while the
// same layout fault under the documents directory answered to it.
func TestCompanyDocumentIDsNonDirectoryAboveCompanyPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows aliases ENOTDIR onto ERROR_PATH_NOT_FOUND, which also reports
		// as os.ErrNotExist. See checkDir's doc comment.
		t.Skip("skipping because windows reports ENOTDIR as os.ErrNotExist")
	}

	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
	)

	conn, _, companiesDir := newTestConnDirs(t)

	// Replaced after the connection was made, which NewConn's own validation
	// would otherwise refuse: the company directory below it then fails the
	// stat with ENOTDIR rather than naming the leaf as a non-directory.
	require.NoError(t, companiesDir.RemoveRecursive(ctx))
	require.NoError(t, companiesDir.WriteAllString(ctx, "not a directory"))

	docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
	require.True(t, errs.Has[fs.ErrIsNotDirectory](err),
		"a non-directory above the company path must answer to the same check as one at it: %v", err)
	require.NotErrorIs(t, err, os.ErrNotExist,
		"callers swallow os.ErrNotExist as 'nothing here', which a corrupt store is not: %v", err)
	require.Empty(t, docIDs)
}

// TestCompanyDocumentIDsUnparseableMarkerDir pins that a company marker
// directory whose path does not parse as a document ID fails the listing
// instead of being skipped. go-fs v1's uuiddir.Enum skips it, which would
// leave the document behind a damaged marker out of the list, and a sync or
// backup driving off the list would silently leave that document behind.
// Hidden entries are still skipped.
func TestCompanyDocumentIDsUnparseableMarkerDir(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("6f296458-24cd-4146-ac3a-33ca885a993e")
		docID     = uu.IDFrom("c538ac93-2cf0-49a9-8378-22cd48b5ab84")
		userID    = uu.IDFrom("ce6f0867-0172-4ffc-a0c0-c5878b921171")
		v0        = docdb.MustVersionTimeFromString("2023-01-01_00-00-00.000")
	)

	// given a document of a company
	conn, _, companiesDir := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("a.txt"), noopOnNew,
	))
	markerParent := companiesDir.Join(companyID.String(), "c5", "38a", "c93", "2cf049a9")

	// and a hidden directory at the document ID level, like an interrupted copy leaves
	require.NoError(t, markerParent.Join(".837822cd48b5ab84.tmp").MakeDir())

	// then the hidden directory is skipped
	docIDs, err := conn.CompanyDocumentIDs(ctx, companyID)
	require.NoError(t, err)
	require.Equal(t, uu.IDSlice{docID}, docIDs)

	// when a marker directory at the document ID level is one hex digit short
	require.NoError(t, markerParent.Join("837822cd48b5ab8").MakeDir())

	// then the listing fails instead of leaving it out
	docIDs, err = conn.CompanyDocumentIDs(ctx, companyID)
	require.ErrorContains(t, err, "can't be parsed as UUID")
	require.Empty(t, docIDs)
}

// TestDocumentVersionInfoMissingCompanyFileFallsBackToDocJSON covers a document
// written before the "company.id" file existed, whose version info JSON also
// predates VersionInfo.CompanyID. Both sources of the company are then absent
// from where documentVersionInfo used to look, and it returned
// "can't read company ID because file does not exist" — failing every caller
// that reads version info, so such a document could not be read, synced or
// repaired at all.
//
// Conn.CompanyID already answers this case from a version's doc.json, and this
// locks the same fallback for version info.
func TestDocumentVersionInfoMissingCompanyFileFallsBackToDocJSON(t *testing.T) {
	var (
		ctx = t.Context()
		// Deliberately different companies: the assertion can only pass if the
		// company came from doc.json, not from a CompanyID left in the version
		// info JSON by an incomplete test setup.
		createdCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-112233445566")
		docJSONCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-998877665544")
		docID            = uu.IDFrom("22222222-3333-4444-8555-666666666666")
		userID           = uu.IDFrom("bbbbbbbb-cccc-4ddd-8eee-ffffffffffff")
		v0               = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, createdCompanyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)

	// given: the version info JSON of an older implementation, without a company
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))

	// and: a doc.json naming the company, like those documents have
	docJSON := docDir.Join(v0.String()).Join("doc.json")
	require.NoError(t, docJSON.WriteJSON(ctx, map[string]any{"companyId": docJSONCompanyID}))

	// and: no company.id file, as documents predating it are stored
	companyFile := docDir.Join("company.id")
	require.True(t, companyFile.Exists(), "company.id must exist before removal, or this test proves nothing")
	require.NoError(t, companyFile.Remove())

	// when
	info, err := conn.DocumentVersionInfo(ctx, docID, v0)

	// then
	require.NoError(t, err, "a missing company.id must fall back to doc.json, not fail the read")
	require.NotNil(t, info)
	assert.Equal(t, docJSONCompanyID, info.CompanyID, "the company must come from the version's own doc.json")
}

// TestDocumentVersionInfoMissingCompanyFileAndDocJSON pins the error when
// neither source names a company, so the fallback cannot invent one.
func TestDocumentVersionInfoMissingCompanyFileAndDocJSON(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-112233445577")
		docID     = uu.IDFrom("33333333-4444-4555-8666-777777777777")
		userID    = uu.IDFrom("cccccccc-dddd-4eee-8fff-000000000000")
		v0        = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))
	require.NoError(t, docDir.Join("company.id").Remove())

	// when: there is no doc.json either
	_, err := conn.DocumentVersionInfo(ctx, docID, v0)

	// then
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no company.id file")
}

// removeVersionInfoCompanyID rewrites a version info JSON file without its
// company, the shape written before VersionInfo.CompanyID existed. The field
// has no JSON tag, so its key is the Go field name.
func removeVersionInfoCompanyID(ctx context.Context, t *testing.T, infoFile fs.File) {
	t.Helper()

	var versionInfo map[string]any
	require.NoError(t, infoFile.ReadJSON(ctx, &versionInfo))
	_, hadCompanyID := versionInfo["CompanyID"]
	require.True(t, hadCompanyID, "version info JSON must carry CompanyID before it is removed, or the test proves nothing")
	delete(versionInfo, "CompanyID")
	require.NoError(t, infoFile.WriteJSON(ctx, versionInfo))
}

// TestDocumentVersionInfoCompanyFileWinsOverDocJSON pins the order of the two
// fallbacks for a version info JSON without a CompanyID: "company.id" holds the
// document's current company and is the only one of the two that reflects a
// move between companies, while a version's doc.json names the company that
// version was written with. Reading doc.json first would answer every version
// of a moved document with the company it was moved away from.
func TestDocumentVersionInfoCompanyFileWinsOverDocJSON(t *testing.T) {
	var (
		ctx              = t.Context()
		currentCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddeeff")
		docJSONCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-112233445588")
		docID            = uu.IDFrom("44444444-5555-4666-8777-888888888888")
		userID           = uu.IDFrom("dddddddd-eeee-4fff-8000-111111111111")
		v0               = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, currentCompanyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))

	// given: a doc.json naming another company than the document is filed
	// under now, the state a moved document is in
	require.NoError(t, docDir.Join(v0.String()).Join("doc.json").
		WriteJSON(ctx, map[string]any{"companyId": docJSONCompanyID}))

	// when: company.id is still there
	info, err := conn.DocumentVersionInfo(ctx, docID, v0)

	// then
	require.NoError(t, err)
	assert.Equal(t, currentCompanyID, info.CompanyID,
		"company.id is the document's current company and must win over the company a version was written with")
}

// TestDocumentVersionInfoUnreadableCompanyFileIsNotADocJSONFallback covers the
// guard that separates "there is no company.id" from "company.id could not be
// read". Only the first may fall back to doc.json: falling back on any read
// error answers with the company a version was written with, which for a moved
// document is not the one it is filed under — the same collapse
// DocumentCompanyID is already guarded against.
func TestDocumentVersionInfoUnreadableCompanyFileIsNotADocJSONFallback(t *testing.T) {
	requirePermissionBitsEnforced(t)

	var (
		ctx              = t.Context()
		currentCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddee11")
		docJSONCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-112233445599")
		docID            = uu.IDFrom("55555555-6666-4777-8888-999999999999")
		userID           = uu.IDFrom("eeeeeeee-ffff-4000-8111-222222222222")
		v0               = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, currentCompanyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))
	require.NoError(t, docDir.Join(v0.String()).Join("doc.json").
		WriteJSON(ctx, map[string]any{"companyId": docJSONCompanyID}))

	companyFile := docDir.Join("company.id")
	require.True(t, companyFile.Exists(), "company.id must exist for this test to mean anything")
	t.Cleanup(func() {
		if err := os.Chmod(companyFile.LocalPath(), 0o600); err != nil {
			t.Errorf("can't restore permissions of %s because of: %s", companyFile.LocalPath(), err)
		}
	})
	require.NoError(t, os.Chmod(companyFile.LocalPath(), 0o000))

	_, err := conn.DocumentVersionInfo(ctx, docID, v0)

	require.ErrorIs(t, err, os.ErrPermission,
		"a company.id that could not be read must not fall through to doc.json")
}

// TestDocumentVersionInfoDocJSONWithoutCompanyID pins the last step of the
// fallback: a doc.json that parses but names no company leaves uu.IDNil, and
// returning that as the version's company would file the document under the nil
// company instead of saying the company is unknown.
func TestDocumentVersionInfoDocJSONWithoutCompanyID(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddee22")
		docID     = uu.IDFrom("66666666-7777-4888-8999-aaaaaaaaaaaa")
		userID    = uu.IDFrom("ffffffff-0000-4111-8222-333333333333")
		v0        = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))
	require.NoError(t, docDir.Join("company.id").Remove())

	// given: a doc.json of a document whose metadata never named a company
	require.NoError(t, docDir.Join(v0.String()).Join("doc.json").
		WriteJSON(ctx, map[string]any{"title": "scan.pdf"}))

	info, err := conn.DocumentVersionInfo(ctx, docID, v0)

	require.Error(t, err, "a doc.json without a companyId must not pass uu.IDNil off as the version's company")
	require.Nil(t, info)
	assert.Contains(t, err.Error(), "has no companyId")
}

// TestSyncDocumentWithoutCompanyIDOutsideDocJSON is the caller-level flow the
// fallback exists for: a document written before both VersionInfo.CompanyID and
// the "company.id" file could not be read at all, so it could not be synced or
// migrated off the store that holds it. Every read of it goes through
// documentVersionInfo, which failed on the missing company.id.
//
// It also pins that the fallback reads the version's own doc.json: resolving the
// company through the latest version instead would re-enter
// documentVersionInfo through latestDocumentVersionInfo and recurse until the
// stack ran out, because that latest version has no CompanyID either.
func TestSyncDocumentWithoutCompanyIDOutsideDocJSON(t *testing.T) {
	var (
		ctx              = t.Context()
		createdCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddee33")
		docJSONCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-1122334455aa")
		docID            = uu.IDFrom("77777777-8888-4999-8aaa-bbbbbbbbbbbb")
		userID           = uu.IDFrom("00000000-1111-4222-8333-444444444444")
		v0               = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
		docJSON          = []byte(`{"companyId":"` + docJSONCompanyID.String() + `"}`)
	)

	src, documentsDir, _ := newTestConnDirs(t)
	// doc.json is a tracked version file of these documents, not a stray, so it
	// is written as one: a file in the version directory that the version info
	// does not track makes ReadHashedDocument reject the whole document.
	require.NoError(t, src.CreateDocument(
		ctx, createdCompanyID, docID, userID, "v0", v0,
		[]fs.FileReader{fs.NewMemFile("doc.json", docJSON), fs.NewMemFile("f0.txt", []byte("f0.txt"))},
		noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))
	require.NoError(t, docDir.Join("company.id").Remove())

	dest := localfsdb.NewTestConn(t)
	require.NoError(t, docdb.SyncDocument(ctx, src, dest, docID, true),
		"a document whose company is only in its doc.json must still be readable and syncable")

	destCompanyID, err := dest.DocumentCompanyID(ctx, docID)
	require.NoError(t, err)
	assert.Equal(t, docJSONCompanyID, destCompanyID,
		"the synced copy must be filed under the company its doc.json names")

	data, err := dest.ReadDocumentVersionFile(ctx, docID, v0, "f0.txt")
	require.NoError(t, err)
	assert.Equal(t, []byte("f0.txt"), data)
}

// TestSyncDocumentStaleVersionInfoSize is the caller-level flow of
// docdb.ContextWithFileContentWinsOverVersionInfo: a store whose version info
// records a size its file no longer has cannot be migrated at all, because
// every read of the document fails on the disagreement. The migrated copy is
// the point of the mode, so it has to come out with metadata describing the
// bytes it actually holds — otherwise the copy inherits the defect and the
// migration fixed nothing.
func TestSyncDocumentStaleVersionInfoSize(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddee44")
		docID     = uu.IDFrom("88888888-9999-4aaa-8bbb-cccccccccccc")
		userID    = uu.IDFrom("11111111-2222-4333-8444-555555555556")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
	)

	src, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, src.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	// given: the state a file rewritten in place without updating its version
	// info leaves behind
	infoFile := uuiddir.Join(documentsDir, docID).Join(v0.String() + ".json")
	setVersionInfoFileSize(ctx, t, infoFile, "f0.txt", 4242)

	dest := localfsdb.NewTestConn(t)

	// then: the default refuses the document, which is what makes the store
	// unmigratable and what the repair mode is asked for
	require.ErrorContains(t,
		docdb.SyncDocument(ctx, src, dest, docID, true),
		"bytes, but expected",
		"the default must refuse this document for the size disagreement, not for some other reason",
	)

	// when
	repairCtx := docdb.ContextWithFileContentWinsOverVersionInfo(ctx)
	require.NoError(t, docdb.SyncDocument(repairCtx, src, dest, docID, true))

	// then
	info, err := dest.DocumentVersionInfo(ctx, docID, v0)
	require.NoError(t, err)
	assert.Equal(t, newFileInfo("f0.txt", []byte("f0.txt")), info.Files["f0.txt"],
		"the copy must record the size and hash of the bytes it holds, not the ones the source recorded")

	data, err := dest.ReadDocumentVersionFile(ctx, docID, v0, "f0.txt")
	require.NoError(t, err)
	assert.Equal(t, []byte("f0.txt"), data)

	_, err = docdb.ReadHashedDocument(ctx, dest, docID)
	require.NoError(t, err,
		"the migrated copy must read without the repair mode, or the migration carried the defect over")
}

// setVersionInfoFileSize rewrites the recorded size of one file of a version
// info JSON file, the shape a store has whose files were rewritten in place
// without updating their version info.
func setVersionInfoFileSize(ctx context.Context, t *testing.T, infoFile fs.File, filename string, size int64) {
	t.Helper()

	var versionInfo map[string]any
	require.NoError(t, infoFile.ReadJSON(ctx, &versionInfo))
	files, ok := versionInfo["Files"].(map[string]any)
	require.True(t, ok, "version info JSON must have a Files object")
	fileInfo, ok := files[filename].(map[string]any)
	require.True(t, ok, "version info JSON must track %s, or the test proves nothing", filename)
	require.NotEqual(t, float64(size), fileInfo["Size"],
		"the recorded size must differ from the real one, or the test proves nothing")
	fileInfo["Size"] = size
	require.NoError(t, infoFile.WriteJSON(ctx, versionInfo))
}

// TestDocumentVersionInfoUnparsableCompanyFile pins that a company.id holding
// something that is not a UUID is reported, not skipped: falling through to
// doc.json would answer a corrupt marker with the company a version was written
// with, and returning uu.IDNil would file the document under the nil company.
func TestDocumentVersionInfoUnparsableCompanyFile(t *testing.T) {
	var (
		ctx              = t.Context()
		companyID        = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-aabbccddee55")
		docJSONCompanyID = uu.IDFrom("7c1e2f3a-4b5c-4d6e-8f70-1122334455bb")
		docID            = uu.IDFrom("99999999-aaaa-4bbb-8ccc-dddddddddddd")
		userID           = uu.IDFrom("22222222-3333-4444-8555-666666666667")
		v0               = docdb.MustVersionTimeFromString("2019-11-08_09-00-23.394")
	)

	conn, documentsDir, _ := newTestConnDirs(t)
	require.NoError(t, conn.CreateDocument(
		ctx, companyID, docID, userID, "v0", v0,
		newTestMemFiles("f0.txt"), noopOnNew,
	))

	docDir := uuiddir.Join(documentsDir, docID)
	removeVersionInfoCompanyID(ctx, t, docDir.Join(v0.String()+".json"))
	require.NoError(t, docDir.Join(v0.String()).Join("doc.json").
		WriteJSON(ctx, map[string]any{"companyId": docJSONCompanyID}))
	require.NoError(t, docDir.Join("company.id").WriteAllString(ctx, "not-a-uuid"))

	info, err := conn.DocumentVersionInfo(ctx, docID, v0)

	require.Error(t, err, "a company.id that cannot be parsed must not be passed over")
	require.Nil(t, info)
	assert.Contains(t, err.Error(), "can't read company ID")
}

// TestVersionWithUnparseableInfoFileIsSkipped pins the enumeration contract for
// a half-written version info JSON: a file that exists but holds no decodable
// VersionInfo must be skipped like a missing one, so reads of the document keep
// working from the versions that are intact.
//
// Screening with a stat honored that contract only for an absent file. An empty
// or truncated info JSON — what an interrupted write leaves behind — stat'ed
// fine, so the enumeration handed the version back as readable and every read of
// it then failed with "can't unmarshal JSON because: unexpected end of JSON
// input". The version being corrupt is exactly why nothing can have used it, so
// failing the whole document over it trades a version no reader ever saw for the
// ones that are still there: it aborted a client company's S3 migration in
// production on a single such file.
//
// The corrupt version here is the newest one, which is the case that costs
// something: it is dropped from the document rather than reported, so
// LatestDocumentVersion answers with the newest version that is actually
// readable.
func TestVersionWithUnparseableInfoFileIsSkipped(t *testing.T) {
	var (
		ctx       = t.Context()
		companyID = uu.IDFrom("3a4f1c2e-7b8d-4e9a-b1c2-d3e4f5a6b7c8")
		docID     = uu.IDFrom("11111111-2222-4333-8444-555555555555")
		userID    = uu.IDFrom("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
		v0        = docdb.MustVersionTimeFromString("2024-01-01_00-00-00.000")
		v1        = docdb.MustVersionTimeFromString("2024-01-02_00-00-00.000")
	)

	for _, scenario := range []struct {
		name    string
		content []byte
	}{
		{name: "empty info file", content: nil},
		{name: "truncated info file", content: []byte(`{"Version":"2024-01-02_00-00-00.0`)},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			conn, documentsDir, _ := newTestConnDirs(t)
			require.NoError(t, conn.CreateDocument(
				ctx, companyID, docID, userID, "v0", v0,
				newTestMemFiles("f0.txt"), noopOnNew,
			))
			require.NoError(t, conn.AddDocumentVersion(ctx, docID, userID, "v1",
				func(context.Context, uu.ID, docdb.VersionTime, docdb.FileProvider) (*docdb.CreateVersionResult, error) {
					return &docdb.CreateVersionResult{Version: v1, WriteFiles: newTestMemFiles("f1.txt")}, nil
				},
				noopOnNew,
			))

			docDir := uuiddir.Join(documentsDir, docID)
			require.NoError(t, os.WriteFile(docDir.Join(v1.String()+".json").LocalPath(), scenario.content, 0o644))

			versions, err := conn.DocumentVersions(ctx, docID)
			require.NoError(t, err, "one unusable version must not fail the listing")
			require.Equal(t, []docdb.VersionTime{v0}, versions,
				"the version whose info JSON does not decode is not a version of the document")

			latest, err := conn.LatestDocumentVersion(ctx, docID)
			require.NoError(t, err, "the document stays readable through its intact version")
			require.Equal(t, v0, latest)

			// The production chain: a document written before company.id existed
			// resolves its company through the latest version info and that
			// version's doc.json, so an undecodable newest version made the whole
			// document unreadable and aborted the S3 migration pre-flight of every
			// company holding one.
			require.NoError(t, docDir.Join(v0.String()).Join("doc.json").
				WriteJSON(ctx, map[string]any{"companyId": companyID}))
			require.NoError(t, os.Remove(docDir.Join("company.id").LocalPath()))
			gotCompanyID, err := conn.DocumentCompanyID(ctx, docID)
			require.NoError(t, err)
			require.Equal(t, companyID, gotCompanyID)
		})
	}
}
