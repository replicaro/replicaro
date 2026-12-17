package repositoryadmission

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/local/replicaro/database"
	"github.com/local/replicaro/engines"
	"github.com/local/replicaro/models"
)

// StageKopiaConnectionUpdate reuses the bounded reconnect artifacts for a
// confirmed same-UUID update. Native configuration is prepared separately,
// atomically activated, and read back before the database may publish the new
// configured location. This also covers a same-location credential refresh.
func StageKopiaConnectionUpdate(ctx context.Context, db *sql.DB, engine engines.Engine, saved, candidate models.Repository) (database.KopiaFilesystemReconnectIntent, error) {
	intent, err := database.FindKopiaFilesystemReconnect(db, saved.ID)
	if errors.Is(err, sql.ErrNoRows) {
		_, priorSHA, fingerprintErr := engines.KopiaActiveConfigFingerprint(engine, saved)
		if fingerprintErr != nil {
			return intent, fmt.Errorf("fingerprint active Kopia configuration: %w", fingerprintErr)
		}
		intent, err = database.ReserveKopiaFilesystemReconnect(db, saved.ID, saved.Location, candidate.Location, priorSHA)
	}
	if err != nil {
		return intent, err
	}
	if intent.CandidatePath != candidate.Location {
		return intent, fmt.Errorf("a different Kopia connection update is already pending")
	}
	paths, err := engines.KopiaFilesystemReconnectArtifacts(engine, candidate, intent.IntentID)
	if err != nil {
		return intent, err
	}
	if intent.State == "prepared" {
		if intent.StagedConfigSHA == "" {
			paths, _, err = engines.PrepareKopiaFilesystemReconnect(ctx, engine, candidate, intent.IntentID, intent.PriorConfigSHA)
			if err != nil {
				return intent, err
			}
			intent.StagedConfigSHA, err = engines.KopiaReconnectConfigFingerprint(paths.Staged)
			if err != nil {
				return intent, err
			}
			if err := database.SetKopiaFilesystemReconnectStaged(db, intent.RepositoryID, intent.IntentID, intent.StagedConfigSHA); err != nil {
				return intent, err
			}
		}
		activeSHA, activeErr := engines.KopiaReconnectConfigFingerprint(paths.Active)
		switch {
		case activeErr == nil && activeSHA == intent.PriorConfigSHA:
			// Preparation only stages files and can be undone; activation replaces the
			// live Kopia config. Check for an already-accepted cancellation right before
			// that first change to live state so a retry still sees an accurate pending state.
			if err := ctx.Err(); err != nil {
				return intent, err
			}
			if err := engines.ActivateKopiaFilesystemReconnect(paths, intent.PriorConfigSHA, intent.StagedConfigSHA); err != nil {
				return intent, err
			}
		case activeErr == nil && activeSHA == intent.StagedConfigSHA:
			// Activation completed before its database transition was durable.
		default:
			return intent, fmt.Errorf("active Kopia configuration matches neither side of the connection update")
		}
		if _, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, candidate, intent.IntentID, intent.StagedConfigSHA); err != nil {
			return intent, err
		}
		if err := database.MarkKopiaFilesystemReconnectActivated(db, intent.RepositoryID, intent.IntentID); err != nil {
			return intent, err
		}
		intent.State = "activated"
	}
	if intent.State == "activated" {
		if _, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, candidate, intent.IntentID, intent.StagedConfigSHA); err != nil {
			return intent, err
		}
		if err := database.CommitKopiaConnectionUpdate(db, intent); err != nil {
			return intent, err
		}
		intent.State = "committed"
	}
	if intent.State != "committed" && intent.State != "cleanup" {
		return intent, fmt.Errorf("Kopia connection update has invalid recovery state %q", intent.State)
	}
	return intent, nil
}

// CleanupKopiaConnectionUpdate runs only after the database transaction has
// published the reviewed row and advanced the intent to cleanup.
func CleanupKopiaConnectionUpdate(ctx context.Context, db *sql.DB, engine engines.Engine, repo models.Repository, intent database.KopiaFilesystemReconnectIntent) error {
	intent, err := database.FindKopiaFilesystemReconnect(db, repo.ID)
	if err != nil {
		return err
	}
	if intent.State != "cleanup" {
		return fmt.Errorf("Kopia connection update is not ready for cleanup")
	}
	paths, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, repo, intent.IntentID, intent.StagedConfigSHA)
	if err != nil {
		return err
	}
	if err := engines.CleanupKopiaFilesystemReconnect(paths); err != nil {
		return err
	}
	return database.DeleteKopiaFilesystemReconnect(db, intent.RepositoryID, intent.IntentID)
}

