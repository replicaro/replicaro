package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"github.com/local/replicaro/command"
	"github.com/local/replicaro/database"
	"github.com/local/replicaro/engines"
	"github.com/local/replicaro/metadata"
	"github.com/local/replicaro/models"
	"github.com/local/replicaro/operationruntime"
	"github.com/local/replicaro/storageavailability"
)

const metadataPageSize = 200

// metadataCacheProblemCodes are the codes of the 409 every route that reads
// a vault's File History cache answers when the cache can't be used. The
// page shows its notice for the code; "error" keeps English text for API
// clients.
var metadataCacheProblemCodes = map[database.MetadataCacheProblem]struct{ code, message string }{
	database.MetadataCacheDamaged:         {"metadata_cache_damaged", "the vault's File History cache is damaged"},
	database.MetadataCacheNewer:           {"metadata_cache_newer", "the vault's File History cache is from a newer version of Replicaro"},
	database.MetadataCacheOtherConnection: {"metadata_cache_other_connection", "the vault's File History cache belongs to an earlier connection"},
	database.MetadataCacheUpgradeFailed:   {"metadata_cache_upgrade_failed", "the vault's File History cache couldn't be updated"},
	database.MetadataCacheUnavailable:     {"metadata_cache_unavailable", "the vault's File History cache couldn't be opened"},
	database.MetadataCacheBlocked:         {"metadata_cache_blocked", "the vault's File History cache couldn't be opened"},
}

func writeMetadataCacheProblemCode(w http.ResponseWriter, problem database.MetadataCacheProblem) {
	answer := metadataCacheProblemCodes[problem]
	writeCodedError(w, http.StatusConflict, answer.code, answer.message)
}

// writeMetadataCacheProblem answers a request whose read of the vault's File
// History cache failed because the cache can't be used, and reports whether
// it did. It is a 409, not a server error, so it adds no error row or
// dashboard issue per request. An error that didn't come from the cache file
// (the main database, a refused argument) is left to the caller.
func writeMetadataCacheProblem(w http.ResponseWriter, writerDB, readDB *sql.DB, repositoryID string, err error) bool {
	problem := logMetadataCacheProblem(writerDB, readDB, repositoryID, err)
	if problem == database.MetadataCacheUsable {
		return false
	}
	writeMetadataCacheProblemCode(w, problem)
	return true
}

// logMetadataCacheProblem returns what err says about the vault's cache. The
// technical error goes to the application log and the diagnostic error log
// once each time the vault's reason changes.
func logMetadataCacheProblem(writerDB, readDB *sql.DB, repositoryID string, err error) database.MetadataCacheProblem {
	problem := database.MetadataCacheProblemOf(err)
	if problem != database.MetadataCacheUsable && database.TakeMetadataCacheProblemReport(readDB, repositoryID, problem) {
		message := fmt.Sprintf("File History cache of vault %s can't be used (%s): %v", repositoryID, problem, err)
		log.Print(message)
		_ = database.LogSupport(writerDB, message)
	}
	return problem
}

// refuseNotedMetadataCacheDamage answers with the damaged notice when a query
// on this vault's open cache has already run into damage, without reading the
// cache again. That query can have been a background refresh, so this may be
// the first answer about the damage and logs it like any other. The note goes
// away when the cache is deleted or passes the delete's own check, the vault
// is removed or Replicaro restarts.
func refuseNotedMetadataCacheDamage(w http.ResponseWriter, writerDB, readDB *sql.DB, repositoryID string) bool {
	return writeMetadataCacheProblem(w, writerDB, readDB, repositoryID, database.NotedMetadataCacheDamage(readDB, repositoryID))
}

var deferMetadataSyncForRestore = metadata.DeferRepositorySyncForRestore

// Whole recovery needs native header identity and profile visibility, not a
// working content catalog. The caller holds the vault lock and has admitted
// the repository before this fresh native read.
func visibleNativeRestoreSnapshot(ctx context.Context, db *sql.DB, repo models.Repository, engine engines.Engine, id string) (models.Snapshot, error) {
	knownJobs, err := database.JobIDsForRepository(db, repo.ID)
	if err != nil {
		return models.Snapshot{}, err
	}
	snapshots, _, err := engines.ListSnapshotsFresh(ctx, engine, repo)
	if err != nil {
		return models.Snapshot{}, err
	}
	for _, snapshot := range snapshots {
		if snapshot.ID == id {
			snapshot = models.PresentSnapshot(snapshot, repo, knownJobs)
			if snapshot.Presentation != models.SnapshotPresentationHidden {
				return snapshot, nil
			}
			break
		}
	}
	return models.Snapshot{}, fmt.Errorf("snapshot %q is absent or not visible to this vault profile", id)
}

func visibleCachedRestoreSnapshots(ctx context.Context, db *sql.DB, repo models.Repository, authority database.MetadataReadAuthority, snapshotIDs []string) (map[string]models.Snapshot, error) {
	// Restore Browse deliberately works per snapshot: a ready snapshot stays
	// usable while another snapshot is indexing or the whole-vault generation is
	// dirty. The restore itself still re-checks against fresh data under the
	// vault lock.
	knownJobs, err := database.JobIDsForRepository(db, repo.ID)
	if err != nil {
		return nil, err
	}
	cached, err := database.ReadyMetadataSnapshotsForAuthority(ctx, db, authority, snapshotIDs)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]models.Snapshot, len(snapshotIDs))
	wanted := make(map[string]bool, len(snapshotIDs))
	for _, id := range snapshotIDs {
		wanted[id] = true
	}
	for _, snapshot := range cached {
		if !wanted[snapshot.ID] {
			continue
		}
		snapshot = models.PresentSnapshot(snapshot, repo, knownJobs)
		if snapshot.Presentation != models.SnapshotPresentationHidden {
			visible[snapshot.ID] = snapshot
		}
	}
	for id := range wanted {
		if _, ok := visible[id]; !ok {
			return nil, fmt.Errorf("snapshot %q is absent or not visible to this vault profile", id)
		}
	}
	return visible, nil
}

