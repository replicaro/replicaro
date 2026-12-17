package database

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// Only this cache schema version is read. It stores shared blocks and ordered
// block lists, each file's and folder's native modified time, and for File
// History versions each file's Kopia object ID plus each Restic snapshot's diff
// marks. A Restic entry's size and every backup's size are stored as the text
// engines.FormatBytes writes, in decimal units ("2.2 MB"); version 6 caches
// hold the binary units of earlier builds ("2.1 MiB"). The two must never be
// mixed in one cache: a Restic entry's size text is part of the key of the
// cached file-version rows, and a backup's size text is compared on its
// snapshot header when the cache is reconciled, so old text next to new text
// would make every header look changed.
//
// Version 8 stores on each entry set the bucket count its block list was
// grouped by. Version 7 had a single count for the whole cache; a version 7
// cache whose catalog, vault and binding match exactly is migrated in place
// when it is opened (see migrateMetadataCacheFromVersion7). Versions 1 to 6
// are never migrated: they lack facts that only the vault can give or hold
// text in another format, so such a cache is thrown away and indexed again
// from the vault like a missing one, whatever vault it was bound to, since
// nothing in it is used (see openMetadataCache and
// DiscardOutdatedMetadataCache). A newer version is refused and left
// untouched.
const CurrentMetadataCacheSchemaVersion = 8

// metadataCacheSchemaVersion7 is the one older version that is migrated
// rather than discarded.
const metadataCacheSchemaVersion7 = 7

var (
	ErrMetadataCacheIncompatible = errors.New("vault metadata cache schema is incompatible")
	// errMetadataCacheOutdated marks a cache written in an older schema version.
	// It wraps ErrMetadataCacheIncompatible so every caller that only checks for
	// an unusable cache keeps working.
	errMetadataCacheOutdated = fmt.Errorf("%w: written by an older version", ErrMetadataCacheIncompatible)
	// errMetadataCacheNewer and errMetadataCacheUpgradeFailed wrap
	// ErrMetadataCacheIncompatible too. They only let the File History notice
	// name the reason (see MetadataCacheProblemOf).
	errMetadataCacheNewer         = fmt.Errorf("%w: written by a newer version", ErrMetadataCacheIncompatible)
	errMetadataCacheUpgradeFailed = fmt.Errorf("%w: could not be updated", ErrMetadataCacheIncompatible)
	// errMetadataCacheNotRegular is a folder (or another non-file) where the
	// cache or one of its -wal/-shm files should be. Deleting the cache can't
	// fix that, so it is never offered for it.
	errMetadataCacheNotRegular = errors.New("metadata cache path must be a regular file")
	ErrMetadataCacheBinding    = errors.New("vault metadata cache binding does not match the authoritative database")
)

// maxNewerMetadataCacheSchemaVersion bounds what counts as a cache from a
// newer Replicaro. Versions go up one at a time, so a number far beyond any
// release means the header bytes are damaged rather than newer.
const maxNewerMetadataCacheSchemaVersion = CurrentMetadataCacheSchemaVersion + 1000

type MetadataReadAuthority struct {
	RepositoryID       string
	CanonicalIdentity  string
	Binding            string
	RequiredGeneration int64
}

type MetadataCacheCleanupError struct{ Err error }

func (e *MetadataCacheCleanupError) Error() string {
	return "vault metadata cache requires cleanup: " + e.Err.Error()
}
func (e *MetadataCacheCleanupError) Unwrap() error { return e.Err }

type metadataCacheHandle struct {
	path    string
	binding string
	writer  *sql.DB
	readers *sql.DB
}

type metadataCacheOpening struct {
	done chan struct{}
}

var metadataCaches = struct {
	sync.Mutex
	handles map[string]*metadataCacheHandle
	opening map[string]*metadataCacheOpening
	closing map[string]bool
	// draining holds the handles a reset closed while queries were still
	// running on them, until a reset has seen those queries end.
	draining   map[string][]*metadataCacheHandle
	retired    map[metadataCacheRetirement]struct{}
	readers    chan struct{}
	closingAll bool
	closeDone  chan struct{}
}{
	handles:  map[string]*metadataCacheHandle{},
	opening:  map[string]*metadataCacheOpening{},
	closing:  map[string]bool{},
	draining: map[string][]*metadataCacheHandle{},
	retired:  map[metadataCacheRetirement]struct{}{},
	readers:  make(chan struct{}, maxReadConnections),
}

type metadataCacheRetirement struct {
	path    string
	binding string
}

var removeMetadataCacheFile = os.Remove
var metadataValidationBeforeFinalSourceCheck = func(string) {}

func LoadMetadataReadAuthority(ctx context.Context, db *sql.DB, repositoryID string) (MetadataReadAuthority, error) {
	var authority MetadataReadAuthority
	err := db.QueryRowContext(ctx, `SELECT id,canonical_identity,metadata_cache_binding,required_generation
		FROM repositories WHERE id=?`, repositoryID).Scan(
		&authority.RepositoryID, &authority.CanonicalIdentity, &authority.Binding, &authority.RequiredGeneration,
	)
	if err != nil {
		// Marked so that a cache function reading the main database partway
		// through never reports this as a problem of the cache.
		return authority, &metadataMainDatabaseError{err: err}
	}
	if err := validateMetadataAuthority(authority); err != nil {
		return MetadataReadAuthority{}, err
	}
	return authority, nil
}

func validateMetadataAuthority(authority MetadataReadAuthority) error {
	if !strictCanonicalUUID(authority.RepositoryID) || !strictCanonicalUUID(authority.Binding) || authority.RequiredGeneration < 0 {
		return fmt.Errorf("authoritative vault metadata binding is invalid")
	}
	return nil
}

func strictCanonicalUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil && parsed.String() == value
}

func metadataRootForDatabase(db *sql.DB) (string, error) {
	value, ok := openedDatabasePaths.Load(db)
	if !ok {
		return "", fmt.Errorf("database path is unavailable for metadata cache routing")
	}
	path, ok := value.(string)
	if !ok || path == "" {
		return "", fmt.Errorf("database path is unavailable for metadata cache routing")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(absolute), "metadata"), nil
}

