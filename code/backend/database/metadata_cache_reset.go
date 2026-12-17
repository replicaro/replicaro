package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// MetadataCacheResetResult is what "Delete cache and reindex" did.
type MetadataCacheResetResult string

const (
	// MetadataCacheResetDeleted: the cache file is gone; the caller queues
	// the vault's indexing, which creates a new cache.
	MetadataCacheResetDeleted MetadataCacheResetResult = "deleted"
	// MetadataCacheResetUsable: the cache opened and passed SQLite's
	// integrity check, so nothing was deleted.
	MetadataCacheResetUsable MetadataCacheResetResult = "usable"
)

var (
	// ErrMetadataCacheResetBusy means the cache could not be taken out of use
	// in time, its check could not be finished, the request was cancelled, or
	// Replicaro is shutting down or removing the vault. Nothing was deleted.
	ErrMetadataCacheResetBusy = errors.New("the vault's File History cache is in use; nothing was deleted")
	// ErrMetadataCacheResetBlocked means deleting the cache would not fix it
	// (see MetadataCacheBlocked). Nothing was deleted.
	ErrMetadataCacheResetBlocked = errors.New("the vault's File History cache can't be fixed by deleting it; nothing was deleted")
)

// MetadataCacheDeleteError is a cache file that could not be deleted. The
// main file is deleted first, so when this is returned nothing was deleted.
type MetadataCacheDeleteError struct{ Err error }

func (e *MetadataCacheDeleteError) Error() string {
	return "delete the File History cache: " + e.Err.Error()
}
func (e *MetadataCacheDeleteError) Unwrap() error { return e.Err }

// metadataCacheResetConnectionWait bounds how long the reset waits for
// queries that were already running on the cache to finish.
var metadataCacheResetConnectionWait = 10 * time.Second

// metadataCacheResetBeforeRecheck, when set by a test, runs once the cache
// has been taken out of use and before it is checked again.
var metadataCacheResetBeforeRecheck func()

// checkMetadataCacheIntegrity is replaced by tests to make the check fail.
var checkMetadataCacheIntegrity = metadataCacheIntegrityProblem