func exactRestoreNativeRoot(snapshot models.Snapshot, identity string, required bool) (models.SnapshotSourceRoot, error) {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		if required {
			if len(snapshot.SourceRoots) == 1 {
				root := snapshot.SourceRoots[0]
				if root.Identity == "" {
					root = models.WithSnapshotNativeRootIdentity(root)
				}
				return root, nil
			}
			return models.SnapshotSourceRoot{}, fmt.Errorf("selected restore requires nativeRootId when a snapshot has multiple roots")
		}
		return models.SnapshotSourceRoot{}, nil
	}
	var matched *models.SnapshotSourceRoot
	for _, root := range snapshot.SourceRoots {
		if root.Identity == "" {
			root = models.WithSnapshotNativeRootIdentity(root)
		}
		if root.Identity != identity {
			continue
		}
		if matched != nil {
			return models.SnapshotSourceRoot{}, fmt.Errorf("nativeRootId is ambiguous")
		}
		copy := root
		matched = &copy
	}
	if matched == nil {
		return models.SnapshotSourceRoot{}, fmt.Errorf("nativeRootId does not belong to the visible snapshot")
	}
	return *matched, nil
}

func metadataOffset(r *http.Request) int {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		return 0
	}
	return offset
}

func metadataExpectedRevision(r *http.Request, offset int) (*int64, error) {
	if offset == 0 {
		return nil, nil
	}
	value := r.URL.Query().Get("revision")
	if value == "" {
		return nil, fmt.Errorf("revision is required for later metadata pages")
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil || revision < 0 {
		return nil, fmt.Errorf("revision must be a non-negative integer")
	}
	return &revision, nil
}

func fileSearch(writerDB, readDB *sql.DB, w http.ResponseWriter, r *http.Request) {
	authority, err := database.LoadMetadataReadAuthority(r.Context(), readDB, r.URL.Query().Get("id"))
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	repoModel := models.Repository{ID: authority.RepositoryID, CanonicalIdentity: authority.CanonicalIdentity}
	if refuseNotedMetadataCacheDamage(w, writerDB, readDB, authority.RepositoryID) {
		return
	}

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) < 2 {
		badRequest(w, "search must contain at least two characters")
		return
	}
	offset := metadataOffset(r)
	expectedRevision, err := metadataExpectedRevision(r, offset)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	// The authority read at the top of this handler and the cache transaction
	// below are all the database work this request does. A main-database change
	// committed after that read is ordered after it and is picked up by the next
	// request, so this response needs no second main read to be correct.
	results, revision, state, err := database.SearchReadyMetadataFilesPageForAuthority(
		r.Context(), readDB, authority, query, metadataPageSize+1, offset, expectedRevision,
	)
	if errors.Is(err, database.ErrMetadataRevisionChanged) {
		writeCodedError(w, http.StatusConflict, "metadata_revision_changed", "backup history changed; restart paging")
		return
	}
	if errors.Is(err, database.ErrMetadataIndexingUnavailable) {
		writeJSON(w, map[string]any{"items": []models.FileSearchResult{}, "indexing": true, "index": state,
			"revision": revision, "offset": offset, "nextOffset": offset, "hasMore": false})
		return
	}
	if writeMetadataCacheProblem(w, writerDB, readDB, authority.RepositoryID, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hasMore := len(results) > metadataPageSize
	if hasMore {
		results = results[:metadataPageSize]
	}
	coordinator := metadata.RepositoryCoordinatorState(writerDB, repoModel)
	indexing := coordinator.Running || coordinator.Pending
	writeJSON(w, map[string]any{"items": results, "indexing": indexing, "index": state, "revision": revision, "offset": offset, "nextOffset": offset + len(results), "hasMore": hasMore})
}

func fileBrowse(writerDB, readDB *sql.DB, w http.ResponseWriter, r *http.Request) {
	authority, err := database.LoadMetadataReadAuthority(r.Context(), readDB, r.URL.Query().Get("id"))
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	repoModel := models.Repository{ID: authority.RepositoryID, CanonicalIdentity: authority.CanonicalIdentity}
	if refuseNotedMetadataCacheDamage(w, writerDB, readDB, authority.RepositoryID) {
		return
	}

	source := r.URL.Query().Get("source")
	rawParent := r.URL.Query().Get("parent")
	if strings.ContainsRune(source, '\x00') || strings.ContainsRune(rawParent, '\x00') {
		badRequest(w, "source and parent must not contain null characters")
		return
	}

	offset := metadataOffset(r)
	expectedRevision, err := metadataExpectedRevision(r, offset)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	parent := rawParent
	if source == "" && parent != "" {
		badRequest(w, "source is required when browsing a folder")
		return
	}
	items, revision, state, err := database.BrowseReadyMetadataEntriesPageForAuthority(
		r.Context(), readDB, authority, source, parent, metadataPageSize+1, offset, expectedRevision,
	)
	if errors.Is(err, database.ErrMetadataRevisionChanged) {
		writeCodedError(w, http.StatusConflict, "metadata_revision_changed", "backup history changed; restart paging")
		return
	}
	if errors.Is(err, database.ErrMetadataIndexingUnavailable) {
		writeJSON(w, map[string]any{"items": []models.FileBrowseEntry{}, "indexing": true, "index": state,
			"revision": revision, "offset": offset, "nextOffset": offset, "hasMore": false})
		return
	}
	if writeMetadataCacheProblem(w, writerDB, readDB, authority.RepositoryID, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hasMore := len(items) > metadataPageSize
	if hasMore {
		items = items[:metadataPageSize]
	}
	coordinator := metadata.RepositoryCoordinatorState(writerDB, repoModel)
	indexing := coordinator.Running || coordinator.Pending
	writeJSON(w, map[string]any{"items": items, "indexing": indexing, "index": state, "revision": revision, "offset": offset, "nextOffset": offset + len(items), "hasMore": hasMore})
}

func fileHistory(writerDB, readDB *sql.DB, w http.ResponseWriter, r *http.Request) {
	authority, err := database.LoadMetadataReadAuthority(r.Context(), readDB, r.URL.Query().Get("id"))
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	repoModel := models.Repository{ID: authority.RepositoryID, CanonicalIdentity: authority.CanonicalIdentity}
	if refuseNotedMetadataCacheDamage(w, writerDB, readDB, authority.RepositoryID) {
		return
	}

	rawPath := r.URL.Query().Get("path")
	source := r.URL.Query().Get("source")
	if source == "" {
		badRequest(w, "source is required")
		return
	}
	if strings.ContainsRune(source, '\x00') || strings.ContainsRune(rawPath, '\x00') {
		badRequest(w, "source and path must not contain null characters")
		return
	}

	offset := metadataOffset(r)
	expectedRevision, err := metadataExpectedRevision(r, offset)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	path := rawPath
	writeIndexing := func(revision int64, state database.MetadataIndexState) {
		writeJSON(w, map[string]any{"items": []models.FileVersion{}, "versions": []models.FileHistoryVersion{}, "indexing": true, "index": state,
			"revision": revision, "offset": offset, "nextOffset": offset, "hasMore": false})
	}
	// An empty path is the source itself. A single-file source has one version
	// per snapshot there. Any other source needs a path inside it and gets
	// "missing file path" even while its snapshots are still being indexed,
	// which is why this check runs before the readiness gate. The history read
	// repeats the file-root check in its own transaction.
	if path == "" {
		holdsFile, lookupErr := database.MetadataSourceHoldsFileVersionForAuthority(r.Context(), readDB, authority, source)
		// A cache that is closed, because its vault is being removed, the user
		// is deleting the cache, or the app is shutting down, cannot say what
		// kind of source this is, so a single-file source must not be told it
		// needs a path. The request gets the indexing page that the history
		// read gives when it cannot open the cache, with no revision or index
		// state. A folder source asked for with an empty path gets the same
		// answer then, because nothing here can tell the two kinds apart; it
		// gets "missing file path" again once the cache can be read. Do not
		// fold lookup failures into "missing file path": the page would then
		// show that error for a single-file source whenever the cache is
		// closed.
		if errors.Is(lookupErr, database.ErrMetadataIndexingUnavailable) {
			writeIndexing(0, database.MetadataIndexState{})
			return
		}
		if writeMetadataCacheProblem(w, writerDB, readDB, authority.RepositoryID, lookupErr) {
			return
		}
		if lookupErr != nil {
			writeError(w, http.StatusInternalServerError, lookupErr)
			return
		}
		if !holdsFile {
			badRequest(w, "missing file path")
			return
		}
	}
	// items keep one entry per backup date and are paged; versions is the
	// file's complete list of versions on every page (empty for a folder).
	history, versions, revision, state, err := database.ReadyMetadataFileHistoryWithVersionsForAuthority(
		r.Context(), readDB, authority, path, source, metadataPageSize+1, offset, expectedRevision,
	)
	if errors.Is(err, database.ErrMetadataRevisionChanged) {
		writeCodedError(w, http.StatusConflict, "metadata_revision_changed", "backup history changed; restart paging")
		return
	}
	if errors.Is(err, database.ErrMetadataIndexingUnavailable) {
		writeIndexing(revision, state)
		return
	}
	if writeMetadataCacheProblem(w, writerDB, readDB, authority.RepositoryID, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	hasMore := len(history) > metadataPageSize
	if hasMore {
		history = history[:metadataPageSize]
	}
	for index := range history {
		history[index].Size = displaySizeText(history[index].Size)
	}
	for index := range versions {
		versions[index].Size = displaySizeText(versions[index].Size)
	}
	coordinator := metadata.RepositoryCoordinatorState(writerDB, repoModel)
	indexing := coordinator.Running || coordinator.Pending
	writeJSON(w, map[string]any{"items": history, "versions": versions, "indexing": indexing, "index": state, "revision": revision, "offset": offset, "nextOffset": offset + len(history), "hasMore": hasMore})
}

// displaySizeText writes a cached entry size for the page in the size format
// Restore browse and File History share (engines.FormatBytes, decimal units),
// the same for both engines. Both engines
// list sizes as byte counts, but the cache holds them differently: a Restic
// size is formatted when the backup is indexed ("2.2 MB"), a Kopia size is
// kept as the byte count ("2202010"). A size that is only digits is formatted
// here; any other text is already in that format and is sent as it is. Kopia's
// is formatted in the response and not in the cache because the stored size
// is part of what identifies a cached file version, and changing what the
// cache stores would change those identities. Every response that sends a
// cached entry size goes through this (Restore browse, File History items and
// versions).
func displaySizeText(size string) string {
	if size == "" || strings.Trim(size, "0123456789") != "" {
		return size
	}
	value, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return size
	}
	return engines.FormatBytes(value)
}

func retryFileIndex(db *sql.DB, w http.ResponseWriter, r *http.Request) {
	repoModel, err := repoFromRequest(db, r)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]bool{"admitted": metadata.RetryRepositoryEntries(db, repoModel)})
}

