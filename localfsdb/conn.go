package localfsdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"unger.software/go-fs"
	"unger.software/go-fs/uuiddir"

	"github.com/domonda/go-docdb"
	"github.com/domonda/go-errs"
	"github.com/domonda/go-types/uu"
)

// Compiler check if *Conn implements docdb.Conn
var _ docdb.Conn = new(Conn)

type Conn struct {
	documentsDir fs.File

	// companiesDir contains directories named by the UUID of a company.
	// Within each company directory, every document of that company will be
	// represented by a directory named by the UUID of the document.
	// Directories are used as atomic, threadsafe filesystem level
	// mapping mechanism between companyID and docID.
	companiesDir fs.File
}

func NewConn(documentsDir, companiesDir fs.File) *Conn {
	// CheckIsDir instead of IsDir: IsDir reports a directory that merely could
	// not be read as "does not exist", which would blame a missing directory
	// for a permission problem or an I/O error.
	if err := documentsDir.CheckIsDir(); err != nil {
		panic("can't use documentsDir: " + err.Error())
	}
	if documentsDir.FileSystem() != fs.Local {
		panic("documentsDir is not on local file-system: '" + string(documentsDir) + "'")
	}
	if err := companiesDir.CheckIsDir(); err != nil {
		panic("can't use companiesDir: " + err.Error())
	}
	if companiesDir.FileSystem() != fs.Local {
		panic("companiesDir is not on local file-system: '" + string(companiesDir) + "'")
	}
	return &Conn{
		documentsDir: documentsDir,
		companiesDir: companiesDir,
	}
}

// NewTestConn creates a new db in a temporary
// directory that will be cleaned up after the test.
func NewTestConn(t *testing.T) *Conn {
	t.Helper()

	dir, err := fs.MakeTempDir()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cleanupErr := dir.RemoveDirContentsRecursive(context.Background())
		if cleanupErr != nil {
			t.Errorf("can't clean up docdb test-dir %s because of: %s", dir.Path(), cleanupErr)
		}
	})

	documentsDir := dir.Join("documents")
	companiesDir := dir.Join("companies")

	err = documentsDir.MakeDir()
	if err != nil {
		t.Fatal(err)
	}
	err = companiesDir.MakeDir()
	if err != nil {
		t.Fatal(err)
	}

	return NewConn(
		documentsDir,
		companiesDir,
	)
}

func (c *Conn) String() string {
	return fmt.Sprintf(
		"localfsdb.Conn{Documents: %q}",
		c.documentsDir.LocalPath(),
	)
}

func (c *Conn) documentDir(docID uu.ID) fs.File {
	return uuiddir.Join(c.documentsDir, docID)
}

// checkDir returns notFound only if dir is genuinely absent and the underlying
// error for a directory that could not be checked at all.
//
// [fs.File.IsDir] collapses every Stat error into false, so a document or
// version directory that merely could not be read — a permission change, an
// I/O error, a stale NFS handle — used to be reported as one that does not
// exist. Callers treat a not-found error as "nothing here, carry on", which
// during a storage outage is exactly the wrong thing to do, so only genuine
// absence may produce one.
//
// Note what this cannot see: a cleanly unmounted volume leaves its mount point
// behind as an empty directory, so every document path under it fails with
// ENOENT and is indistinguishable from a document that was never stored.
// Telling those apart needs a liveness marker inside the store, not a better
// error check.
//
// A path that exists but is not a directory is a corrupt store rather than a
// missing document and is reported as an [fs.ErrIsNotDirectory] error. go-fs
// reports a non-directory higher up the path, which fails the stat with
// ENOTDIR, as that type too, so callers have a single thing to test for. Note
// that the error names the path that was looked up, not the component that is
// actually not a directory — the OS does not report which one it was.
//
// Unix only: Windows defines syscall.ENOTDIR as ERROR_PATH_NOT_FOUND, which
// [syscall.Errno.Is] also reports as [os.ErrNotExist], so go-fs reports a
// non-directory above the leaf as a missing path and so does this, as a
// missing document. Distinguishing the two on Windows needs a walk up the
// path rather than the errno.
func checkDir(dir fs.File, notFound error) error {
	exists, err := dirState(dir)
	switch {
	case err != nil:
		return err
	case !exists:
		return notFound
	default:
		return nil
	}
}

// dirState reports whether dir is an existing directory, telling genuine
// absence — (false, nil) — apart from a directory that could not be checked at
// all, which is returned as an error rather than as "not there". It is the one
// place this package classifies the result of a directory stat; see checkDir
// for why, and for what this cannot see.
func dirState(dir fs.File) (exists bool, err error) {
	err = dir.CheckIsDir()
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

func (c *Conn) documentAndVersionDir(docID uu.ID, version docdb.VersionTime) (docDir fs.File, versionDir fs.File, err error) {
	docDir = c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return docDir, "", err
	}
	versionDir = docDir.Join(version.String())
	if err = checkDir(versionDir, docdb.NewErrDocumentVersionNotFound(docID, version)); err != nil {
		return docDir, versionDir, err
	}
	return docDir, versionDir, nil
}

// companyDocumentDir returns the marker directory for a document of a company
// the existence of this directory acts as a threadsafe marker that a docID belongs to a companyID.
func (c *Conn) companyDocumentDir(companyID, docID uu.ID) fs.File {
	companyDir := c.companiesDir.Join(companyID.String())
	return uuiddir.Join(companyDir, docID)
}

func (c *Conn) DocumentExists(ctx context.Context, docID uu.ID) (exists bool, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	if err = ctx.Err(); err != nil {
		return false, err
	}

	// Only a genuine absence is a clean (false, nil): a document directory that
	// could not be read at all, or a path occupied by a non-directory, is
	// returned as an error so no caller can mistake an unreadable store for a
	// store that does not hold the document. checkDir does the same mapping
	// for the callers that answer with an error instead of a bool, and its
	// doc comment carries the reasoning and the one case this cannot see.
	return dirState(c.documentDir(docID))
}