func MetadataCachePath(db *sql.DB, repositoryID string) (string, error) {
	if !strictCanonicalUUID(repositoryID) {
		return "", fmt.Errorf("vault UUID must be canonical")
	}
	root, err := metadataRootForDatabase(db)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, repositoryID+".db"), nil
}

func metadataCacheForAuthority(db *sql.DB, authority MetadataReadAuthority) (*metadataCacheHandle, error) {
	if err := validateMetadataAuthority(authority); err != nil {
		return nil, err
	}
	path, err := MetadataCachePath(db, authority.RepositoryID)
	if err != nil {
		return nil, err
	}
	for {
		metadataCaches.Lock()
		if _, retired := metadataCaches.retired[metadataCacheRetirement{path: path, binding: authority.Binding}]; retired {
			metadataCaches.Unlock()
			return nil, ErrMetadataCacheBinding
		}
		if metadataCaches.closingAll || metadataCaches.closing[path] {
			metadataCaches.Unlock()
			return nil, ErrMetadataIndexingUnavailable
		}
		if handle := metadataCaches.handles[path]; handle != nil {
			metadataCaches.Unlock()
			if handle.binding != authority.Binding {
				return nil, noteMetadataCacheFailure(path, ErrMetadataCacheBinding, false)
			}
			return handle, nil
		}
		if opening := metadataCaches.opening[path]; opening != nil {
			done := opening.done
			metadataCaches.Unlock()
			<-done
			continue
		}
		// Cold WAL admission can copy a large cache. Reserve only this vault's
		// opening while disk I/O runs outside the registry lock, so unrelated
		// vaults remain usable. Close/removal must drain this reservation before
		// retiring its handle; unlocking without it would race publication.
		opening := &metadataCacheOpening{done: make(chan struct{})}
		metadataCaches.opening[path] = opening
		metadataCaches.Unlock()

		handle, err := openMetadataCache(path, authority.RepositoryID, authority.Binding)
		if err == nil {
			if cleanupErr := removeAbandonedMetadataReplacements(path); cleanupErr != nil {
				err = errors.Join(&MetadataCacheCleanupError{Err: cleanupErr}, closeMetadataCacheHandle(handle))
				handle = nil
			}
		}
		metadataCaches.Lock()
		delete(metadataCaches.opening, path)
		if err == nil {
			metadataCaches.handles[path] = handle
		}
		close(opening.done)
		metadataCaches.Unlock()
		if err != nil {
			return nil, noteMetadataCacheFailure(path, err, false)
		}
		clearMetadataCacheNote(path, false)
		return handle, nil
	}
}

func metadataCacheWriter(ctx context.Context, mainDB *sql.DB, repositoryID string) (*metadataCacheHandle, MetadataReadAuthority, error) {
	authority, err := LoadMetadataReadAuthority(ctx, mainDB, repositoryID)
	if err != nil {
		return nil, authority, err
	}
	handle, err := metadataCacheForAuthority(mainDB, authority)
	return handle, authority, err
}

func metadataCacheReader(ctx context.Context, mainDB *sql.DB, repositoryID string) (*metadataCacheHandle, MetadataReadAuthority, func(), error) {
	authority, err := LoadMetadataReadAuthority(ctx, mainDB, repositoryID)
	if err != nil {
		return nil, authority, nil, err
	}
	return metadataCacheReaderForAuthority(ctx, mainDB, authority)
}

func metadataCacheReaderForAuthority(ctx context.Context, mainDB *sql.DB, authority MetadataReadAuthority) (*metadataCacheHandle, MetadataReadAuthority, func(), error) {
	handle, err := metadataCacheForAuthority(mainDB, authority)
	if err != nil {
		return nil, authority, nil, err
	}
	select {
	case metadataCaches.readers <- struct{}{}:
	case <-ctx.Done():
		return nil, authority, nil, ctx.Err()
	}
	metadataCaches.Lock()
	if metadataCaches.closing[handle.path] || metadataCaches.handles[handle.path] != handle {
		metadataCaches.Unlock()
		<-metadataCaches.readers
		return nil, authority, nil, ErrMetadataIndexingUnavailable
	}
	metadataCaches.Unlock()
	return handle, authority, func() { <-metadataCaches.readers }, nil
}

func openMetadataCache(path, repositoryID, binding string) (*metadataCacheHandle, error) {
	initialize, migrate, err := preflightMetadataCache(path, repositoryID, binding)
	if errors.Is(err, errMetadataCacheOutdated) {
		// A cache from an older version lacks facts only the vault can give
		// (see CurrentMetadataCacheSchemaVersion), so it is treated as missing:
		// its files are removed and an empty current cache takes their place.
		// The next refresh then indexes the vault again. The version is checked
		// before the binding, so an older cache goes whatever vault it was
		// bound to: nothing in it is used. Only an older version gets this; a
		// newer or corrupt cache, or a current-version cache bound to another
		// vault, is still refused and left alone, because this version can't
		// tell what it holds or whose it is.
		if err := discardOutdatedMetadataCache(path); err != nil {
			return nil, err
		}
		initialize, migrate, err = preflightMetadataCache(path, repositoryID, binding)
	}
	if err != nil {
		return nil, err
	}
	writer, err := openSQLiteWriter(path)
	if err != nil {
		return nil, err
	}
	closeOnError := func(err error) (*metadataCacheHandle, error) {
		_ = closeMetadataCacheDatabase(writer)
		return nil, err
	}
	if initialize {
		if err := initializeMetadataCache(writer, repositoryID, binding); err != nil {
			return closeOnError(err)
		}
	}
	if migrate {
		if err := migrateMetadataCacheFromVersion7(writer, repositoryID, binding); err != nil {
			return closeOnError(err)
		}
		log.Printf("Updated the File History cache %s to version %d", filepath.Base(path), CurrentMetadataCacheSchemaVersion)
	}
	if err := validateOpenedMetadataCache(writer, repositoryID, binding); err != nil {
		return closeOnError(err)
	}
	readers, err := OpenReadPool(path)
	if err != nil {
		return closeOnError(err)
	}
	return &metadataCacheHandle{path: path, binding: binding, writer: writer, readers: readers}, nil
}