type metadataPreparationRequest struct {
	Action string `json:"action"`
}

func metadataStatusResponse(ctx context.Context, coordinatorDB, readDB *sql.DB, repo models.Repository) (map[string]any, error) {
	state, readySnapshotIDs, coordinator, err := metadata.RepositoryStatusSnapshotWithReader(ctx, coordinatorDB, readDB, repo)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"index": state, "running": coordinator.Running, "pending": coordinator.Pending,
		"paused": coordinator.Paused,
		"stage":  coordinator.Stage, "completeHeaderListing": coordinator.CompleteHeaderListing,
		"readySnapshotIds": readySnapshotIDs,
	}, nil
}

func metadataStatus(writerDB, readDB *sql.DB, w http.ResponseWriter, r *http.Request) {
	repo, err := repoFromRequest(readDB, r)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	if refuseNotedMetadataCacheDamage(w, writerDB, readDB, repo.ID) {
		return
	}
	response, err := metadataStatusResponse(r.Context(), writerDB, readDB, repo)
	if writeMetadataCacheProblem(w, writerDB, readDB, repo.ID, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, response)
}

func prepareMetadata(db, readDB *sql.DB, w http.ResponseWriter, r *http.Request) {
	repo, err := repoFromRequest(readDB, r)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	var request metadataPreparationRequest
	if err := decodeRequest(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if refuseNotedMetadataCacheDamage(w, db, readDB, repo.ID) {
		return
	}
	var admitted bool
	switch request.Action {
	case "access":
		admitted, err = metadata.ScheduleRepositoryAccessWithReader(db, readDB, repo)
		if writeMetadataCacheProblem(w, db, readDB, repo.ID, err) {
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	case "retry":
		admitted = metadata.RetryRepositoryEntries(db, repo)
	case "force":
		admitted = metadata.ForceRepositoryRefresh(db, repo)
	default:
		badRequest(w, "metadata action must be access, retry, or force")
		return
	}
	response, err := metadataStatusResponse(r.Context(), db, readDB, repo)
	if writeMetadataCacheProblem(w, db, readDB, repo.ID, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	response["admitted"] = admitted
	writeJSONStatus(w, http.StatusAccepted, response)
}

// resetMetadataCache is "Delete cache and reindex": it deletes the vault's
// File History cache when the cache still can't be used and queues the
// vault's indexing (see metadata.ResetRepositoryCache). It is refused during
// shutdown and while the vault is being removed, and shutdown or a closed page
// cancels one that hasn't reached the delete yet. The answer is 200 with
// "deleted" or "usable" (the cache passed its check and was kept), or a coded
// 409 when nothing was deleted: the vault is busy, the cache is blocked, or
// the delete itself failed.
func resetMetadataCache(db *sql.DB, runtimeManager *operationruntime.Manager, w http.ResponseWriter, r *http.Request) {
	repo, err := repoFromRequest(db, r)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	lifetime, done, err := runtimeManager.BeginBackground()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	defer done()
	if err := database.RequireVaultNotBeingRemoved(db, repo.ID); err != nil {
		if !writeVaultWorkRefusal(w, err) {
			writeError(w, http.StatusInternalServerError, err)
		}
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	defer context.AfterFunc(lifetime, stop)()
	result, err := metadata.ResetRepositoryCache(ctx, db, repo)
	var deleteErr *database.MetadataCacheDeleteError
	switch {
	case err == nil:
		writeJSON(w, map[string]string{"result": string(result)})
	case errors.Is(err, database.ErrMetadataCacheResetBusy):
		writeCodedError(w, http.StatusConflict, "metadata_cache_reset_busy", database.ErrMetadataCacheResetBusy.Error())
	case errors.Is(err, database.ErrMetadataCacheResetBlocked):
		message := fmt.Sprintf("File History cache of vault %s was not deleted: %v", repo.ID, err)
		log.Print(message)
		_ = database.LogSupport(db, message)
		writeMetadataCacheProblemCode(w, database.MetadataCacheBlocked)
	case errors.As(err, &deleteErr):
		message := fmt.Sprintf("File History cache of vault %s could not be deleted: %v", repo.ID, err)
		log.Print(message)
		_ = database.LogSupport(db, message)
		writeCodedError(w, http.StatusConflict, "metadata_cache_delete_failed", "the File History cache couldn't be deleted; nothing was deleted")
	default:
		writeError(w, http.StatusInternalServerError, err)
	}
}

func snapshotIDs(snapshots []models.Snapshot) []string {
	ids := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		ids = append(ids, snapshot.ID)
	}
	return ids
}

// These strings name the native tree, never the viewing machine's filesystem.
func normalizeSnapshotPath(value string) string { return strings.Trim(value, "/") }

// Slash components define archive containment. LF/CR/tab and backslashes can
// name native entries; configured-source eligibility and host path grammar do
// not apply here. Reject traversal instead of cleaning it to another selection.
func canonicalRestoreSelectionPath(value string) (string, error) {
	if value == "" || strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("restore selection contains an invalid character")
	}
	if strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("restore selection must be relative to the snapshot source")
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("restore selection must use exact native path components")
		}
	}
	return value, nil
}