// DropStaleRecoveryConnection removes a recovery or takeover that can never finish
// (see database.DropStaleRecoveryConnection). The local engine files it leaves
// are dealt with first:
//
//   - For a saved vault, its Kopia configuration may already be staged or in use,
//     for another location or with other storage credentials than the saved vault
//     has, so the previous configuration comes back. The saved vault, which this
//     connection never changed, then works as before and can be reconnected or
//     removed.
//   - For a vault that isn't saved here, the engine configuration and cache under
//     its ID are this connection's own, and no removal of a vault would ever
//     clean them up. They are deleted, because the next Connect would go on using
//     them: Kopia's configuration names the old location, and its cached format
//     file still refuses a password that was changed in the meantime.
//
// CanonicalIdentity is the vault ID from the connection's payload, the same value
// that becomes repositories.id, so a saved vault is always found by it. Only a
// missing row counts as not saved; any other read error keeps the files and the
// connection. If the process stops in between, the connection is still there and
// the next attempt does the same again. The caller holds the vault lock, so the
// vault can't be saved or removed meanwhile.
func DropStaleRecoveryConnection(db *sql.DB, connectionID string) error {
	connection, err := database.FindRepositoryConnectionIntentByID(db, connectionID)
	if err != nil {
		return err
	}
	update, err := database.FindKopiaFilesystemReconnect(db, connection.CanonicalIdentity)
	if err == nil {
		err = engines.RevertKopiaReconnect(update.RepositoryID, update.IntentID, update.PriorConfigSHA, update.StagedConfigSHA)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := database.GetRepository(db, connection.CanonicalIdentity); errors.Is(err, sql.ErrNoRows) {
		unsaved := models.Repository{ID: connection.CanonicalIdentity, Engine: connection.Engine}
		if err := errors.Join(engines.CleanupRepositoryArtifacts(unsaved), engines.RemoveRepositoryCaches(unsaved)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return database.DropStaleRecoveryConnection(db, connectionID)
}

// ContinueKopiaFilesystemReconnect is exported only so startup recovery can
// resume the saved intent of a confirmed connection update. It is not a
// general-purpose workflow and never publishes an automatic alias.
func ContinueKopiaFilesystemReconnect(ctx context.Context, db *sql.DB, engine engines.Engine, repo models.Repository, intent database.KopiaFilesystemReconnectIntent) error {
	paths, err := engines.KopiaFilesystemReconnectArtifacts(engine, repo, intent.IntentID)
	if err != nil {
		return err
	}
	if intent.State == "prepared" {
		if intent.StagedConfigSHA == "" {
			paths, _, err = engines.PrepareKopiaFilesystemReconnect(ctx, engine, repo, intent.IntentID, intent.PriorConfigSHA)
			if err != nil {
				return err
			}
			intent.StagedConfigSHA, err = engines.KopiaReconnectConfigFingerprint(paths.Staged)
			if err != nil {
				return err
			}
			if err := database.SetKopiaFilesystemReconnectStaged(db, intent.RepositoryID, intent.IntentID, intent.StagedConfigSHA); err != nil {
				return err
			}
		}
		activeSHA, activeErr := engines.KopiaReconnectConfigFingerprint(paths.Active)
		switch {
		case activeErr == nil && activeSHA == intent.PriorConfigSHA:
			// Startup/operation continuation shares the same last cancellation gate;
			// neither path may activate an already-cancelled staged candidate.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := engines.ActivateKopiaFilesystemReconnect(paths, intent.PriorConfigSHA, intent.StagedConfigSHA); err != nil {
				return err
			}
		case activeErr == nil && activeSHA == intent.StagedConfigSHA:
			// Activation completed before its database transition was durable.
		default:
			return fmt.Errorf("active Kopia configuration matches neither side of the reconnect intent")
		}
		if _, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, repo, intent.IntentID, intent.StagedConfigSHA); err != nil {
			return err
		}
		if err := database.MarkKopiaFilesystemReconnectActivated(db, intent.RepositoryID, intent.IntentID); err != nil {
			return err
		}
		intent.State = "activated"
	}
	if intent.State == "activated" {
		if _, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, repo, intent.IntentID, intent.StagedConfigSHA); err != nil {
			return err
		}
		if _, connectionErr := database.FindRepositoryConnectionIntent(db, intent.RepositoryID); connectionErr == nil {
			if err := database.CommitKopiaConnectionUpdate(db, intent); err != nil {
				return err
			}
		} else if errors.Is(connectionErr, sql.ErrNoRows) {
			// Only a confirmed connection update may commit a staged Kopia
			// config. Anything else would be an automatic relocation publishing
			// an alias, which is not supported; those intents are discarded at
			// startup and must never be committed here.
			return fmt.Errorf("Kopia reconnect intent has no pending confirmed connection update")
		} else {
			return connectionErr
		}
		intent.State = "committed"
	}
	if intent.State == "committed" {
		if _, _, err := engines.VerifyActiveKopiaFilesystemReconnect(ctx, engine, repo, intent.IntentID, intent.StagedConfigSHA); err != nil {
			return err
		}
		if _, connectionErr := database.FindRepositoryConnectionIntent(db, intent.RepositoryID); connectionErr == nil {
			// The confirmed connection transaction alone publishes the configured
			// location and advances cleanup.
			return nil
		} else if !errors.Is(connectionErr, sql.ErrNoRows) {
			return connectionErr
		}
		return fmt.Errorf("committed Kopia reconnect intent has no pending confirmed connection update")
	}
	if intent.State == "cleanup" {
		if err := engines.CleanupKopiaFilesystemReconnect(paths); err != nil {
			return err
		}
		return database.DeleteKopiaFilesystemReconnect(db, intent.RepositoryID, intent.IntentID)
	}
	return nil
}