// discardOutdatedMetadataCache removes an older-version cache and its SQLite
// sidecars with removeMetadataCacheFiles, the routine the user's "Delete
// cache and reindex" uses too. It runs while this vault's cache opening is
// reserved, so nothing in this process has the file open. If removal stops
// part way (a crash, or Windows refusing a file that another program holds),
// what is left is still the old cache or no cache, and the next open finds it
// outdated or missing and simply tries again.
func discardOutdatedMetadataCache(path string) error {
	if err := removeMetadataCacheFiles(path); err != nil {
		return fmt.Errorf("remove metadata cache of an older version: %w", err)
	}
	log.Printf("Removed the File History cache %s written by an older Replicaro version; the vault will be indexed again", filepath.Base(path))
	return nil
}

// DiscardOutdatedMetadataCache removes the vault's cache when its main file
// says it was written in a cache schema that is never migrated (1 to 6), and
// reports whether it did. Startup calls it once per vault, before anything
// opens a cache, and queues a refresh for each vault whose cache it removed.
//
// It reads only the main file's SQLite header (the format magic and
// user_version), without opening the database or copying anything, so a
// leftover WAL costs nothing here, whatever its size. Nothing in such a cache
// is used, so it is removed whichever vault it was bound to; the binding is not
// checked. Anything else is left alone and not queued: a missing or empty file,
// version 0, version 7 (migrated in place by the first open), a current or
// newer version, or a file that isn't SQLite. The normal open path
// (openMetadataCache) decides about those, so a newer, corrupt, or wrongly
// bound cache is refused there and left untouched. Because the old cache is
// gone after the first start whether or not its vault could be reached, the
// indexing is queued once after an upgrade and never again.
func DiscardOutdatedMetadataCache(db *sql.DB, repositoryID string) (bool, error) {
	path, err := MetadataCachePath(db, repositoryID)
	if err != nil {
		return false, err
	}
	version, ok, err := metadataCacheFileVersion(path)
	if err != nil || !ok || version < 1 || version >= metadataCacheSchemaVersion7 {
		return false, err
	}
	return true, discardOutdatedMetadataCache(path)
}

// metadataCacheFileVersion reads user_version from a SQLite main file's
// header: 4 bytes, big-endian, at offset 60, after the 16-byte format magic.
// ok is false for a missing, short, non-regular or non-SQLite file.
func metadataCacheFileVersion(path string) (version uint32, ok bool, err error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, false, err
	}
	if !info.Mode().IsRegular() {
		return 0, false, nil
	}
	var header [64]byte
	if _, err := io.ReadFull(file, header[:]); errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return 0, false, nil
	}
	return binary.BigEndian.Uint32(header[60:64]), true, nil
}

func closeMetadataCacheDatabase(db *sql.DB) error {
	if db == nil {
		return nil
	}
	openedDatabasePaths.Delete(db)
	return db.Close()
}

func closeMetadataCacheHandle(handle *metadataCacheHandle) error {
	if handle == nil {
		return nil
	}
	return errors.Join(closeMetadataCacheDatabase(handle.readers), closeMetadataCacheDatabase(handle.writer))
}

// preflightMetadataCache admits an existing cache without changing it.
// initialize is true when there is no cache yet; migrate is true for a
// version 7 cache that matched the version 7 catalog, the vault and the
// binding, which the caller migrates once it holds the writer.
func preflightMetadataCache(path, repositoryID, binding string) (initialize, migrate bool, err error) {
	// Like the main database, the cache lives wherever the app-data root
	// resolves to and links are followed. There's deliberately no ancestor
	// walk or link refusal on the cache or its -wal/-shm files: those would
	// only resist tampering by anyone with access to the computer (other
	// local users or software running on it), which Replicaro doesn't try to
	// defend against, and they break symlinked home or state folders. The
	// regular-file checks just turn a stray folder into a clear error.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !info.Mode().IsRegular() {
		return false, false, errMetadataCacheNotRegular
	}
	// If the cache file is a link, SQLite keeps -wal and -shm next to its
	// target; see sqliteSidecarBase.
	base, err := sqliteSidecarBase(path)
	if err != nil {
		return false, false, err
	}
	var walInfo, shmInfo os.FileInfo
	for _, sidecar := range []string{base + "-wal", base + "-shm"} {
		sidecarInfo, sidecarErr := os.Stat(sidecar)
		if errors.Is(sidecarErr, os.ErrNotExist) {
			continue
		}
		if sidecarErr != nil {
			return false, false, sidecarErr
		}
		if !sidecarInfo.Mode().IsRegular() {
			return false, false, fmt.Errorf("%w: %s", errMetadataCacheNotRegular, filepath.Base(sidecar))
		}
		if sidecar == base+"-wal" {
			walInfo = sidecarInfo
		} else {
			shmInfo = sidecarInfo
		}
	}
	if info.Size() == 0 {
		if walInfo != nil && walInfo.Size() > 0 {
			return false, false, fmt.Errorf("%w: empty database has a nonempty WAL", ErrMetadataCacheIncompatible)
		}
		return true, false, nil
	}
	// Even a compatible main file can have an incompatible schema or binding
	// committed only in WAL. Inspect every nonempty WAL, not just caches whose
	// immutable main-file version check would fail.
	if walInfo != nil && walInfo.Size() > 0 {
		migrate, err := validateMetadataCacheWALCopy(path, base, info, walInfo, shmInfo, repositoryID, binding)
		if onlyMetadataCacheEmpty(err) {
			return true, false, nil
		}
		return false, migrate, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false, false, err
	}
	readOnlyDSN := sqliteReadOnlyDSN(absolute, runtime.GOOS)
	separator := "?"
	if strings.Contains(readOnlyDSN, "?") {
		separator = "&"
	}
	readOnly, err := sql.Open("sqlite", readOnlyDSN+separator+"immutable=1")
	if err != nil {
		return false, false, err
	}
	readOnly.SetMaxOpenConns(1)
	defer readOnly.Close()
	migrate, err = validatePreflightMetadataCache(readOnly, repositoryID, binding)
	if err == errMetadataCacheEmpty {
		return true, false, nil
	}
	return false, migrate, err
}

// errMetadataCacheEmpty is a cache at version 0 with nothing in its catalog.
// Opening a new cache creates the file and switches it to WAL before the
// first transaction writes the schema, so a crash in between leaves exactly
// this. Preflight then admits it like a missing cache: the schema is written
// and the vault is indexed, as the main database treats a version 0 database
// with no tables as new.
var errMetadataCacheEmpty = errors.New("vault metadata cache has never been initialized")