func (c *Conn) CompanyIDs(ctx context.Context) (companyIDs uu.IDSlice, err error) {
	defer errs.WrapWithFuncParams(&err, ctx)

	// companiesDir holds one sub-directory per company, named by the company's
	// UUID. List those directory names and parse each back into a company ID.
	err = c.companiesDir.ListDirInfo(ctx, func(info *fs.FileInfo) error {
		if !info.IsDir || info.IsHidden {
			return nil
		}
		companyID, e := uu.IDFromString(info.Name)
		if e != nil {
			log.ErrorCtx(ctx, "companies directory contains a sub-directory that is not a company UUID, skipping and continuing...").
				Str("dirName", info.Name).
				Str("dirPath", info.File.Path()).
				Err(e).
				Log()
			return nil
		}
		companyIDs = append(companyIDs, companyID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	companyIDs.Sort() // Sort by ID for a consistent order
	return companyIDs, nil
}

func (c *Conn) CompanyDocumentIDs(ctx context.Context, companyID uu.ID) (docIDs uu.IDSlice, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, companyID)

	companyDir := c.companiesDir.Join(companyID.String())
	// Not fs.File.Info: it turns every Stat error into a non-existing FileInfo,
	// so a company directory that merely could not be read was reported as a
	// company with no documents. This is the enumeration a backup, sync or
	// cleanup caller drives off, and "no documents" is the answer that
	// authorizes it to skip or delete the company.
	//
	// Through dirState rather than classifying the stat here: that is the one
	// place this package decides what a failed directory stat means, so a
	// non-directory above the company directory is reported as the same
	// fs.ErrIsNotDirectory error as one above a document directory.
	companyDirExists, err := dirState(companyDir)
	if err != nil {
		// Includes a path that exists but is not a directory: surface this
		// on-disk inconsistency instead of silently reporting the company as
		// empty.
		return nil, err
	}
	if !companyDirExists {
		// No documents have ever been stored for this company, so the company
		// directory does not exist. Return nil instead of enumerating a missing
		// directory (which would error), matching the empty-result behavior of
		// other backends.
		return nil, nil
	}

	docIDs, err = uuidDirIDs(ctx, companyDir)
	if err != nil {
		return nil, err
	}
	docIDs.Sort() // Sort by ID for a consistent order
	return docIDs, nil
}

// uuidDirIDs returns the IDs of all uuiddir directories below baseDir.
//
// Not uuiddir.Enum: since go-fs v1 it skips a directory at the UUID level whose
// path does not parse as a UUID, so a damaged company marker would drop its
// document from CompanyDocumentIDs without a word, and a sync or backup that
// drives off that list would leave the document behind. Such a directory is an
// error here, as it was in uuiddir.Enum before v1. Hidden entries and
// non-directories are skipped like uuiddir.Enum skips them.
func uuidDirIDs(ctx context.Context, baseDir fs.File) (ids uu.IDSlice, err error) {
	const levels = 5 // uuiddir splits a UUID into 5 directory levels

	var walkLevel func(dir fs.File, level int) error
	walkLevel = func(dir fs.File, level int) error {
		return dir.ListDirInfo(ctx, func(info *fs.FileInfo) error {
			if info.IsHidden {
				return nil
			}
			isDir := info.IsDir
			if info.IsSymlink && !isDir {
				// A listing describes a symbolic link itself,
				// so whether it leads to a directory needs a Stat
				isDir = info.File.IsDir()
			}
			if !isDir {
				return nil
			}
			if level < levels {
				return walkLevel(info.File, level+1)
			}
			id, err := uuiddir.Parse(info.File)
			if err != nil {
				return err
			}
			ids = append(ids, id)
			return nil
		})
	}
	err = walkLevel(baseDir, 1)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (c *Conn) makeCompanyDocumentDir(companyID, docID uu.ID) error {
	return c.companyDocumentDir(companyID, docID).MakeAllDirs()
}

func (c *Conn) removeCompanyDocumentDirIfExists(ctx context.Context, companyID, docID uu.ID) error {
	docDir := c.companyDocumentDir(companyID, docID)
	// Not Exists: a stat that failed would make this a silent no-op and leave
	// the company still mapped to a document its caller has moved or deleted,
	// which CompanyDocumentIDs then reports forever.
	exists, err := dirState(docDir)
	if err != nil || !exists {
		return err
	}
	companyDir := c.companiesDir.Join(companyID.String())
	return uuiddir.RemoveDir(ctx, companyDir, docDir)
}

func (c *Conn) latestDocumentVersionInfo(ctx context.Context, docID uu.ID) (versionInfo *docdb.VersionInfo, versionDir fs.File, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	docDir := c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return nil, "", err
	}

	var latestVersion docdb.VersionTime
	skipped, err := enumVersionDirs(ctx, docDir, docID, func(version docdb.VersionTime, dir fs.File, _ *docdb.VersionTime) {
		if version.Time.After(latestVersion.Time) {
			latestVersion = version
			versionDir = dir
		}
	})
	if err != nil {
		return nil, "", err
	}

	if latestVersion.Time.IsZero() {
		// Only a document whose directory holds nothing the enumeration had to
		// skip is genuinely version-less. One whose every version directory was
		// unaccountable — a half-written version, an unreadable info file — has
		// versions that could not be read, and reporting that as
		// ErrDocumentNotFound is the same lie this file stopped telling about
		// directories it could not stat.
		if skipped > 0 {
			return nil, "", errs.Errorf("document %s has no readable version but %d version director(ies) that could not be accounted for", docID, skipped)
		}
		return nil, "", errs.Errorf("document %s directory exists but has no version subdirectories: %w", docID, docdb.NewErrDocumentNotFound(docID))
	}

	versionInfo, _, err = c.documentVersionInfo(ctx, docID, latestVersion)
	if err != nil {
		return nil, "", err
	}

	return versionInfo, versionDir, nil
}

func (c *Conn) DocumentCompanyID(ctx context.Context, docID uu.ID) (companyID uu.ID, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	if err = ctx.Err(); err != nil {
		return uu.IDNil, err
	}

	return c.documentCompanyID(ctx, docID)
}

func (c *Conn) documentCompanyID(ctx context.Context, docID uu.ID) (companyID uu.ID, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	// Read straight through rather than checking existence first: a stat that
	// failed would silently take the backward-compatible path below and answer
	// from a version's doc.json, which names the company that version was
	// written with rather than the current one.
	file := c.documentDir(docID).Join("company.id")
	uuidStr, err := file.ReadAllString(ctx)
	switch {
	case err == nil:
		return uu.IDFromString(uuidStr)
	case !errors.Is(err, os.ErrNotExist):
		return uu.IDNil, err
	}

	// Backward compatible way, when no company.id file exists:
	version, versionDir, err := c.latestDocumentVersionInfo(ctx, docID)
	if err != nil {
		return uu.IDNil, err
	}
	var doc struct {
		CompanyID uu.ID `json:"companyId"`
	}
	err = versionDir.Join("doc.json").ReadJSON(ctx, &doc)
	if err != nil {
		return uu.IDNil, err
	}
	if doc.CompanyID.IsNil() {
		return uu.IDNil, errs.Errorf("document %s version %s/doc.json has no companyId", docID, version.Version)
	}

	return doc.CompanyID, nil
}

func (c *Conn) SetDocumentCompanyID(ctx context.Context, docID, companyID uu.ID) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, companyID)

	if err = ctx.Err(); err != nil {
		return err
	}

	docWriteMtx.Lock(docID)
	defer docWriteMtx.Unlock(docID)

	return c.setDocumentCompanyID(ctx, docID, companyID)
}

func (c *Conn) setDocumentCompanyID(ctx context.Context, docID, companyID uu.ID) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, companyID)

	// Not cancelable, as it was before go-fs took a ctx for these reads and
	// writes. A move removes the old company's marker before it writes
	// company.id, so a cancellation between the two would leave the document
	// listed under no company. This is also the undo AddDocumentVersion runs
	// when onNewVersion failed, most often because ctx was cancelled, and on
	// that ctx the undo would fail before it changed anything.
	ctx = context.WithoutCancel(ctx)

	if err = companyID.Validate(); err != nil {
		return err
	}

	docDir := c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return err
	}

	currCompanyID, err := c.documentCompanyID(ctx, docID)
	if err != nil {
		return err
	}
	var (
		currCompanyDir         = c.companiesDir.Join(currCompanyID.String())
		currCompanyDocumentDir = c.companyDocumentDir(currCompanyID, docID)
	)
	// Not Exists: a stat that failed would read as "no marker to remove" and
	// leave the document mapped to its old company as well as its new one.
	currCompanyDocumentDirExists, err := dirState(currCompanyDocumentDir)
	if err != nil {
		return err
	}

	if currCompanyID == companyID {
		// Same company, make sure currCompanyDocumentDir exists and return
		if !currCompanyDocumentDirExists {
			return currCompanyDocumentDir.MakeAllDirs()
		}
		return nil
	}

	if currCompanyDocumentDirExists {
		err = uuiddir.RemoveDir(ctx, currCompanyDir, currCompanyDocumentDir)
		if err != nil {
			return err
		}
	}

	err = docDir.Join("company.id").WriteAllString(ctx, companyID.String())
	if err != nil {
		return err
	}
	return c.companyDocumentDir(companyID, docID).MakeAllDirs()
}

func (c *Conn) DocumentVersions(ctx context.Context, docID uu.ID) (versions []docdb.VersionTime, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	versions, skipped, err := c.documentVersions(ctx, docID, nil)
	if err != nil {
		return nil, err
	}
	// The read-side half of what DeleteDocumentVersion refuses to act on: an
	// empty result is the answer a caller acts on destructively, and a document
	// whose every version directory was unaccountable has versions that could
	// not be read rather than no versions. Only the empty case, like
	// latestDocumentVersionInfo: a listing that produced versions is a usable
	// answer even when it had to skip one.
	if len(versions) == 0 && skipped > 0 {
		return nil, errs.Errorf("document %s has no readable version but %d version director(ies) that could not be accounted for", docID, skipped)
	}
	return versions, nil
}

// documentVersions returns the document's versions in ascending order together
// with the number of version directories the enumeration could not account
// for. See enumVersionDirs: a caller that reads versions can ignore skipped, a
// caller that acts destructively on an empty result cannot.
// If supplied, onVersion sees each version with its stored predecessor, nil for
// a first version, during the same scan that checks the info files, in
// directory order.
func (c *Conn) documentVersions(ctx context.Context, docID uu.ID, onVersion func(version docdb.VersionTime, prev *docdb.VersionTime)) (versions []docdb.VersionTime, skipped int, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, onVersion)

	docDir := c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return nil, 0, err
	}
	skipped, err = enumVersionDirs(ctx, docDir, docID, func(version docdb.VersionTime, _ fs.File, prev *docdb.VersionTime) {
		versions = append(versions, version)
		if onVersion != nil {
			onVersion(version, prev)
		}
	})
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(versions, func(a, b docdb.VersionTime) int { return a.Compare(b) })
	return versions, skipped, nil
}

// enumVersionDirs lists version subdirectories of docDir that have a
// corresponding .json info file, calling callback for each, and returns how
// many version directories it could not account for: a directory named after a
// version whose info JSON file is missing or unreadable. Those are logged and
// skipped, because a half-written version is still data and a read must not
// fail on one.
//
// A caller that only reads versions can ignore skipped. A caller that decides
// something destructive from an empty result must not: skipped > 0 means the
// enumeration is incomplete, so an empty result does not establish that the
// document has no versions left.
//
// A sub-directory whose name does not parse as a VersionTime is logged but not
// counted, like the files and hidden entries above it. Every version directory
// this store writes is named by its version, so an unparseable name is not a
// version of the document at all — an interrupted copy, a manual backup — and
// counting it kept a document with no versions left alive forever, in a state
// newVersionInfo rejects and only DeleteDocument could clear.
func enumVersionDirs(ctx context.Context, docDir fs.File, docID uu.ID, callback func(version docdb.VersionTime, dir fs.File, prev *docdb.VersionTime)) (skipped int, err error) {
	err = docDir.ListDirInfo(ctx, func(dirInfo *fs.FileInfo) error {
		if !dirInfo.IsDir || dirInfo.IsHidden {
			return nil
		}
		version, err := docdb.VersionTimeFromString(dirInfo.Name)
		if err != nil {
			log.ErrorCtx(ctx, "Can't parse document sub-directory name as version, skipping version and continuing...").
				UUID("docID", docID).
				Str("dirName", dirInfo.Name).
				Str("dirPath", dirInfo.File.Path()).
				Err(err).
				Log()
			return nil
		}
		// Decoded, not stat'ed — and not Exists, nor CheckExists which is built
		// on it — so the log says whether the info file is missing, could not
		// be read, or holds no usable VersionInfo. All three are skipped and
		// counted either way, but an operator reading "has no info file" about
		// a file that is right there looks in the wrong place.
		//
		// A stat only proves the file exists, which is less than the contract
		// above promises: an empty or truncated info JSON — what an interrupted
		// write leaves behind — passed that screen, was handed back as a
		// readable version, and then failed every read of it with "can't
		// unmarshal JSON because: unexpected end of JSON input". That is the
		// read this function exists to keep from failing, and it aborted whole
		// client company migrations on a single half-written file.
		//
		// The cost is reading one small JSON file per version directory instead
		// of stat'ing it, paid on every enumeration. The alternative is an
		// enumeration that promises more than it checked.
		infoFile := docDir.Join(version.String() + ".json")
		info, _, infoErr := readVersionInfoJSON(ctx, infoFile)
		if infoErr != nil {
			versionFiles, listErr := dirInfo.File.ListDirMax(ctx, 20)
			if listErr != nil {
				log.ErrorCtx(ctx, "Error listing document version directory").Err(listErr).Log()
			}
			log.ErrorCtx(ctx, "Document version info JSON file is missing or unreadable, skipping version and continuing...").
				UUID("docID", docID).
				Err(infoErr).
				Str("jsonFile", infoFile.Name()).
				Str("versionDir", dirInfo.Name).
				Strs("versionFiles", fs.FileNames(versionFiles)).
				Str("docDir", docDir.Path()).
				Log()
			skipped++
			return nil
		}
		callback(version, dirInfo.File, info.PrevVersion)
		return nil
	})
	return skipped, err
}

