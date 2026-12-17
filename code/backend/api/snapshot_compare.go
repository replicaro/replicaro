package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/local/replicaro/command"
	"github.com/local/replicaro/database"
	"github.com/local/replicaro/engines"
	"github.com/local/replicaro/models"
	"github.com/local/replicaro/operationruntime"
	"github.com/local/replicaro/repositoryadmission"
	"github.com/local/replicaro/storageavailability"
	"github.com/local/replicaro/vaultlock"
	"github.com/local/replicaro/vaultreconnect"
)

// snapshotComparePath compares two backups of one source with the engine's
// own diff and answers with everything that differs. The engine says what
// differs; the sizes, dates, permissions and types shown next to each path
// come from the indexed listing of those two backups.
//
// Like a download, the comparison runs inside its request and holds the vault
// lock for itself: a busy vault refuses it at once, and a backup that becomes
// due meanwhile waits for it. It ends when the page closes the request or the
// application stops. It is only a look at the vault, so there is no operation
// record, nothing is saved, and it isn't in Active now.
const snapshotComparePath = "/api/snapshots/compare"

// compareSnapshotsNative runs the engine's comparison; tests replace it.
var compareSnapshotsNative = engines.CompareSnapshots

var (
	errCompareNotFound    = errors.New("the backup was not found")
	errCompareNotReady    = errors.New("backup data is still being prepared")
	errCompareUnrelated   = errors.New("only two backups of the same source can be compared")
	errCompareOrder       = errors.New("the older backup must come first")
	errCompareKopiaFile   = errors.New("Kopia can't compare backups of a single file")
	errCompareVaultBusy   = errors.New("vault is busy with another operation")
	errCompareReconnect   = errors.New("the vault must be reconnected")
	errCompareReplaced    = errors.New("the page started another comparison")
	errCompareStorageGone = errors.New("the vault's storage is unavailable")
	errCompareListingGaps = errors.New("the comparison names files the indexed listing doesn't have")
)

type snapshotCompareRequest struct {
	RepositoryID    string `json:"repositoryId"`
	OlderSnapshotID string `json:"olderSnapshotId"`
	NewerSnapshotID string `json:"newerSnapshotId"`
	// PageID is any text that is unique to the open page. A page shows one
	// comparison at a time, so a new request with the same PageID ends the
	// page's earlier comparison and takes the vault after it. Without it,
	// choosing another backup could find the vault still held by the comparison
	// that the page has just cancelled, whose engine is still shutting down.
	PageID string `json:"pageId"`
}

// snapshotCompareSide is what one backup holds at a path. The size is empty
// for a folder. File marks a regular file, the only kind that can be restored
// or downloaded by itself.
type snapshotCompareSide struct {
	Size     string `json:"size,omitempty"`
	Modified int64  `json:"modified,omitempty"`
	Mode     string `json:"mode,omitempty"`
	IsDir    bool   `json:"isDir,omitempty"`
	File     bool   `json:"file,omitempty"`
}

// The changes a row can name. "dateAndPermissions" is one row, not two.
const (
	compareAdded              = "added"
	compareRemoved            = "removed"
	compareChanged            = "changed"
	compareDate               = "date"
	comparePermissions        = "permissions"
	compareDateAndPermissions = "dateAndPermissions"
)

// snapshotCompareRow leaves out the side that doesn't have the path. Mode is
// only sent on rows about permissions, which keeps a large answer small.
type snapshotCompareRow struct {
	Path   string               `json:"path"`
	Change string               `json:"change"`
	Older  *snapshotCompareSide `json:"older,omitempty"`
	Newer  *snapshotCompareSide `json:"newer,omitempty"`
}