// onlyMetadataCacheEmpty reports whether err says the cache is empty and
// nothing else. The WAL validation joins its cleanup and close errors onto
// its result, and a cleanup failure has to stay visible rather than be
// admitted as a missing cache.
func onlyMetadataCacheEmpty(err error) bool {
	if err == errMetadataCacheEmpty {
		return true
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return false
	}
	for _, part := range joined.Unwrap() {
		if !onlyMetadataCacheEmpty(part) {
			return false
		}
	}
	return len(joined.Unwrap()) > 0
}

// validatePreflightMetadataCache admits a current cache, or a version 7 cache
// that the caller then migrates (migrate is true). Each version is checked
// against its own exact catalog before the vault and binding are compared.
// It returns errMetadataCacheEmpty for a version 0 cache with an empty
// catalog. SQLite errors stay wrapped (%w) so their codes still tell a
// damaged file from a busy or unreadable one (see MetadataCacheProblemOf).
func validatePreflightMetadataCache(db *sql.DB, repositoryID, binding string) (migrate bool, err error) {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, err
	}
	schema := metadataCacheSchema
	switch {
	case version == CurrentMetadataCacheSchemaVersion:
	case version == metadataCacheSchemaVersion7:
		schema, migrate = metadataCacheSchemaV7, true
	case version > 0 && version < metadataCacheSchemaVersion7:
		return false, fmt.Errorf("%w (found version %d, expected %d)", errMetadataCacheOutdated, version, CurrentMetadataCacheSchemaVersion)
	case version > CurrentMetadataCacheSchemaVersion && version <= maxNewerMetadataCacheSchemaVersion:
		return false, fmt.Errorf("%w (found version %d, expected %d)", errMetadataCacheNewer, version, CurrentMetadataCacheSchemaVersion)
	case version == 0:
		var objects bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema)`).Scan(&objects); err != nil {
			return false, fmt.Errorf("%w: %w", ErrMetadataCacheIncompatible, err)
		}
		if !objects {
			return false, errMetadataCacheEmpty
		}
		return false, fmt.Errorf("%w (found version 0 with tables, expected %d)", ErrMetadataCacheIncompatible, CurrentMetadataCacheSchemaVersion)
	default:
		return false, fmt.Errorf("%w (found version %d, expected %d)", ErrMetadataCacheIncompatible, version, CurrentMetadataCacheSchemaVersion)
	}
	if err := validateMetadataCacheSchema(db, schema); err != nil {
		return false, fmt.Errorf("%w: %w", ErrMetadataCacheIncompatible, err)
	}
	var storedRepositoryID, storedBinding string
	if err := db.QueryRow(`SELECT id,metadata_cache_binding FROM repositories WHERE database_id=1`).Scan(&storedRepositoryID, &storedBinding); err != nil {
		return false, fmt.Errorf("%w: %w", ErrMetadataCacheIncompatible, err)
	}
	if storedRepositoryID != repositoryID || storedBinding != binding {
		return false, ErrMetadataCacheBinding
	}
	return migrate, nil
}

// An immutable SQLite read ignores WAL, while an ordinary read-only open can
// create or update SHM beside the original. Neither can admit a crashed cache
// while preserving the no-touch guarantee for rejected schema/binding state.
// Let SQLite interpret a private DB/WAL copy instead; omit SHM so SQLite rebuilds
// that disposable index. This copy is only for validation, never publication or
// recovery. Reusing exact-vault replacement names lets existing cleanup reclaim
// crash residue without adding a second recovery lifecycle. sidecarBase is
// what the -wal and -shm names hang off (see sqliteSidecarBase); the private
// copy itself always goes next to path. Both copied files are created 0600 and,
// on Windows, inherit the application folder's protected DACL, so they get no
// ACL write of their own.
func validateMetadataCacheWALCopy(path, sidecarBase string, databaseInfo, walInfo, shmInfo os.FileInfo, repositoryID, binding string) (migrate bool, resultErr error) {
	temporaryFile, err := os.CreateTemp(filepath.Dir(path), metadataReplacementPrefix(path)+"*.db")
	if err != nil {
		return false, err
	}
	temporary := temporaryFile.Name()
	defer func() {
		var cleanupErr error
		for _, candidate := range []string{temporary + "-shm", temporary + "-wal", temporary} {
			if err := removeMetadataCacheFile(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		if cleanupErr != nil {
			resultErr = errors.Join(resultErr, &MetadataCacheCleanupError{Err: cleanupErr})
		}
	}()
	databaseSource, openedDatabaseInfo, err := openMetadataValidationSource(path, databaseInfo)
	if err != nil {
		_ = temporaryFile.Close()
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, databaseSource.Close()) }()
	walSource, openedWALInfo, err := openMetadataValidationSource(sidecarBase+"-wal", walInfo)
	if err != nil {
		_ = temporaryFile.Close()
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, walSource.Close()) }()
	if err := copyMetadataValidationFile(databaseSource, openedDatabaseInfo, temporaryFile); err != nil {
		_ = temporaryFile.Close()
		return false, err
	}
	if err := temporaryFile.Close(); err != nil {
		return false, err
	}

	temporaryWAL := temporary + "-wal"
	walFile, err := os.OpenFile(temporaryWAL, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if err := copyMetadataValidationFile(walSource, openedWALInfo, walFile); err != nil {
		_ = walFile.Close()
		return false, err
	}
	if err := walFile.Close(); err != nil {
		return false, err
	}
	if err := metadataValidationSourceUnchanged(databaseSource, openedDatabaseInfo); err != nil {
		return false, err
	}
	if err := metadataValidationSourceUnchanged(walSource, openedWALInfo); err != nil {
		return false, err
	}

	absolute, err := filepath.Abs(temporary)
	if err != nil {
		return false, err
	}
	readOnly, err := sql.Open("sqlite", sqliteReadOnlyDSN(absolute, runtime.GOOS))
	if err != nil {
		return false, err
	}
	readOnly.SetMaxOpenConns(1)
	migrate, err = validatePreflightMetadataCache(readOnly, repositoryID, binding)
	empty := err == errMetadataCacheEmpty
	if err != nil && !empty {
		return false, errors.Join(err, readOnly.Close())
	}
	if err := readOnly.Close(); err != nil {
		return false, err
	}
	metadataValidationBeforeFinalSourceCheck(path)
	if err := metadataValidationPathUnchanged(path, openedDatabaseInfo); err != nil {
		return false, err
	}
	if err := metadataValidationPathUnchanged(sidecarBase+"-wal", openedWALInfo); err != nil {
		return false, err
	}
	if err := metadataValidationOptionalPathUnchanged(sidecarBase+"-shm", shmInfo); err != nil {
		return false, err
	}
	if empty {
		return false, errMetadataCacheEmpty
	}
	return migrate, nil
}

func metadataReplacementPrefix(path string) string {
	return "." + filepath.Base(path) + ".replacement-"
}

// removeAbandonedMetadataReplacements deletes WAL validation copies (and their
// -wal and -shm files) that a process exit left next to this vault's cache.
// Earlier versions built bucket regrouping replacements under the same names,
// so a crash during one of those is cleaned up here too. It is called with
// cache admission held, after the original has passed binding
// and schema validation and before a handle is published, so no copy of this
// vault is in use.
func removeAbandonedMetadataReplacements(path string) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	prefix := metadataReplacementPrefix(path)
	var result error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !entry.Type().IsRegular() {
			continue
		}
		suffix := strings.TrimPrefix(name, prefix)
		if strings.HasSuffix(suffix, "-wal") || strings.HasSuffix(suffix, "-shm") {
			suffix = suffix[:len(suffix)-4]
		}
		if !strings.HasSuffix(suffix, ".db") {
			continue
		}
		// os.CreateTemp uses decimal random suffixes. Restrict cleanup to that
		// exact shape, including orphaned WAL/SHM files left after a crash.
		number := strings.TrimSuffix(suffix, ".db")
		if number == "" || strings.Trim(number, "0123456789") != "" {
			continue
		}
		if err := removeMetadataCacheFile(filepath.Join(filepath.Dir(path), name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func openMetadataValidationSource(path string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	source, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := source.Stat()
	if err != nil {
		_ = source.Close()
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(expected, opened) || opened.Size() != expected.Size() {
		_ = source.Close()
		return nil, nil, fmt.Errorf("metadata cache changed before validation copy")
	}
	return source, opened, nil
}

func copyMetadataValidationFile(source *os.File, opened os.FileInfo, destination *os.File) error {
	written, err := io.Copy(destination, io.LimitReader(source, opened.Size()+1))
	if err != nil {
		return err
	}
	if written != opened.Size() {
		return fmt.Errorf("metadata cache changed during validation copy")
	}
	// This private copy is read immediately and discarded, never published or
	// reused after a crash. Ordinary writes make its bytes available to SQLite;
	// forcing them to stable storage adds I/O without protecting recovery state.
	// The caller still checks Close errors. Original DB/WAL durability is separate.
	return nil
}

func metadataValidationSourceUnchanged(source *os.File, opened os.FileInfo) error {
	after, err := source.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(opened, after) || after.Size() != opened.Size() || !after.ModTime().Equal(opened.ModTime()) {
		return fmt.Errorf("metadata cache changed during validation copy")
	}
	return nil
}

// The two checks below re-stat the cache files after the validation copy,
// following links like the rest of preflight. The database and WAL are
// compared against the stat of the file we opened and copied; -shm isn't
// copied, so it's compared against what preflight saw. A mismatch means the
// files changed while we copied them and the copy can't be trusted. These are
// consistency checks, not a defense against deliberate file swaps.
func metadataValidationPathUnchanged(path string, opened os.FileInfo) error {
	current, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("metadata cache changed after validation copy: %w", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(opened, current) ||
		current.Size() != opened.Size() || !current.ModTime().Equal(opened.ModTime()) {
		return fmt.Errorf("metadata cache changed after validation copy")
	}
	return nil
}

func metadataValidationOptionalPathUnchanged(path string, opened os.FileInfo) error {
	current, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if opened == nil {
			return nil
		}
		return fmt.Errorf("metadata cache changed after validation copy")
	}
	if err != nil {
		return err
	}
	if opened == nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) ||
		current.Size() != opened.Size() || !current.ModTime().Equal(opened.ModTime()) {
		return fmt.Errorf("metadata cache changed after validation copy")
	}
	return nil
}

func validateOpenedMetadataCache(db *sql.DB, repositoryID, binding string) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != CurrentMetadataCacheSchemaVersion {
		return ErrMetadataCacheIncompatible
	}
	if err := validateMetadataCacheSchema(db, metadataCacheSchema); err != nil {
		return fmt.Errorf("%w: %w", ErrMetadataCacheIncompatible, err)
	}
	var storedRepositoryID, storedBinding string
	if err := db.QueryRow(`SELECT id,metadata_cache_binding FROM repositories WHERE database_id=1`).Scan(&storedRepositoryID, &storedBinding); err != nil {
		return err
	}
	if storedRepositoryID != repositoryID || storedBinding != binding {
		return ErrMetadataCacheBinding
	}
	return nil
}

type metadataSchemaReader interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// validateMetadataCacheSchema requires the cache's catalog to be exactly the
// one schema creates, ignoring only whitespace.
func validateMetadataCacheSchema(db metadataSchemaReader, schema string) error {
	expected := make(map[string]string)
	for _, statement := range strings.Split(schema, ";") {
		normalized := strings.Join(strings.Fields(statement), " ")
		if normalized == "" {
			continue
		}
		fields := strings.Fields(normalized)
		if len(fields) < 3 || fields[0] != "CREATE" {
			return fmt.Errorf("cache schema definition contains an invalid statement")
		}
		expected[fields[2]] = normalized
	}

	rows, err := db.Query(`SELECT name,sql FROM sqlite_schema
		WHERE name NOT GLOB 'sqlite_*' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	actual := make(map[string]string)
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return err
		}
		actual[name] = strings.Join(strings.Fields(definition), " ")
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("cache schema catalog contains %d objects, expected %d", len(actual), len(expected))
	}
	for name, definition := range expected {
		if actual[name] != definition {
			return fmt.Errorf("cache schema object %q does not match", name)
		}
	}
	return nil
}