func (c *Conn) documentVersionInfo(ctx context.Context, docID uu.ID, version docdb.VersionTime) (versionInfo *docdb.VersionInfo, docDir fs.File, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version)

	if err = version.Validate(); err != nil {
		return nil, "", err
	}

	docDir = c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return nil, docDir, err
	}

	infoFile := docDir.Join(version.String() + ".json")
	versionInfo, err = readAndFixVersionInfoJSON(ctx, infoFile, true)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Warn("Document version JSON file not found").
				Err(err).
				UUID("docID", docID).
				Stringer("version", version).
				Str("filename", infoFile.Name()).
				Log()
			err = errs.Errorf("document %s version %s directory exists but version info JSON file is missing: %w", docID, version, docdb.NewErrDocumentVersionNotFound(docID, version))
		}
		return nil, docDir, err
	}

	// Older implementations did not include VersionInfo.CompanyID
	if versionInfo.CompanyID.IsNil() {
		versionInfo.CompanyID, err = c.versionCompanyIDFallback(ctx, docID, version, docDir)
		if err != nil {
			return nil, "", err
		}
	}

	return versionInfo, docDir, nil
}

// versionCompanyIDFallback answers the company of a version whose info JSON
// predates VersionInfo.CompanyID.
//
// The document's current company from "company.id" is preferred, as the only
// value that reflects a move between companies. Documents written before that
// file existed have none, and for those the company recorded in the version's
// own doc.json is used instead, the same data Conn.CompanyID falls back to.
// Without it such a document cannot be read at all: every caller of
// documentVersionInfo fails, which is how it broke reading, syncing and
// repairing those documents rather than only reporting an unknown company.
//
// This version's doc.json is read, never the latest: reaching the latest goes
// through latestDocumentVersionInfo, which calls documentVersionInfo, so a
// document whose newest version also predates VersionInfo.CompanyID would
// recurse until the stack ran out.
func (c *Conn) versionCompanyIDFallback(ctx context.Context, docID uu.ID, version docdb.VersionTime, docDir fs.File) (companyID uu.ID, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version, docDir)

	uuidStr, err := docDir.Join("company.id").ReadAllString(ctx)
	switch {
	case err == nil:
		companyID, err = uu.IDFromString(uuidStr)
		if err != nil {
			return uu.IDNil, errs.Errorf("document %s can't read company ID because %w", docID, err)
		}
		return companyID, nil
	case !errors.Is(err, os.ErrNotExist):
		return uu.IDNil, errs.Errorf("document %s can't read company ID because %w", docID, err)
	}

	var doc struct {
		CompanyID uu.ID `json:"companyId"`
	}
	docJSON := docDir.Join(version.String()).Join("doc.json")
	if err = docJSON.ReadJSON(ctx, &doc); err != nil {
		return uu.IDNil, errs.Errorf("document %s version %s has no company.id file and can't read company ID from %s because %w", docID, version, docJSON.Name(), err)
	}
	if doc.CompanyID.IsNil() {
		return uu.IDNil, errs.Errorf("document %s version %s has no company.id file and %s has no companyId", docID, version, docJSON.Name())
	}

	return doc.CompanyID, nil
}

func (c *Conn) DocumentVersionInfo(ctx context.Context, docID uu.ID, version docdb.VersionTime) (versionInfo *docdb.VersionInfo, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version)

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	versionInfo, _, err = c.documentVersionInfo(ctx, docID, version)
	if err != nil {
		return nil, err
	}

	return versionInfo, nil
}

func (c *Conn) LatestDocumentVersionInfo(ctx context.Context, docID uu.ID) (versionInfo *docdb.VersionInfo, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	versionInfo, _, err = c.latestDocumentVersionInfo(ctx, docID)
	return versionInfo, err
}

func (c *Conn) LatestDocumentVersion(ctx context.Context, docID uu.ID) (latest docdb.VersionTime, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	info, err := c.LatestDocumentVersionInfo(ctx, docID)
	if err != nil {
		return docdb.VersionTime{}, err
	}
	return info.Version, nil
}

func (c *Conn) ReadDocumentVersionFile(ctx context.Context, docID uu.ID, version docdb.VersionTime, filename string) (data []byte, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version, filename)

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	_, versionDir, err := c.documentAndVersionDir(docID, version)
	if err != nil {
		return nil, err
	}
	// Read straight through rather than checking existence first: the check
	// turned a file it could not stat into ErrDocumentFileNotFound, which
	// matches os.ErrNotExist, so an unreadable version directory read as a
	// version that simply does not hold the file.
	data, err = versionDir.Join(filename).ReadAll(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return nil, docdb.NewErrDocumentFileNotFound(docID, filename)
	}
	return data, err
}

func (c *Conn) DocumentVersionFileProvider(ctx context.Context, docID uu.ID, version docdb.VersionTime) (p docdb.FileProvider, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version)

	if err = ctx.Err(); err != nil {
		return nil, err
	}

	_, versionDir, err := c.documentAndVersionDir(docID, version)
	if err != nil {
		return nil, err
	}
	return docdb.DirFileProvider(versionDir), nil
}

func (c *Conn) DeleteDocument(ctx context.Context, docID uu.ID) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID)

	if ctx.Err() != nil {
		return ctx.Err()
	}
	docWriteMtx.Lock(docID)
	defer docWriteMtx.Unlock(docID)

	log.InfoCtx(ctx, "DeleteDocument").
		UUID("docID", docID).
		Log()

	// Not Exists: it collapses every Stat error into false, so an unreadable
	// document was reported as one that is not there. A path occupied by a
	// non-directory is refused here too rather than removed: the removal below
	// is recursive and would delete whatever is sitting in the document's
	// place, on a call that then returns an error anyway.
	docDir := c.documentDir(docID)
	if err = checkDir(docDir, docdb.NewErrDocumentNotFound(docID)); err != nil {
		return err
	}

	// The company marker and the document go together, so the document is only
	// removed once the marker is. Removing it anyway on a company that could
	// not be read left the marker behind with nothing to point at, and
	// CompanyDocumentIDs then listed a document that no longer exists — a stale
	// mapping no operation removes, on a call that returned an error the caller
	// cannot act on. Refusing keeps the two consistent and lets the delete be
	// retried once the store is readable again.
	companyID, err := c.documentCompanyID(ctx, docID)
	if err != nil {
		return err
	}
	// Not cancelable from here on: the marker is removed before the document,
	// so a cancellation between the two would leave a document on disk that
	// no company lists.
	ctx = context.WithoutCancel(ctx)
	// Dropping only "it was not there": a marker that is already gone leaves
	// nothing inconsistent behind, so it is not a reason to refuse the delete.
	err = fs.RemoveErrDoesNotExist(uuiddir.Remove(ctx, c.companiesDir.Join(companyID.String()), docID))
	if err != nil {
		return err
	}

	return uuiddir.RemoveDir(ctx, c.documentsDir, docDir)
}