// snapshotCompareGroup identifies the source a backup is a backup of: the job,
// the computer and the native source paths. Two backups can be compared when
// they have the same one. Restic records real paths, so after a job's source
// was moved its older backups have other paths in the vault, and a comparison
// across the move would show everything as removed and added. A backup without
// a job marker is grouped by computer and paths alone. Empty means the backup
// can't be compared: its paths are only clear with a single native root.
func snapshotCompareGroup(snapshot models.Snapshot) string {
	if len(snapshot.SourceRoots) != 1 {
		return ""
	}
	root := snapshot.SourceRoots[0]
	job, computer := "", "client:"+snapshot.PresentationClientUUID
	if snapshot.OwnershipMarker.Status == models.SnapshotOwnershipValid {
		job = snapshot.OwnershipMarker.JobID
	}
	if snapshot.PresentationClientUUID == "" {
		computer = "native:" + root.User + "@" + root.Host
	}
	paths := slices.Clone(snapshot.NativeSourcePaths)
	slices.Sort(paths)
	raw, err := json.Marshal([]any{job, computer, root.Path, slices.Compact(paths)})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// snapshotComparisons remembers which comparison each page has running, only
// in memory and only until it ends.
type snapshotComparisons struct {
	mu      sync.Mutex
	running map[string]runningSnapshotComparison
}

type runningSnapshotComparison struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// begin ends the page's earlier comparison, waits until it has let go of the
// vault, and registers the new one. The returned function ends the
// registration and must be called last.
func (comparisons *snapshotComparisons) begin(ctx context.Context, pageID string) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	if pageID == "" {
		return ctx, cancel, nil
	}
	for {
		comparisons.mu.Lock()
		earlier, exists := comparisons.running[pageID]
		if !exists {
			current := runningSnapshotComparison{cancel: cancel, done: make(chan struct{})}
			comparisons.running[pageID] = current
			comparisons.mu.Unlock()
			return ctx, func() {
				cancel()
				comparisons.mu.Lock()
				delete(comparisons.running, pageID)
				comparisons.mu.Unlock()
				close(current.done)
			}, nil
		}
		comparisons.mu.Unlock()
		earlier.cancel()
		select {
		case <-earlier.done:
		case <-ctx.Done():
			cancel()
			return nil, nil, ctx.Err()
		}
	}
}

func registerSnapshotCompareHandler(mux *http.ServeMux, db *sql.DB, runtimeManager *operationruntime.Manager) {
	comparisons := &snapshotComparisons{running: map[string]runningSnapshotComparison{}}
	handle(mux, snapshotComparePath, func(w http.ResponseWriter, r *http.Request) {
		compareSnapshots(db, runtimeManager, comparisons, w, r)
	})
}

// checkSnapshotComparison makes the checks that come before the engine runs,
// and again under the vault lock: both backups are indexed and visible to this
// vault profile, they are backups of the same source, and the older one is
// named first, since both engines describe the way from the first to the
// second.
func checkSnapshotComparison(ctx context.Context, db *sql.DB, authority database.MetadataReadAuthority, repo models.Repository, request snapshotCompareRequest) (older, newer models.Snapshot, err error) {
	knownJobs, err := database.JobIDsForRepository(db, repo.ID)
	if err != nil {
		return older, newer, err
	}
	cached, err := database.ListMetadataSnapshotsForAuthority(ctx, db, authority)
	if err != nil {
		return older, newer, err
	}
	for _, snapshot := range cached {
		if models.PresentSnapshot(snapshot, repo, knownJobs).Presentation == models.SnapshotPresentationHidden {
			continue
		}
		switch snapshot.ID {
		case request.OlderSnapshotID:
			older = snapshot
		case request.NewerSnapshotID:
			newer = snapshot
		}
	}
	if older.ID == "" || newer.ID == "" {
		return older, newer, errCompareNotFound
	}
	if group := snapshotCompareGroup(older); group == "" || group != snapshotCompareGroup(newer) {
		return older, newer, errCompareUnrelated
	}
	olderTime, olderErr := time.Parse(time.RFC3339, older.Timestamp)
	newerTime, newerErr := time.Parse(time.RFC3339, newer.Timestamp)
	if olderErr != nil || newerErr != nil || olderTime.After(newerTime) {
		return older, newer, errCompareOrder
	}
	ready, err := database.ReadyMetadataSnapshotsForAuthority(ctx, db, authority, []string{older.ID, newer.ID})
	if err != nil {
		return older, newer, err
	}
	if len(ready) != 2 {
		return older, newer, errCompareNotReady
	}
	if repo.Engine == engines.KopiaID && (older.NativeRootType == "f" || newer.NativeRootType == "f") {
		return older, newer, errCompareKopiaFile
	}
	return older, newer, nil
}