// writeRestoreRequestRefusal reports a restore refused before any work was
// queued by engines.ValidateRestoreRequest. The coded refusals let the UI show
// its own text, and for an invalid name offer to restore the containing
// folder instead.
func writeRestoreRequestRefusal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, engines.ErrRestoreSelectionNameInvalid):
		writeCodedError(w, http.StatusUnprocessableEntity, "restore_selection_name_invalid", err.Error())
	case errors.Is(err, engines.ErrRestoreDestinationNotAbsolute):
		writeCodedError(w, http.StatusBadRequest, "restore_destination_not_absolute", err.Error())
	case errors.Is(err, engines.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, err)
	default:
		writeError(w, http.StatusBadRequest, err)
	}
}

// errSelectionSnapshotNotReady means a selected item's snapshot is known to the
// metadata cache but its entries are not indexed yet.
var errSelectionSnapshotNotReady = errors.New("selected snapshot entries are not indexed yet")

// cachedSelectionItem is what the metadata cache, which the selection was made
// from, knows about one selected item.
type cachedSelectionItem struct {
	isDir bool
	// source is the source File History lists the item under. For a Restic
	// backup of a job whose source was moved that is the job's original source,
	// not the path the backup recorded, so two backups of one job count as the
	// same source here as they do in the UI. Empty when the cache doesn't have
	// the item's backup or root.
	source string
}

// cachedSelectionItems looks up each selected item in the metadata cache.
//
// An item whose snapshot is still being indexed makes the answer
// errSelectionSnapshotNotReady. Any other item the cache can't place counts as
// a file: the restore refuses an unknown snapshot or root before any native
// call, Kopia reads the item's type from the backup itself, and Restic
// restores such an item under its own name, so a folder's contents never land
// loose among the other items.
func cachedSelectionItems(ctx context.Context, db *sql.DB, repo models.Repository, items []RestoreSelectionItem) ([]cachedSelectionItem, error) {
	authority, err := database.LoadMetadataReadAuthority(ctx, db, repo.ID)
	if err != nil {
		return nil, err
	}
	jobSources, err := database.JobSourcesForRepository(db, repo.ID)
	if err != nil {
		return nil, err
	}
	type listing struct {
		snapshot models.Snapshot
		entries  []models.SnapshotEntry
		ready    bool
	}
	listings := map[string]listing{}
	result := make([]cachedSelectionItem, len(items))
	for index, item := range items {
		parent := ""
		if slash := strings.LastIndex(item.Path, "/"); slash >= 0 {
			parent = item.Path[:slash]
		}
		key := item.SnapshotID + "\x00" + parent
		children, cached := listings[key]
		if !cached {
			children.snapshot, children.entries, children.ready, err =
				database.ReadyMetadataSnapshotEntriesForAuthority(ctx, db, authority, item.SnapshotID, parent)
			if err != nil {
				return nil, err
			}
			listings[key] = children
		}
		if !children.ready {
			// A snapshot the cache doesn't know comes back with an empty ID.
			if children.snapshot.ID != "" {
				return nil, errSelectionSnapshotNotReady
			}
			continue
		}
		root, rootErr := exactRestoreNativeRoot(children.snapshot, item.NativeRootID, true)
		if rootErr != nil {
			continue
		}
		result[index].source = database.MetadataGroupingRoot(repo.Engine, repo.ProfileUUID, children.snapshot, jobSources)
		if result[index].source == "" {
			result[index].source = root.Path
		}
		for _, entry := range children.entries {
			if entry.Path == item.Path && entry.SourceRoot == root.Path {
				result[index].isDir = entry.IsDir
			}
		}
	}
	return result, nil
}