func (c *Conn) DeleteDocumentVersion(ctx context.Context, docID uu.ID, version docdb.VersionTime) (leftVersions []docdb.VersionTime, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, version)

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	docWriteMtx.Lock(docID)
	defer docWriteMtx.Unlock(docID)

	log.InfoCtx(ctx, "DeleteDocumentVersion").
		UUID("docID", docID).
		Stringer("version", version).
		Log()

	docDir, versionDir, err := c.documentAndVersionDir(docID, version)
	if err != nil {
		return nil, err
	}

	// The predecessor this version's successor has to take over, read before
	// the version is removed. A version whose info file is missing or unreadable
	// — a half-written version, which this method exists to clean up after —
	// names no predecessor that can be recovered, and its successor is left
	// alone like a genesis delete leaves it below.
	versionInfoFile := docDir.Joinf("%s.json", version)
	// Read straight through: the Exists check this replaces collapsed a stat
	// that failed into "no info file", which lands in the same skip-the-relink
	// branch below but by way of a guard that claimed to know something it did
	// not.
	var deletedPrevVersion *docdb.VersionTime
	deletedInfo, infoErr := readAndFixVersionInfoJSON(ctx, versionInfoFile, false)
	if infoErr != nil && ctx.Err() != nil {
		// The read failed on the cancellation, not on the file, so there is no
		// unreadable info file to report or delete around. Nothing has been
		// removed yet, so stopping here leaves the version and its successor's
		// link intact for a retry. Left to the branch below, the delete was
		// logged as relink-less and only stopped because the RemoveRecursive
		// after it happened to check the context first.
		return nil, ctx.Err()
	}
	if infoErr != nil {
		// Deleted anyway, with the relink skipped, rather than refused. An
		// unreadable info file is one of the states a crash mid-write
		// leaves behind, so refusing here made the versions this method
		// exists to remove the ones it could not remove: the only way out
		// was deleting the file by hand, and until someone did,
		// enumVersionDirs reported the version on every read of the
		// document.
		//
		// The predecessor to hand the successor to is recorded in this file
		// alone, so it is lost with it and the successor keeps naming a
		// version that is gone. That is the same state a genesis delete
		// leaves behind, it is visible rather than silent, and a
		// merge-restore of the deleted version undoes it by taking the
		// version back.
		log.ErrorCtx(ctx, "Can't read version info JSON file of the version being deleted, deleting it without relinking its successor...").
			Err(infoErr).
			UUID("docID", docID).
			Stringer("version", version).
			Str("jsonFile", versionInfoFile.Path()).
			Log()
	} else {
		deletedPrevVersion = deletedInfo.PrevVersion
	}

	err = versionDir.RemoveRecursive(ctx)
	if err != nil {
		return nil, err
	}
	// Not cancelable once the version is gone: what follows relinks its
	// successor and removes the document with its last version, and a
	// cancellation in between would leave a successor naming the removed
	// version or a document without any versions.
	ctx = context.WithoutCancel(ctx)

	// Removed unconditionally, dropping only "it was not there": an info file
	// this could not stat was left behind by the Exists check this replaces,
	// so the version directory was gone while documentVersionInfo still
	// answered for the version.
	err = errors.Join(err, fs.RemoveErrDoesNotExist(versionInfoFile.Remove()))

	// The deleted version's successor is chained onto the deleted version's own
	// predecessor, so no version is left naming one the document no longer has.
	// This is what pgstore does in the same call, and RestoreDocument on both
	// implementations undoes exactly this relink when the version is restored
	// (see CreateDocumentVersionInput.RelinkSuccessor); leaving the successor on
	// the removed version instead made the two answer differently for the same
	// delete, and a caller walking the chain backwards ran into a predecessor
	// that DocumentVersions does not list.
	//
	// Nothing is relinked when the deleted version had no predecessor of its
	// own, which is the rule pgstore deletes by as well: the successor of a
	// deleted genesis version keeps naming it, so a merge-restore of the
	// earliest version takes it back rather than filling a second version in
	// front of a successor that has already become a genesis itself.
	if deletedPrevVersion != nil {
		err = errors.Join(err, relinkSuccessorsOfDeletedVersion(ctx, docDir, docID, version, *deletedPrevVersion))
	}

	leftVersions, skipped, lErr := c.documentVersions(ctx, docID, nil)
	err = errors.Join(err, lErr)
	// An empty result is only permission to delete the document when the
	// enumeration actually established that nothing is left. It does not when
	// the listing failed, and it does not when the listing succeeded but had
	// to skip version directories it could not account for — a half-written
	// version is still data. Neither may reach the company re-derivation
	// either, which would index an empty slice. Spelled as a switch so the
	// empty case is decided once and cannot fall through.
	switch {
	case lErr != nil:
		// The versions could not be listed, so nothing is known about what is
		// left. The error is already joined into err above.

	case len(leftVersions) == 0 && skipped > 0:
		// Every version directory still in the document was one the
		// enumeration could not account for: an unparseable name, or a missing
		// or unreadable info JSON file. Removing the document would take their
		// file content with it on the strength of a listing that admits it is
		// incomplete, so the document stays and the caller is told why instead
		// of being handed a silent success.
		err = errors.Join(err, errs.Errorf("document %s has %d version director(ies) that could not be accounted for, so it was not removed as empty", docID, skipped))

	case len(leftVersions) == 0:
		// If no versions left, delete the company document entry
		// and the document directory. Both or neither, for the reason
		// DeleteDocument gives: a document removed while its company marker
		// stays behind leaves CompanyDocumentIDs listing a document that is
		// gone, and nothing removes that mapping afterwards.
		companyID, e := c.documentCompanyID(ctx, docID)
		if e == nil {
			e = fs.RemoveErrDoesNotExist(uuiddir.Remove(ctx, c.companiesDir.Join(companyID.String()), docID))
		}
		if e == nil {
			e = uuiddir.RemoveDir(ctx, c.documentsDir, docDir)
		}
		err = errors.Join(err, e)

	case version.After(leftVersions[len(leftVersions)-1]):
		// A document belongs to the company of its latest version, so deleting
		// the latest version of a document that was moved between companies
		// re-assigns it to the company of the version that becomes the latest
		// one — otherwise the document would stay listed under a company that
		// none of its remaining versions names.
		//
		// Only for a delete that actually removed the latest version, which is
		// what documentVersions returning nothing after it proves: leftVersions
		// is ascending, so version being after the last of them is what makes
		// it the one that was on top. Re-deriving the company after deleting an
		// older version instead would overwrite a company marker that
		// SetDocumentCompanyID moved without committing a version — that marker
		// names a company no version of the document names, on purpose, and
		// deleting a version that cannot affect ownership must leave it alone.
		// leftVersions is ascending and its last entry is the version that
		// becomes the latest, so its info file is read directly instead of
		// re-enumerating the document directory to rediscover it.
		latestVersionInfo, _, e := c.documentVersionInfo(ctx, docID, leftVersions[len(leftVersions)-1])
		if e == nil {
			e = c.setDocumentCompanyID(ctx, docID, latestVersionInfo.CompanyID)
		}
		err = errors.Join(err, e)
	}

	// Never a version list alongside an error: the branches above error out
	// exactly when they could not establish what is left — a listing that
	// failed, or one that had to skip a version directory it could not account
	// for — and an empty leftVersions then reads as "this document has no
	// versions left" to a caller that logs or reports it, which is the claim
	// those branches refused to act on.
	if err != nil {
		return nil, err
	}
	return leftVersions, nil
}

// diagnosePathConflict walks targetPath from the leaf toward basePath looking
// for the first non-directory entry. If found, returns an [docdb.ErrPathConflict]
// describing the offending on-disk entry; nil when the walk found none, and the
// stat error when a component could not be looked at. basePath is the inclusive
// lower bound of the walk and is never inspected itself.
//
// Used to enrich [os.ErrExist] errors from MakeAllDirs so operators can see
// which exact path component is occupied by a regular file, symlink, or other
// non-directory entry.
//
// Stat rather than [fs.File.Info], which collapses every Stat error into a
// non-existing FileInfo: a component that could not be looked at read as an
// absent one, the walk carried on past it to the first readable directory above
// and returned "no conflict found", so the diagnostic this helper exists to
// produce disappeared exactly when a permission or I/O error was in the way.
// The walk cannot see past such a component, so it says so instead.
func diagnosePathConflict(companyID, docID uu.ID, basePath, targetPath fs.File) error {
	cur := targetPath
	for cur.Path() != basePath.Path() {
		info, err := cur.Stat()
		switch {
		case err == nil:
			if info.IsDir() {
				return nil
			}
			entryType := "irregular entry"
			switch {
			case info.Mode().IsRegular():
				entryType = "regular file"
			case cur.IsSymbolicLink():
				entryType = "symbolic link"
			}
			return docdb.NewErrPathConflict(
				docID, companyID,
				string(targetPath),
				string(cur),
				entryType,
				info.Size(),
				info.ModTime(),
			)
		case errors.Is(err, os.ErrNotExist), errors.Is(err, fs.ErrIsNotDirectory{}):
			// Genuinely absent, or unreachable because a component above it is
			// not a directory — which is the conflict this walk is looking for.
			// Either way it is further up the path.
		default:
			// A permission or I/O error: the walk cannot see past this
			// component, and a non-directory above it would be reported as an
			// absent one. Say why instead of returning "no conflict found",
			// which reads as a clean layout.
			return err
		}
		parent := cur.Dir()
		if parent.Path() == cur.Path() {
			return nil
		}
		cur = parent
	}
	return nil
}

// wrapMakeAllDirsErr returns origErr enriched with a [docdb.ErrPathConflict]
// when a non-directory entry can be located along targetPath, or with the
// reason the walk could not look for one. The original error is preserved via
// [errors.Join] so log searches for the underlying "file already exists" /
// "file is not a directory" / "not a directory" messages still match.
//
// Runs unconditionally on any non-nil origErr because the underlying failure
// can surface as [os.ErrExist] (ErrAlreadyExists wrap) or
// [fs.ErrIsNotDirectory] depending on which code path triggered it. The
// diagnose walk does its own Stat per component, so a no-op (no non-dir found)
// leaves origErr untouched.
func wrapMakeAllDirsErr(companyID, docID uu.ID, basePath, targetPath fs.File, origErr error) error {
	if origErr == nil {
		return nil
	}
	if diagnosis := diagnosePathConflict(companyID, docID, basePath, targetPath); diagnosis != nil {
		return errors.Join(origErr, diagnosis)
	}
	return origErr
}