// writeSnapshotCompareError answers a comparison that gave no result. The
// engine's own error text can hold paths, repository details and, for Kopia,
// parts of its debug log. It stays here: the page gets a code and shows its
// own text.
func writeSnapshotCompareError(w http.ResponseWriter, db *sql.DB, err error) {
	var unreadable *command.OutputProcessingFailure
	var storageFailure *storageavailability.RepositoryStorageFailureError
	switch {
	case errors.Is(err, errCompareNotFound):
		writeCodedError(w, http.StatusNotFound, "compare_not_found", errCompareNotFound.Error())
	case errors.Is(err, errCompareUnrelated), errors.Is(err, errCompareOrder):
		writeCodedError(w, http.StatusUnprocessableEntity, "compare_not_comparable", err.Error())
	case errors.Is(err, errCompareKopiaFile):
		writeCodedError(w, http.StatusUnprocessableEntity, "compare_kopia_file", errCompareKopiaFile.Error())
	case errors.Is(err, errCompareNotReady), errors.Is(err, database.ErrMetadataIndexingUnavailable):
		writeCodedError(w, http.StatusConflict, "metadata_not_ready", errCompareNotReady.Error())
	case errors.Is(err, errCompareVaultBusy):
		writeCodedError(w, http.StatusConflict, "vault_busy", errCompareVaultBusy.Error())
	case errors.Is(err, errCompareReplaced):
		writeCodedError(w, http.StatusConflict, "compare_replaced", errCompareReplaced.Error())
	case repositoryadmission.IsUnavailable(err), errors.As(err, &storageFailure):
		// A disconnected drive or share, a vault folder that is gone from a
		// connected one, a different drive at the vault's path, or a storage
		// check that failed: no engine ran, so this isn't an engine error.
		writeCodedError(w, http.StatusConflict, "vault_unavailable", errCompareStorageGone.Error())
	case vaultreconnect.Conclusive(err):
		// Another computer took over this vault's profile, or the vault password
		// was changed there. The checks before the engine found that, so this
		// isn't an engine error either. The error itself can name the other
		// computer. The vault card's saved reconnect state isn't set here: only
		// recorded operations and the background workers do that.
		writeCodedError(w, http.StatusConflict, "vault_reconnect_required", errCompareReconnect.Error())
	case writeVaultWorkRefusal(w, err):
	case errors.Is(err, errCompareListingGaps):
		writeSnapshotCompareFailure(w, db, errCompareListingGaps.Error())
	case errors.As(err, &unreadable):
		writeSnapshotCompareFailure(w, db, "the engine's output could not be read completely")
	default:
		writeSnapshotCompareFailure(w, db, "the engine did not finish the comparison")
	}
}

// writeSnapshotCompareFailure answers a comparison the engine couldn't give a
// result for. The page itself shows the failure and offers to try again, so it
// is marked as expected: an error row would also leave an issue on the
// dashboard and in the tray, although no backup is affected. The support report
// still gets the reason, which is always one of the fixed texts above.
func writeSnapshotCompareFailure(w http.ResponseWriter, db *sql.DB, reason string) {
	message := "the backups could not be compared: " + reason
	markSupportResponseError(w, errors.New(message), true)
	_ = database.LogSupport(db, message)
	writeCodedError(w, http.StatusInternalServerError, "compare_failed", message)
}

func compareSnapshots(db *sql.DB, runtimeManager *operationruntime.Manager, comparisons *snapshotComparisons, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		badRequest(w, "invalid method")
		return
	}
	var request snapshotCompareRequest
	if err := decodeRequest(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if request.RepositoryID == "" || request.OlderSnapshotID == "" || request.NewerSnapshotID == "" {
		badRequest(w, "repositoryId, olderSnapshotId and newerSnapshotId are required")
		return
	}
	if len(request.PageID) > 128 {
		badRequest(w, "pageId is too long")
		return
	}
	if request.OlderSnapshotID == request.NewerSnapshotID {
		badRequest(w, "a backup can't be compared with itself")
		return
	}
	repo, err := repositoryByID(db, request.RepositoryID)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	if refuseWhilePasswordChangeUnfinished(w, db, repo.ID) {
		return
	}
	if err := database.RequireVaultNotBeingRemoved(db, repo.ID); err != nil {
		writeSnapshotCompareError(w, db, err)
		return
	}
	authority, err := database.LoadMetadataReadAuthority(r.Context(), db, repo.ID)
	if err != nil {
		writeError(w, lookupFailureStatus(err), err)
		return
	}
	if _, _, err := checkSnapshotComparison(r.Context(), db, authority, repo, request); err != nil {
		if !writeMetadataCacheProblem(w, db, db, repo.ID, err) {
			writeSnapshotCompareError(w, db, err)
		}
		return
	}
	lifetime, done, err := runtimeManager.BeginBackground()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	defer done()
	ctx, end, err := comparisons.begin(r.Context(), request.PageID)
	if err != nil {
		// The page's request already ended.
		return
	}
	defer end()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(lifetime, stop)()

	rows, err := runSnapshotComparison(ctx, db, authority, repo, request)
	switch {
	case err == nil:
		writeJSON(w, map[string]any{"changes": rows})
	case r.Context().Err() != nil:
		// The page closed the request; nobody reads an answer.
	case lifetime.Err() != nil:
		// Ended on purpose like a cancelled one, so it leaves no error row.
		markSupportResponseError(w, errDownloadAppStopping, true)
		writeError(w, http.StatusServiceUnavailable, errDownloadAppStopping)
	case ctx.Err() != nil:
		// The page's next comparison ended this one, and the server hasn't
		// noticed yet that the page has closed this request.
		writeSnapshotCompareError(w, db, errCompareReplaced)
	case writeMetadataCacheProblem(w, db, db, repo.ID, err):
	case errors.Is(err, database.ErrVaultPasswordChangeRecoveryRequired):
		writeError(w, http.StatusConflict, err)
	default:
		writeSnapshotCompareError(w, db, err)
	}
}