// ResetMetadataCache deletes the vault's File History cache when it can't be
// used, so the next indexing builds it again from the vault. It is the
// backend of the user's "Delete cache and reindex" and never runs on its own.
//
// The page's reason is not trusted. With this vault's cache opening reserved
// (so nothing opens it meanwhile) and its handle closed, the cache is admitted
// again exactly as an open would (a version 7 cache is migrated) and then
// checked with PRAGMA integrity_check. A cache that passes both is kept and
// put back in use; a blocked one is refused, and one whose check couldn't be
// finished is left for another try. Only then is anything deleted, by
// removeMetadataCacheFiles.
//
// Cancelling ctx (a closed page, or shutdown) ends the waits and the check,
// which can take long on a large cache. Until the delete itself starts, a
// cancelled reset reports busy and leaves the files alone.
//
// The caller has already paused and drained this vault's indexing. No vault
// lock is taken, so a running backup goes on; queries that are already
// running on the old handle are waited for, up to a limit. The main
// database's binding and generation are not touched: the new cache starts at
// generation 0, so reads report indexing until indexing publishes. Shutdown
// and vault removal take priority: the reset refuses while either is under
// way, and both wait for its reservation.
func ResetMetadataCache(ctx context.Context, db *sql.DB, repositoryID string) (MetadataCacheResetResult, error) {
	authority, err := LoadMetadataReadAuthority(ctx, db, repositoryID)
	if err != nil {
		if ctx.Err() != nil {
			return "", ErrMetadataCacheResetBusy
		}
		return "", err
	}
	path, err := MetadataCachePath(db, repositoryID)
	if err != nil {
		return "", err
	}
	reservation := &metadataCacheOpening{done: make(chan struct{})}
	var draining []*metadataCacheHandle
	for {
		metadataCaches.Lock()
		_, retired := metadataCaches.retired[metadataCacheRetirement{path: path, binding: authority.Binding}]
		if retired || metadataCaches.closingAll || metadataCaches.closing[path] {
			metadataCaches.Unlock()
			return "", ErrMetadataCacheResetBusy
		}
		if opening := metadataCaches.opening[path]; opening != nil {
			done := opening.done
			metadataCaches.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return "", ErrMetadataCacheResetBusy
			}
		}
		metadataCaches.opening[path] = reservation
		// An earlier reset may have given up while queries were still running
		// on the handle it closed. Those are waited for as well.
		draining = metadataCaches.draining[path]
		if handle := metadataCaches.handles[path]; handle != nil {
			delete(metadataCaches.handles, path)
			draining = append(draining, handle)
			metadataCaches.draining[path] = draining
		}
		metadataCaches.Unlock()
		break
	}
	var reopened *metadataCacheHandle
	defer func() {
		metadataCaches.Lock()
		delete(metadataCaches.opening, path)
		if reopened != nil {
			metadataCaches.handles[path] = reopened
		}
		close(reservation.done)
		metadataCaches.Unlock()
	}()

	for _, handle := range draining {
		if err := closeMetadataCacheHandle(handle); err != nil {
			log.Printf("close the File History cache %s before deleting it: %v", filepath.Base(path), err)
		}
	}
	// sql.DB.Close closes only idle connections; a query that is still running
	// keeps its connection until it finishes.
	if !waitForClosedMetadataCacheHandles(ctx, draining, metadataCacheResetConnectionWait) {
		return "", ErrMetadataCacheResetBusy
	}
	metadataCaches.Lock()
	delete(metadataCaches.draining, path)
	metadataCaches.Unlock()
	if metadataCacheResetBeforeRecheck != nil {
		metadataCacheResetBeforeRecheck()
	}
	if ctx.Err() != nil {
		return "", ErrMetadataCacheResetBusy
	}

	handle, openErr := openMetadataCache(path, repositoryID, authority.Binding)
	if openErr == nil {
		if cleanupErr := removeAbandonedMetadataReplacements(path); cleanupErr != nil {
			openErr = errors.Join(&MetadataCacheCleanupError{Err: cleanupErr}, closeMetadataCacheHandle(handle))
			handle = nil
		}
	}
	if openErr == nil {
		problem, checkErr := checkMetadataCacheIntegrity(ctx, handle.writer)
		if checkErr == nil && problem == "" {
			reopened = handle
			clearMetadataCacheNote(path, true)
			return MetadataCacheResetUsable, nil
		}
		if err := closeMetadataCacheHandle(handle); err != nil {
			log.Printf("close the File History cache %s after its check: %v", filepath.Base(path), err)
		}
		if checkErr != nil {
			log.Printf("The check of the File History cache %s couldn't be finished, so the cache was kept: %v", filepath.Base(path), checkErr)
			return "", ErrMetadataCacheResetBusy
		}
		log.Printf("The File History cache %s failed its check: %q", filepath.Base(path), problem)
	} else if MetadataCacheProblemOf(&metadataCacheFailure{err: openErr}) == MetadataCacheBlocked {
		return "", fmt.Errorf("%w: %w", ErrMetadataCacheResetBlocked, openErr)
	}

	if ctx.Err() != nil {
		return "", ErrMetadataCacheResetBusy
	}
	if err := removeMetadataCacheFiles(path); err != nil {
		return "", &MetadataCacheDeleteError{Err: err}
	}
	clearMetadataCacheNote(path, true)
	log.Printf("Deleted the File History cache %s at the user's request; the vault will be indexed again", filepath.Base(path))
	return MetadataCacheResetDeleted, nil
}

