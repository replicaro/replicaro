package database

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/local/replicaro/models"
	"modernc.org/sqlite"
)

// MetadataCacheProblem says why a vault's File History cache can't be used
// right now. File History and Restore show a notice for it, and every route
// that reads the cache answers it with a coded 409.
type MetadataCacheProblem string

const (
	MetadataCacheUsable MetadataCacheProblem = ""
	// MetadataCacheUnavailable is a problem that usually goes away on its
	// own: the file is locked or busy, the disk is full, Replicaro may not
	// read or write it, or anything this code doesn't recognise.
	MetadataCacheUnavailable MetadataCacheProblem = "unavailable"
	// MetadataCacheOtherConnection is a cache bound to another vault or to an
	// earlier binding of this vault (it was removed and added again).
	MetadataCacheOtherConnection MetadataCacheProblem = "other_connection"
	MetadataCacheNewer           MetadataCacheProblem = "newer"
	// MetadataCacheUpgradeFailed is a version 7 cache whose migration to the
	// current schema failed for a reason that isn't temporary.
	MetadataCacheUpgradeFailed MetadataCacheProblem = "upgrade_failed"
	MetadataCacheDamaged       MetadataCacheProblem = "damaged"
	// MetadataCacheBlocked is a cache that deleting would not fix: a folder
	// where the cache or one of its -wal/-shm files should be, or a leftover
	// validation copy next to it that can't be removed. The user only gets
	// Retry for it, and the reset refuses it.
	MetadataCacheBlocked MetadataCacheProblem = "blocked"
)

// metadataCacheFailure marks an error that came from this vault's cache file
// (opening it, or a query on its open handle), as opposed to the main
// database. Only marked errors are ever reported as a cache problem, so a
// failure of replicaro.db can't end up offering to delete the cache.
type metadataCacheFailure struct{ err error }

func (e *metadataCacheFailure) Error() string { return e.err.Error() }
func (e *metadataCacheFailure) Unwrap() error { return e.err }

// metadataMainDatabaseError marks a main-database error raised inside a
// function that otherwise works on the cache handle, so settle leaves it
// unmarked.
type metadataMainDatabaseError struct{ err error }

func (e *metadataMainDatabaseError) Error() string { return e.err.Error() }
func (e *metadataMainDatabaseError) Unwrap() error { return e.err }

// SQLite primary result codes the classification uses.
const (
	sqliteBusy      = 5
	sqliteLocked    = 6
	sqliteNoMem     = 7
	sqliteInterrupt = 9
	sqliteIOErr     = 10
	sqliteCorrupt   = 11
	sqliteFull      = 13
	sqliteCantOpen  = 14
	sqliteProtocol  = 15
	sqliteNotADB    = 26
)

func sqlitePrimaryCode(err error) (int, bool) {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return 0, false
	}
	return sqliteErr.Code() & 0xff, true
}

// MetadataCacheProblemOf sorts a failure to open or read a vault's cache
// into the one reason the page shows. The order matters: a failed version 7
// migration caused by a locked file is temporary, not "couldn't be updated",
// and a binding found wrong during the migration is "earlier connection".
// A version far beyond the current one in an intact header counts as damage,
// not as newer (see maxNewerMetadataCacheSchemaVersion). An error that didn't
// come from the cache file is never a cache problem.
func MetadataCacheProblemOf(err error) MetadataCacheProblem {
	var failure *metadataCacheFailure
	if err == nil || !errors.As(err, &failure) {
		return MetadataCacheUsable
	}
	cause := failure.err
	var cleanup *MetadataCacheCleanupError
	switch {
	case errors.Is(cause, errMetadataCacheNotRegular) || errors.As(cause, &cleanup):
		return MetadataCacheBlocked
	case temporaryMetadataCacheError(cause):
		return MetadataCacheUnavailable
	case errors.Is(cause, ErrMetadataCacheBinding):
		return MetadataCacheOtherConnection
	case errors.Is(cause, errMetadataCacheNewer):
		return MetadataCacheNewer
	case errors.Is(cause, errMetadataCacheUpgradeFailed):
		return MetadataCacheUpgradeFailed
	case errors.Is(cause, ErrMetadataCacheIncompatible):
		return MetadataCacheDamaged
	}
	if code, ok := sqlitePrimaryCode(cause); ok && (code == sqliteCorrupt || code == sqliteNotADB) {
		return MetadataCacheDamaged
	}
	return MetadataCacheUnavailable
}

