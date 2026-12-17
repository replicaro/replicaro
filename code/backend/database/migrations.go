package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/local/replicaro/engines"
	"github.com/local/replicaro/operationlog"
)

// Schema 70 binding columns hold either a legacy storage-identity descriptor
// or the recorded mount-point and filesystem-type facts; a legacy binding is
// converted in place at its first successful probe (see
// storageidentity.DecodeBinding), so no schema bump is needed. Reject older
// databases explicitly; never delete an installation as an automatic
// compatibility step.
const CurrentSchemaVersion = 70

// ErrDatabaseResetRequired covers every replicaro.db this version can't use.
// Startup shows its text to the user as the reason Replicaro couldn't start.
// The database holds the only local copy of the vault credentials and jobs,
// so the advice is to move it aside, never to delete it.
var ErrDatabaseResetRequired = errors.New("This data isn't in a format this version of Replicaro can use. To start over with this version, move replicaro.db, and replicaro.db-wal and replicaro.db-shm if they exist, somewhere else first (don't delete them)")

// ErrDatabaseFromNewerVersion is the incompatible case users actually hit:
// they went back to an older Replicaro after a newer one had already written
// replicaro.db. Reinstalling the newer version is the fix that keeps their
// data, so it gets its own wording. It still matches ErrDatabaseResetRequired
// with errors.Is.
var ErrDatabaseFromNewerVersion error = newerDatabaseError{}

type newerDatabaseError struct{}

func (newerDatabaseError) Error() string {
	return "This data was written by a newer version of Replicaro. Install that version again. To start over with this version instead, move replicaro.db, and replicaro.db-wal and replicaro.db-shm if they exist, somewhere else first (don't delete them)."
}

func (newerDatabaseError) Is(target error) bool { return target == ErrDatabaseResetRequired }

// incompatibleSchemaVersion is the error for a database whose schema version
// this version can't use: a user_version other than CurrentSchemaVersion, or
// version 0 with tables already in it. The two numbers go on their own log
// line rather than into the error, because the error is the sentence the
// user reads and support is the one who needs the numbers.
func incompatibleSchemaVersion(found int) error {
	log.Printf("replicaro.db has schema version %d; this version of Replicaro uses schema version %d", found, CurrentSchemaVersion)
	if found > CurrentSchemaVersion {
		return ErrDatabaseFromNewerVersion
	}
	return ErrDatabaseResetRequired
}