func (c *Conn) CreateDocument(ctx context.Context, companyID, docID, userID uu.ID, reason string, newVersion docdb.VersionTime, files []fs.FileReader, onNewVersion docdb.OnNewVersionFunc) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, companyID, docID, userID, reason, newVersion, files, onNewVersion)

	if err = ctx.Err(); err != nil {
		return err
	}
	if err = companyID.Validate(); err != nil {
		return err
	}
	if err = docID.Validate(); err != nil {
		return err
	}
	if err = userID.Validate(); err != nil {
		return err
	}
	if err = newVersion.Validate(); err != nil {
		return err
	}
	if onNewVersion == nil {
		return errs.New("nil onNewVersion func passed to CreateDocument")
	}
	if len(files) == 0 {
		// The first version of a document must contain at least one file:
		// a document cannot start with an empty, change-less version.
		return errs.Errorf("cannot create document %s without files", docID)
	}

	docWriteMtx.Lock(docID)
	defer docWriteMtx.Unlock(docID)

	// Decided before the rollback below is registered, and with dirState
	// rather than IsDir: IsDir reports a document path it could not stat as
	// free, so a create proceeded against an unreadable or corrupt store, and
	// when it then failed the rollback deleted whatever was at that path —
	// a create destroying pre-existing data. Only a genuinely absent path is
	// free to create.
	docDir := c.documentDir(docID)
	docExists, err := dirState(docDir)
	if err != nil {
		return err
	}
	if docExists {
		return docdb.NewErrDocumentAlreadyExists(docID)
	}

	newVersionDir := docDir.Join(newVersion.String())

	defer func() {
		if err != nil {
			// Removed unconditionally, dropping only "it was not there": the
			// Exists check this replaced turned a path it could not stat into
			// "nothing to roll back", so a half-created document survived a
			// failed create with nothing said about it.
			//
			// WithoutCancel because cancellation is one of the failures this
			// rolls back, and a cancelled ctx would fail the removal too.
			ctx := context.WithoutCancel(ctx)
			e := fs.RemoveErrDoesNotExist(uuiddir.RemoveDir(ctx, c.documentsDir, docDir))
			err = errors.Join(err, e)
			e = c.removeCompanyDocumentDirIfExists(ctx, companyID, docID)
			err = errors.Join(err, e)
		}
	}()
	// Turn a panic into the error the rollback above keys on: registered after
	// it so it runs first, and deferred directly because recover only recovers
	// when the deferred function calls it itself — from inside the rollback
	// closure it would return nil and the panic would escape with the
	// half-created document left on disk.
	defer errs.RecoverPanicAsError(&err)

	err = newVersionDir.MakeAllDirs()
	if err != nil {
		return wrapMakeAllDirsErr(companyID, docID, c.documentsDir, newVersionDir, err)
	}

	err = docDir.Join("company.id").WriteAll(ctx, companyID.StringBytes())
	if err != nil {
		return err
	}

	err = c.makeCompanyDocumentDir(companyID, docID)
	if err != nil {
		return wrapMakeAllDirsErr(companyID, docID, c.companiesDir.Join(companyID.String()), c.companyDocumentDir(companyID, docID), err)
	}

	for _, file := range files {
		err = fs.CopyFile(ctx, file, newVersionDir)
		if err != nil {
			return err
		}
	}

	// NewVersionInfo reads newVersionDir, this could be optimized
	// by copying and content hashing the files in one loop
	versionInfo, err := newVersionInfo(
		ctx,
		companyID,
		docID,
		newVersion,
		nil, // prevVersion
		userID,
		reason,
		newVersionDir,
		fs.InvalidFile, // prevVersionDir
	)
	if err != nil {
		return err
	}

	err = versionInfo.WriteJSON(docDir.Joinf("%s.json", newVersion))
	if err != nil {
		return err
	}

	return safelyCallOnNewVersionFunc(ctx, versionInfo, onNewVersion)
}

func (c *Conn) AddDocumentVersion(ctx context.Context, docID, userID uu.ID, reason string, createVersion docdb.CreateVersionFunc, onNewVersion docdb.OnNewVersionFunc) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docID, userID, reason, createVersion, onNewVersion)

	if err = ctx.Err(); err != nil {
		return err
	}
	if err = docID.Validate(); err != nil {
		return err
	}
	if err = userID.Validate(); err != nil {
		return err
	}
	if createVersion == nil {
		return errs.New("nil createVersion func passed to AddDocumentVersion")
	}
	if onNewVersion == nil {
		return errs.New("nil onNewVersion func passed to AddDocumentVersion")
	}

	docWriteMtx.Lock(docID)
	defer docWriteMtx.Unlock(docID)

	// Register the rollback after acquiring the lock so cleanup runs while the
	// lock is still held (defers are LIFO). Otherwise the unlock would fire
	// first and a concurrent writer could chain a new version off the
	// half-written one this call is about to remove.
	//
	// The rollback only ever removes what this call created, which is what
	// naming the paths after the create below rather than before it
	// establishes: they stay empty until the version directory has been made,
	// and an empty fs.File is skipped by the rollback. A pre-existing version
	// directory — the half-written one this method exists to leave alone — is
	// refused below while these are still empty, so refusing it cannot delete
	// it.
	var (
		createdVersionDir fs.File
		createdInfoFile   fs.File
	)
	defer func() {
		if err != nil {
			// See CreateDocument's rollback: removed unconditionally, dropping
			// only "it was not there", so a stat that failed cannot turn into
			// a half-written version left behind in silence.
			//
			// Skipped while empty rather than removed: go-fs v1 reports the
			// removal of an empty path as ErrEmptyPath, which is no longer an
			// ErrDoesNotExist, so every rollback before the create would
			// otherwise add an "empty file path" error to the one it rolls
			// back.
			ctx := context.WithoutCancel(ctx)
			if createdVersionDir != "" {
				err = errors.Join(err, fs.RemoveErrDoesNotExist(createdVersionDir.RemoveRecursive(ctx)))
			}
			if createdInfoFile != "" {
				err = errors.Join(err, fs.RemoveErrDoesNotExist(createdInfoFile.Remove()))
			}
		}
	}()
	// See CreateDocument: a panic must reach the rollback above as an error.
	defer errs.RecoverPanicAsError(&err)

	prevVersionInfo, prevVersionDir, err := c.latestDocumentVersionInfo(ctx, docID)
	if err != nil {
		return err
	}

	result, err := safelyCallCreateVersionFunc(
		ctx,
		docID,
		prevVersionInfo.Version,
		docdb.DirFileProvider(prevVersionDir),
		createVersion,
	)
	if err != nil {
		return err
	}
	if err = result.Validate(); err != nil {
		return err
	}
	if !result.Version.After(prevVersionInfo.Version) {
		return errs.Errorf("version %s returned from CreateVersionFunc is not after previous version %s", result.Version, prevVersionInfo.Version)
	}

	docDir := c.documentDir(docID)
	newVersionDir := docDir.Join(result.Version.String())
	newVersionInfoFile := docDir.Joinf("%s.json", result.Version)

	// dirState, not Exists: a path this could not stat is not a path known to
	// be free. Decided while the rollback above still holds nothing, like
	// CreateDocument decides its own before registering one: both refusals
	// below return an error, and handing the rollback a path this call did not
	// create would make it delete the very version directory the refusal is
	// protecting.
	newVersionDirExists, err := dirState(newVersionDir)
	if err != nil {
		return err
	}
	if newVersionDirExists {
		return errs.Errorf("new version %s directory already exists", result.Version)
	}
	err = newVersionDir.MakeDir()
	if err != nil {
		return err
	}
	// Created by this call and therefore this call's to remove again.
	createdVersionDir = newVersionDir

	// Copy previous version files that are not in writeFiles or deleteFiles
	for filename := range prevVersionInfo.Files {
		if fs.NameIndex(result.WriteFiles, filename) >= 0 || slices.Contains(result.RemoveFiles, filename) {
			continue // Don't copy writeFiles or deleteFiles
		}
		err = fs.CopyFile(ctx, prevVersionDir.Join(filename), newVersionDir)
		if err != nil {
			return err
		}
	}

	// Write new files of version
	for _, writeFile := range result.WriteFiles {
		err = fs.CopyFile(ctx, writeFile, newVersionDir)
		if err != nil {
			return err
		}
	}

	companyID := result.NewCompanyID.GetOr(prevVersionInfo.CompanyID)

	// NewVersionInfo reads newVersionDir and prevVersionDir, this could be optimized
	// by copying and content hashing the files in one loop
	versionInfo, err := newVersionInfo(
		ctx,
		companyID,
		docID,
		result.Version,
		&prevVersionInfo.Version,
		userID,
		reason,
		newVersionDir,
		prevVersionDir,
	)
	if err != nil {
		return err
	}

	if versionInfo.ChangesNothing(prevVersionInfo, companyID) {
		return docdb.ErrNoChanges
	}

	// Handed to the rollback before the write rather than after it, so a write
	// that failed part way through does not leave a truncated info file behind.
	createdInfoFile = newVersionInfoFile
	err = versionInfo.WriteJSON(newVersionInfoFile)
	if err != nil {
		return err
	}

	// Change company as last step after everything else succeeded
	if companyID != prevVersionInfo.CompanyID {
		err = c.setDocumentCompanyID(ctx, docID, companyID)
		if err != nil {
			return err
		}
	}

	err = safelyCallOnNewVersionFunc(ctx, versionInfo, onNewVersion)
	if err != nil {
		// Undo company change
		if companyID != prevVersionInfo.CompanyID {
			err = errors.Join(err, c.setDocumentCompanyID(ctx, docID, prevVersionInfo.CompanyID))
		}
		return err
	}

	return nil
}