func temporaryMetadataCacheError(err error) bool {
	if code, ok := sqlitePrimaryCode(err); ok {
		switch code {
		case sqliteBusy, sqliteLocked, sqliteNoMem, sqliteIOErr, sqliteFull, sqliteCantOpen, sqliteProtocol:
			return true
		}
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if runtime.GOOS == "windows" {
		// ERROR_SHARING_VIOLATION, ERROR_LOCK_VIOLATION, ERROR_HANDLE_DISK_FULL
		// and ERROR_DISK_FULL.
		switch errno {
		case 32, 33, 39, 112:
			return true
		}
		return false
	}
	return errno == syscall.ENOSPC
}

// metadataCacheNote is what this process last saw of one vault's cache. It
// is only kept in memory: nothing about a refusal is saved, so the next
// start tries the cache again from scratch.
type metadataCacheNote struct {
	problem MetadataCacheProblem
	// atRead marks damage that a query on an open handle ran into. That
	// handle stays open and keeps the damage, so the note stays until the
	// cache is deleted or passes the check before the delete, the vault is
	// removed or Replicaro restarts.
	atRead bool
	// failure is the technical error, kept so that damage first met by a
	// background refresh can still be logged when a page is told about it.
	failure error
	since   time.Time
	// reported is set once the technical error of this problem has been
	// written to the logs.
	reported bool
}

var metadataCacheNotes = struct {
	sync.Mutex
	byPath map[string]metadataCacheNote
}{byPath: map[string]metadataCacheNote{}}

// metadataCacheIssue reports whether a problem gets a dashboard issue. A
// temporary or blocked cache doesn't: deleting the cache isn't the answer to
// either.
func metadataCacheIssue(problem MetadataCacheProblem) bool {
	switch problem {
	case MetadataCacheDamaged, MetadataCacheNewer, MetadataCacheOtherConnection, MetadataCacheUpgradeFailed:
		return true
	}
	return false
}

// noteMetadataCacheFailure marks err as a failure of the cache at path and
// records what it says about the cache. The caller returns the result.
func noteMetadataCacheFailure(path string, err error, atRead bool) error {
	failure := &metadataCacheFailure{err: err}
	problem := MetadataCacheProblemOf(failure)
	sticky := atRead && problem == MetadataCacheDamaged
	metadataCacheNotes.Lock()
	previous, known := metadataCacheNotes.byPath[path]
	if known && previous.atRead {
		// Damage found in an open cache isn't cleared or replaced by a later
		// failure that says less about the file.
		metadataCacheNotes.Unlock()
		return failure
	}
	changed := !known || previous.problem != problem
	if changed || sticky {
		note := metadataCacheNote{problem: problem, atRead: sticky, failure: failure, since: time.Now()}
		if !changed {
			note.since, note.reported = previous.since, previous.reported
		}
		metadataCacheNotes.byPath[path] = note
	}
	metadataCacheNotes.Unlock()
	if changed && (metadataCacheIssue(problem) || known && metadataCacheIssue(previous.problem)) {
		dashboardChanged()
	}
	return failure
}

// clearMetadataCacheNote forgets what was seen of the cache at path after it
// was opened or read without an error. Damage seen in an open cache stays
// unless includingDamage is set (the cache was deleted, the vault removed,
// or a full check passed).
func clearMetadataCacheNote(path string, includingDamage bool) {
	metadataCacheNotes.Lock()
	previous, known := metadataCacheNotes.byPath[path]
	if !known || previous.atRead && !includingDamage {
		metadataCacheNotes.Unlock()
		return
	}
	delete(metadataCacheNotes.byPath, path)
	metadataCacheNotes.Unlock()
	if metadataCacheIssue(previous.problem) {
		dashboardChanged()
	}
}

// settle runs when a function that worked on this open handle returns. A
// SQLite error from the cache is marked as a cache failure and noted; success
// clears what an earlier failure noted. The caller's other errors (no rows, a
// changed revision, a refused argument) are returned as they are.
//
// A handle that was taken out of use meanwhile (the cache was reset, or is
// closing) no longer says anything about the file now at its path, so it
// leaves the note alone, and its failures are reported like those of a cache
// that isn't ready. The registry stays locked while the note is written:
// otherwise a reset could delete the cache and clear its note in between, and
// this would bring the old note back.
func (handle *metadataCacheHandle) settle(err error) error {
	metadataCaches.Lock()
	defer metadataCaches.Unlock()
	inUse := metadataCaches.handles[handle.path] == handle
	if err == nil {
		if inUse {
			clearMetadataCacheNote(handle.path, false)
		}
		return nil
	}
	var failure *metadataCacheFailure
	var mainDatabase *metadataMainDatabaseError
	if errors.As(err, &failure) || errors.As(err, &mainDatabase) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code, fromSQLite := sqlitePrimaryCode(err)
	fromCache := errors.Is(err, ErrMetadataCacheBinding) || fromSQLite && code != sqliteInterrupt
	if !inUse {
		// database/sql doesn't export the error of a closed pool.
		if fromCache || strings.Contains(err.Error(), "sql: database is closed") {
			return ErrMetadataIndexingUnavailable
		}
		return err
	}
	if !fromCache {
		return err
	}
	return noteMetadataCacheFailure(handle.path, err, true)
}

func metadataCachePathForNote(db *sql.DB, repositoryID string) (string, bool) {
	path, err := MetadataCachePath(db, repositoryID)
	return path, err == nil
}

// NotedMetadataCacheDamage returns the damage a query on this vault's open
// cache has run into, or nil. The pages' reads check this first, so File
// History and Restore keep showing the damage even when a later query happens
// to miss the damaged part of the file.
func NotedMetadataCacheDamage(db *sql.DB, repositoryID string) error {
	path, ok := metadataCachePathForNote(db, repositoryID)
	if !ok {
		return nil
	}
	metadataCacheNotes.Lock()
	defer metadataCacheNotes.Unlock()
	if note, known := metadataCacheNotes.byPath[path]; known && note.atRead {
		return note.failure
	}
	return nil
}

// TakeMetadataCacheProblemReport reports whether problem is new for this
// vault's cache since its technical error was last written to the logs, and
// marks it written. The caller then logs it, so each change of reason is
// logged once rather than on every request.
func TakeMetadataCacheProblemReport(db *sql.DB, repositoryID string, problem MetadataCacheProblem) bool {
	path, ok := metadataCachePathForNote(db, repositoryID)
	if !ok || problem == MetadataCacheUsable {
		return false
	}
	metadataCacheNotes.Lock()
	defer metadataCacheNotes.Unlock()
	note, known := metadataCacheNotes.byPath[path]
	if !known || note.problem != problem || note.reported {
		return false
	}
	note.reported = true
	metadataCacheNotes.byPath[path] = note
	return true
}

// MetadataCacheIssue is a vault whose File History cache has a problem that
// deleting the cache would fix.
type MetadataCacheIssue struct {
	RepositoryID string
	Name         string
	Problem      MetadataCacheProblem
	Since        time.Time
}

// MetadataCacheIssues lists the vaults whose cache was last seen damaged,
// newer, bound to an earlier connection or failing its upgrade. It only reads
// what this process has already noted and never opens a cache, so the
// dashboard adds no reads of its own.
func MetadataCacheIssues(db *sql.DB, reader queryer) ([]MetadataCacheIssue, error) {
	root, err := metadataRootForDatabase(db)
	if err != nil {
		return nil, nil
	}
	noted := map[string]metadataCacheNote{}
	metadataCacheNotes.Lock()
	for path, note := range metadataCacheNotes.byPath {
		if !metadataCacheIssue(note.problem) || filepath.Dir(path) != root {
			continue
		}
		noted[strings.TrimSuffix(filepath.Base(path), ".db")] = note
	}
	metadataCacheNotes.Unlock()
	if len(noted) == 0 {
		return nil, nil
	}
	rows, err := reader.Query(`SELECT id,name FROM repositories ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var issues []MetadataCacheIssue
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if note, ok := noted[id]; ok {
			issues = append(issues, MetadataCacheIssue{RepositoryID: id, Name: name, Problem: note.problem, Since: note.since})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return issues, nil
}

// metadataCacheDashboardIssue is the dashboard entry of one cache issue. Its
// title is the vault's name; the page writes the sentence around it.
func metadataCacheDashboardIssue(issue MetadataCacheIssue, reviewedAt string) models.DashboardIssue {
	return models.DashboardIssue{
		ID: "metadata-cache-" + issue.RepositoryID, Timestamp: formatSortableTimestamp(issue.Since),
		Kind: models.DashboardIssueMetadataCacheUnusable, IsNew: issueNewSince(issue.Since, reviewedAt),
		Severity: "warning", Title: issue.Name,
	}
}