// runSnapshotComparison holds the vault lock from its checks until the engine
// has exited, and lets go of it on every way out, panics included: net/http
// recovers a handler's panic and the application keeps running, so a lock left
// held would block the vault until a restart.
func runSnapshotComparison(ctx context.Context, db *sql.DB, authority database.MetadataReadAuthority, repo models.Repository, request snapshotCompareRequest) ([]snapshotCompareRow, error) {
	unlock, ok, err := vaultlock.YieldLowPriorityAndTryExclusiveContext(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errCompareVaultBusy
	}
	release := sync.OnceFunc(unlock)
	defer release()
	if err := database.RequireVaultNotBeingRemoved(db, repo.ID); err != nil {
		return nil, err
	}
	if err := database.RequireNoPrecommitVaultPasswordChange(db, repo.ID); err != nil {
		return nil, err
	}
	repo, err = admitPersistedRepository(ctx, db, repo)
	if err != nil {
		return nil, err
	}
	engine, err := resolveEngine(repo)
	if err != nil {
		return nil, err
	}
	older, newer, err := checkSnapshotComparison(ctx, db, authority, repo, request)
	if err != nil {
		return nil, err
	}
	if err := engines.AutoUnlockRestic(ctx, engine, repo); err != nil {
		return nil, err
	}
	changes, err := compareSnapshotsNative(ctx, engine, repo, older, newer)
	if err != nil {
		return nil, err
	}
	// The rest only reads the index, so a waiting backup can start.
	release()
	paths := make([]string, len(changes))
	for index, change := range changes {
		paths[index] = change.Path
	}
	olderEntries, olderReady, err := database.ReadyMetadataSnapshotEntriesAtPathsForAuthority(ctx, db, authority, older.ID, paths)
	if err != nil {
		return nil, err
	}
	newerEntries, newerReady, err := database.ReadyMetadataSnapshotEntriesAtPathsForAuthority(ctx, db, authority, newer.ID, paths)
	if err != nil {
		return nil, err
	}
	if !olderReady || !newerReady {
		return nil, errCompareNotReady
	}
	return snapshotCompareRows(repo.Engine, changes, olderEntries, newerEntries)
}