// checkSchemaVersion accepts a database this version can use: one at
// CurrentSchemaVersion, or an empty one (user_version 0 and no tables) that
// Migrate initializes.
func checkSchemaVersion(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version == 0 {
		var existing int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema
			WHERE name NOT GLOB 'sqlite_*'`).Scan(&existing); err != nil {
			return err
		}
		if existing > 0 {
			return incompatibleSchemaVersion(version)
		}
		return nil
	}
	if version != CurrentSchemaVersion {
		return incompatibleSchemaVersion(version)
	}
	return nil
}

// Migrate initializes only the current schema. Older application databases
// are rejected without migration, import, or metadata-cache backfill.
func Migrate(db *sql.DB) error {
	if err := checkSchemaVersion(db); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	schema := `
	CREATE TABLE IF NOT EXISTS repositories (
		database_id INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		engine TEXT NOT NULL CHECK (engine IN ('restic', 'kopia')),
		connector TEXT NOT NULL,
		cold_storage INTEGER NOT NULL DEFAULT 0 CHECK (cold_storage IN (0,1)),
		archive_write_class TEXT NOT NULL DEFAULT '',
		location TEXT NOT NULL,
		canonical_identity TEXT NOT NULL,
		storage_identity_version TEXT NOT NULL DEFAULT '',
		storage_identity_key TEXT NOT NULL DEFAULT '',
		storage_identity_json TEXT NOT NULL DEFAULT '',
		resolved_repository_path TEXT NOT NULL DEFAULT '',
		resolved_repository_observed_at TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		passphrase TEXT NOT NULL DEFAULT '',
		pending_passphrase TEXT NOT NULL DEFAULT '',
		connector_options TEXT NOT NULL DEFAULT '{}',
		native_repository_id TEXT NOT NULL,
		profile_uuid TEXT NOT NULL,
		attachment_generation INTEGER NOT NULL CHECK (attachment_generation > 0),
		metadata_cache_binding TEXT NOT NULL UNIQUE,
		required_generation INTEGER NOT NULL DEFAULT 0 CHECK (required_generation >= 0),
		vault_size_bytes INTEGER CHECK (vault_size_bytes IS NULL OR vault_size_bytes >= 0),
		vault_size_measured_at TEXT NOT NULL DEFAULT '',
		vault_size_dirty INTEGER NOT NULL DEFAULT 0 CHECK (vault_size_dirty IN (0,1)),
		vault_size_dirty_count INTEGER NOT NULL DEFAULT 0 CHECK (vault_size_dirty_count >= 0),
		vault_size_last_attempt_at TEXT NOT NULL DEFAULT '',
		check_schedule TEXT NOT NULL DEFAULT 'manual',
		next_check TEXT NOT NULL DEFAULT '',
		last_check TEXT NOT NULL DEFAULT '',
		last_check_status TEXT NOT NULL DEFAULT '',
		maintenance_schedule TEXT NOT NULL DEFAULT 'daily',
		object_lock_json TEXT NOT NULL DEFAULT '{"enrolled":false,"paused":false}',
		next_maintenance TEXT NOT NULL DEFAULT '',
		last_maintenance TEXT NOT NULL DEFAULT '',
		last_maintenance_status TEXT NOT NULL DEFAULT '',
		concurrency_mode TEXT NOT NULL DEFAULT 'native'
			CHECK (concurrency_mode IN ('reduced','native','increased','maximum')),
		auto_unlock INTEGER NOT NULL DEFAULT 1 CHECK (auto_unlock IN (0,1)),
		created_at DATETIME,
		ecc_overhead_percent INTEGER NOT NULL DEFAULT 0 CHECK (ecc_overhead_percent >= 0),
		upload_limit_bytes_per_second INTEGER NOT NULL DEFAULT 0
			CHECK (upload_limit_bytes_per_second = 0 OR upload_limit_bytes_per_second >= 1024),
		download_limit_bytes_per_second INTEGER NOT NULL DEFAULT 0
			CHECK (download_limit_bytes_per_second = 0 OR download_limit_bytes_per_second >= 1024),
		CHECK ((vault_size_bytes IS NULL AND vault_size_measured_at = '') OR
		       (vault_size_bytes IS NOT NULL AND vault_size_measured_at <> '')),
		CHECK ((cold_storage = 0 AND archive_write_class = '') OR
		       (cold_storage = 1 AND engine = 'restic' AND connector = 's3' AND archive_write_class IN ('DEEP_ARCHIVE','GLACIER')))
	);

	CREATE TABLE IF NOT EXISTS activity_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp DATETIME,
		level TEXT,
		message TEXT
	);

	CREATE TABLE IF NOT EXISTS backup_jobs (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		source TEXT NOT NULL,
		source_kind TEXT NOT NULL DEFAULT '' CHECK (source_kind IN ('','file','unknown')),
		source_storage_version TEXT NOT NULL,
		source_storage_key TEXT NOT NULL,
		source_storage_json TEXT NOT NULL,
		source_binding_state TEXT NOT NULL DEFAULT 'bound'
			CHECK (source_binding_state IN ('bound','unbound_imported')),
		resolved_source_path TEXT NOT NULL DEFAULT '',
		resolved_source_observed_at TEXT NOT NULL DEFAULT '',
		schedule TEXT NOT NULL,
		enabled INTEGER NOT NULL,
		next_run DATETIME,
		last_run DATETIME,
		retention INTEGER NOT NULL DEFAULT 100 CHECK (retention >= 0),
		retention_hourly INTEGER CHECK (retention_hourly BETWEEN 1 AND 2147483647),
		retention_daily INTEGER CHECK (retention_daily BETWEEN 1 AND 2147483647),
		retention_weekly INTEGER CHECK (retention_weekly BETWEEN 1 AND 2147483647),
		retention_monthly INTEGER CHECK (retention_monthly BETWEEN 1 AND 2147483647),
		retention_yearly INTEGER CHECK (retention_yearly BETWEEN 1 AND 2147483647),
		excludes TEXT NOT NULL DEFAULT '',
		skip_nobackup_folders INTEGER NOT NULL DEFAULT 0 CHECK (skip_nobackup_folders IN (0,1)),
		skip_cachedir_folders INTEGER NOT NULL DEFAULT 0 CHECK (skip_cachedir_folders IN (0,1)),
		skip_marker_file_name TEXT NOT NULL DEFAULT '',
		skip_cloud_only_files INTEGER NOT NULL DEFAULT 0 CHECK (skip_cloud_only_files IN (0,1)),
		tag TEXT NOT NULL DEFAULT '',
		before_script_path TEXT NOT NULL DEFAULT '',
		before_script_must_succeed INTEGER NOT NULL DEFAULT 0 CHECK (before_script_must_succeed IN (0,1)),
		after_script_path TEXT NOT NULL DEFAULT '',
		after_script_must_succeed INTEGER NOT NULL DEFAULT 0 CHECK (after_script_must_succeed IN (0,1)),
		engine_settings TEXT NOT NULL DEFAULT '{"version":1,"engines":{}}',
		portable_target_ids TEXT NOT NULL DEFAULT '[]'
	);

	CREATE TABLE IF NOT EXISTS backup_job_targets (
		job_id TEXT NOT NULL,
		repository_id TEXT NOT NULL,
		last_run DATETIME NOT NULL DEFAULT '',
		last_status TEXT NOT NULL DEFAULT '',
		logical_size_bytes INTEGER CHECK (logical_size_bytes IS NULL OR logical_size_bytes >= 0),
		logical_size_measured_at TEXT NOT NULL DEFAULT '',
		CHECK ((logical_size_bytes IS NULL AND logical_size_measured_at = '') OR
		       (logical_size_bytes IS NOT NULL AND logical_size_measured_at <> '')),
		PRIMARY KEY (job_id, repository_id),
		FOREIGN KEY (job_id) REFERENCES backup_jobs(id) ON DELETE CASCADE,
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS job_target_schedule_state (
		job_id TEXT NOT NULL,
		repository_id TEXT NOT NULL,
		pending_catchup INTEGER NOT NULL DEFAULT 0 CHECK (pending_catchup IN (0,1)),
		coalesced_missed_count INTEGER NOT NULL DEFAULT 0 CHECK (coalesced_missed_count >= 0),
		first_deferred_due_at TEXT NOT NULL DEFAULT '',
		last_due_at TEXT NOT NULL DEFAULT '',
		source_availability TEXT NOT NULL DEFAULT 'unknown'
			CHECK (source_availability IN ('available','unavailable','unknown')),
		source_reason_code TEXT NOT NULL DEFAULT 'not_checked',
		source_checked_at TEXT NOT NULL DEFAULT '',
		target_availability TEXT NOT NULL DEFAULT 'unknown'
			CHECK (target_availability IN ('available','unavailable','unknown')),
		target_reason_code TEXT NOT NULL DEFAULT 'not_checked',
		target_checked_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL DEFAULT '',
		full_source_read_pending INTEGER NOT NULL DEFAULT 0 CHECK (full_source_read_pending IN (0,1)),
		PRIMARY KEY (job_id, repository_id),
		FOREIGN KEY (job_id, repository_id)
			REFERENCES backup_job_targets(job_id, repository_id) ON DELETE CASCADE,
		CHECK (
			(pending_catchup = 0 AND coalesced_missed_count = 0 AND first_deferred_due_at = '') OR
			(pending_catchup = 1 AND coalesced_missed_count > 0 AND length(trim(first_deferred_due_at)) > 0)
		)
	);

	CREATE TRIGGER IF NOT EXISTS backup_job_targets_schedule_state
	AFTER INSERT ON backup_job_targets
	BEGIN
		INSERT INTO job_target_schedule_state (job_id, repository_id)
		VALUES (NEW.job_id, NEW.repository_id);
	END;

	CREATE TABLE IF NOT EXISTS kopia_policy_state (
		repository_id TEXT PRIMARY KEY,
		desired_digest TEXT NOT NULL CHECK (length(desired_digest) = 64),
		applied_digest TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL CHECK (state IN ('dirty','applying','ready','error')),
		last_error TEXT NOT NULL DEFAULT '',
		last_reconciled_at TEXT NOT NULL DEFAULT '',
		active_fence_path TEXT NOT NULL DEFAULT '',
		proof_kind TEXT NOT NULL DEFAULT '',
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS operations (
		id TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		engine TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		title TEXT NOT NULL,
		job_id TEXT NOT NULL DEFAULT '',
		repository_id TEXT NOT NULL DEFAULT '',
		started_at DATETIME NOT NULL,
		finished_at DATETIME NOT NULL DEFAULT '',
		issue_kind TEXT NOT NULL DEFAULT ''
	);

	CREATE TABLE IF NOT EXISTS operation_steps (
		id TEXT PRIMARY KEY,
		operation_id TEXT NOT NULL,
		domain TEXT NOT NULL CHECK (domain IN ('native','orchestration','application')),
		kind TEXT NOT NULL,
		status TEXT NOT NULL CHECK (
			status IN ('running','succeeded','failed','skipped','warning','interrupted')
			AND (status <> 'interrupted' OR domain = 'native')
		),
		started_at TEXT NOT NULL,
		finished_at TEXT NOT NULL DEFAULT '',
		UNIQUE (operation_id, kind),
		FOREIGN KEY (operation_id) REFERENCES operations(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS scheduled_admission_groups (
		id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		generation INTEGER NOT NULL CHECK (generation > 0),
		admitted_at TEXT NOT NULL CHECK (length(trim(admitted_at)) > 0),
		previous_job_last_run TEXT NOT NULL,
		any_started INTEGER NOT NULL DEFAULT 0 CHECK (any_started IN (0,1)),
		UNIQUE (job_id, generation),
		FOREIGN KEY (job_id) REFERENCES backup_jobs(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS scheduled_operation_restorations (
		operation_id TEXT PRIMARY KEY,
		group_id TEXT NOT NULL,
		job_id TEXT NOT NULL,
		repository_id TEXT NOT NULL,
		coalesced_missed_count INTEGER NOT NULL CHECK (coalesced_missed_count > 0),
		first_deferred_due_at TEXT NOT NULL CHECK (length(trim(first_deferred_due_at)) > 0),
		last_due_at TEXT NOT NULL CHECK (length(trim(last_due_at)) > 0),
		restore_state TEXT NOT NULL DEFAULT 'eligible'
			CHECK (restore_state IN ('eligible','started','restored')),
		FOREIGN KEY (operation_id) REFERENCES operations(id) ON DELETE CASCADE,
		FOREIGN KEY (group_id) REFERENCES scheduled_admission_groups(id) ON DELETE CASCADE,
		FOREIGN KEY (job_id, repository_id)
			REFERENCES backup_job_targets(job_id, repository_id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS owner_transfer_operations (
		operation_uuid TEXT PRIMARY KEY,
		repository_id TEXT NOT NULL,
		from_profile_uuid TEXT NOT NULL,
		to_profile_uuid TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('reviewed','native_owner_applied','root_published','completed','failed')),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE,
		CHECK (from_profile_uuid <> to_profile_uuid)
	);

	CREATE TABLE IF NOT EXISTS vault_password_change_operations (
		repository_id TEXT PRIMARY KEY,
		operation_uuid TEXT NOT NULL UNIQUE,
		phase TEXT NOT NULL CHECK (phase IN ('preparing','native_started','publishing','cleanup_pending')),
		native_status TEXT NOT NULL DEFAULT ''
			CHECK (native_status = '' OR native_status IN ('not_started','succeeded','failed','interrupted')),
		native_mutation_disposition TEXT NOT NULL DEFAULT 'unknown'
			CHECK (native_mutation_disposition IN ('unknown','rejected_before_mutation')),
		native_output TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS repository_creation_intents (
		id TEXT PRIMARY KEY,
		canonical_identity TEXT NOT NULL UNIQUE,
		storage_identity_version TEXT NOT NULL DEFAULT '',
		storage_identity_key TEXT NOT NULL DEFAULT '',
		storage_identity_json TEXT NOT NULL DEFAULT '',
		engine TEXT NOT NULL,
		connector TEXT NOT NULL,
		cold_storage INTEGER NOT NULL DEFAULT 0 CHECK (cold_storage IN (0,1)),
		archive_write_class TEXT NOT NULL DEFAULT '',
		location TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		description TEXT NOT NULL DEFAULT '',
		check_schedule TEXT NOT NULL DEFAULT 'manual',
		maintenance_schedule TEXT NOT NULL DEFAULT 'daily',
		concurrency_mode TEXT NOT NULL DEFAULT 'native'
			CHECK (concurrency_mode IN ('reduced','native','increased','maximum')),
		object_lock_json TEXT NOT NULL DEFAULT '{"enrolled":false,"paused":false}',
		publication_operation_id TEXT NOT NULL,
		reviewed_options_json TEXT NOT NULL DEFAULT '{}',
		profile_sha256 TEXT NOT NULL DEFAULT '',
		profile_json TEXT NOT NULL DEFAULT '',
		native_fingerprint TEXT NOT NULL DEFAULT '',
		native_operation_id TEXT NOT NULL DEFAULT '',
		phase TEXT NOT NULL DEFAULT 'prepared' CHECK (phase IN ('prepared','native_started','native_ready')),
		last_error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		ecc_overhead_percent INTEGER NOT NULL DEFAULT 0 CHECK (ecc_overhead_percent >= 0),
		upload_limit_bytes_per_second INTEGER NOT NULL DEFAULT 0
			CHECK (upload_limit_bytes_per_second = 0 OR upload_limit_bytes_per_second >= 1024),
		download_limit_bytes_per_second INTEGER NOT NULL DEFAULT 0
			CHECK (download_limit_bytes_per_second = 0 OR download_limit_bytes_per_second >= 1024),
		CHECK ((cold_storage = 0 AND archive_write_class = '') OR
		       (cold_storage = 1 AND engine = 'restic' AND connector = 's3' AND archive_write_class IN ('DEEP_ARCHIVE','GLACIER')))
	);

	CREATE TABLE IF NOT EXISTS vault_profile_sync (
		repository_id TEXT PRIMARY KEY,
		revision INTEGER NOT NULL DEFAULT 1,
		last_error TEXT NOT NULL DEFAULT '',
		attempt_count INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TEXT NOT NULL DEFAULT '',
		operation_id TEXT NOT NULL DEFAULT '',
		profile_sha256 TEXT NOT NULL DEFAULT '',
		profile_json TEXT NOT NULL DEFAULT '',
		expected_current_sha256 TEXT NOT NULL DEFAULT '',
		create_only INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL
	);

	-- One row per vault that has, or had, a reconnect problem (see
	-- vault_reconnect.go). It is kept apart from vault_profile_sync and
	-- kopia_policy_state on purpose: a local edit resets the profile sync
	-- attempt count and startup resets every Kopia policy error to dirty,
	-- and the failing-since times here must survive both. Schema 70
	-- databases from before this table existed get it from this same
	-- CREATE TABLE IF NOT EXISTS on their next start; nothing is backfilled,
	-- so every existing vault starts with no reconnect state and no clock.
	CREATE TABLE IF NOT EXISTS vault_reconnect_state (
		repository_id TEXT PRIMARY KEY,
		reconnect_required INTEGER NOT NULL DEFAULT 0 CHECK (reconnect_required IN (0,1)),
		reconnect_source TEXT NOT NULL DEFAULT '',
		reconnect_set_at TEXT NOT NULL DEFAULT '',
		profile_sync_failing_since TEXT NOT NULL DEFAULT '',
		kopia_policy_failing_since TEXT NOT NULL DEFAULT '',
		profile_sync_last_failure_at TEXT NOT NULL DEFAULT '',
		kopia_policy_last_failure_at TEXT NOT NULL DEFAULT '',
		reconnect_reason TEXT NOT NULL DEFAULT '',
		CHECK ((reconnect_required = 0 AND reconnect_source = '' AND reconnect_set_at = '') OR
		       (reconnect_required = 1 AND reconnect_source <> '' AND reconnect_set_at <> '')),
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS dormant_recovery_jobs (
		repository_id TEXT NOT NULL,
		job_id TEXT NOT NULL,
		definition_json TEXT NOT NULL,
		created_at TEXT NOT NULL,
		PRIMARY KEY (repository_id, job_id),
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS repository_connection_intents (
		id TEXT PRIMARY KEY,
		canonical_identity TEXT NOT NULL UNIQUE,
		connector TEXT NOT NULL,
		location TEXT NOT NULL,
		reviewed_options_json TEXT NOT NULL DEFAULT '{}',
		mode TEXT NOT NULL,
		preview_digest TEXT NOT NULL,
		payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
		profile_sha256 TEXT NOT NULL,
		native_fingerprint TEXT NOT NULL,
		publication_operation_id TEXT NOT NULL,
		state TEXT NOT NULL DEFAULT 'prepared'
			CHECK (state IN ('prepared','publication_started','attachment_pending')),
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TRIGGER IF NOT EXISTS repository_connection_intent_payload_immutable
	BEFORE UPDATE OF canonical_identity,connector,location,reviewed_options_json,mode,
		preview_digest,payload_json,profile_sha256,native_fingerprint,publication_operation_id
	ON repository_connection_intents
	BEGIN
		SELECT RAISE(ABORT, 'repository connection intent is immutable');
	END;
	CREATE TABLE IF NOT EXISTS repository_connection_name_reservations (
		connection_id TEXT PRIMARY KEY,
		repository_id TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		FOREIGN KEY (connection_id) REFERENCES repository_connection_intents(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS kopia_filesystem_reconnect_intents (
		repository_id TEXT PRIMARY KEY,
		intent_id TEXT NOT NULL UNIQUE,
		prior_resolved_path TEXT NOT NULL,
		candidate_path TEXT NOT NULL,
		prior_config_sha256 TEXT NOT NULL CHECK (length(prior_config_sha256) = 64),
		staged_config_sha256 TEXT NOT NULL DEFAULT '' CHECK (staged_config_sha256 = '' OR length(staged_config_sha256) = 64),
		state TEXT NOT NULL CHECK (state IN ('prepared','activated','committed','cleanup')),
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
	);
	CREATE TABLE IF NOT EXISTS repository_connection_job_name_reservations (
		connection_id TEXT NOT NULL,
		job_id TEXT NOT NULL,
		name TEXT NOT NULL COLLATE NOCASE UNIQUE,
		PRIMARY KEY (connection_id, job_id),
		FOREIGN KEY (connection_id) REFERENCES repository_connection_intents(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS backup_job_targets_repository
		ON backup_job_targets (repository_id);
	CREATE INDEX IF NOT EXISTS job_target_schedule_pending
		ON job_target_schedule_state (pending_catchup, job_id, repository_id);
	CREATE INDEX IF NOT EXISTS repositories_canonical_identity
		ON repositories (canonical_identity);
	CREATE INDEX IF NOT EXISTS operations_status_started
		ON operations (status, started_at);
	CREATE INDEX IF NOT EXISTS operations_job_target_status
		ON operations (job_id, repository_id, status);
	CREATE INDEX IF NOT EXISTS scheduled_admission_groups_job_generation
		ON scheduled_admission_groups (job_id, generation);
	CREATE INDEX IF NOT EXISTS scheduled_operation_restorations_group_state
		ON scheduled_operation_restorations (group_id, restore_state);
	CREATE INDEX IF NOT EXISTS dormant_recovery_jobs_job
		ON dormant_recovery_jobs (job_id, repository_id);
	`
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	// Some schema 70 databases were created before the password-mutation
	// disposition column existed. Add it in place with the conservative default so
	// existing operations stay fail-closed; older schema versions are still rejected.
	var dispositionColumns int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('vault_password_change_operations')
		WHERE name='native_mutation_disposition'`).Scan(&dispositionColumns); err != nil {
		return err
	}
	if dispositionColumns == 0 {
		if _, err := tx.Exec(`ALTER TABLE vault_password_change_operations
			ADD COLUMN native_mutation_disposition TEXT NOT NULL DEFAULT 'unknown'
			CHECK (native_mutation_disposition IN ('unknown','rejected_before_mutation'))`); err != nil {
			return err
		}
	}
	// Same in-place treatment for the per-target "re-read every source file"
	// flag (see markJobTargetFullSourceRead for when it is set). Existing rows
	// start at 0 on purpose: an alias changed before this column existed is
	// not retroactively re-read, and the schema version stays 70. The
	// schedule-state trigger keeps inserting new rows with the default 0; the
	// few paths that need a new pair flagged set it explicitly.
	var fullReadColumns int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('job_target_schedule_state')
		WHERE name='full_source_read_pending'`).Scan(&fullReadColumns); err != nil {
		return err
	}
	if fullReadColumns == 0 {
		if _, err := tx.Exec(`ALTER TABLE job_target_schedule_state
			ADD COLUMN full_source_read_pending INTEGER NOT NULL DEFAULT 0
			CHECK (full_source_read_pending IN (0,1))`); err != nil {
			return err
		}
	}
	// vault_reconnect_state tables created by an earlier start of this version
	// have no last-failure columns. Add them in place, empty: an empty last
	// failure makes the next failure start a new run (see
	// RecordVaultWorkerFailure), so a clock saved before the column existed can
	// only escalate later than it would have, never earlier. Every other column
	// and row is kept.
	for _, column := range []string{"profile_sync_last_failure_at", "kopia_policy_last_failure_at"} {
		var present int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('vault_reconnect_state')
			WHERE name=?`, column).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := tx.Exec(`ALTER TABLE vault_reconnect_state
				ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	// Why a vault needs a reconnect. A state saved before this column existed
	// keeps an empty reason, which the vault card shows as the general line,
	// until the next conclusive failure names one (MarkVaultReconnectRequired).
	if err := addColumnIfMissing(tx, "vault_reconnect_state", "reconnect_reason", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	// The job's "skip the contents of any folder that contains ..." choices.
	// Existing jobs start with all three of the user's own choices off. A job
	// with a Kopia vault still skips CACHEDIR.TAG folders, because that box
	// is forced on while the job has one (see models.BackupJob.UsesKopia);
	// for a job that also has Restic vaults, that means its Restic backups
	// now pass --exclude-caches as well.
	for _, column := range []struct{ name, definition string }{
		{"skip_nobackup_folders", `INTEGER NOT NULL DEFAULT 0 CHECK (skip_nobackup_folders IN (0,1))`},
		{"skip_cachedir_folders", `INTEGER NOT NULL DEFAULT 0 CHECK (skip_cachedir_folders IN (0,1))`},
		{"skip_marker_file_name", `TEXT NOT NULL DEFAULT ''`},
	} {
		if err := addColumnIfMissing(tx, "backup_jobs", column.name, column.definition); err != nil {
			return err
		}
	}
	// The job's "skip cloud-only or on-demand files" choice. Existing jobs
	// start with it off, so their backups keep reading cloud-only files.
	if err := addColumnIfMissing(tx, "backup_jobs", "skip_cloud_only_files",
		`INTEGER NOT NULL DEFAULT 0 CHECK (skip_cloud_only_files IN (0,1))`); err != nil {
		return err
	}
	// A job's source can be a single file. The kind is its own column rather
	// than part of the storage binding, so the binding format and every row
	// that already exists stay exactly as they are. A folder has no kind (''),
	// which is what every existing job gets here; only file sources and
	// recovered jobs whose kind isn't known yet store a value. An older build
	// opening the database ignores the column, and its inserts get ''.
	if err := addColumnIfMissing(tx, "backup_jobs", "source_kind",
		`TEXT NOT NULL DEFAULT '' CHECK (source_kind IN ('','file','unknown'))`); err != nil {
		return err
	}
	// Vault Size measures without holding the vault lock, so a backup can
	// mark the vault dirty while a measurement runs. The count lets the
	// measurement's result clear the flag only when nothing marked the vault
	// after the measurement started (see PublishVaultSize). Existing vaults
	// start at 0; the count only has to change, not mean anything absolute.
	if err := addColumnIfMissing(tx, "repositories", "vault_size_dirty_count",
		`INTEGER NOT NULL DEFAULT 0 CHECK (vault_size_dirty_count >= 0)`); err != nil {
		return err
	}
	// The Kopia error correction overhead a vault's repository reported (see
	// models.Repository.ECCOverheadPercent). Existing vaults start at 0, shown
	// as off: a vault created by Replicaro before this column existed has no
	// error correction, and a Kopia vault created elsewhere with it shows the
	// real value after its next Reconnect. Nothing reads every vault once to
	// fill it in.
	if err := addColumnIfMissing(tx, "repositories", "ecc_overhead_percent",
		`INTEGER NOT NULL DEFAULT 0 CHECK (ecc_overhead_percent >= 0)`); err != nil {
		return err
	}
	// The overhead a pending creation asked for (see
	// RepositoryCreationIntent.ECCOverheadPercent). A pending creation saved
	// before this column existed had no error correction, so 0 (off) is its
	// real value and its Retry still matches.
	if err := addColumnIfMissing(tx, "repository_creation_intents", "ecc_overhead_percent",
		`INTEGER NOT NULL DEFAULT 0 CHECK (ecc_overhead_percent >= 0)`); err != nil {
		return err
	}
	// A vault's bandwidth limits on this computer, in bytes per second (see
	// models.Repository.UploadLimitBytesPerSecond), for the saved vault and
	// for a pending creation, whose Retry has to ask for the same values.
	// Existing rows get 0, no limit, which is what every vault and pending
	// creation had before; nothing else changes for them. 1024 is the stored
	// floor (models.MinimumStoredBandwidthLimit), below which Restic would get
	// 0 KiB/s and read it as no limit.
	for _, table := range []string{"repositories", "repository_creation_intents"} {
		for _, column := range []string{"upload_limit_bytes_per_second", "download_limit_bytes_per_second"} {
			if err := addColumnIfMissing(tx, table, column,
				`INTEGER NOT NULL DEFAULT 0 CHECK (`+column+` = 0 OR `+column+` >= 1024)`); err != nil {
				return err
			}
		}
	}
	// A completed_with_issues backup can carry a qualifier such as
	// "locked_files" (see models.OperationIssueLockedFiles). Existing rows get
	// '' and keep showing plain completed with issues; they are not
	// reclassified. The status values themselves are unchanged, so nothing
	// that matches on them needs migrating.
	if err := addColumnIfMissing(tx, "operations", "issue_kind", `TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO settings (key,value) VALUES ('installationId',?)
		ON CONFLICT(key) DO NOTHING`, uuid.NewString()); err != nil {
		return err
	}
	discardedReconnects, err := retireAutomaticRelocationState(tx)
	if err != nil {
		return err
	}
	if err := refreshMetadataGroupingRootsOnce(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS temp.startup_stuck_restic_repositories`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE startup_stuck_restic_repositories (
		repository_id TEXT PRIMARY KEY
	)`); err != nil {
		return err
	}
	// Only the kinds that run native Restic commands under the vault lock can
	// leave a stale Restic lock behind: backup, restore, check, maintenance,
	// snapshot deletion ("delete") and a file download (`restic dump` takes
	// Restic's own lock while it reads). A job deletion record runs no Restic
	// command, and a queued record never started anything, so neither selects
	// a vault for the unlock. Keep this list to those kinds when adding new
	// operation kinds.
	if _, err := tx.Exec(`INSERT INTO startup_stuck_restic_repositories (repository_id)
		SELECT r.id FROM repositories r
		WHERE r.engine = 'restic' AND r.auto_unlock = 1 AND (
			r.last_check_status = 'running' OR r.last_maintenance_status = 'running' OR
			EXISTS (SELECT 1 FROM operations o WHERE o.repository_id = r.id AND o.status = 'running'
				AND o.kind IN ('backup', 'restore', 'check', 'maintenance', 'delete', 'download'))
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, CurrentSchemaVersion)); err != nil {
		return err
	}

	// A database can already hold a never-started group that retention, vault
	// removal or job target removal emptied (see
	// deleteEmptyUnstartedAdmissionGroups); the group check below would refuse
	// every start. Remove such groups before anything here reconciles a job.
	// It deletes nothing on a consistent database, so running it on every
	// start is harmless.
	if _, err := tx.Exec(deleteEmptyUnstartedAdmissionGroups); err != nil {
		return err
	}
	// Put back admitted scheduled occurrences whose requested native backup never
	// started. Starting the operation process does not consume an occurrence. After
	// a crash, any non-skipped native backup step is conservatively treated as a
	// start, while a skipped step records that the requested backup did not run.
	queuedRows, err := tx.Query(`SELECT o.id FROM operations o
		LEFT JOIN scheduled_operation_restorations r ON r.operation_id=o.id
		WHERE o.kind='backup' AND (
			o.status='queued' OR (
				o.status='running' AND r.restore_state='eligible' AND NOT EXISTS (
					SELECT 1 FROM operation_steps s WHERE s.operation_id=o.id
					AND s.domain='native' AND s.kind='backup' AND s.status<>'skipped'
				)
			)
		) ORDER BY o.started_at,o.id`)
	if err != nil {
		return err
	}
	queuedIDs := []string{}
	for queuedRows.Next() {
		var operationID string
		if err := queuedRows.Scan(&operationID); err != nil {
			_ = queuedRows.Close()
			return err
		}
		queuedIDs = append(queuedIDs, operationID)
	}
	if err := closeRows(queuedRows); err != nil {
		return err
	}
	for _, operationID := range queuedIDs {
		if err := restoreQueuedBackupOperationTx(
			tx, operationID,
			"Application stopped before the operation started.",
			time.Now().UTC(),
		); err != nil {
			return err
		}
	}
	// Conversely, a durable non-skipped requested-backup step must never be
	// replayed after a crash. Consume its still-eligible restoration before
	// generic interruption.
	if _, err := tx.Exec(`UPDATE scheduled_operation_restorations SET restore_state='started'
		WHERE restore_state='eligible' AND operation_id IN (
			SELECT o.id FROM operations o WHERE o.status='running' AND EXISTS (
				SELECT 1 FROM operation_steps s WHERE s.operation_id=o.id
				AND s.domain='native' AND s.kind='backup' AND s.status<>'skipped'
			)
		)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE scheduled_admission_groups SET any_started=1
		WHERE id IN (SELECT group_id FROM scheduled_operation_restorations WHERE restore_state='started')`); err != nil {
		return err
	}
	reconciliationRows, err := tx.Query(`SELECT DISTINCT job_id FROM scheduled_admission_groups ORDER BY job_id`)
	if err != nil {
		return err
	}
	reconciliationJobs := []string{}
	for reconciliationRows.Next() {
		var jobID string
		if err := reconciliationRows.Scan(&jobID); err != nil {
			_ = reconciliationRows.Close()
			return err
		}
		reconciliationJobs = append(reconciliationJobs, jobID)
	}
	if err := closeRows(reconciliationRows); err != nil {
		return err
	}
	for _, jobID := range reconciliationJobs {
		if err := reconcileScheduledAdmissionGroupsTx(tx, jobID); err != nil {
			return err
		}
	}
	// A request-started operation (restore, manual check or maintenance,
	// snapshot or job deletion, vault password change, settings save or
	// removal) is queued while it waits for the vault. Queued
	// means nothing has run yet, so there is nothing to recover: it becomes
	// interrupted and is not resumed. Queued backups are the exception handled
	// above; their scheduled occurrence goes back for catch-up. Without this the
	// record would stay queued forever and keep blocking vault removal.
	neverStartedRows, err := tx.Query(`SELECT id FROM operations WHERE status='queued' AND kind<>'backup' ORDER BY started_at,id`)
	if err != nil {
		return err
	}
	neverStartedIDs := []string{}
	for neverStartedRows.Next() {
		var operationID string
		if err := neverStartedRows.Scan(&operationID); err != nil {
			_ = neverStartedRows.Close()
			return err
		}
		neverStartedIDs = append(neverStartedIDs, operationID)
	}
	if err := closeRows(neverStartedRows); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE operations SET status='interrupted', finished_at=?
		WHERE status='queued' AND kind<>'backup'`, formatSortableTimestamp(time.Now())); err != nil {
		return err
	}
	type startupStep struct{ operationID, engine, domain, kind string }
	startupSteps := []startupStep{}
	stepRows, err := tx.Query(`SELECT s.operation_id,o.engine,s.domain,s.kind
		FROM operation_steps s JOIN operations o ON o.id=s.operation_id
		WHERE s.status='running' ORDER BY s.started_at,s.id`)
	if err != nil {
		return err
	}
	for stepRows.Next() {
		var step startupStep
		if err := stepRows.Scan(&step.operationID, &step.engine, &step.domain, &step.kind); err != nil {
			_ = stepRows.Close()
			return err
		}
		startupSteps = append(startupSteps, step)
	}
	if err := closeRows(stepRows); err != nil {
		return err
	}
	type startupOperation struct{ id, engine, kind string }
	startupOperations := []startupOperation{}
	// A running vault password change is the one exception to "every running
	// operation becomes interrupted": its saved phase record is the recovery
	// authority, and startup password recovery (runner.StartupPasswordRecovery,
	// prepared right after Migrate) resumes it and finishes this record with
	// the phase outcome. Marking it interrupted here would report a change that
	// recovery then completes. A queued one never started and is interrupted
	// above like every other queued operation.
	operationRows, err := tx.Query(`SELECT id,engine,kind FROM operations WHERE status='running' AND kind<>? ORDER BY started_at,id`, VaultPasswordChangeKind)
	if err != nil {
		return err
	}
	for operationRows.Next() {
		var operation startupOperation
		if err := operationRows.Scan(&operation.id, &operation.engine, &operation.kind); err != nil {
			_ = operationRows.Close()
			return err
		}
		startupOperations = append(startupOperations, operation)
	}
	if err := closeRows(operationRows); err != nil {
		return err
	}
	retentionOperations := []startupOperation{}
	retentionRows, err := tx.Query(`SELECT o.id,o.engine,o.kind
		FROM operations o
		JOIN repositories r ON r.id=o.repository_id AND r.engine='restic'
		JOIN backup_jobs j ON j.id=o.job_id AND j.retention>0
		JOIN operation_steps b ON b.operation_id=o.id AND b.kind='backup' AND b.domain='native' AND b.status='succeeded'
		WHERE o.status='running'
		  AND NOT EXISTS (SELECT 1 FROM operation_steps s WHERE s.operation_id=o.id AND s.kind='retention')`)
	if err != nil {
		return err
	}
	for retentionRows.Next() {
		var operation startupOperation
		if err := retentionRows.Scan(&operation.id, &operation.engine, &operation.kind); err != nil {
			_ = retentionRows.Close()
			return err
		}
		retentionOperations = append(retentionOperations, operation)
	}
	if err := closeRows(retentionRows); err != nil {
		return err
	}
	interruptedAt := formatSortableTimestamp(time.Now())
	// No running operation survives a restart. A durable native start without a
	// durable result is conservatively interrupted and is never retried.
	if _, err := tx.Exec(`UPDATE backup_job_targets
		SET last_status = 'interrupted',
			last_run = COALESCE((
				SELECT o.started_at FROM operations o
				WHERE o.job_id = backup_job_targets.job_id
					AND o.repository_id = backup_job_targets.repository_id
					AND o.status = 'running'
				ORDER BY o.started_at DESC, o.id DESC LIMIT 1
			), last_run)
		WHERE last_status = 'running' OR EXISTS (
			SELECT 1 FROM operations o
			WHERE o.job_id = backup_job_targets.job_id
				AND o.repository_id = backup_job_targets.repository_id
				AND o.status = 'running'
		)`); err != nil {
		return err
	}
	// A Restic backup may have completed just before a crash, before its retention
	// step was recorded. Record the retention step as skipped (it never started);
	// do not guess a native result or launch the missed command on startup.
	if _, err := tx.Exec(`INSERT INTO operation_steps
		(id,operation_id,domain,kind,status,started_at,finished_at)
		SELECT lower(hex(randomblob(16))),o.id,'native','retention','skipped',
		       ?,?
		FROM operations o
		JOIN repositories r ON r.id=o.repository_id AND r.engine='restic'
		JOIN backup_jobs j ON j.id=o.job_id AND j.retention>0
		JOIN operation_steps b ON b.operation_id=o.id AND b.kind='backup' AND b.domain='native' AND b.status='succeeded'
		WHERE o.status='running'
		  AND NOT EXISTS (SELECT 1 FROM operation_steps s WHERE s.operation_id=o.id AND s.kind='retention')`,
		interruptedAt, interruptedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE operations
		SET status = 'interrupted',
			finished_at = ?
		WHERE status = 'running' AND kind <> ?`, interruptedAt, VaultPasswordChangeKind); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE operation_steps
		SET status = CASE WHEN domain='native' THEN 'interrupted' ELSE 'failed' END,
			finished_at = ?
		WHERE status = 'running'`, interruptedAt); err != nil {
		return err
	}
	// The running check or maintenance operation was just marked interrupted,
	// so the vault's own last status says the same instead of failed.
	if _, err := tx.Exec(`UPDATE repositories SET last_check_status = 'interrupted' WHERE last_check_status = 'running'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE repositories SET last_maintenance_status = 'interrupted' WHERE last_maintenance_status = 'running'`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// The clean-up above interrupts operations left queued or running. At a
	// normal start nothing listens yet and the tray reads its state once when
	// it starts; the notice is sent anyway so every operation writer goes
	// through the same call.
	dashboardChanged()
	// Best effort, after the rows are gone: a leftover staged or previous
	// config copy is harmless residue (no credentials), and the next start no
	// longer knows its token, so a failure here is only logged.
	for _, intent := range discardedReconnects {
		if err := engines.DiscardKopiaReconnectArtifacts(intent.repositoryID, intent.intentID); err != nil {
			log.Printf("discarded Kopia reconnect files for vault %s could not be removed: %v", intent.repositoryID, err)
		}
	}
	// Startup status repair remains authoritative even when its corresponding
	// local diagnostic append fails; the file can be absent or incomplete.
	for _, operationID := range append(queuedIDs, neverStartedIDs...) {
		var engine, kind string
		_ = db.QueryRow(`SELECT engine,kind FROM operations WHERE id=?`, operationID).Scan(&engine, &kind)
		_ = operationlog.AppendFinal(operationID, engine, kind, "interrupted", "Application stopped before the operation started.")
	}
	for _, step := range startupSteps {
		status := "failed"
		body := "Application stopped before this step completed."
		if step.domain == "native" {
			status = "interrupted"
			body = "Application stopped before native launch or completion could be durably resolved."
		} else if step.kind == "notification" {
			body = "desktop/webhook notification delivery did not complete because the application stopped"
		}
		_ = operationlog.AppendSection(step.operationID, operationlog.Section{
			Engine: step.engine, Domain: step.domain, Kind: step.kind, Status: status, Body: body,
		})
	}
	for _, operation := range retentionOperations {
		_ = operationlog.AppendSection(operation.id, operationlog.Section{
			Engine: operation.engine, Domain: "native", Kind: "retention", Status: "skipped",
			Body: "Application stopped before immediate native retention could be durably started; retention was not started.",
		})
	}
	for _, operation := range startupOperations {
		_ = operationlog.AppendFinal(operation.id, operation.engine, operation.kind, "interrupted",
			"Application stopped before the operation completed; the operation was marked interrupted.")
	}
	return nil
}

// retireAutomaticRelocationState removes what automatic relocation left
// behind. Automatic relocation (cached vault aliases, mounted fallback, and the
// Kopia reconnect that published an alias) was removed: a vault now runs only
// at its registered location, and a moved vault is reconnected by the user
// through the existing connect/update flow.
//
//   - resolved_repository_path is cleared. Nothing writes it any more, so this
//     is idempotent and runs on every start. A Kopia vault whose native config
//     still points at a former alias reports its ordinary configuration error.
//   - Filesystem Kopia reconnect intents without a pending confirmed
//     connection update are automatic-relocation intents; resuming them would
//     publish an alias again, so they are discarded, and Migrate then deletes
//     their staged and previous config copies. Intents already in cleanup
//     only remove staged local files and are left for the normal startup
//     recovery. Confirmed connection updates keep their intents.
//
// Job aliases (resolved_source_path) are deliberately kept: an alias created by
// automatic relocation stays the job's user-visible location until the user
// changes it. This cleanup needs no schema change.
type discardedKopiaReconnect struct{ repositoryID, intentID string }

func retireAutomaticRelocationState(tx *sql.Tx) ([]discardedKopiaReconnect, error) {
	if _, err := tx.Exec(`UPDATE repositories SET resolved_repository_path='',resolved_repository_observed_at=''
		WHERE resolved_repository_path<>'' OR resolved_repository_observed_at<>''`); err != nil {
		return nil, err
	}
	const automatic = `state<>'cleanup'
		  AND repository_id IN (SELECT id FROM repositories WHERE connector='fs')
		  AND NOT EXISTS (SELECT 1 FROM repository_connection_intents c
			WHERE c.canonical_identity=kopia_filesystem_reconnect_intents.repository_id)`
	rows, err := tx.Query(`SELECT repository_id,intent_id FROM kopia_filesystem_reconnect_intents WHERE ` + automatic)
	if err != nil {
		return nil, err
	}
	discarded := []discardedKopiaReconnect{}
	for rows.Next() {
		var intent discardedKopiaReconnect
		if err := rows.Scan(&intent.repositoryID, &intent.intentID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		discarded = append(discarded, intent)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM kopia_filesystem_reconnect_intents WHERE ` + automatic); err != nil {
		return nil, err
	}
	return discarded, nil
}

// addColumnIfMissing adds one column to a schema 70 table in place when a
// database created by an earlier build doesn't have it yet. New tables get the
// column from CREATE TABLE above; the definition must give existing rows a
// safe default. The schema version stays 70, so an older Replicaro still opens
// the database and simply ignores the column.
func addColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	var present int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, table, column).Scan(&present); err != nil {
		return err
	}
	if present > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition)
	return err
}
