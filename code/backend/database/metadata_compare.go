package database

import (
	"context"
	"database/sql"
	"strings"

	"github.com/local/replicaro/models"
)

// metadataCompareBatch paths are looked up per statement, two parameters each,
// which stays below metadataInsertParameterLimit with room for the snapshot's.
const metadataCompareBatch = 400

// The wanted names are joined first, so every entry is one lookup in the
// files table's unique index and one in the snapshot's block, however large
// the snapshot is. CROSS JOIN keeps SQLite to that order.
const metadataSnapshotEntriesAtPathsSQL = `SELECT f.parent_path,f.name,r.path,v.mode,v.size,v.is_dir,v.mtime
 FROM wanted w
 CROSS JOIN metadata_cache_snapshots s ON s.repository_database_id=? AND s.snapshot_id=?
 CROSS JOIN metadata_cache_entry_sets setrow ON setrow.entry_set_id=s.entry_set_id
 CROSS JOIN metadata_cache_snapshot_roots r ON r.repository_database_id=s.repository_database_id AND r.snapshot_id=s.snapshot_id
 CROSS JOIN metadata_cache_files f ON f.repository_database_id=s.repository_database_id AND f.root=r.normalized_root
	AND f.parent_path=w.parent_path AND f.name=w.name
 CROSS JOIN metadata_cache_block_list_items l ON l.block_list_id=setrow.block_list_id AND l.bucket=f.file_id % setrow.bucket_count
 CROSS JOIN metadata_cache_block_entries e ON e.block_id=l.block_id AND e.file_id=f.file_id
 JOIN metadata_cache_file_versions v ON v.file_id=f.file_id AND v.file_version_id=e.file_version_id`

// ReadyMetadataSnapshotEntriesAtPathsForAuthority returns the entries one
// indexed snapshot holds at the given paths, by path; a path it doesn't hold is
// absent. The empty path is the entry of a source that is itself a file. The
// snapshot must have a single native root, since a path alone doesn't say which
// of several roots it is under. It reports false when the snapshot isn't
// indexed.
func ReadyMetadataSnapshotEntriesAtPathsForAuthority(ctx context.Context, db *sql.DB, authority MetadataReadAuthority, snapshotID string, paths []string) (_ map[string]models.SnapshotEntry, _ bool, err error) {
	handle, _, release, err := metadataCacheReaderForAuthority(ctx, db, authority)
	if err != nil {
		return nil, false, err
	}
	defer func() { err = handle.settle(err) }()
	defer release()
	tx, err := handle.readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	repositoryDatabaseID, err := metadataRepositoryDatabaseIDForAuthority(ctx, tx, authority)
	if err != nil {
		return nil, false, err
	}
	if ready, err := metadataSnapshotReadyInTx(ctx, tx, repositoryDatabaseID, snapshotID); err != nil || !ready {
		return nil, false, err
	}
	result := make(map[string]models.SnapshotEntry, len(paths))
	for start := 0; start < len(paths); start += metadataCompareBatch {
		batch := paths[start:min(start+metadataCompareBatch, len(paths))]
		args := make([]any, 0, 2*len(batch)+2)
		for _, path := range batch {
			parent, name := splitMetadataRelative(path)
			args = append(args, parent, name)
		}
		query := `WITH wanted(parent_path,name) AS (VALUES ` + strings.Repeat("(?,?),", len(batch)-1) + `(?,?)) ` + metadataSnapshotEntriesAtPathsSQL
		if err := readMetadataEntriesAtPaths(ctx, tx, query, append(args, repositoryDatabaseID, snapshotID), result); err != nil {
			return nil, false, err
		}
	}
	return result, true, tx.Commit()
}

func readMetadataEntriesAtPaths(ctx context.Context, tx *sql.Tx, query string, args []any, result map[string]models.SnapshotEntry) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry models.SnapshotEntry
		var parent string
		var isDir int
		if err := rows.Scan(&parent, &entry.Name, &entry.SourceRoot, &entry.Mode, &entry.Size, &isDir, &entry.Modified); err != nil {
			return err
		}
		entry.Path, entry.IsDir = joinMetadataRelative(parent, entry.Name), isDir != 0
		result[entry.Path] = entry
	}
	return rows.Err()
}