// snapshotCompareRows turns the engine's answer into rows, sorted by path with
// a folder right before its contents. Which paths changed is only ever the
// engine's word; the listing adds the details and tells what a change of
// metadata was. Two things the engines report are left out:
//   - A change of metadata that is neither the date (in whole seconds) nor the
//     permissions, such as the owner, the inode or the time of the last
//     metadata change. Replicaro has nothing to show for it.
//   - A folder's date that says nothing about the folder itself. For Restic
//     that is the date of a folder with something directly in it added,
//     removed or changed. For Kopia it is every folder's date: Kopia stores the
//     newest date found anywhere below a folder instead of the folder's own, so
//     every folder above a touched file would be listed. A folder's permissions
//     are its own with both engines.
//
// Restic calls a symlink with another target a change of metadata, and doesn't
// say that it was the target. A link gets another target by being made again,
// which gives it a new date, so a new date on something that is neither a file
// nor a folder is listed as changed. A new target with the old date can't be
// told from a new owner, and isn't listed. Kopia compares the target itself, so
// there only the date changed.
//
// Every path must be in the listing of the side the engine says has it.
// Otherwise the two don't describe the same backup, and a row with made-up
// blanks would be shown as fact, so the comparison fails instead.
func snapshotCompareRows(engine string, changes []engines.SnapshotChange, older, newer map[string]models.SnapshotEntry) ([]snapshotCompareRow, error) {
	madeAgain := func(path string) bool {
		before, after := older[path], newer[path]
		return engine == engines.ResticID && before.Modified != after.Modified && snapshotCompareType(after) == "other"
	}
	contentsChanged := map[string]bool{}
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		// Two names that the engine prints the same way, such as names that
		// aren't valid UTF-8, can't be told apart.
		if seen[change.Path] {
			return nil, errCompareListingGaps
		}
		seen[change.Path] = true
		switch change.Kind {
		case engines.SnapshotChangeAdded, engines.SnapshotChangeRemoved, engines.SnapshotChangeChanged:
			contentsChanged[snapshotCompareParent(change.Path)] = true
		case engines.SnapshotChangeMetadata:
			if madeAgain(change.Path) {
				contentsChanged[snapshotCompareParent(change.Path)] = true
			}
		}
	}
	rows := make([]snapshotCompareRow, 0, len(changes))
	for _, change := range changes {
		before, inOlder := older[change.Path]
		after, inNewer := newer[change.Path]
		if change.Path == "" {
			// The source itself is indexed only when it is a file. A source folder
			// isn't listed as a row; its contents are.
			if !inOlder && !inNewer {
				continue
			}
			if !inOlder {
				before, inOlder = models.SnapshotEntry{IsDir: true}, true
			}
			if !inNewer {
				after, inNewer = models.SnapshotEntry{IsDir: true}, true
			}
		}
		needsOlder, needsNewer := change.Kind != engines.SnapshotChangeAdded, change.Kind != engines.SnapshotChangeRemoved
		if (needsOlder && !inOlder) || (needsNewer && !inNewer) {
			return nil, errCompareListingGaps
		}
		row := snapshotCompareRow{Path: change.Path}
		folder := before.IsDir && after.IsDir
		date, permissions := before.Modified != after.Modified, before.Mode != after.Mode
		if folder && (engine == engines.KopiaID || contentsChanged[change.Path]) {
			date = false
		}
		switch {
		case change.Kind == engines.SnapshotChangeAdded:
			row.Change = compareAdded
		case change.Kind == engines.SnapshotChangeRemoved:
			row.Change = compareRemoved
		case change.Kind == engines.SnapshotChangeChanged,
			change.Kind == engines.SnapshotChangeDiffers && !folder,
			// Kopia compares what is stored, and a link is stored as its target's
			// name: a file that became a link to what the file said has the same
			// contents.
			snapshotCompareType(before) != snapshotCompareType(after),
			madeAgain(change.Path):
			row.Change = compareChanged
		case date && permissions:
			row.Change = compareDateAndPermissions
		case date:
			row.Change = compareDate
		case permissions:
			row.Change = comparePermissions
		default:
			continue
		}
		showMode := row.Change == comparePermissions || row.Change == compareDateAndPermissions
		if needsOlder {
			row.Older = compareSide(before, showMode)
		}
		if needsNewer {
			row.Newer = compareSide(after, showMode)
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(left, right snapshotCompareRow) int { return compareSnapshotPaths(left.Path, right.Path) })
	return rows, nil
}

func compareSide(entry models.SnapshotEntry, showMode bool) *snapshotCompareSide {
	side := &snapshotCompareSide{Modified: entry.Modified, IsDir: entry.IsDir, File: !entry.IsDir && models.RegularFileMode(entry.Mode)}
	if !entry.IsDir {
		side.Size = displaySizeText(entry.Size)
	}
	if showMode {
		side.Mode = entry.Mode
	}
	return side
}

// snapshotCompareType tells files, folders and everything else (links,
// devices, pipes) apart. Mode texts can't simply be compared by their first
// letter, because a file that became setuid starts with another one too.
func snapshotCompareType(entry models.SnapshotEntry) string {
	switch {
	case entry.IsDir:
		return "folder"
	case models.RegularFileMode(entry.Mode):
		return "file"
	}
	return "other"
}

// snapshotCompareParent returns the folder a path is in, "" for the source.
func snapshotCompareParent(path string) string {
	if index := strings.LastIndexByte(path, '/'); index >= 0 {
		return path[:index]
	}
	return ""
}

// compareSnapshotPaths orders paths component by component, so everything in
// "a" comes before "a b", although a space sorts before a slash.
func compareSnapshotPaths(left, right string) int {
	for {
		leftName, leftRest, leftMore := strings.Cut(left, "/")
		rightName, rightRest, rightMore := strings.Cut(right, "/")
		if order := cmp.Compare(leftName, rightName); order != 0 {
			return order
		}
		if !leftMore || !rightMore {
			return cmp.Compare(len(left), len(right))
		}
		left, right = leftRest, rightRest
	}
}
