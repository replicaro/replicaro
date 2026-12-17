package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/local/replicaro/database"
	"github.com/local/replicaro/models"
)

// ScheduleOutdatedCacheRebuilds starts indexing each vault whose metadata
// cache was written in a cache schema that is never migrated (1 to 6), once,
// when Replicaro starts. Such a cache can't be read (it lacks the facts File
// History versions need), and waiting for someone to open File History would
// leave the whole re-index for that moment. It is the one case where startup
// begins remote indexing on its own; a vault with a current cache, a version 7
// cache (migrated in place when it is first opened), or none at all is left
// alone, and it uses the ordinary queue, locking, deferral and global slots
// like any other refresh.
//
// The old cache is removed here, from its header alone, before the refresh is
// queued (see database.DiscardOutdatedMetadataCache), whatever vault it was
// bound to. So the next start finds nothing outdated even when this refresh
// never opened the cache: a vault that can't be reached right now, or whose
// indexing is interrupted, continues on its next use like any vault whose
// cache is missing.
//
// Call it after StartContext and before the API starts taking requests, so no
// cache is open while the old files are removed.
func ScheduleOutdatedCacheRebuilds(db *sql.DB) {
	repos, err := database.ListRepositories(db)
	if err != nil {
		log.Printf("check for File History caches of an older version: %v", err)
		return
	}
	for _, repo := range repos {
		discarded, err := database.DiscardOutdatedMetadataCache(db, repo.ID)
		if err != nil {
			log.Printf("check the File History cache of vault %s (%s): %v", repo.Name, repo.ID, err)
			continue
		}
		if !discarded {
			continue
		}
		log.Printf("vault %s (%s): the File History cache was written by an older version and is being rebuilt from the vault", repo.Name, repo.ID)
		scheduleRepositorySync(db, syncRequest{repository: repo, intent: intentHeaders}, false)
	}
}

// metadataCacheResetDrainWait bounds how long "Delete cache and reindex"
// waits for the vault's running indexing to stop.
var metadataCacheResetDrainWait = 30 * time.Second

// ResetRepositoryCache is the user's "Delete cache and reindex" for one
// vault. It pauses the vault's indexing and waits for running indexing to
// stop, as a restore does, then lets database.ResetMetadataCache check the
// cache again and delete it only when it still can't be used. After a delete
// it queues the vault's complete indexing (the same request a deleted
// outdated cache gets at startup) before the pause ends, so that indexing
// starts as soon as the pause is released. A vault that can't be reached
// then continues on its next use like any vault without a cache.
//
// No vault lock is taken: a running backup is not waited for and does not
// fail. Indexing that doesn't stop in time makes the reset report busy with
// nothing deleted, and so does cancelling ctx before the delete.
func ResetRepositoryCache(ctx context.Context, db *sql.DB, repo models.Repository) (database.MetadataCacheResetResult, error) {
	drainCtx, cancel := context.WithTimeout(ctx, metadataCacheResetDrainWait)
	defer cancel()
	release, err := DeferRepositorySyncForRestore(drainCtx, db, repo)
	if err != nil {
		// The wait ran out, or the request was cancelled.
		return "", fmt.Errorf("%w: %w", database.ErrMetadataCacheResetBusy, err)
	}
	defer release()
	result, err := database.ResetMetadataCache(ctx, db, repo.ID)
	if err != nil || result != database.MetadataCacheResetDeleted {
		return result, err
	}
	scheduleRepositorySync(db, syncRequest{repository: repo, intent: intentHeaders}, false)
	return result, nil
}