func (c *Conn) AddMultiDocumentVersion(ctx context.Context, docIDs uu.IDSlice, userID uu.ID, reason string, createVersion docdb.CreateVersionFunc, onNewVersion docdb.OnNewVersionFunc) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docIDs, userID, reason, createVersion, onNewVersion)

	return docdb.AddMultiDocumentVersionImpl(ctx, c, docIDs, userID, reason, createVersion, onNewVersion)
}

func safelyCallCreateVersionFunc(ctx context.Context, docID uu.ID, prevVersion docdb.VersionTime, prevFiles docdb.FileProvider, createVersion docdb.CreateVersionFunc) (result *docdb.CreateVersionResult, err error) {
	defer errs.RecoverPanicAsError(&err)

	return createVersion(ctx, docID, prevVersion, prevFiles)
}

func safelyCallOnNewVersionFunc(ctx context.Context, versionInfo *docdb.VersionInfo, onNewVersion docdb.OnNewVersionFunc) (err error) {
	defer errs.RecoverPanicAsError(&err)

	return onNewVersion(ctx, versionInfo)
}

// newVersionInfo builds a VersionInfo by reading file hashes from versionDir
// and diffing against prevVersionDir (if not "").
func newVersionInfo(ctx context.Context, companyID, docID uu.ID, version docdb.VersionTime, prevVersion *docdb.VersionTime, commitUserID uu.ID, commitReason string, versionDir, prevVersionDir fs.File) (versionInfo *docdb.VersionInfo, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, companyID, docID, version, prevVersion, commitUserID, commitReason, versionDir, prevVersionDir)

	if (prevVersion == nil) != (prevVersionDir == "") {
		return nil, errs.New("prevVersion and prevVersionDir must either both be set or both be empty")
	}

	versionInfo = &docdb.VersionInfo{
		CompanyID:    companyID,
		DocID:        docID,
		Version:      version,
		PrevVersion:  prevVersion,
		CommitUserID: commitUserID,
		CommitReason: commitReason,
	}

	versionInfo.Files, err = versionDirFileInfos(ctx, versionDir)
	if err != nil {
		return nil, err
	}
	if len(versionInfo.Files) == 0 {
		// Every version must contain at least one file: a document cannot start
		// with, or be reduced to, an empty change-less version, and
		// HashedDocument.Validate rejects one — a document with such a version
		// can never be backed up, synced or restored again.
		//
		// Checked here rather than at each call site because this is where a
		// version's file set is established, and it is not the set the caller
		// passed: the directory is enumerated through docdb.DirFileProvider,
		// which does not report hidden entries or sub-directories as files of a
		// version. A caller that wrote only such entries ends up with an empty
		// set however many files it handed over, which is how CreateDocument
		// used to create a document tracking nothing and RestoreDocument used
		// to restore a version reading back empty.
		return nil, errs.Errorf("document %s version %s has no files: every version must contain at least one file", docID, version)
	}

	// A nil prevVersionFiles for the first version of a document
	// makes SetFileDeltas report all files as added.
	//
	// TODO: this re-reads and content-hashes every file of the previous version
	// although the callers already hold those hashes. AddDocumentVersion parsed
	// <prev>.json into prevVersionInfo.Files, and RestoreDocument has the
	// backup's FileHashes, both of which carry exactly the name/hash pairs
	// SetFileDeltas compares — so committing a one-line change to a 200 MB
	// version reads and hashes 400 MB instead of 200 MB. Passing the previous
	// file set in instead of the directory would remove the second read; it is
	// left as is here because it changes newVersionInfo's signature and its
	// prevVersion/prevVersionDir invariant, which is more than this release's
	// correctness fixes should touch.
	var prevVersionFiles map[string]docdb.FileInfo
	if prevVersionDir != "" {
		prevVersionFiles, err = versionDirFileInfos(ctx, prevVersionDir)
		if err != nil {
			return nil, err
		}
	}
	versionInfo.SetFileDeltas(prevVersionFiles)

	return versionInfo, nil
}

// versionDirFileInfos reads the FileInfos of the files in a version directory
// keyed by filename.
//
// It enumerates the directory with docdb.DirFileProvider so that a version's
// metadata describes exactly the files a reader of that version will get:
// entries the provider hides (hidden files, sub-directories) must not end up
// in Files, and must not be reported as removed when they are only present in
// the previous version's directory.
func versionDirFileInfos(ctx context.Context, versionDir fs.File) (map[string]docdb.FileInfo, error) {
	filenames, err := docdb.DirFileProvider(versionDir).ListFiles(ctx)
	if err != nil {
		return nil, err
	}
	fileInfos := make(map[string]docdb.FileInfo, len(filenames))
	for _, filename := range filenames {
		fileInfos[filename], err = docdb.ReadFileInfo(ctx, versionDir.Join(filename))
		if err != nil {
			return nil, err
		}
	}
	return fileInfos, nil
}