// selectionOverlaps reports whether two items of the same source are the same
// item or one inside the other. Restoring both would write the same files
// twice. Items of different sources may have the same paths;
// engines.RestoreNames keeps those apart in the destination. An item whose
// source isn't known counts as belonging to any source.
func selectionOverlaps(items []RestoreSelectionItem, cached []cachedSelectionItem) bool {
	for left := range items {
		for right := left + 1; right < len(items); right++ {
			if cached[left].source != cached[right].source && cached[left].source != "" && cached[right].source != "" {
				continue
			}
			leftPath, rightPath := items[left].Path, items[right].Path
			if leftPath == rightPath || strings.HasPrefix(leftPath, rightPath+"/") || strings.HasPrefix(rightPath, leftPath+"/") {
				return true
			}
		}
	}
	return false
}

// selectionRestoreNames applies engines.RestoreNames to a request. Its only
// error is the refusal of two Restic files with one name, worded for the user.
func selectionRestoreNames(engineID string, items []RestoreSelectionItem, cached []cachedSelectionItem) ([]string, error) {
	named := make([]engines.RestoreItem, len(items))
	for index, item := range items {
		named[index] = engines.RestoreItem{Path: item.Path, IsDir: cached[index].isDir, Destination: item.TargetPath}
		if item.fileRoot != nil {
			// A version of a single-file source is named after the file its
			// backup recorded, which is also the name File History shows. Kopia
			// can hold another name in the backup's root entry after a job's
			// source was moved to a differently named file.
			named[index].Path = database.MetadataFileRootName(item.fileRoot.Path)
		}
	}
	names, err := engines.RestoreNames(engineID, runtime.GOOS, named)
	var conflict *engines.RestoreNameConflict
	if errors.As(err, &conflict) {
		return nil, fmt.Errorf("Restic can't restore files with the same name into the same destination, because one would overwrite or skip the other: %s and %s. Choose a different destination for each file with \"One destination per item\", or restore them separately.",
			selectionDisplayPath(items[conflict.First], cached[conflict.First]), selectionDisplayPath(items[conflict.Second], cached[conflict.Second]))
	}
	return names, err
}