func initializeMetadataCache(db *sql.DB, repositoryID, binding string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(metadataCacheSchema); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO repositories(database_id,id,metadata_cache_binding) VALUES (1,?,?)`, repositoryID, binding); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO metadata_cache_state(repository_database_id) VALUES (1)`); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, CurrentMetadataCacheSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateMetadataCacheFromVersion7 adds the per-list bucket count to a version
// 7 cache that preflight has already admitted. Every list in a version 7 cache
// was grouped by the cache's single count, so each entry set that has a block
// list gets that count; a set without one (a file root indexed with no entry)
// keeps NULL, as it does in a new cache. The version, catalog, vault and
// binding are checked again inside the transaction, so the writer migrates
// exactly what was admitted. The schema change, the counts and user_version 8
// commit together, or the rollback leaves the version 7 file as it was and
// the next open tries again; the file is never deleted here.
func migrateMetadataCacheFromVersion7(db *sql.DB, repositoryID, binding string) (resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("%w: migrating version %d: %w", errMetadataCacheUpgradeFailed, metadataCacheSchemaVersion7, resultErr)
		}
	}()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != metadataCacheSchemaVersion7 {
		return fmt.Errorf("found version %d", version)
	}
	if err := validateMetadataCacheSchema(tx, metadataCacheSchemaV7); err != nil {
		return err
	}
	var storedRepositoryID, storedBinding string
	if err := tx.QueryRow(`SELECT id,metadata_cache_binding FROM repositories WHERE database_id=1`).Scan(&storedRepositoryID, &storedBinding); err != nil {
		return err
	}
	if storedRepositoryID != repositoryID || storedBinding != binding {
		return ErrMetadataCacheBinding
	}
	for _, statement := range []string{
		`ALTER TABLE metadata_cache_entry_sets ADD COLUMN ` + metadataEntrySetBucketCountColumn,
		`UPDATE metadata_cache_entry_sets SET bucket_count=(SELECT bucket_count FROM metadata_cache_state WHERE repository_database_id=1)
			WHERE block_list_id IS NOT NULL`,
		fmt.Sprintf(`PRAGMA user_version = %d`, CurrentMetadataCacheSchemaVersion),
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	if err := validateMetadataCacheSchema(tx, metadataCacheSchema); err != nil {
		return err
	}
	var unstamped int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM metadata_cache_entry_sets
		WHERE block_list_id IS NOT NULL AND bucket_count IS NULL)`).Scan(&unstamped); err != nil {
		return err
	}
	if unstamped != 0 {
		return fmt.Errorf("an entry set was left without a bucket count")
	}
	if metadataCacheMigrationBeforeCommit != nil {
		if err := metadataCacheMigrationBeforeCommit(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// metadataCacheMigrationBeforeCommit, when set by a test, runs after the
// migration has written everything and before it commits.
var metadataCacheMigrationBeforeCommit func() error

func CloseMetadataCaches(ctx context.Context) error {
	var shutdownDone chan struct{}
	for {
		metadataCaches.Lock()
		if !metadataCaches.closingAll {
			metadataCaches.closingAll = true
			metadataCaches.closeDone = make(chan struct{})
			shutdownDone = metadataCaches.closeDone
			metadataCaches.Unlock()
			break
		}
		pendingClose := metadataCaches.closeDone
		metadataCaches.Unlock()
		select {
		case <-pendingClose:
			continue
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		metadataCaches.Lock()
		opening := make([]<-chan struct{}, 0, len(metadataCaches.opening))
		for _, pending := range metadataCaches.opening {
			opening = append(opening, pending.done)
		}
		metadataCaches.Unlock()
		if len(opening) == 0 {
			break
		}
		for _, done := range opening {
			select {
			case <-done:
			case <-ctx.Done():
				metadataCaches.Lock()
				metadataCaches.closingAll = false
				metadataCaches.closeDone = nil
				close(shutdownDone)
				metadataCaches.Unlock()
				return ctx.Err()
			}
		}
	}
	metadataCaches.Lock()
	handles := make([]*metadataCacheHandle, 0, len(metadataCaches.handles))
	for path, handle := range metadataCaches.handles {
		metadataCaches.closing[path] = true
		handles = append(handles, handle)
		delete(metadataCaches.handles, path)
	}
	metadataCaches.Unlock()
	var result error
	for _, handle := range handles {
		result = errors.Join(result, closeMetadataCacheHandle(handle))
	}
	metadataCaches.Lock()
	for _, handle := range handles {
		delete(metadataCaches.closing, handle.path)
	}
	metadataCaches.closingAll = false
	metadataCaches.closeDone = nil
	close(shutdownDone)
	metadataCaches.Unlock()
	return result
}

type metadataCacheRemoval struct {
	path         string
	repositoryID string
	binding      string
}

func closeMetadataCacheForRemoval(db *sql.DB, repositoryID string) (metadataCacheRemoval, func(), error) {
	authority, err := LoadMetadataReadAuthority(context.Background(), db, repositoryID)
	if err != nil {
		return metadataCacheRemoval{}, nil, err
	}
	path, err := MetadataCachePath(db, repositoryID)
	if err != nil {
		return metadataCacheRemoval{}, nil, err
	}
	removal := metadataCacheRemoval{path: path, repositoryID: repositoryID, binding: authority.Binding}
	var handle *metadataCacheHandle
	for {
		metadataCaches.Lock()
		if metadataCaches.closingAll {
			metadataCaches.Unlock()
			return metadataCacheRemoval{}, nil, ErrMetadataIndexingUnavailable
		}
		if opening := metadataCaches.opening[path]; opening != nil {
			done := opening.done
			metadataCaches.Unlock()
			<-done
			continue
		}
		metadataCaches.closing[path] = true
		handle = metadataCaches.handles[path]
		delete(metadataCaches.handles, path)
		metadataCaches.Unlock()
		break
	}
	if handle != nil {
		if err := closeMetadataCacheHandle(handle); err != nil {
			metadataCaches.Lock()
			delete(metadataCaches.closing, path)
			metadataCaches.Unlock()
			return metadataCacheRemoval{}, nil, err
		}
	}
	var once sync.Once
	reopen := func() {
		once.Do(func() {
			metadataCaches.Lock()
			delete(metadataCaches.closing, path)
			metadataCaches.Unlock()
		})
	}
	return removal, reopen, nil
}

func retireMetadataCacheRemoval(removal metadataCacheRemoval) {
	metadataCaches.Lock()
	metadataCaches.retired[metadataCacheRetirement{path: removal.path, binding: removal.binding}] = struct{}{}
	delete(metadataCaches.draining, removal.path)
	metadataCaches.Unlock()
	// The vault is gone, so its File History cache can no longer be an issue.
	clearMetadataCacheNote(removal.path, true)
}

func removeClosedMetadataCache(removal metadataCacheRemoval) error {
	path := removal.path
	defer func() {
		metadataCaches.Lock()
		delete(metadataCaches.closing, path)
		metadataCaches.Unlock()
	}()
	// A version 7 cache is admitted here exactly as an open would admit it, but
	// it isn't migrated: it is about to be deleted.
	initialize, _, err := preflightMetadataCache(path, removal.repositoryID, removal.binding)
	if err != nil {
		return err
	}
	// Removal may be the first cache operation after a crash during a WAL
	// validation copy. Once the vault row is gone, lazy opening can no longer
	// reclaim those copies. Reuse the same exact-vault cleanup under the
	// existing removal admission.
	var result error
	if _, statErr := os.Stat(path); !initialize || statErr == nil {
		// A never-created cache may not even have a metadata directory. Only
		// an original that passed preflight establishes this crash-recovery
		// cleanup scope; an empty version 0 file is one too, although it is
		// admitted like a missing cache.
		result = removeAbandonedMetadataReplacements(path)
	}
	// os.Remove never follows a link. When the cache file is a link, only the
	// link goes away. Its target and the -wal/-shm files SQLite keeps next to
	// the target are left alone, so the target stays a complete database for
	// whoever put it there; deleting just the target's WAL would silently drop
	// committed transactions from a file we aren't removing. The -wal/-shm
	// names next to the link are in Replicaro's own metadata folder and are
	// removed if anything is there. Missing files are fine; anything else is
	// reported.
	for _, candidate := range []string{path, path + "-wal", path + "-shm"} {
		if err := removeMetadataCacheFile(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// Bucket counts: metadata_cache_entry_sets.bucket_count is the count the set's
// block list was grouped by (a file's bucket is file_id % bucket_count) and is
// written together with block_list_id. Reads that look a file up in a block
// list use the set's own count, so sets grouped by different counts can live
// side by side and a list is never regrouped. It is NULL only for a set
// without a block list. metadata_cache_state.bucket_count is only the count
// the next new list is grouped by.
//
// The File History version columns:
//
//   - metadata_cache_file_versions.mtime is the entry's native modified time in
//     whole Unix seconds, for files and folders: Restore browse and File
//     History show a folder's time as well as a file's. It is the time the
//     engine lists for the item; for a folder, Restic's is the folder's own
//     and Kopia's is the newest within it (see the Kopia directory reader,
//     engines/kopia_directory.go). object_id is
//     Kopia's object ID of a file (always empty for Restic and for folders,
//     which File History keeps per backup date, so a change inside a folder
//     doesn't add a row for the folder).
//   - metadata_cache_snapshot_marks lists, for one Restic snapshot, each file
//     `restic diff --metadata` marked with anything but a removal against the
//     snapshot in marks_base. A snapshot with marks_base NULL has no marks yet.
//     Removals aren't stored: a file missing from the snapshot already says so.
//     Marks belong to the snapshot row and go with it (ON DELETE CASCADE), so
//     re-indexing or dropping a snapshot always clears them.
//   - metadata_cache_snapshots.native_source_paths is the JSON array of the
//     source paths the snapshot's native header lists, sorted and without
//     repeats (Restic's `paths`, Kopia's one source path). Together with the
//     computer group it places the snapshot in its chain of File History
//     versions. It is not the indexing roots: an untagged Restic snapshot is
//     indexed beneath "/" whatever folders it holds.
const metadataCacheSchema = `
CREATE TABLE repositories (
	database_id INTEGER PRIMARY KEY CHECK (database_id=1),
	id TEXT NOT NULL UNIQUE,
	metadata_cache_binding TEXT NOT NULL UNIQUE
);
CREATE TABLE metadata_cache_entry_sets (
	entry_set_id INTEGER PRIMARY KEY AUTOINCREMENT,
	repository_database_id INTEGER NOT NULL CHECK (repository_database_id=1),
	engine TEXT NOT NULL,
	native_identity TEXT NOT NULL,
	root_scope TEXT NOT NULL,
	block_list_id INTEGER REFERENCES metadata_cache_block_lists(block_list_id),
	bucket_count INTEGER CHECK (bucket_count>=100),
	UNIQUE (repository_database_id,engine,native_identity,root_scope),
	UNIQUE (repository_database_id,entry_set_id),
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_snapshots (
 native_root_type TEXT NOT NULL DEFAULT '' CHECK (native_root_type IN ('','d','f')),
	repository_database_id INTEGER NOT NULL CHECK (repository_database_id=1),
	snapshot_id TEXT NOT NULL,
	entry_set_id INTEGER,
	timestamp TEXT NOT NULL,
	size TEXT NOT NULL DEFAULT '',
	total_file_count INTEGER CHECK(total_file_count>=0),
	duration TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT '',
	marker_status TEXT NOT NULL DEFAULT 'missing' CHECK (marker_status IN ('missing','valid','malformed','duplicate','conflicting')),
	marker_profile_uuid TEXT NOT NULL DEFAULT '',
	marker_job_uuid TEXT NOT NULL DEFAULT '',
	presentation_client_uuid TEXT NOT NULL DEFAULT '',
	presentation_machine_label TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','ready','failed')),
	indexed_at TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	marks_base TEXT,
	native_source_paths TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repository_database_id,snapshot_id),
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE,
	FOREIGN KEY (repository_database_id,entry_set_id) REFERENCES metadata_cache_entry_sets(repository_database_id,entry_set_id)
);
CREATE TABLE metadata_cache_snapshot_roots (
	repository_database_id INTEGER NOT NULL CHECK (repository_database_id=1),
	snapshot_id TEXT NOT NULL,
	root_ordinal INTEGER NOT NULL CHECK (root_ordinal>=0),
	path TEXT NOT NULL,
	normalized_root TEXT NOT NULL,
	native_user TEXT NOT NULL DEFAULT '',
	native_host TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repository_database_id,snapshot_id,root_ordinal),
	UNIQUE (repository_database_id,snapshot_id,normalized_root),
	UNIQUE (repository_database_id,snapshot_id,path,native_user,native_host),
	FOREIGN KEY (repository_database_id,snapshot_id) REFERENCES metadata_cache_snapshots(repository_database_id,snapshot_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_files (
	file_id INTEGER PRIMARY KEY AUTOINCREMENT,
	repository_database_id INTEGER NOT NULL CHECK (repository_database_id=1),
	root TEXT NOT NULL,
	parent_path TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL,
	UNIQUE (repository_database_id,root,parent_path,name),
	UNIQUE (repository_database_id,file_id),
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_file_versions (
	file_version_id INTEGER PRIMARY KEY AUTOINCREMENT,
	file_id INTEGER NOT NULL,
	mode TEXT NOT NULL DEFAULT '',
	size TEXT NOT NULL DEFAULT '',
	is_dir INTEGER NOT NULL CHECK (is_dir IN (0,1)),
	mtime INTEGER NOT NULL DEFAULT 0,
	object_id TEXT NOT NULL DEFAULT '',
	UNIQUE (file_id,mode,size,is_dir,mtime,object_id),
	UNIQUE (file_id,file_version_id),
	FOREIGN KEY (file_id) REFERENCES metadata_cache_files(file_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_snapshot_marks (
	repository_database_id INTEGER NOT NULL CHECK (repository_database_id=1),
	snapshot_id TEXT NOT NULL,
	file_id INTEGER NOT NULL REFERENCES metadata_cache_files(file_id) ON DELETE CASCADE,
	PRIMARY KEY (repository_database_id,snapshot_id,file_id),
	FOREIGN KEY (repository_database_id,snapshot_id) REFERENCES metadata_cache_snapshots(repository_database_id,snapshot_id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE TABLE metadata_cache_blocks (
 block_id INTEGER PRIMARY KEY AUTOINCREMENT,
 digest BLOB NOT NULL
);
CREATE TABLE metadata_cache_block_entries (
 block_id INTEGER NOT NULL REFERENCES metadata_cache_blocks(block_id) ON DELETE CASCADE,
 file_id INTEGER NOT NULL,
 file_version_id INTEGER NOT NULL,
 PRIMARY KEY(block_id,file_id),
 FOREIGN KEY(file_id,file_version_id) REFERENCES metadata_cache_file_versions(file_id,file_version_id)
) WITHOUT ROWID;
CREATE TABLE metadata_cache_block_lists (
 block_list_id INTEGER PRIMARY KEY AUTOINCREMENT,
 digest BLOB NOT NULL,
 content BLOB NOT NULL,
 UNIQUE(digest,content)
);
CREATE TABLE metadata_cache_block_list_items (
 block_list_id INTEGER NOT NULL REFERENCES metadata_cache_block_lists(block_list_id) ON DELETE CASCADE,
 bucket INTEGER NOT NULL CHECK(bucket>=0),
 block_id INTEGER NOT NULL REFERENCES metadata_cache_blocks(block_id),
 PRIMARY KEY(block_list_id,bucket)
) WITHOUT ROWID;
CREATE VIEW metadata_cache_entries AS
 SELECT s.entry_set_id,e.file_id,e.file_version_id
 FROM metadata_cache_entry_sets s
 JOIN metadata_cache_block_list_items l ON l.block_list_id=s.block_list_id
 JOIN metadata_cache_block_entries e ON e.block_id=l.block_id;
CREATE TABLE metadata_cache_state (
	repository_database_id INTEGER PRIMARY KEY CHECK (repository_database_id=1),
	bucket_count INTEGER NOT NULL DEFAULT 100 CHECK(bucket_count>=100),
	last_reconciled TEXT NOT NULL DEFAULT '',
	applied_generation INTEGER NOT NULL DEFAULT 0 CHECK (applied_generation>=0),
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_failures (
	repository_database_id INTEGER PRIMARY KEY CHECK (repository_database_id=1),
	attempted_at TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE
);
CREATE TABLE metadata_cache_revisions (
	repository_database_id INTEGER PRIMARY KEY CHECK (repository_database_id=1),
	revision INTEGER NOT NULL DEFAULT 0 CHECK (revision>=0),
	FOREIGN KEY (repository_database_id) REFERENCES repositories(database_id) ON DELETE CASCADE
);
CREATE INDEX metadata_cache_blocks_digest ON metadata_cache_blocks(digest);
CREATE INDEX metadata_cache_block_entries_file_version ON metadata_cache_block_entries(file_id,file_version_id);
CREATE INDEX metadata_cache_block_list_items_block ON metadata_cache_block_list_items(block_id);
CREATE INDEX metadata_cache_entry_sets_list ON metadata_cache_entry_sets(block_list_id);
CREATE INDEX metadata_cache_snapshots_entry_set ON metadata_cache_snapshots(repository_database_id,entry_set_id);
CREATE INDEX metadata_cache_snapshots_status ON metadata_cache_snapshots(repository_database_id,status);
CREATE INDEX metadata_cache_snapshot_marks_file ON metadata_cache_snapshot_marks(file_id);
`

// metadataEntrySetBucketCountColumn is the one column version 8 added. The
// migration adds it with exactly this definition, which SQLite records right
// after block_list_id, so a migrated catalog matches metadataCacheSchema.
const metadataEntrySetBucketCountColumn = `bucket_count INTEGER CHECK (bucket_count>=100)`

// metadataCacheSchemaV7 is the catalog of a version 7 cache: the current
// schema without the per-list bucket count. A version 7 cache must match it
// exactly to be migrated. If a later version changes any other part of
// metadataCacheSchema, this must become a literal copy of the version 7
// catalog; TestMetadataCacheVersion7FixtureMatchesFrozenCatalog compares it
// with a cache written by version 7 and fails until it is.
var metadataCacheSchemaV7 = strings.Replace(metadataCacheSchema, "\n\t"+metadataEntrySetBucketCountColumn+",", "", 1)