func (c *Conn) RestoreDocument(ctx context.Context, doc *docdb.HashedDocument, recreate bool) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, doc, recreate)

	if err = ctx.Err(); err != nil {
		return err
	}
	if err = doc.Validate(); err != nil {
		return err
	}

	docWriteMtx.Lock(doc.ID)
	defer docWriteMtx.Unlock(doc.ID)

	// Not Exists: it collapses every Stat error into false, so an unreadable or
	// corrupt document path read as absent and sent the restore down the
	// create-fresh branch, skipping the company-mismatch check and the
	// existing-version comparison that branch exists to run.
	docDir := c.documentDir(doc.ID)
	docExisted, err := dirState(docDir)
	if err != nil {
		return err
	}

	if recreate && docExisted {
		// NOTE: recreate deletes the existing document before the replacement
		// is written and is therefore not atomic — a later failure in this call
		// leaves the document absent (the rollback below only undoes what this
		// call created, not this up-front delete). See Conn.RestoreDocument.
		//
		// Surface a failure to read the current company instead of swallowing
		// it: without the company we cannot remove the old company-document
		// marker, so proceeding would leave a stale mapping behind.
		currCompanyID, e := c.documentCompanyID(ctx, doc.ID)
		if e != nil {
			return e
		}
		// Not cancelable between the marker and the document, for the reason
		// DeleteDocument gives.
		ctx := context.WithoutCancel(ctx)
		e = uuiddir.Remove(ctx, c.companiesDir.Join(currCompanyID.String()), doc.ID)
		if e != nil {
			return e
		}
		e = uuiddir.RemoveDir(ctx, c.documentsDir, docDir)
		if e != nil {
			return e
		}
		// The document was just removed, so everything below must treat it as
		// absent — what re-statting the directory here used to establish.
		docExisted = false
	}

	var (
		versionTimes       = doc.VersionTimes()
		existingVersionSet map[int64]bool
		// relinkSuccessors holds the stored version to relink for the versions
		// of the backup that take one over, by versionTimeKey.
		relinkSuccessors map[int64]docdb.VersionTime
		prevVersion      *docdb.VersionTime
		prevVersionDir   fs.File
	)

	if docExisted {
		currCompanyID, err := c.documentCompanyID(ctx, doc.ID)
		if err != nil {
			return err
		}
		// The stored links are read, since the order of the timestamps alone
		// cannot tell which version follows which.
		chain := newVersionChain()
		existingVersions, skipped, err := c.documentVersions(ctx, doc.ID, chain.add)
		if err != nil {
			return err
		}
		// A version directory the enumeration could not account for — a
		// half-written version, an unreadable info file — is not a version this
		// merge may treat as absent. It is missing from existingVersions, so a
		// version of the backup that names it takes the create branch below,
		// where MakeDir succeeds on the directory that is already there
		// (go-fs makes it idempotent), the backup's files are written in
		// alongside whatever it holds, and the info file this call then writes
		// records those strays as files of the version. The pre-existing
		// directory also ends up in createdVersionDirs, so a later failure
		// deletes it. It would also make CheckRestoreCompanyID decide from an
		// incomplete version list. None of that is recoverable, so the restore
		// refuses instead.
		if skipped > 0 {
			return errs.Errorf("document %s has %d version director(ies) that could not be accounted for, so it cannot be restored into", doc.ID, skipped)
		}
		// Compared against the company the backup names for the latest version
		// on disk, not against the backup's current company, so a backup whose
		// newer versions move the document to another company restores that
		// move instead of being refused as a mismatch.
		err = docdb.CheckRestoreCompanyID(doc, existingVersions, currCompanyID)
		if err != nil {
			return err
		}
		// Checked for all versions before the first one is written, so a merge
		// that is refused has not touched the document.
		existingVersionSet = versionTimeSet(existingVersions)
		relinkSuccessors, err = chain.insertMissing(doc.ID, versionTimes, existingVersionSet)
		if err != nil {
			return err
		}
		// prevVersion/prevVersionDir are intentionally left nil/empty here.
		// VersionTimes() is ascending and the loop below sets the predecessor
		// as it walks (both for skipped existing versions and newly written
		// ones), so the earliest missing version is correctly diffed against
		// its real predecessor (or none) rather than the latest on-disk version.
	} else {
		err = docDir.MakeAllDirs()
		if err != nil {
			return err
		}
		// WithoutCancel because this runs before the rollback below is
		// registered: a write cancelled here would leave an empty document
		// directory that every later restore refuses as a document without
		// versions.
		err = docDir.Join("company.id").WriteAll(context.WithoutCancel(ctx), doc.CompanyID.StringBytes())
		if err != nil {
			return err
		}
		err = c.makeCompanyDocumentDir(doc.CompanyID, doc.ID)
		if err != nil {
			return err
		}
	}

	var (
		createdVersionDirs []fs.File
		createdInfoFiles   []fs.File
		relinkedInfoFiles  []relinkedInfoFile
		// relinkedInfoFileSaved keeps the rollback from saving the same info
		// file twice, which would put back what this call wrote rather than
		// what the file held before it.
		relinkedInfoFileSaved = make(map[fs.File]bool)
	)
	defer func() {
		if err == nil {
			return
		}
		// See CreateDocument's rollback for WithoutCancel.
		ctx := context.WithoutCancel(ctx)
		for _, d := range createdVersionDirs {
			err = errors.Join(err, fs.RemoveErrDoesNotExist(d.RemoveRecursive(ctx)))
		}
		for _, f := range createdInfoFiles {
			err = errors.Join(err, fs.RemoveErrDoesNotExist(f.Remove()))
		}
		// A relinked successor is a version this call did not create and must
		// not remove, so its original bytes are written back instead.
		for _, r := range relinkedInfoFiles {
			err = errors.Join(err, r.file.WriteAll(ctx, r.data))
		}
		if !docExisted {
			err = errors.Join(err, c.removeCompanyDocumentDirIfExists(ctx, doc.CompanyID, doc.ID))
			err = errors.Join(err, fs.RemoveErrDoesNotExist(uuiddir.RemoveDir(ctx, c.documentsDir, docDir)))
		}
	}()

	// latestWritten is the newest version this call wrote, which the ascending
	// walk below leaves at the last one it wrote. It decides whether the
	// company marker has to be re-derived at the end.
	var latestWritten *docdb.VersionTime

	for _, v := range versionTimes {
		if existingVersionSet[versionTimeKey(v)] {
			prevVersion = &v
			prevVersionDir = docDir.Join(v.String())
			continue
		}

		versionDir := docDir.Join(v.String())
		err = versionDir.MakeDir()
		if err != nil {
			return err
		}
		createdVersionDirs = append(createdVersionDirs, versionDir)

		hv := doc.Versions[v]
		for filename, hash := range hv.FileHashes {
			if err = versionDir.Join(filename).WriteAll(ctx, doc.HashedFiles[hash]); err != nil {
				return err
			}
		}

		// Every version is written with the company of that version, so a
		// document moved between companies keeps its move history instead of
		// having every version filed under its current company.
		versionInfo, viErr := newVersionInfo(
			ctx,
			doc.VersionCompanyID(v),
			doc.ID,
			v,
			prevVersion,
			hv.CommitUserID,
			hv.CommitReason,
			versionDir,
			prevVersionDir,
		)
		if viErr != nil {
			return viErr
		}

		infoFile := docDir.Joinf("%s.json", v)
		if err = versionInfo.WriteJSON(infoFile); err != nil {
			return err
		}
		createdInfoFiles = append(createdInfoFiles, infoFile)

		if successor, ok := relinkSuccessors[versionTimeKey(v)]; ok {
			var relinked *relinkedInfoFile
			relinked, err = relinkSuccessorInfoFile(ctx, docDir, doc.ID, successor, prevVersion, v)
			if err != nil {
				return err
			}
			// Only the content from before this call can undo it: a
			// successor that a run of restored versions is filled in front
			// of is rewritten once per version, and every rewrite but the
			// first saves what an earlier one of them wrote.
			if relinked != nil && !relinkedInfoFileSaved[relinked.file] {
				relinkedInfoFileSaved[relinked.file] = true
				relinkedInfoFiles = append(relinkedInfoFiles, *relinked)
			}
		}

		prevVersion = &v
		prevVersionDir = versionDir
		latestWritten = &v
	}

	// The document belongs to the company of its latest version, which merging
	// a backup into an existing document can move: its newer versions can be
	// the ones that moved the document, leaving the company marker naming the
	// company from before the move. Only the merge path needs this — a document
	// created by this call had its marker written as doc.CompanyID above, which
	// doc.Validate() requires to be the company of the backup's latest version.
	//
	// Gated on this call having written the version that is now the document's
	// latest one. A merge that wrote nothing, or only versions below the latest
	// one on disk, changed nothing about who owns the document, and re-deriving
	// the company from the latest version would then overwrite a marker that
	// SetDocumentCompanyID moved without committing a version: that marker
	// names a company no version names, on purpose, and ReadHashedDocument
	// documents it as the answer that wins. Reverting it on every merge made
	// every incremental sync into this store undo every such move.
	//
	// Done as the last step, after which nothing can fail, because the deferred
	// rollback above only removes the versions and files this call created, not
	// a company re-assignment.
	if docExisted && latestWritten != nil {
		latestVersionInfo, _, err := c.latestDocumentVersionInfo(ctx, doc.ID)
		if err != nil {
			return err
		}
		if latestVersionInfo.Version.Equal(*latestWritten) {
			return c.setDocumentCompanyID(ctx, doc.ID, latestVersionInfo.CompanyID)
		}
	}
	return nil
}

// versionChain holds the predecessor that every version of a document names,
// keyed by versionTimeKey. RestoreDocument uses it to refuse a version that
// would break the chain before writing anything, which storeconn leaves to the
// unique indexes of its database.
type versionChain struct {
	predecessors map[int64]int64
	successors   map[int64]int // number of versions naming the key as predecessor
	hasFirst     bool          // whether a version has no predecessor
}

func newVersionChain() *versionChain {
	return &versionChain{
		predecessors: make(map[int64]int64),
		successors:   make(map[int64]int),
	}
}

// add records a version with the predecessor it names, nil for a first version.
func (c *versionChain) add(version docdb.VersionTime, prev *docdb.VersionTime) {
	if prev == nil {
		c.hasFirst = true
		return
	}
	c.predecessors[versionTimeKey(version)] = versionTimeKey(*prev)
	c.successors[versionTimeKey(*prev)]++
}

// insertMissing inserts every version of a backup that is not stored after the
// version before it in the backup. versions are all versions of the backup in
// ascending order. It returns the stored version that has to be relinked to an
// inserted one, by the versionTimeKey of the inserted version, or the error of
// insert for the first version that would break the chain.
//
// A version written back into the middle of an existing chain has to
// take back the successor that DeleteDocumentVersion relinked to this
// version's own predecessor when it was removed. Only a version of the
// backup is ever taken over, and only while it still chains off that
// same predecessor, which is the rule storeconn restores by (see
// storeconn.CreateDocumentVersionInput.RelinkSuccessor): no property of
// a stored version identifies it as this one's successor, and a version
// the destination has but the backup does not is kept as-is rather than
// adopted.
//
// The successor to take back is the backup's next version that the
// destination actually holds, not simply the next one in the backup.
// Two adjacent missing versions otherwise name one that is not there
// yet: nothing is relinked, and the version that does chain off the
// predecessor stays on it — restoring v1 and v2 into a destination
// holding v0 and v3 of v0→v1→v2→v3 named the absent v2 while filling
// v1 in, left v3 on v0 and forked the chain. Scanning forward relinks
// v3 onto v1 and then onto v2 as each of them is filled in, the same
// way storeconn's merge-restore does.
func (c *versionChain) insertMissing(docID uu.ID, versions []docdb.VersionTime, stored map[int64]bool) (relinkSuccessors map[int64]docdb.VersionTime, err error) {
	relinkSuccessors = make(map[int64]docdb.VersionTime)
	for i, version := range versions {
		if stored[versionTimeKey(version)] {
			continue
		}
		var prev, successor *docdb.VersionTime
		if i > 0 {
			prev = &versions[i-1]
		}
		for j := i + 1; j < len(versions); j++ {
			if stored[versionTimeKey(versions[j])] {
				successor = &versions[j]
				break
			}
		}
		relink, err := c.insert(docID, version, prev, successor)
		if err != nil {
			return nil, err
		}
		if relink {
			relinkSuccessors[versionTimeKey(version)] = *successor
		}
	}
	return relinkSuccessors, nil
}