// selectionDisplayPath is an item's full original path as File History shows
// it: the source, then the path below it in the source's own path style.
func selectionDisplayPath(item RestoreSelectionItem, cached cachedSelectionItem) string {
	if item.fileRoot != nil {
		return item.fileRoot.Path
	}
	windows := strings.HasPrefix(cached.source, `\\`) || len(cached.source) > 2 && cached.source[1] == ':' && cached.source[0] != '/'
	if windows && !strings.Contains(item.Path, `\`) {
		return strings.TrimSuffix(cached.source, `\`) + `\` + strings.ReplaceAll(item.Path, "/", `\`)
	}
	return strings.TrimSuffix(cached.source, "/") + "/" + item.Path
}

// confirmFileRootVersions accepts each empty-path item only when the metadata
// cache shows that its snapshot recorded its native root as a single file, and
// marks it with that root. An empty selection means a whole-snapshot restore to
// both engines, so an item that isn't confirmed is refused exactly like any
// other missing path, and a folder source can never be restored whole from
// File History. When the snapshot is still being indexed the answer is the
// retryable 409 that browsing gives. It reports whether the request may go on;
// otherwise it has written the response.
func confirmFileRootVersions(w http.ResponseWriter, r *http.Request, db *sql.DB, repositoryID string, items []RestoreSelectionItem) bool {
	snapshotIDs := []string{}
	for _, item := range items {
		if item.Path == "" {
			snapshotIDs = append(snapshotIDs, item.SnapshotID)
		}
	}
	notReady := func() bool {
		writeCodedError(w, http.StatusConflict, "metadata_not_ready", "backup data is still being prepared")
		return false
	}
	authority, err := database.LoadMetadataReadAuthority(r.Context(), db, repositoryID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return false
	}
	fileRoots, err := database.MetadataSnapshotFileRootsForAuthority(r.Context(), db, authority, snapshotIDs)
	if errors.Is(err, database.ErrMetadataIndexingUnavailable) {
		return notReady()
	}
	if writeMetadataCacheProblem(w, db, db, repositoryID, err) {
		return false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return false
	}
	for index := range items {
		if items[index].Path != "" {
			continue
		}
		root, confirmed := fileRoots[items[index].SnapshotID][strings.TrimSpace(items[index].NativeRootID)]
		if !confirmed {
			// Only a snapshot the cache knows but hasn't indexed yet is worth
			// retrying. The ready check below reads no entries for it.
			ready, readyErr := database.ReadyMetadataSnapshotIDsForAuthority(r.Context(), db, authority, []string{items[index].SnapshotID})
			if readyErr == nil && !ready[items[index].SnapshotID] {
				var cached models.Snapshot
				cached, _, _, readyErr = database.ReadyMetadataSnapshotEntriesForAuthority(r.Context(), db, authority, items[index].SnapshotID, "")
				if readyErr == nil && cached.ID != "" {
					return notReady()
				}
			}
			if errors.Is(readyErr, database.ErrMetadataIndexingUnavailable) {
				return notReady()
			}
			if writeMetadataCacheProblem(w, db, db, repositoryID, readyErr) {
				return false
			}
			if readyErr != nil {
				writeError(w, http.StatusInternalServerError, readyErr)
				return false
			}
			badRequest(w, "every restore item needs a snapshotId and path")
			return false
		}
		items[index].fileRoot = &root
	}
	return true
}

func restoreSelection(db *sql.DB, runtimeManager *operationruntime.Manager, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		badRequest(w, "invalid method")
		return
	}

	var req RestoreSelectionRequest
	if err := decodeRequest(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	ownDestinations := 0
	for _, item := range req.Items {
		if item.TargetPath != "" {
			ownDestinations++
		}
	}
	if req.RepositoryID == "" || len(req.Items) == 0 || req.TargetPath == "" && ownDestinations == 0 {
		badRequest(w, "repositoryId, targetPath and at least one item are required")
		return
	}
	if ownDestinations != 0 && ownDestinations != len(req.Items) {
		badRequest(w, "either every restore item or none needs its own targetPath")
		return
	}
	if len(req.Items) > 100 {
		badRequest(w, "no more than 100 items can be restored at once")
		return
	}
	repoModel, err := repositoryByID(db, req.RepositoryID)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	normalized := make([]RestoreSelectionItem, len(req.Items))
	fileRootCandidates := false
	for index, item := range req.Items {
		snapshotID := item.SnapshotID
		if item.Content != nil {
			if item.Content.Kind != "snapshot" || item.Content.SnapshotID == "" ||
				snapshotID != "" && snapshotID != item.Content.SnapshotID {
				writeCodedError(w, http.StatusUnprocessableEntity, "unsupported_content_reference",
					"snapshot restore requires content {kind: \"snapshot\", snapshotId: ...}")
				return
			}
			snapshotID = item.Content.SnapshotID
		}
		// An empty path can only be a version of a single-file source, which
		// is always addressed by its exact native root. It stays a candidate
		// until confirmFileRootVersions has checked the cached entry.
		if item.Path == "" && snapshotID != "" && strings.TrimSpace(item.NativeRootID) != "" {
			normalized[index] = RestoreSelectionItem{SnapshotID: snapshotID, NativeRootID: item.NativeRootID, TargetPath: item.TargetPath}
			fileRootCandidates = true
			continue
		}
		path, pathErr := canonicalRestoreSelectionPath(item.Path)
		if snapshotID == "" || pathErr != nil {
			badRequest(w, "every restore item needs a snapshotId and path")
			return
		}
		normalized[index] = RestoreSelectionItem{SnapshotID: snapshotID, Path: path, NativeRootID: item.NativeRootID, TargetPath: item.TargetPath}
	}
	if fileRootCandidates && !confirmFileRootVersions(w, r, db, repoModel.ID, normalized) {
		return
	}
	manager, engineErr := resolveEngine(repoModel)
	if engineErr != nil {
		writeError(w, http.StatusBadRequest, engineErr)
		return
	}
	descriptor := manager.Descriptor()
	if descriptor.ID == "" {
		descriptor.ID = manager.ID()
	}
	for _, item := range normalized {
		options := engines.RestoreOptions{Destination: req.destination(item), Selection: item.Path, FileRootVersion: item.fileRoot != nil, ConflictMode: req.ConflictMode}
		if validationErr := engines.ValidateRestoreRequest(descriptor, options); validationErr != nil {
			writeRestoreRequestRefusal(w, validationErr)
			return
		}
		if item.fileRoot != nil {
			if validationErr := engines.ValidateFileRootVersionRestore(descriptor.ID, *item.fileRoot); validationErr != nil {
				writeRestoreRequestRefusal(w, validationErr)
				return
			}
		}
	}
	// These rules compare the items of one request, using the cached entry
	// types, so they sit here rather than in engines.ValidateRestoreRequest,
	// which checks one item without the database. The background run names the
	// items again from the same data.
	cached, cacheErr := cachedSelectionItems(r.Context(), db, repoModel, normalized)
	// The cache is briefly unreadable while the user deletes it, its vault is
	// removed, or the app shuts down, and a selected snapshot can still be
	// indexing. That is not a failure of this request: nothing has been queued
	// or restored, so answer the same retryable 409 that browsing gives and let
	// the user try again.
	if errors.Is(cacheErr, database.ErrMetadataIndexingUnavailable) || errors.Is(cacheErr, errSelectionSnapshotNotReady) {
		writeCodedError(w, http.StatusConflict, "metadata_not_ready", "backup data is still being prepared")
		return
	}
	if writeMetadataCacheProblem(w, db, db, repoModel.ID, cacheErr) {
		return
	}
	if cacheErr != nil {
		writeError(w, http.StatusInternalServerError, cacheErr)
		return
	}
	if selectionOverlaps(normalized, cached) {
		badRequest(w, "restore selection contains duplicate or overlapping paths")
		return
	}
	if _, nameErr := selectionRestoreNames(descriptor.ID, normalized, cached); nameErr != nil {
		writeCodedError(w, http.StatusUnprocessableEntity, "restic_same_name_files", nameErr.Error())
		return
	}
	if refuseWhilePasswordChangeUnfinished(w, db, repoModel.ID) {
		return
	}
	title := fmt.Sprintf("Restore %d selected items", len(req.Items))
	operationID, err := startTrackedOperation(db, runtimeManager, database.QueuedOperation{
		Kind: "restore", Title: title, RepositoryID: repoModel.ID,
	}, func(operationID, status string) func() {
		return prepareOperationNotification(db, operationID, "restore", title, status, len(req.Items))
	}, func(op *trackedOperation) {
		restoreSelectionInBackground(op, repoModel, req, normalized)
	})
	if err != nil {
		writeTrackedStartError(w, err)
		return
	}
	// The response carries only the operation ID. The per-item results are in
	// the operation's log (read through /api/operations/output) once it
	// finishes, because the work outlives this request.
	writeTrackedOperationStarted(w, operationID)
}

// destination is the folder an item is restored to.
func (req RestoreSelectionRequest) destination(item RestoreSelectionItem) string {
	if item.TargetPath != "" {
		return item.TargetPath
	}
	return req.TargetPath
}

// restoreSelectionInBackground restores each selected item with its own native
// restore, under one vault lock and one operation record.
func restoreSelectionInBackground(op *trackedOperation, repoModel models.Repository, req RestoreSelectionRequest, normalized []RestoreSelectionItem) {
	db := op.db
	releaseMetadataDeferral, err := deferMetadataSyncForRestore(op.ctx, db, repoModel)
	if err != nil {
		op.notStarted(err)
		return
	}
	defer releaseMetadataDeferral()
	unlock, err := op.waitForVault(repoModel.ID)
	if err != nil {
		op.notStarted(err)
		return
	}
	defer unlock()
	if err := op.activate(); err != nil {
		op.fail(fmt.Errorf("start restore: %w", err))
		return
	}
	repoModel, err = admitPersistedRepository(op.ctx, db, repoModel)
	if err != nil {
		op.fail(err)
		return
	}
	manager, err := resolveEngine(repoModel)
	if err != nil {
		op.fail(err)
		return
	}
	snapshotIDs := make([]string, 0, len(normalized))
	for _, item := range normalized {
		snapshotIDs = append(snapshotIDs, item.SnapshotID)
	}
	authority, authorityErr := database.LoadMetadataReadAuthority(op.ctx, db, repoModel.ID)
	if authorityErr != nil {
		op.fail(authorityErr)
		return
	}
	visibleSnapshots, visibilityErr := visibleCachedRestoreSnapshots(op.ctx, db, repoModel, authority, snapshotIDs)
	if visibilityErr != nil {
		op.fail(visibilityErr)
		return
	}
	// One root per item, by position: two single-file sources of one Restic
	// snapshot share the snapshot ID and the empty path, so neither can key it.
	nativeRoots := make([]models.SnapshotSourceRoot, len(normalized))
	for index, item := range normalized {
		root, rootErr := exactRestoreNativeRoot(visibleSnapshots[item.SnapshotID], item.NativeRootID, true)
		if rootErr != nil {
			op.fail(rootErr)
			return
		}
		nativeRoots[index] = root
	}
	operationCtx, closeCancelGate := op.ctx, op.closeGate

	cached, cacheErr := cachedSelectionItems(op.ctx, db, repoModel, normalized)
	if cacheErr != nil {
		op.fail(cacheErr)
		return
	}
	names, nameErr := selectionRestoreNames(manager.ID(), normalized, cached)
	if nameErr != nil {
		op.fail(nameErr)
		return
	}
	attempted, restored, failed, notAttempted, orchestrationFailed, completedWithIssues := 0, 0, 0, 0, 0, 0
	results := make([]RestoreSelectionItemResult, 0, len(normalized))
	stopReason := ""
	cancellationInterrupted := false
	// itemErrors keeps each item's error for the operation's cause (see the
	// end of this function).
	var itemErrors []error
	for itemIndex, item := range normalized {
		if stopReason != "" || operationCtx.Err() != nil {
			closeCancelGate()
			notAttempted++
			reason := stopReason
			if reason == "" {
				reason = "not attempted because the restore request was cancelled"
				cancellationInterrupted = true
			}
			results = append(results, RestoreSelectionItemResult{
				SnapshotID: item.SnapshotID, Path: item.Path, TargetPath: item.TargetPath, Domain: "orchestration", Status: "not_attempted",
				Error: reason,
			})
			continue
		}
		destination := req.destination(item)
		if destinationErr := engines.CreateRestoreDestination(destination); destinationErr != nil {
			// Only the items that go to this folder fail. The next item can have
			// another destination, so unlike an engine that can't be prepared
			// this doesn't stop the request.
			failed++
			orchestrationFailed++
			itemErrors = append(itemErrors, destinationErr)
			results = append(results, RestoreSelectionItemResult{
				SnapshotID: item.SnapshotID, Path: item.Path, TargetPath: item.TargetPath, Domain: "orchestration", Status: "failed",
				Error: engines.ErrRestoreDestinationNotCreated.Error(), NativeStatus: "not_attempted",
				OrchestrationStatus: "failed", OrchestrationError: destinationErr.Error(),
			})
			continue
		}
		destinationNotices, destinationRelative := "", names[itemIndex]
		options := engines.RestoreOptions{Destination: destination, DestinationName: names[itemIndex],
			Selection: item.Path, SelectionIsFolder: cached[itemIndex].isDir,
			ReportDestination: func(relative, notice string) {
				destinationRelative = relative
				destinationNotices += notice + "\n"
			},
			NativeRoot: nativeRoots[itemIndex], FileRootVersion: item.fileRoot != nil, ConflictMode: req.ConflictMode}
		nativeContext := command.ContextWithFinalCancellationAdmission(operationCtx)
		output, restoreErr := manager.Restore(nativeContext, repoModel, item.SnapshotID, options)
		operationStatus, processStarted, _, nativeStageErr, followupErr, stageKnown :=
			engines.RequestedOperationOutcome(restoreErr)
		// The engine reports any context error as interrupted, including an
		// internal deadline such as a local rclone preparation command's time
		// limit. Only this request's own cancel or shutdown makes the item (and
		// the request) interrupted; an internal timeout is handled as the
		// preparation or native failure it is, so the request still fails and
		// notifies, the same way a whole restore does.
		ownCancel := stageKnown && operationStatus == engines.RequestedOperationInterrupted &&
			operationruntime.TerminalStatus(operationCtx, restoreErr) == "interrupted"
		if itemIndex == len(normalized)-1 || operationCtx.Err() != nil || ownCancel {
			// The last requested restore child has returned, or cancellation means no
			// later selection will run. Close the cancel gate before per-item
			// bookkeeping so a late cancel request cannot change results the engine has
			// already reported.
			closeCancelGate()
		}
		result := RestoreSelectionItemResult{
			SnapshotID: item.SnapshotID, Path: item.Path, TargetPath: item.TargetPath, DestinationRelative: destinationRelative,
			Domain: "native", Status: "restored", Output: destinationNotices + output,
			NativeStatus: "restored", NativeOutput: output,
		}
		if engines.RestoreReportedErrors(restoreErr) {
			// The engine finished this item and reported that some of its files
			// failed. That is neither "restored" nor "failed": the item is
			// completed with issues, and so is the whole request.
			//
			// nativeStatus still says exactly how the engine exited, using the
			// same values as every other item: Restic ends such a restore with
			// exit code 1, so it is "failed" with that exit as the native error;
			// Kopia (run with --ignore-errors) exits 0, so it is "restored". Only
			// the item status carries the completed-with-issues meaning. Don't
			// add a separate native value for this case.
			attempted++
			completedWithIssues++
			result.Status = "completed_with_issues"
			result.Error = restoreErr.Error()
			if stageKnown && operationStatus == engines.RequestedOperationFailed {
				result.NativeStatus = "failed"
				result.NativeError = result.Error
				if nativeStageErr != nil {
					result.NativeError = nativeStageErr.Error()
				}
			}
			// A later Replicaro step (for example rclone session cleanup) can
			// still fail after the engine reported. It is kept as its own fact.
			if stageKnown && followupErr != nil {
				orchestrationFailed++
				result.OrchestrationStatus = "failed"
				result.OrchestrationError = followupErr.Error()
			}
		} else if restoreErr != nil {
			itemErrors = append(itemErrors, restoreErr)
			orchestrationErrors := make([]string, 0, 1)
			if followupErr != nil {
				orchestrationErrors = append(orchestrationErrors, followupErr.Error())
			}
			orchestrationError := strings.Join(orchestrationErrors, "\n")
			if stageKnown && operationStatus == engines.RequestedOperationSucceeded && engines.RestoreOutcomeIsUnknown(restoreErr) {
				// Kopia exited 0 but its summary could not be read, so nothing
				// shows what this item restored. The native status keeps the
				// exit-0 success, but the item is failed and is not counted as
				// restored, so it can never lift the request to success or
				// completed_with_issues on its own (see
				// engines.RestoreOutcomeUnknown).
				attempted++
				failed++
				orchestrationFailed++
				result.Domain = "orchestration"
				result.Status = "failed"
				result.Error = restoreErr.Error()
				result.NativeStatus = "restored"
				result.OrchestrationStatus = "failed"
				result.OrchestrationError = orchestrationError
				results = append(results, result)
				continue
			}
			if stageKnown && operationStatus == engines.RequestedOperationSucceeded {
				attempted++
				restored++
				failed++
				orchestrationFailed++
				result.Domain = "orchestration"
				result.Status = "failed"
				result.NativeStatus = "restored"
				result.NativeOutput = output
				result.OrchestrationStatus = "failed"
				result.OrchestrationError = orchestrationError
				if result.OrchestrationError == "" {
					result.OrchestrationError = "native restore succeeded but its orchestration follow-up failed"
				}
				results = append(results, result)
				continue
			}
			if stageKnown && (operationStatus == engines.RequestedOperationNotStarted ||
				operationStatus == engines.RequestedOperationInterrupted && !processStarted) {
				notAttempted++
				orchestrationFailed++
				result.Domain = "orchestration"
				result.Status = "not_attempted"
				// For a preparation failure this is the engine's generic text, or
				// a reason it considers safe to show, such as a wrong password.
				result.Error = restoreErr.Error()
				result.NativeStatus = "not_attempted"
				result.NativeOutput = ""
				result.NativeError = ""
				result.OrchestrationStatus = "failed"
				result.OrchestrationError = "native engine preparation failed; requested native restore was not started"
				if ownCancel {
					cancellationInterrupted = true
					stopReason = "not attempted because the restore request was cancelled"
				} else {
					stopReason = "not attempted because native engine preparation failed"
				}
			} else if errors.Is(restoreErr, storageavailability.ErrRepositoryStorageUnavailable) {
				failed++
				orchestrationFailed++
				result.Domain = "orchestration"
				result.Status = "failed"
				result.Error = restoreErr.Error()
				result.NativeStatus = "not_attempted"
				result.NativeOutput = ""
				result.NativeError = ""
				result.OrchestrationStatus = "failed"
				result.OrchestrationError = result.Error
				stopReason = "not attempted because repository storage became unavailable"
			} else {
				attempted++
				result.Status = "failed"
				result.Error = restoreErr.Error()
				result.NativeStatus = "failed"
				result.NativeError = result.Error
				if stageKnown && nativeStageErr != nil {
					result.Error = nativeStageErr.Error()
					result.NativeError = result.Error
				}
				if ownCancel {
					result.Status = "interrupted"
					result.NativeStatus = "interrupted"
					cancellationInterrupted = true
					stopReason = "not attempted because the restore request was cancelled"
				} else {
					failed++
				}
			}
			// Native failure or interruption and wrapper follow-up failure are
			// independent facts. Preserve both in the per-item result instead of
			// allowing native status classification to discard the follow-up.
			if stageKnown && processStarted && orchestrationError != "" {
				if result.OrchestrationStatus != "failed" {
					orchestrationFailed++
				}
				result.OrchestrationStatus = "failed"
				if result.OrchestrationError == "" {
					result.OrchestrationError = orchestrationError
				} else {
					result.OrchestrationError += "\n" + orchestrationError
				}
			}
		} else {
			attempted++
			restored++
		}
		results = append(results, result)
	}
	// Every item is its own native restore, so the request as a whole is:
	//   - success when every item was restored with nothing left over;
	//   - failed when no item was restored (restored counts items whose native
	//     restore succeeded, including ones whose follow-up then failed, but not
	//     a Kopia exit 0 whose summary could not be read);
	//   - completed_with_issues otherwise: some items restored and some failed or
	//     were not attempted, an item's engine reported completed with errors,
	//     or an item was restored but a Replicaro follow-up failed.
	// Items skipped because of a cancel make the whole request interrupted
	// below, which takes precedence.
	status := "success"
	if restored == 0 && completedWithIssues == 0 {
		status = "failed"
	} else if failed > 0 || orchestrationFailed > 0 || notAttempted > 0 || completedWithIssues > 0 {
		status = "completed_with_issues"
	}
	encoded, _ := json.Marshal(map[string]any{"attempted": attempted, "restored": restored, "failed": failed, "orchestrationFailed": orchestrationFailed, "notAttempted": notAttempted, "completedWithIssues": completedWithIssues, "items": results})
	operationOutput := string(encoded)
	persistedStatus := status
	if cancellationInterrupted {
		persistedStatus = "interrupted"
	}
	closeCancelGate()
	// A failed request passes its item errors as the cause, like a whole
	// restore passes its one error, so a conclusive reconnect error found while
	// preparing the items saves the vault as needing a reconnect
	// (vaultreconnect.RecordOperationResult). Only a failed request does: in
	// any other outcome at least one item reached the vault. The joined errors
	// are only classified there; the saved output above is unchanged.
	var cause error
	if persistedStatus == "failed" {
		cause = errors.Join(itemErrors...)
	}
	op.finishWithCause(persistedStatus, operationOutput, cause)
}