// waitForClosedMetadataCacheHandles waits until no connection of the closed
// handles is left. It gives up after limit or when ctx ends.
func waitForClosedMetadataCacheHandles(ctx context.Context, handles []*metadataCacheHandle, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for _, handle := range handles {
		for handle.writer.Stats().OpenConnections != 0 || handle.readers.Stats().OpenConnections != 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	return true
}

// metadataCacheIntegrityProblem runs SQLite's integrity_check, which reads
// every page in use and also compares each index with its table. Damage
// that admission never looks at shows up here; quick_check would miss an index
// and a table that disagree after a lost page write.
//
// It returns the first problem found, or "" for a sound cache. A file the
// disk can't read fails the check like a damaged one: Retry doesn't help such
// a cache, and the user has confirmed deleting it. Any other error means the
// check couldn't be finished (the file is locked, memory ran out, ctx ended),
// which says nothing about the cache.
//
// One problem is enough to decide, so the check stops there; that also keeps
// all of its work inside the first step, the only one the SQLite driver
// interrupts when ctx ends.
func metadataCacheIntegrityProblem(ctx context.Context, db *sql.DB) (string, error) {
	var finding string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&finding); err != nil {
		if code, ok := sqlitePrimaryCode(err); ok && (code == sqliteCorrupt || code == sqliteNotADB || code == sqliteIOErr) {
			return err.Error(), nil
		}
		return "", err
	}
	if finding == "ok" {
		return "", nil
	}
	if err := metadataCacheFindingUnfinished(finding, func(page int64) error {
		var data []byte
		return db.QueryRowContext(ctx, `SELECT data FROM sqlite_dbpage WHERE pgno=?`, page).Scan(&data)
	}); err != nil {
		return "", err
	}
	return finding, nil
}

var (
	metadataCacheNoMemoryFinding = regexp.MustCompile(`unable to get the page\. error code=7\b`)
	metadataCacheNoPageFinding   = regexp.MustCompile(`failed to get page (\d+)`)
)

// metadataCacheFindingUnfinished returns an error when finding doesn't show a
// problem in the file. SQLite lists a page it couldn't load as a finding even
// when only memory ran out, and a sound cache must not be deleted for that.
// Most of these findings carry the error code. The one for a page of the free
// list or of a long value doesn't, so that page is read once more to learn why.
func metadataCacheFindingUnfinished(finding string, readPage func(page int64) error) error {
	if metadataCacheNoMemoryFinding.MatchString(finding) {
		return fmt.Errorf("integrity_check ran out of memory: %q", finding)
	}
	match := metadataCacheNoPageFinding.FindStringSubmatch(finding)
	if match == nil {
		return nil
	}
	page, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return nil
	}
	err = readPage(page)
	code, _ := sqlitePrimaryCode(err)
	if errors.Is(err, sql.ErrNoRows) || code == sqliteIOErr || code == sqliteCorrupt || code == sqliteNotADB {
		return nil
	}
	return fmt.Errorf("integrity_check couldn't load a page: %q (reading it again: %v)", finding, err)
}

// removeMetadataCacheFiles deletes the cache at path and then its own -wal
// and -shm files. The schema 1 to 6 discard and the user's "Delete cache and
// reindex" both use it.
//
// The main file goes first. If it can't be deleted (Windows refuses a file
// another program holds), nothing has changed and the error is returned.
// Deleting a WAL first and then failing on the main file would leave a main
// file that still opens, with its committed work silently gone. Once the main
// file is gone, a leftover -wal or -shm is harmless: the next open of the
// missing cache creates a new file, and SQLite deletes a WAL it finds next to
// an empty database instead of replaying it. Those failures are only logged.
//
// Only names next to path are deleted, with os.Remove, which never follows a
// link: when the cache is a link, only the link goes, and its target and the
// target's -wal and -shm are left as they are. A folder at any of these names
// is never removed.
func removeMetadataCacheFiles(path string) error {
	if err := removeMetadataCacheEntry(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := removeMetadataCacheEntry(sidecar); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("leftover file next to the deleted File History cache %s: %v", filepath.Base(path), err)
		}
	}
	return nil
}

func removeMetadataCacheEntry(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a folder", filepath.Base(path))
	}
	return removeMetadataCacheFile(path)
}