// insert adds version after prev and reports whether successor has to be
// relinked from prev to version, which is the case if it names prev. successor
// is the only version that may move, nil if there is none.
//
// It returns the errors storeconn returns, and changes nothing, if this would
// add
//   - a second version without a predecessor: ErrDocumentAlreadyExists.
//   - another version naming prev, or by the relink another one naming version:
//     ErrDocumentChanged. A version can be named before it is inserted, because
//     the successor of a deleted first version keeps naming it. That alone is
//     no conflict: inserting the deleted version again completes the chain.
//
// A fork that is already stored, which earlier releases could leave behind, is
// not refused as long as the insert does not add to it.
func (c *versionChain) insert(docID uu.ID, version docdb.VersionTime, prev, successor *docdb.VersionTime) (relinkSuccessor bool, err error) {
	if prev == nil {
		if c.hasFirst {
			return false, docdb.NewErrDocumentAlreadyExists(docID)
		}
		c.add(version, nil)
		return false, nil
	}

	versionKey, prevKey := versionTimeKey(version), versionTimeKey(*prev)
	if successor != nil {
		successorPrevKey, hasPrev := c.predecessors[versionTimeKey(*successor)]
		relinkSuccessor = hasPrev && successorPrevKey == prevKey
	}
	if relinkSuccessor {
		// version takes the place of successor after prev, so only version
		// gets one more successor.
		if c.successors[versionKey] > 0 {
			return false, docdb.NewErrDocumentChanged(docID, *prev)
		}
		c.successors[prevKey]--
		c.add(*successor, &version)
	} else if c.successors[prevKey] > 0 {
		return false, docdb.NewErrDocumentChanged(docID, *prev)
	}
	c.add(version, prev)
	return relinkSuccessor, nil
}

// relinkedInfoFile is the original content of a version info file that
// RestoreDocument rewrote to relink a chain, kept so the rollback can put the
// file back as it was.
type relinkedInfoFile struct {
	file fs.File
	data []byte
}

// relinkSuccessorInfoFile makes successor name newVersion as its predecessor,
// but only while it still names prevVersion. It returns the file's original
// content so the caller can undo the rewrite, or nil when nothing was
// rewritten.
//
// Both callers hand a successor from one predecessor to another: RestoreDocument
// gives it to the version it fills in front of it, and DeleteDocumentVersion
// gives it to the deleted version's own predecessor. A successor that names
// something else is not the row either of them may move: it never chained off
// prevVersion or was already relinked, and taking it over would leave it naming
// a predecessor whose file set it never derived from. A nil prevVersion relinks
// nothing — for a restore that is the earliest version of the backup, which had
// no predecessor to be filled in after.
//
// Only PrevVersion is rewritten. The successor's added/modified/removed lists
// still describe its diff against the version it used to chain off, which is
// what storeconn's relink leaves behind as well — the two stores stay
// equivalent, rather than one of them silently deriving different change lists
// for the same restore.
func relinkSuccessorInfoFile(ctx context.Context, docDir fs.File, docID uu.ID, successor docdb.VersionTime, prevVersion *docdb.VersionTime, newVersion docdb.VersionTime) (relinked *relinkedInfoFile, err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docDir, docID, successor, prevVersion, newVersion)

	if prevVersion == nil {
		return nil, nil
	}
	// The original content is kept for the rollback, so the VersionInfo is
	// decoded from those same bytes rather than reading the file a second time.
	// Read straight through rather than checking existence first: the check
	// turned an info file it could not stat into "no successor to relink", so
	// the successor was left naming a version the document no longer has.
	infoFile := docDir.Joinf("%s.json", successor)
	original, err := infoFile.ReadAll(ctx)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// A successor whose info file is gone names no predecessor to relink.
		return nil, nil
	case err != nil:
		return nil, err
	}
	versionInfo, legacyFormat, err := unmarshalVersionInfoJSON(original)
	if err != nil {
		return nil, err
	}
	if legacyFormat {
		log.Info("Loading old VersionInfo format").Str("file", string(infoFile)).Log()
	}
	if versionInfo.PrevVersion == nil || !versionInfo.PrevVersion.Equal(*prevVersion) {
		return nil, nil
	}
	versionInfo.PrevVersion = &newVersion
	if err = versionInfo.WriteJSON(infoFile); err != nil {
		return nil, err
	}
	return &relinkedInfoFile{file: infoFile, data: original}, nil
}

// relinkSuccessorsOfDeletedVersion chains every remaining version that names
// deletedVersion as its predecessor onto prevVersion, which is the predecessor
// deletedVersion itself named.
//
// Successors are found by the predecessor they name rather than by their place
// in the version order, which is how pgstore finds them too (`where
// prev_version = <deleted version>`): a version naming anything else is not a
// successor of the deleted one and keeps the predecessor its file set was
// derived from. Every match is relinked rather than only the first one found,
// because localfsdb has no index that refuses two versions naming the same
// predecessor, so a document can hold more than one of them.
func relinkSuccessorsOfDeletedVersion(ctx context.Context, docDir fs.File, docID uu.ID, deletedVersion, prevVersion docdb.VersionTime) (err error) {
	defer errs.WrapWithFuncParams(&err, ctx, docDir, docID, deletedVersion, prevVersion)

	var versions []docdb.VersionTime
	// A version whose info file could not be read names no successor to relink
	// and is skipped here as it is everywhere else, so the count is discarded.
	_, err = enumVersionDirs(ctx, docDir, docID, func(version docdb.VersionTime, _ fs.File, _ *docdb.VersionTime) {
		versions = append(versions, version)
	})
	if err != nil {
		return err
	}
	for _, version := range versions {
		// The original content is only needed by a caller that can roll its
		// rewrite back, which a delete cannot: the version it would relink the
		// successor to is already gone.
		_, err = relinkSuccessorInfoFile(ctx, docDir, docID, version, &deletedVersion, prevVersion)
		if err != nil {
			return err
		}
	}
	return nil
}

// versionTimeSet returns versions as a set for membership tests, so the restore
// walk below does not scan the whole slice once per version.
// versionTimeKey returns the map key a version is looked up by in the sets
// below: its Unix millisecond count as a decimal string.
//
// A docdb.VersionTime must not be used as a map key directly. Map lookup
// compares the embedded time.Time bitwise, while VersionTime.Equal truncates
// both sides to milliseconds first — "just to make sure it's comparable", as it
// puts it — and the versions compared here arrive from two sources that do not
// agree on precision: VersionTimeFrom, which VersionTime.Scan and localfsdb's
// directory listing go through, truncates, while VersionTimeFromString, which
// every version deserialized from a backup goes through, does not. Two
// VersionTimes naming the same version then miss each other as map keys even
// though Equal reports them equal, and the restore takes the create path for a
// version that already exists instead of skipping it.
//
// The key is the millisecond count itself rather than a formatted timestamp.
// It is exactly the equivalence class Equal defines: Time.UnixMilli divides a
// nanosecond count that Go normalizes to be non-negative, so it floors the way
// Truncate(time.Millisecond) does, for instants before 1970 as well as after.
// It also names an absolute instant, so it does not depend on the time's
// location the way VersionTime.String() does — two VersionTimes for the same
// instant in different locations are Equal and must not miss each other here.
// And an int64 key costs no allocation per lookup and hashes cheaper than a
// string. These keys are only ever compared, never read.
func versionTimeKey(v docdb.VersionTime) int64 {
	return v.Time.UnixMilli()
}

func versionTimeSet(versions []docdb.VersionTime) map[int64]bool {
	set := make(map[int64]bool, len(versions))
	for _, v := range versions {
		set[versionTimeKey(v)] = true
	}
	return set
}

// readVersionInfoJSON decodes the info file without rewriting legacy data.
// Enumeration needs the predecessor but must leave the file untouched.
func readVersionInfoJSON(ctx context.Context, file fs.File) (versionInfo *docdb.VersionInfo, legacyFormat bool, err error) {
	data, err := file.ReadAll(ctx)
	if err != nil {
		return nil, false, err
	}
	return unmarshalVersionInfoJSON(data)
}

// readAndFixVersionInfoJSON reads a VersionInfo from a JSON file.
// It handles a legacy format where ModifiedFiles was misspelled as "ModidfiedFiles".
// If writeFixedVersion is true and the legacy field is found, the file is rewritten
// with the corrected field name.
func readAndFixVersionInfoJSON(ctx context.Context, file fs.File, writeFixedVersion bool) (versionInfo *docdb.VersionInfo, err error) {
	versionInfo, legacyFormat, err := readVersionInfoJSON(ctx, file)
	if err != nil {
		return nil, err
	}
	if legacyFormat {
		if writeFixedVersion {
			log.Info("Fixing old VersionInfo format").Str("file", string(file)).Log()
			err = versionInfo.WriteJSON(file)
			if err != nil {
				return nil, err
			}
		} else {
			log.Info("Loading old VersionInfo format").Str("file", string(file)).Log()
		}
	}
	return versionInfo, nil
}

// unmarshalVersionInfoJSON decodes a VersionInfo from the JSON content of a
// version info file, reporting whether it was in the legacy format where
// ModifiedFiles was misspelled as "ModidfiedFiles". Decoding is separate from
// reading so a caller that already holds the bytes does not read the file twice.
func unmarshalVersionInfoJSON(data []byte) (versionInfo *docdb.VersionInfo, legacyFormat bool, err error) {
	var i struct {
		docdb.VersionInfo
		ModidfiedFiles []string // with typo
	}
	err = json.Unmarshal(data, &i)
	if err != nil {
		return nil, false, fmt.Errorf("%w because: %w", fs.ErrUnmarshalJSON, err)
	}
	if len(i.ModidfiedFiles) > 0 && len(i.ModifiedFiles) == 0 {
		i.ModifiedFiles = i.ModidfiedFiles
		return &i.VersionInfo, true, nil
	}
	return &i.VersionInfo, false, nil
}
