package engines

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/local/replicaro/appdata"
	"github.com/local/replicaro/command"
	"github.com/local/replicaro/models"
)

// ErrColdStorageArchivedObject marks the pinned Restic failure on a regular S3
// connection that the user can fix by reconnecting the vault as Cold Storage.
// Restic's own output is kept separately for operation diagnostics.
var ErrColdStorageArchivedObject = errors.New(models.ColdStorageArchivedObjectHelp)

type resticEngine struct {
	path, statusError string
	custom            bool
}

func newRestic(custom string) Engine {
	path, statusError := detectBinary(ResticID, custom, binaryName("restic"))
	return &resticEngine{path: path, statusError: statusError, custom: custom != ""}
}
func (e *resticEngine) ID() string { return ResticID }
func (e *resticEngine) version(ctx context.Context) (string, error) {
	out, err := e.run(ctx, nil, []string{"version"}, engineVersionTimeout)
	return strings.TrimSpace(out), err
}
func (e *resticEngine) Descriptor() Descriptor {
	return e.descriptor(context.Background())
}
func (e *resticEngine) descriptor(ctx context.Context) Descriptor {
	d := Descriptor{ID: ResticID, Name: "Restic", Compression: "Zstandard", Encryption: "AES-256", Installed: e.path != "", Path: e.path, Operations: operationNames(), JobSettings: []string{"additionalOptions"}, Providers: storageProviderDescriptors(ResticID), Capabilities: capabilitiesFor(ResticID)}
	if e.statusError != "" {
		d.Error = e.statusError
	}
	if e.path != "" {
		if version, err := e.version(ctx); err == nil {
			parsedVersion, parseErr := parseEngineVersion(ResticID, version)
			if parseErr != nil {
				d.Installed = false
				d.Error = "Restic version output is not parseable"
			} else {
				d.Version = parsedVersion.String()
				if e.custom && !semanticVersionEqual(version, "0.20.0") {
					d.CompatibilityWarning = "Custom Restic version is outside the tested 0.20.0 range."
				}
			}
		} else {
			d.Installed = false
			d.Error = "Restic executable is not working: " + err.Error()
		}
	}
	return d
}

func resticLiveOutputEnabled(_ models.Repository, args []string) bool {
	// We found no case where the pinned Restic commands print stored passwords or
	// keys in their normal output, so live output is shown unchanged for every
	// connector. Only the public support export is redacted.
	return eligibleResticLiveCommand(args)
}

func (e *resticEngine) Info(ctx context.Context, repo models.Repository) (output string, err error) {
	out, err := e.runRepo(ctx, repo, []string{"cat", "config"}, command.NoTotalDeadline)
	if err != nil {
		return out, err
	}
	var config struct {
		Version     int    `json:"version"`
		Compression string `json:"compression"`
	}
	if err := json.Unmarshal([]byte(out), &config); err != nil {
		return out, fmt.Errorf("parse restic repository config: %w", err)
	}
	if config.Version != 2 {
		return out, fmt.Errorf("restic repository format v2 with compression is required")
	}
	if strings.EqualFold(config.Compression, "off") {
		return out, fmt.Errorf("restic repository compression is disabled")
	}
	return out, nil
}
func (e *resticEngine) Create(ctx context.Context, repo models.Repository) (output string, err error) {
	// Vault creation runs a user-requested restic init, so stream its output: it
	// shows progress while the HTTP response is still pending. The private config
	// and identity probes still keep their output hidden.
	ctx = command.ContextWithLiveOutputEnabled(ctx)
	out, err := e.runRepo(ctx, repo, []string{"init", "--repository-version", "2", "--compression", "auto"}, command.NoTotalDeadline)
	return out, err
}

func (e *resticEngine) unlock(ctx context.Context, repo models.Repository) (output string, err error) {
	// Deliberately delegate the complete lock decision to Restic. In particular,
	// do not add --remove-all or inspect, classify, or remove lock objects here.
	out, err := e.runRepo(ctx, repo, []string{"unlock"}, command.NoTotalDeadline)
	return out, err
}

// resticCloudOnlyArgs is the backup flag for a job that skips cloud-only
// files, on the given operating system.
//
// Restic registers --exclude-cloud-files only in its Windows and macOS builds;
// the Linux build stops with "unknown flag" and saves nothing. A job saved
// with the option on can still end up on Linux or in Docker (a recovered
// profile, a copied database), and it must back up normally there, so the flag
// is left out instead of refusing the run.
//
// Restic decides which files count by one mark per system:
// FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS on Windows and the "dataless" flag on
// macOS. It doesn't look at where a file is stored, so a file the app has
// already downloaded is backed up like any other. It applies the same check to
// folders, so a folder that carries the mark is left out with everything in it,
// downloaded files included. Whether a sync app marks folders is not known.
//
// Not every app's files carry the Windows attribute. Restic users report (issue
// 4704, pull request 22231; not reproduced here) that Dropbox's online-only
// files show up as irregular files instead. Restic then neither downloads nor
// backs them up and reports `unsupported file type "irregular"` for each one,
// with this flag or without it, so the backup ends with issues.
//
// Restic's changelog says the option can prevent downloads from macOS 14 on; on
// macOS 13 the files are still downloaded. Like all of Restic's file rules, it
// doesn't apply to a source that is itself a file.
func resticCloudOnlyArgs(skip bool, goos string) []string {
	if skip && (goos == "windows" || goos == "darwin") {
		return []string{"--exclude-cloud-files"}
	}
	return nil
}

func (e *resticEngine) Backup(ctx context.Context, repo models.Repository, source string, options BackupOptions) (snapshot models.Snapshot, output string, err error) {
	extra, err := normalizedOptions(options.Settings)
	if err != nil {
		return models.Snapshot{}, "", err
	}
	if err := validateOptions(ResticID, extra); err != nil {
		return models.Snapshot{}, "", err
	}
	_, _, readConcurrency, err := resticConcurrency(repo)
	if err != nil {
		return models.Snapshot{}, "", resticPreparationFailure(err)
	}
	args := []string{"backup", "--json", "--compression", "auto", "--read-concurrency", strconv.Itoa(readConcurrency)}
	if options.Tag != "" {
		args = append(args, "--tag", options.Tag)
	}
	if options.OwnerProfileID != "" {
		args = append(args, "--tag", "replicaro-profile:"+options.OwnerProfileID)
	}
	if options.OwnerJobID != "" {
		args = append(args, "--tag", "replicaro-job:"+options.OwnerJobID)
	}
	if options.OwnerProfileID != "" && options.OwnerJobID != "" {
		for _, tag := range backupPresentationTags(repo) {
			args = append(args, "--tag", tag)
		}
	}
	for _, exclude := range options.Excludes {
		if exclude != "" {
			args = append(args, "--exclude", exclude)
		}
	}
	// Restic skips a folder's contents when the file exists, whatever it
	// contains, and keeps the folder and the marker file itself. A saved
	// Advanced option --exclude-caches can repeat the CACHEDIR.TAG flag;
	// Restic accepts it twice.
	if options.SkipNoBackupFolders {
		args = append(args, "--exclude-if-present", models.NoBackupMarkerFile)
	}
	if options.SkipCacheDirFolders {
		args = append(args, "--exclude-caches")
	}
	if options.SkipMarkerFileName != "" {
		// validated as one plain name without ":" (Restic would read
		// "name:header" as a name plus a required first line)
		args = append(args, "--exclude-if-present", options.SkipMarkerFileName)
	}
	args = append(args, resticCloudOnlyArgs(options.SkipCloudOnlyFiles, runtime.GOOS)...)
	args = append(args, extra...)
	args = append(args, source)
	capture, out, runErr := e.runRepoCommandCaptured(ctx, repo, nil, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if runErr != nil {
		if partial, confirmed := resticPartialSnapshot(capture, runErr); confirmed {
			return partial, out, &BackupSourceReadFailure{SnapshotID: partial.ID, Err: runErr,
				LockedFiles: resticLockedFiles(capture, source, lockedFilesOS)}
		}
		reportBackupStorageFull(ctx, repo, capture, source, options.LogicalSource)
		return models.Snapshot{}, out, runErr
	}
	// Stdout is the exact native machine-readable stream. Successful stderr is
	// carried only in the returned diagnostic body and never enters this parser.
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		return models.Snapshot{}, out, resticCommandFailure(&command.OutputProcessingFailure{Err: openErr}, true)
	}
	snapshot, parseErr := parseResticBackupReader(stdout)
	_ = stdout.Close()
	if parseErr != nil {
		return models.Snapshot{}, out, resticCommandFailure(&command.OutputProcessingFailure{Err: parseErr}, true)
	}
	// The backup summary is sufficient for bounded Job Size accounting but not
	// for marker/source presentation. The pre-reserved cache generation remains
	// dirty until the access-driven native listing rebuilds authoritative headers.
	return snapshot, out, nil
}

func (e *resticEngine) ApplyRetention(ctx context.Context, repo models.Repository, jobUUID string, policy RetentionPolicy) (output string, err error) {
	if policy.Latest <= 0 {
		return "", fmt.Errorf("Restic retention requires an active keep-latest policy")
	}
	if parsed, parseErr := uuid.Parse(jobUUID); parseErr != nil || parsed == uuid.Nil || parsed.String() != jobUUID {
		return "", fmt.Errorf("Restic retention job identity is invalid")
	}
	args := []string{"forget", "--json", "--tag", "replicaro-job:" + jobUUID,
		"--group-by=", "--keep-last", strconv.Itoa(policy.Latest)}
	for _, tier := range []struct {
		flag  string
		value *int
	}{
		{"--keep-hourly", policy.Hourly}, {"--keep-daily", policy.Daily},
		{"--keep-weekly", policy.Weekly}, {"--keep-monthly", policy.Monthly},
		{"--keep-yearly", policy.Yearly},
	} {
		if tier.value != nil {
			if *tier.value <= 0 {
				return "", fmt.Errorf("Restic retention tier %s must be positive when enabled", tier.flag)
			}
			args = append(args, tier.flag, strconv.Itoa(*tier.value))
		}
	}
	// Empty grouping is deliberate: the stable job tag is one native cohort
	// across profile takeover, host changes, and source relocation.
	out, err := e.runRepo(ctx, repo, args, command.NoTotalDeadline)
	return out, err
}
func (e *resticEngine) ListSnapshots(ctx context.Context, repo models.Repository) (snapshots []models.Snapshot, output string, err error) {
	return e.listSnapshots(ctx, repo)
}

type resticSnapshotRow struct {
	ID       string   `json:"id"`
	Tree     string   `json:"tree"`
	Time     string   `json:"time"`
	Hostname string   `json:"hostname"`
	Paths    []string `json:"paths"`
	Tags     []string `json:"tags"`
	Size     struct {
		TotalBytesProcessed int64           `json:"total_bytes_processed"`
		TotalFilesProcessed json.RawMessage `json:"total_files_processed"`
	} `json:"summary"`
}

func decodeResticSnapshotRows(data []byte) ([]resticSnapshotRow, error) {
	return decodeResticSnapshotRowsReader(bytes.NewReader(data))
}

func decodeResticSnapshotRowsReader(reader io.Reader) ([]resticSnapshotRow, error) {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, fmt.Errorf("snapshot inventory is not a JSON array")
	}
	var rows []resticSnapshotRow
	for decoder.More() {
		value, ambiguousCount, err := readUniqueJSONValueAtPath(decoder, nil, []string{"summary", "total_files_processed"})
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		var row resticSnapshotRow
		if err := json.Unmarshal(encoded, &row); err != nil {
			return nil, err
		}
		if ambiguousCount {
			row.Size.TotalFilesProcessed = nil
		}
		rows = append(rows, row)
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim(']') {
		return nil, fmt.Errorf("snapshot inventory has an incomplete JSON array")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("snapshot inventory has trailing JSON")
	}
	return rows, nil
}

func (e *resticEngine) listSnapshots(ctx context.Context, repo models.Repository, ids ...string) ([]models.Snapshot, string, error) {
	result, _, output, _, err := e.listSnapshotRows(ctx, repo, ids...)
	return result, output, err
}

// Restic releases before 0.20.0 exit 0 from `restic snapshots` when they
// can't load some snapshots, list only what they could load, and may print one
// of these lines on stderr:
//
//	could not load snapshots: <error>
//	Ignoring "<full snapshot id>": failed to load snapshot <short id>: <error>
//
// With a local repository, an unreadable snapshots folder gives the first line
// and an unreadable snapshot file that Restic has no cached copy of gives the
// second. Pinned Restic (0.20.0) exits 1 in both cases instead, with nothing
// on stdout, so the listing fails as a whole. With rclone's `local` backend
// (pinned rclone 1.76.0), pinned Restic also fails on an unreadable snapshot
// file after its own load retries, but an unreadable snapshots folder still
// gives exit 0 and `[]` with only rclone's own error on stderr, which these
// lines don't cover. Other rclone backends may report these failures
// differently.
//
// The lines are still matched because a custom Restic binary may be older than
// the pinned one; Replicaro accepts it and only warns that it is outside the
// tested version. Do not drop this match while such binaries are accepted.
// These are Restic 0.19.1's texts, matched exactly.
// TestRealResticSnapshotListingPremises pins what the pinned Restic does
// instead; if a Restic update changes that, the test must fail first.
const (
	resticCouldNotLoadSnapshots = "could not load snapshots"
	resticIgnoringSnapshot      = `Ignoring "`
	resticFailedToLoadSnapshot  = `": failed to load snapshot`
)

// resticIgnoredSnapshotLine reads the snapshot ID from an `Ignoring` line.
// Restic quotes the full ID in the same lowercase 64-character form that
// `snapshots --json` lists, so it can be compared with listed IDs as it is.
var resticIgnoredSnapshotLine = regexp.MustCompile(`^Ignoring "([0-9a-f]{64})": failed to load snapshot `)

// ResticIgnoredSnapshotID returns the full snapshot ID that one of Restic's
// `Ignoring "<id>": failed to load snapshot …` lines names. It returns false
// for every other line, including an `Ignoring` line in a shape it doesn't
// know, so callers must treat false as "this warning names no snapshot".
func ResticIgnoredSnapshotID(line string) (string, bool) {
	match := resticIgnoredSnapshotLine.FindStringSubmatch(line)
	if match == nil {
		return "", false
	}
	return match[1], true
}

// resticSnapshotLoadWarnings returns, unchanged, the stderr lines of one
// `restic snapshots` run in which Restic said it skipped snapshots it could
// not load. Other stderr lines (lock and retry messages) are left out.
func resticSnapshotLoadWarnings(stderr io.Reader) (string, error) {
	var warnings []string
	reader := bufio.NewReader(stderr)
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.Contains(line, resticCouldNotLoadSnapshots) ||
			(strings.Contains(line, resticIgnoringSnapshot) && strings.Contains(line, resticFailedToLoadSnapshot)) {
			warnings = append(warnings, line)
		}
		if err == io.EOF {
			return strings.Join(warnings, "\n"), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func (e *resticEngine) listSnapshotRows(ctx context.Context, repo models.Repository, ids ...string) ([]models.Snapshot, []resticSnapshotRow, string, string, error) {
	args := []string{"snapshots", "--json"}
	args = append(args, ids...)
	capture, out, err := e.runRepoCommandCaptured(ctx, repo, nil, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return nil, nil, out, "", err
	}
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		failure := &command.OutputProcessingFailure{Err: fmt.Errorf("parse restic snapshots: %w", openErr)}
		return nil, nil, out, "", resticCommandFailure(failure, true)
	}
	rows, err := decodeResticSnapshotRowsReader(stdout)
	_ = stdout.Close()
	if err != nil {
		failure := &command.OutputProcessingFailure{Err: fmt.Errorf("parse restic snapshots: %w", err)}
		return nil, nil, out, "", resticCommandFailure(failure, true)
	}
	outputFailure := func(err error) error {
		return resticCommandFailure(&command.OutputProcessingFailure{Err: err}, true)
	}
	// Read the complete captured stderr rather than the bounded diagnostic
	// excerpt in out, which also mixes in stdout (snapshot paths and tags).
	stderr, openErr := capture.OpenStderr()
	if openErr != nil {
		return nil, nil, out, "", outputFailure(fmt.Errorf("read restic snapshots warnings: %w", openErr))
	}
	loadWarnings, warningsErr := resticSnapshotLoadWarnings(stderr)
	_ = stderr.Close()
	if warningsErr != nil {
		return nil, nil, out, "", outputFailure(fmt.Errorf("read restic snapshots warnings: %w", warningsErr))
	}
	result := make([]models.Snapshot, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		if strings.TrimSpace(row.ID) == "" || strings.TrimSpace(row.Time) == "" || len(row.Paths) == 0 {
			return nil, nil, out, "", outputFailure(fmt.Errorf("parse restic snapshots: snapshot is missing id, time, or source"))
		}
		if !resticSnapshotIDPattern.MatchString(row.ID) {
			return nil, nil, out, "", outputFailure(fmt.Errorf("parse restic snapshots: snapshot id %q is not a full canonical ID", row.ID))
		}
		parsedTime, parseErr := time.Parse(time.RFC3339Nano, row.Time)
		if parseErr != nil {
			return nil, nil, out, "", outputFailure(fmt.Errorf("parse restic snapshots: snapshot %q has malformed time", row.ID))
		}
		roots := make([]models.SnapshotSourceRoot, 0, len(row.Paths))
		rootSeen := map[string]bool{}
		for _, path := range row.Paths {
			if path == "" {
				return nil, nil, out, "", outputFailure(fmt.Errorf("parse restic snapshots: snapshot %q has an empty source path", row.ID))
			}
			if !rootSeen[path] {
				rootSeen[path] = true
				roots = append(roots, models.WithSnapshotNativeRootIdentity(models.SnapshotSourceRoot{Path: path, Host: row.Hostname}))
			}
		}
		source := row.Paths[0]
		if seen[row.ID] {
			return nil, nil, out, "", outputFailure(fmt.Errorf("parse restic snapshots: duplicate snapshot id %q", row.ID))
		}
		seen[row.ID] = true
		result = append(result, models.SnapshotWithTags(models.Snapshot{ID: row.ID, Timestamp: parsedTime.UTC().Format(time.RFC3339Nano), Source: source, SourceRoots: roots, NativeSourcePaths: append([]string(nil), row.Paths...), NativeSourceHost: row.Hostname, TotalFileCount: optionalNativeFileCount(row.Size.TotalFilesProcessed), Size: formatBytes(row.Size.TotalBytesProcessed)}, row.Tags))
	}
	return result, rows, out, loadWarnings, nil
}

func (e *resticEngine) ListPath(ctx context.Context, repo models.Repository, id, path string) ([]models.SnapshotEntry, string, error) {
	return e.listPath(ctx, repo, id, path, false)
}

// This only decides how snapshots are indexed; it doesn't affect profile
// visibility or retention. A deleted job keeps its native source layout.
// Profile markers are handled separately by the presentation classifier.
func resticHasJobTag(tags []string) bool {
	count := 0
	for _, tag := range tags {
		if tag != "replicaro-job" && !strings.HasPrefix(tag, models.SnapshotOwnershipMarkerPrefix) {
			continue
		}
		value := strings.TrimPrefix(tag, models.SnapshotOwnershipMarkerPrefix)
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return false
		}
		count++
	}
	return count == 1
}
func (e *resticEngine) ListPathRecursive(ctx context.Context, repo models.Repository, id, path string) ([]models.SnapshotEntry, string, error) {
	return e.listPath(ctx, repo, id, path, true)
}
func (e *resticEngine) listPath(ctx context.Context, repo models.Repository, id, path string, recursive bool) (entries []models.SnapshotEntry, output string, err error) {
	source, sourceOutput, sourceErr := e.snapshotSource(ctx, repo, id)
	if sourceErr != nil {
		return nil, sourceOutput, sourceErr
	}
	return e.listPathFromSource(ctx, repo, id, source, path, recursive)
}

func (e *resticEngine) listPathFromSource(ctx context.Context, repo models.Repository, id, source, path string, recursive bool) (entries []models.SnapshotEntry, output string, err error) {
	commandSource, commandSourceErr := resticSnapshotTreePath(source)
	if commandSourceErr != nil {
		return nil, "", commandSourceErr
	}
	storedPath := commandSource
	requestedPath := ""
	if path != "" {
		var ok bool
		storedPath, ok = resticStoredPath(commandSource, path)
		if !ok {
			return nil, "", fmt.Errorf("restic path %q is outside snapshot source", path)
		}
		requestedPath, ok = normalizeResticEntryPath(normalizeResticPath(source), storedPath)
		if !ok {
			return nil, "", fmt.Errorf("restic path %q is outside snapshot source", path)
		}
	}
	args := []string{"ls", "--json", id}
	if source != "/" || path != "" {
		args = append(args, resticPathFilter(storedPath))
	}
	if recursive {
		args = append(args, "--recursive")
	}
	capture, out, err := e.runRepoCommandCaptured(ctx, repo, nil, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return nil, out, err
	}
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		failure := &command.OutputProcessingFailure{Err: fmt.Errorf("parse restic listing: %w", openErr)}
		return nil, out, resticCommandFailure(failure, true)
	}
	entries, parseErr := parseResticDirectoryEntriesReader(stdout, id, source, requestedPath, recursive)
	_ = stdout.Close()
	if parseErr != nil {
		parseErr = resticCommandFailure(&command.OutputProcessingFailure{Err: parseErr}, true)
	}
	return entries, out, parseErr
}

type resticSnapshotIndexSession struct {
	engine       *resticEngine
	repo         models.Repository
	snapshots    []SnapshotIndexItem
	loadWarnings string
}

// SnapshotLoadWarnings returns the "could not load snapshots" and
// `Ignoring "…": failed to load snapshot` lines Restic printed while producing
// this session's listing, or "" when there were none.
func (s *resticSnapshotIndexSession) SnapshotLoadWarnings() string { return s.loadWarnings }

// ResticSnapshotLoadWarnings returns the snapshot load warnings of a Restic
// header listing session (see resticSnapshotLoadWarnings). It returns "" for
// any other session, including Kopia's.
func ResticSnapshotLoadWarnings(session SnapshotIndexSession) string {
	reporter, ok := session.(interface{ SnapshotLoadWarnings() string })
	if !ok {
		return ""
	}
	return reporter.SnapshotLoadWarnings()
}

type resticSnapshotIndexReference struct {
	Sources []string
	Tree    string
}

func (s *resticSnapshotIndexSession) Snapshots() []SnapshotIndexItem { return s.snapshots }
func (s *resticSnapshotIndexSession) Close() error                   { return nil }
func (s *resticSnapshotIndexSession) ListPathRecursive(ctx context.Context, snapshot SnapshotIndexItem, path string) ([]models.SnapshotEntry, string, error) {
	reference, ok := snapshot.NativeReference.(resticSnapshotIndexReference)
	if !ok || len(reference.Sources) == 0 {
		return nil, "", fmt.Errorf("restic snapshot %q has no reusable source reference", snapshot.Snapshot.ID)
	}
	var entries []models.SnapshotEntry
	var outputs []string
	for _, source := range reference.Sources {
		if source == "" {
			return nil, strings.Join(outputs, "\n"), fmt.Errorf("restic snapshot %q has an empty reusable source reference", snapshot.Snapshot.ID)
		}
		rootEntries, output, err := s.engine.listPathFromSource(ctx, s.repo, snapshot.Snapshot.ID, source, path, true)
		outputs = append(outputs, output)
		if err != nil {
			return nil, strings.Join(outputs, "\n"), err
		}
		for index := range rootEntries {
			rootEntries[index].SourceRoot = source
		}
		entries = append(entries, rootEntries...)
	}
	return entries, strings.Join(outputs, "\n"), nil
}

func (e *resticEngine) BeginSnapshotIndex(ctx context.Context, repo models.Repository) (SnapshotIndexSession, string, error) {
	snapshots, rows, output, loadWarnings, err := e.listSnapshotRows(ctx, repo)
	if err != nil {
		return nil, output, err
	}
	items := make([]SnapshotIndexItem, 0, len(snapshots))
	for index, snapshot := range snapshots {
		if !resticHasJobTag(snapshot.Tags) {
			// Index native imports beneath their actual archive root. Keep the
			// native header roots returned by ListSnapshots intact for adoption.
			snapshot.SourceRoots = []models.SnapshotSourceRoot{models.WithSnapshotNativeRootIdentity(models.SnapshotSourceRoot{Path: "/", Host: snapshot.NativeSourceHost})}
		}
		sources := make([]string, 0, len(snapshot.SourceRoots))
		for _, root := range snapshot.SourceRoots {
			sources = append(sources, root.Path)
		}
		if len(sources) == 0 {
			sources = append(sources, snapshot.Source)
		}
		tree := rows[index].Tree
		if tree != "" && !resticSnapshotIDPattern.MatchString(tree) {
			return nil, output, fmt.Errorf("parse restic snapshots: snapshot %q has invalid tree identity", snapshot.ID)
		}
		identity := ""
		if tree != "" {
			identityBytes, marshalErr := json.Marshal(struct {
				Tree    string   `json:"tree"`
				Sources []string `json:"sources"`
			}{Tree: tree, Sources: append([]string(nil), rows[index].Paths...)})
			if marshalErr != nil {
				return nil, output, fmt.Errorf("encode restic content identity: %w", marshalErr)
			}
			identity = string(identityBytes)
		}
		items = append(items, SnapshotIndexItem{
			Snapshot: snapshot, NativeContentIdentity: identity,
			NativeReference: resticSnapshotIndexReference{Sources: sources, Tree: tree},
		})
	}
	return &resticSnapshotIndexSession{engine: e, repo: repo, snapshots: items, loadWarnings: loadWarnings}, output, nil
}
func (e *resticEngine) Restore(ctx context.Context, repo models.Repository, id string, options RestoreOptions) (output string, err error) {
	if err := ValidateSnapshotIDArgument(id); err != nil {
		return "", resticPreparationFailure(err)
	}
	selection, err := validateRestoreOptions(options)
	if err != nil {
		return "", err
	}
	if options.OriginalLocation {
		return "", fmt.Errorf("restic original-location restore is unsupported")
	}
	layout, err := e.restoreLayout(ctx, repo, id, selection, options)
	if err != nil {
		return "", resticPreparationFailure(err)
	}
	// --json is how a partly failed restore is recognised. Restic carries on
	// past files it cannot write and ends with exit code 1, but so does every
	// fatal failure; only the structured records (per-file errors, the summary
	// and "There were N errors") tell them apart. See
	// resticRestoreCompletedWithErrors before removing it or reading the text
	// output instead.
	args := []string{"restore", "--json", layout.selector, "--target", layout.target}
	if layout.include != "" {
		args = append(args, "--include", resticLiteralIncludePath(layout.include))
	}
	switch options.ConflictMode {
	case "always":
		args = append(args, "--overwrite", "always")
	case "never":
		args = append(args, "--overwrite", "never")
	default:
		return "", fmt.Errorf("unsupported Restic conflict mode %q", options.ConflictMode)
	}
	capture, out, err := e.runRepoCommandCaptured(ctx, repo, nil, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		if count, reported := resticRestoreCompletedWithErrors(capture, err); reported {
			return out, &RestoreCompletedWithErrors{Engine: ResticID, NativeErr: err, Errors: count}
		}
	}
	return out, err
}

// resticRestoreLayout is the part of a restore command that decides what lands
// where: restic restore <selector> --target <target> [--include <include>].
type resticRestoreLayout struct{ selector, target, include string }

// restoreLayout chooses the layout of a restore before anything is written.
//
// Restic recreates every folder between the tree it is pointed at and the
// restored files. Pointed at the snapshot, or at the source of a selected item,
// that is the full recorded path (<destination>/home/me/photos/...), which is
// rarely what somebody restoring one folder wants and not what Kopia does. So
// the restore is pointed as deep as possible: at the folder itself, whose
// contents then land directly in the target, or at the folder that holds the
// item, with the item as the only include. Both are Restic's own
// <snapshot>:<subfolder> form; Replicaro never moves what Restic wrote.
//
// Which of the two a folder gets matters for more than its place: Restic
// restores the owner, permissions and dates of everything below the tree it is
// pointed at, but not of that tree's own folder, because it doesn't see the
// target as part of the backup. So a folder that gets a subfolder under its own
// name is restored as an include of its parent and keeps those attributes. A
// folder that must be called something else (photos_1, or a name made valid for
// Windows) can only be the tree itself, and its new folder then has the
// attributes Restic creates folders with. The same goes for a destination that
// receives a folder's contents.
//
// That form needs the subfolder to exist in the backup under the recorded path.
// It doesn't always: an unmanaged backup made with a relative path
// (restic backup docs) records the absolute source but stores the tree from
// "docs" on. "restic cat tree" answers that first. When it can't confirm the
// subfolder, the full-path layout is used, which works for every backup, and
// the operation says so. A cancelled check ends the restore, and so does a
// vault that can't be opened. After the restore command has started, its result
// stands: a second attempt with the other layout would mix two layouts in one
// destination.
func (e *resticEngine) restoreLayout(ctx context.Context, repo models.Repository, id, selection string, options RestoreOptions) (resticRestoreLayout, error) {
	target := options.Destination
	switch {
	case options.FileRootVersion:
		// The single file of a source, confirmed by the metadata cache. There is
		// no other layout to fall back to here, so there is nothing to check.
		if selection != "" {
			return resticRestoreLayout{}, fmt.Errorf("restic file version restore cannot also select a path")
		}
		parent, name, err := resticFileRootParentAndName(options.NativeRoot.Path)
		if err != nil {
			return resticRestoreLayout{}, err
		}
		selector, err := resticRestoreSnapshotID(id, parent)
		return resticRestoreLayout{selector, target, name}, err

	case selection != "":
		if options.NativeRoot.Path == "" {
			return resticRestoreLayout{}, fmt.Errorf("restic selected restore requires an exact native source root")
		}
		root, err := resticSnapshotTreePath(options.NativeRoot.Path)
		if err != nil {
			return resticRestoreLayout{}, err
		}
		item := strings.TrimSuffix(root, "/") + "/" + selection
		index := strings.LastIndexByte(item, '/')
		tree, include := item[:index], item[index+1:]
		subfolder := target
		if options.SelectionIsFolder && options.DestinationName != "" {
			// One of several items in the same destination (see RestoreNames).
			if subfolder, err = restoreDestinationChild(target, options.DestinationName); err != nil {
				return resticRestoreLayout{}, err
			}
		}
		if options.SelectionIsFolder && options.DestinationName != include {
			tree, include, target = item, "", subfolder
			if options.DestinationName != "" {
				reportChangedFolderName(options, selection, target)
			}
		} else if !strings.Contains(selection, "/") {
			// The item is directly in its source, so both layouts are this one.
			return resticRestoreLayout{id + ":" + root, target, include}, nil
		}
		found, err := e.resticTreeFound(ctx, repo, id+":"+tree, "")
		if err != nil {
			return resticRestoreLayout{}, err
		}
		if found {
			return resticRestoreLayout{id + ":" + tree, target, include}, nil
		}
		// A folder keeps its own subfolder here too, or the full path of two
		// items could end in the same place.
		target = subfolder
		landed := selection
		if options.SelectionIsFolder {
			landed = pathpkg.Join(options.DestinationName, selection)
		}
		reportResticFullPath(options, landed, tree)
		return resticRestoreLayout{id + ":" + root, target, selection}, nil

	case options.SoleSourceRoot:
		if options.NativeRoot.Path == "" {
			return resticRestoreLayout{}, fmt.Errorf("restic single-source restore requires an authoritative native source root")
		}
		// The full-path layout of a Windows network folder needs a folder named
		// \\server\share, which Windows can't create. A job's backup of one is
		// therefore always restored from the source itself, also when the checks
		// below can't confirm it.
		uncJob := options.JobBackup && strings.HasPrefix(options.NativeRoot.Path, `\\`)
		root, rootErr := resticSnapshotTreePath(options.NativeRoot.Path)
		if rootErr == nil && !options.JobBackup {
			kind, err := e.resticLoneSourceType(ctx, repo, id, root)
			if err != nil {
				return resticRestoreLayout{}, err
			}
			if kind == "dir" {
				return resticRestoreLayout{id + ":" + root, target, ""}, nil
			}
			if parent, name, err := resticFileRootParentAndName(options.NativeRoot.Path); kind == "file" && err == nil {
				selector, err := resticRestoreSnapshotID(id, parent)
				return resticRestoreLayout{selector, target, name}, err
			}
			reportResticFullPath(options, "", options.NativeRoot.Path)
			return resticRestoreLayout{id, target, ""}, nil
		}
		if rootErr == nil {
			found, err := e.resticTreeFound(ctx, repo, id+":"+root, "")
			if err != nil {
				return resticRestoreLayout{}, err
			}
			if found {
				return resticRestoreLayout{id + ":" + root, target, ""}, nil
			}
		} else if uncJob {
			return resticRestoreLayout{}, rootErr
		}
		// Not a folder in the backup. The source may be a single file, which
		// Restic can only restore from the folder that holds it. The folder
		// existing isn't enough here: an include that matches nothing restores
		// nothing and still exits 0, so the file itself has to be listed in it.
		if parent, name, err := resticFileRootParentAndName(options.NativeRoot.Path); err == nil {
			selector, err := resticRestoreSnapshotID(id, parent)
			if err != nil {
				return resticRestoreLayout{}, err
			}
			found, err := e.resticTreeFound(ctx, repo, selector, name)
			if err != nil {
				return resticRestoreLayout{}, err
			}
			if found {
				return resticRestoreLayout{selector, target, name}, nil
			}
		}
		if uncJob {
			return resticRestoreLayout{id + ":" + root, target, ""}, nil
		}
		reportResticFullPath(options, "", options.NativeRoot.Path)
	}
	// The whole snapshot: several sources keep their full paths, because those
	// are what tells them apart below one destination.
	return resticRestoreLayout{id, target, ""}, nil
}

func reportResticFullPath(options RestoreOptions, relative, item string) {
	if options.ReportDestination != nil {
		options.ReportDestination(relative, fmt.Sprintf("Replicaro restore layout: %q could not be restored on its own from this backup, so the folder layout stored in the backup is kept.", item))
	}
}

// resticLoneSourceType returns the type ("dir" or "file") of a whole backup's
// only source, and "" unless everything in the backup is that source.
//
// It is for backups Replicaro's own jobs didn't make. Their recorded source is
// absolute even when the backup was made with a relative path, while the files
// are stored from the relative path on, and then the recorded path can exist in
// the backup and mean something else. "cd /mnt && restic backup ." records /mnt
// and stores the contents of /mnt at the top. If there is a folder /mnt/mnt, it
// is stored as /mnt, so <snapshot>:/mnt opens that inner folder, and restoring
// it would leave out every other file and still end in success. Seeing that the
// path opens is therefore not enough for such a backup.
//
// Instead every level above the source, from the top of the backup down, has to
// hold one node, which is the next element of the recorded path. Then nothing
// in the backup is outside the source, whatever path it was made with, and
// restoring only the source can't lose a file. Backups made with an absolute
// path always look like that. The others keep the stored layout.
//
// Don't use this for the backups of Replicaro's jobs: they are always made with
// the absolute path, and each level costs one Restic command, which has to open
// the vault first.
func (e *resticEngine) resticLoneSourceType(ctx context.Context, repo models.Repository, id, root string) (string, error) {
	kind, above := "dir", ""
	for _, name := range strings.FieldsFunc(root, func(r rune) bool { return r == '/' }) {
		var nodes []resticTreeNode
		selector := id + ":" + above
		if above == "" {
			selector += "/"
		}
		found, err := e.resticTree(ctx, repo, selector, &nodes)
		if err != nil {
			return "", err
		}
		if !found || len(nodes) != 1 || !nodes[0].named(name) {
			return "", nil
		}
		kind, above = nodes[0].Type, above+"/"+name
	}
	if kind != "dir" && kind != "file" {
		return "", nil
	}
	return kind, nil
}

// resticTreeNode is one entry of a folder in "restic cat tree" output.
type resticTreeNode struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// named compares with a real name. Restic writes node names Go-quoted without
// the surrounding quotes, on top of the JSON encoding: a name with a double
// quote reads a\"b here.
func (node resticTreeNode) named(name string) bool {
	quoted := strconv.Quote(name)
	return node.Name == quoted[1:len(quoted)-1]
}

// resticTreeFound reports whether the backup has the folder that selector
// (<snapshot>:<path>) names and, when file is set, whether that folder lists a
// regular file of that name.
func (e *resticEngine) resticTreeFound(ctx context.Context, repo models.Repository, selector, file string) (bool, error) {
	if file == "" {
		return e.resticTree(ctx, repo, selector, nil)
	}
	var nodes []resticTreeNode
	if found, err := e.resticTree(ctx, repo, selector, &nodes); !found {
		return false, err
	}
	for _, node := range nodes {
		if node.named(file) && node.Type == "file" {
			return true, nil
		}
	}
	return false, nil
}

// resticTree runs "restic cat tree" on a folder of the backup, reports whether
// the backup has that folder, and reads what is in it when nodes is set.
//
// Restic exits 1 for a file and for a missing path, and that is the answer
// "no", as is a listing that can't be read: the caller then uses a layout that
// needs no such folder. A cancelled restore is an error, and so are the exit
// codes that say Restic couldn't open the vault at all. Those say nothing about
// the folder, so they must not change where the files go. The restore ends
// before it starts, and shows Restic's message, which is the one the restore
// command itself would have ended with.
//
// The output is the folder's listing and can be large, so it is captured to a
// file like the other listings and never shown in the operation's log.
func (e *resticEngine) resticTree(ctx context.Context, repo models.Repository, selector string, nodes *[]resticTreeNode) (bool, error) {
	capture, _, err := e.runRepoCommandCaptured(ctx, repo, nil, []string{"cat", "tree", selector}, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	switch code, _ := ResticExitCode(err); code {
	case ResticExitNoRepository, ResticExitLocked, ResticExitWrongPassword:
		return false, &userSafeConnectorError{message: err.Error(), cause: err}
	}
	if err != nil || nodes == nil {
		return err == nil, nil
	}
	if capture == nil {
		return false, nil
	}
	stdout, err := capture.OpenStdout()
	if err != nil {
		return false, nil
	}
	defer stdout.Close()
	var tree struct {
		Nodes []resticTreeNode `json:"nodes"`
	}
	if err := json.NewDecoder(stdout).Decode(&tree); err != nil {
		return false, nil
	}
	*nodes = tree.Nodes
	return true, nil
}

func (e *resticEngine) snapshotSource(ctx context.Context, repo models.Repository, id string) (string, string, error) {
	capture, out, err := e.runRepoCommandCaptured(ctx, repo, nil, []string{"snapshots", "--json", id}, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return "", out, resticPreparationFailure(err)
	}
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		failure := &command.OutputProcessingFailure{Err: fmt.Errorf("parse restic snapshot sources: %w", openErr)}
		return "", out, resticCommandFailure(failure, true)
	}
	source, err := parseResticSnapshotSourceReader(stdout, id)
	_ = stdout.Close()
	if err != nil {
		return "", out, resticCommandFailure(&command.OutputProcessingFailure{Err: err}, true)
	}
	return source, out, nil
}

func parseResticSnapshotSource(out, id string) (string, error) {
	return parseResticSnapshotSourceReader(strings.NewReader(out), id)
}

func parseResticSnapshotSourceReader(reader io.Reader, id string) (string, error) {
	var rows []struct {
		ID    string   `json:"id"`
		Paths []string `json:"paths"`
		Tags  []string `json:"tags"`
	}
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&rows); err != nil {
		return "", fmt.Errorf("parse restic snapshot sources: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return "", fmt.Errorf("parse restic snapshot sources: trailing JSON")
		}
		return "", fmt.Errorf("parse restic snapshot sources: trailing data: %w", err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if strings.TrimSpace(row.ID) == "" || seen[row.ID] {
			return "", fmt.Errorf("restic snapshot source lookup returned a missing or duplicate ID")
		}
		seen[row.ID] = true
	}
	if len(rows) == 1 && rows[0].ID == id && len(rows[0].Paths) > 0 && !resticHasJobTag(rows[0].Tags) {
		for _, source := range rows[0].Paths {
			if source == "" {
				return "", fmt.Errorf("restic snapshot %q has an empty source path", id)
			}
		}
		return "/", nil
	}
	if len(rows) == 1 && rows[0].ID == id && len(rows[0].Paths) == 1 && rows[0].Paths[0] != "" {
		return rows[0].Paths[0], nil
	}
	if len(rows) == 1 && rows[0].ID == id && len(rows[0].Paths) != 1 {
		return "", fmt.Errorf("restic snapshot %q is an unsupported multi-root snapshot (expected exactly one source path)", id)
	}
	return "", fmt.Errorf("restic snapshot %q has no recorded source path", id)
}

// resticFileRootParentAndName splits a single-file root into the archive tree
// folder that holds it and the file's name. Restic can't restore a file by
// naming it as the snapshot subfolder (<id>:/home/me/report.txt fails with
// "not a directory"), so the file is restored from its parent folder with the
// file as the only include, which writes <target>/<name> just like a selected
// file inside a folder.
//
// The split is on the archive tree path, where "/" is the only separator: a
// backslash in a POSIX name stays part of the name, a drive root becomes
// /C/..., and a UNC root keeps its /\\server\share volume component in the
// parent, which then goes through resticRestoreSnapshotID like any other
// UNC subfolder. The name gets the same check as a selected name, because an
// include that matches nothing still exits 0 having restored nothing.
func resticFileRootParentAndName(root string) (parent, name string, err error) {
	if root == "" {
		return "", "", fmt.Errorf("restic file version restore requires an exact native source root")
	}
	tree, err := resticSnapshotTreePath(root)
	if err != nil {
		return "", "", err
	}
	index := strings.LastIndexByte(tree, '/')
	parent, name = tree[:index], tree[index+1:]
	if name == "" {
		return "", "", fmt.Errorf("restic file version restore requires a root that names a file")
	}
	if parent == "" {
		parent = "/"
	}
	if err := validateRestoreSelectionName(ResticID, name, runtime.GOOS); err != nil {
		return "", "", err
	}
	return parent, name, nil
}

func resticRestoreSnapshotID(id, source string) (string, error) {
	// Restic subfolder selectors address its archive tree, not the spelling in
	// the snapshot header. This distinction matters for Windows volumes: drives
	// are virtual /C/... roots and UNC volumes are one /\\server\share component.
	// Keep the conversion here so listing and restore cannot drift apart.
	commandSource, err := resticSnapshotTreePath(source)
	if err != nil {
		return "", err
	}
	return id + ":" + resticPathFilter(commandSource), nil
}

func (e *resticEngine) DeleteSnapshot(ctx context.Context, repo models.Repository, id string) (output string, err error) {
	return e.DeleteSnapshots(ctx, repo, []string{id})
}
func (e *resticEngine) DeleteSnapshots(ctx context.Context, repo models.Repository, ids []string) (output string, err error) {
	for _, id := range ids {
		if err := ValidateSnapshotIDArgument(id); err != nil {
			return "", err
		}
	}
	args := append([]string{"forget"}, ids...)
	out, err := e.runRepo(ctx, repo, args, command.NoTotalDeadline)
	return out, err
}
func (e *resticEngine) Check(ctx context.Context, repo models.Repository) (output string, err error) {
	// Cold storage has no integrity check path at all. The whole-repository
	// check would read every archived pack, and the snapshot-filtered
	// `check --read-data <id>` that cold vaults could once use was removed with
	// the unused snapshot check endpoint. Don't add a snapshot argument back
	// here as a way around this refusal.
	if repo.ColdStorage {
		return "", fmt.Errorf("%s", models.ColdStorageIntegrityHelp)
	}
	args := []string{"check", "--read-data"}
	// Replicaro runs integrity checks only for the current vault owner and
	// serializes all of its own work with the managed vault UUID lock. For the
	// supported external-backup overlap, Restic's publication order keeps this
	// safe: an unindexed pack is a non-critical additional file, an
	// indexed pack is verified even if its snapshot was not captured, and a pack
	// published after enumeration is deferred to the next check. Success covers
	// the repository view captured by this run, not every concurrent upload.
	// Restic mutations started outside Replicaro aren't covered by any of this
	// and must not run at the same time as this no-lock check.
	out, err := e.runRepoWithGlobal(ctx, repo, []string{"--no-cache", "--no-lock"}, args, command.NoTotalDeadline)
	return out, err
}
func (e *resticEngine) Maintenance(ctx context.Context, repo models.Repository) (output string, err error) {
	out, err := e.runRepo(ctx, repo, []string{"prune"}, command.NoTotalDeadline)
	return out, err
}

func (e *resticEngine) changeRepositoryPassword(ctx context.Context, repo models.Repository, newPassword, _ string, nativeInputPath string) (output string, err error) {
	if err := models.ValidateVaultPassword(newPassword); err != nil {
		return "", requestedOperationPreparationFailure(ResticID, err)
	}
	if filepath.Base(nativeInputPath) != "restic-new-password.txt" {
		return "", requestedOperationPreparationFailure(ResticID, fmt.Errorf("native password input path is invalid"))
	}
	args := []string{"key", "passwd", "--new-password-file", nativeInputPath}
	if hint, ok := ctx.Value(resticKeyHintKey{}).(string); ok {
		if !resticKeyIDPattern.MatchString(hint) {
			return "", requestedOperationPreparationFailure(ResticID, fmt.Errorf("Restic key hint is invalid"))
		}
		// `key passwd` replaces the key the committed password opened. When
		// another key has the same password, Restic would otherwise pick
		// whichever it tries first, so the change is pointed at the key
		// recorded before the first launch, on every launch.
		args = append(args, "--key-hint", hint)
	}
	return e.runRepo(ctx, repo, args, command.NoTotalDeadline)
}

type resticKeyHintKey struct{}

var resticKeyIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ContextWithResticKeyHint makes the Restic password change started with ctx
// replace the key with this full ID.
func ContextWithResticKeyHint(ctx context.Context, keyID string) context.Context {
	return context.WithValue(ctx, resticKeyHintKey{}, keyID)
}

// listKeys runs `key list --json` with repo.Passphrase and returns the full
// key IDs and the ID of the key that password opened.
func (e *resticEngine) listKeys(ctx context.Context, repo models.Repository) (current string, ids []string, err error) {
	output, err := e.runRepo(ctx, repo, []string{"key", "list", "--json"}, command.NoTotalDeadline)
	if err != nil {
		return "", nil, err
	}
	var keys []struct {
		Current bool   `json:"current"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(output), &keys); err != nil {
		return "", nil, fmt.Errorf("parse Restic key list: %w", err)
	}
	for _, key := range keys {
		if !resticKeyIDPattern.MatchString(key.ID) {
			return "", nil, fmt.Errorf("Restic key list has an invalid key ID")
		}
		if key.Current {
			if current != "" {
				return "", nil, fmt.Errorf("Restic key list has more than one current key")
			}
			current = key.ID
		}
		ids = append(ids, key.ID)
	}
	if current == "" {
		return "", nil, fmt.Errorf("Restic key list has no current key")
	}
	return current, ids, nil
}

// removeKey runs `key remove <id>` with repo.Passphrase. Restic refuses to
// remove the key that password opened.
func (e *resticEngine) removeKey(ctx context.Context, repo models.Repository, keyID string) (string, error) {
	if !resticKeyIDPattern.MatchString(keyID) {
		return "", fmt.Errorf("Restic key ID is invalid")
	}
	return e.runRepo(ctx, repo, []string{"key", "remove", keyID}, command.NoTotalDeadline)
}

func (e *resticEngine) probeRepositoryPassword(ctx context.Context, repo models.Repository) (string, error) {
	var fingerprint string
	ctx = context.WithValue(ctx, resticRawConfigObserverKey{}, func(output string) error {
		var config struct {
			Version     int    `json:"version"`
			Compression string `json:"compression"`
		}
		if err := json.Unmarshal([]byte(output), &config); err != nil || config.Version != 2 || strings.EqualFold(config.Compression, "off") {
			return fmt.Errorf("native Restic repository config is invalid")
		}
		digest := sha256.Sum256(append([]byte(output), []byte("\x00"+ResticID)...))
		fingerprint = hex.EncodeToString(digest[:])
		return nil
	})
	_, err := e.runRepo(ctx, repo, []string{"cat", "config"}, command.NoTotalDeadline)
	if err != nil {
		return "", err
	}
	if fingerprint == "" {
		return "", fmt.Errorf("native Restic repository config fingerprint is unavailable")
	}
	return fingerprint, nil
}

type resticRawConfigObserverKey struct{}

func (e *resticEngine) runRepo(ctx context.Context, repo models.Repository, args []string, timeout time.Duration) (string, error) {
	if resticFileBackedOutput(args) {
		capture, output, err := e.runRepoCommandCaptured(ctx, repo, nil, args, timeout)
		if capture != nil {
			defer capture.Close()
		}
		return output, err
	}
	return e.runRepoCommand(ctx, repo, nil, args, timeout, nil)
}

func (e *resticEngine) runRepoWithGlobal(ctx context.Context, repo models.Repository, global, args []string, timeout time.Duration) (string, error) {
	if resticFileBackedOutput(args) {
		capture, output, err := e.runRepoCommandCaptured(ctx, repo, global, args, timeout)
		if capture != nil {
			defer capture.Close()
		}
		return output, err
	}
	return e.runRepoCommand(ctx, repo, global, args, timeout, nil)
}

func (e *resticEngine) runRepoCommandCaptured(ctx context.Context, repo models.Repository, global, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
	var capture *command.CapturedOutput
	output, err := e.runRepoCommand(ctx, repo, global, args, timeout, func(commandCtx context.Context, env, commandArgs []string, timeout time.Duration) (string, error, bool) {
		kind := resticOutputKind(args)
		if kind != "" {
			commandCtx = command.ContextWithCapturedOutputKind(commandCtx, kind)
		}
		var runErr error
		var invokeOutput string
		capture, invokeOutput, runErr = e.runCaptured(commandCtx, env, commandArgs, timeout)
		archivedObject := false
		if resticCapturedNativeFailure(runErr) && !repo.ColdStorage && repo.Engine == ResticID && repo.Connector == "s3" && capture != nil {
			archivedObject = capturedResticArchivedObject(capture)
		}
		return invokeOutput, runErr, archivedObject
	})
	return capture, output, err
}

type resticCommandInvoker func(context.Context, []string, []string, time.Duration) (string, error, bool)

func (e *resticEngine) runRepoCommand(ctx context.Context, repo models.Repository, global, args []string, timeout time.Duration, invoke resticCommandInvoker) (string, error) {
	archiveWriteClass, err := models.NormalizeColdStorage(repo.Engine, repo.Connector, repo.ColdStorage, repo.ArchiveWriteClass)
	if err != nil {
		return "", err
	}
	cache, err := resticCacheDir(repo)
	if err != nil {
		return "", err
	}
	repository, connectorArgs, connectorEnv, closeStorage, err :=
		prepareResticStorage(ctx, repo)
	if err != nil {
		return "", resticPreparationFailure(err)
	}
	backend, connections, _, err := resticConcurrency(repo)
	if err != nil {
		if closeStorage != nil {
			err = errors.Join(err, closeStorage())
		}
		return "", resticPreparationFailure(err)
	}
	// This is a Restic backend option, including for the rclone backend. It
	// controls how many backend operations Restic submits; Replicaro does not
	// alter rclone's own transfer or checker concurrency.
	connectorArgs = append(connectorArgs, "-o", backend+".connections="+strconv.Itoa(connections))
	// The vault's bandwidth limits go on every repository-backed command, the
	// same way as connections above, so they also cover the rclone backend.
	bandwidthArgs, err := resticBandwidthArgs(repo)
	if err != nil {
		if closeStorage != nil {
			err = errors.Join(err, closeStorage())
		}
		return "", resticPreparationFailure(err)
	}
	connectorArgs = append(connectorArgs, bandwidthArgs...)
	if repo.ColdStorage && len(args) > 0 && args[0] != "unlock" {
		connectorArgs = append(connectorArgs,
			"-o", "s3.storage-class="+archiveWriteClass,
			"-o", "s3.enable-restore=true",
			"-o", "s3.restore-days=7",
			"-o", "s3.restore-tier=Standard",
			"-o", "s3.restore-timeout=72h",
		)
		connectorEnv = append(connectorEnv, "RESTIC_FEATURES=s3-restore")
	}
	env := append([]string{"RESTIC_PASSWORD=" + repo.Passphrase, "RESTIC_CACHE_DIR=" + cache}, connectorEnv...)
	if eligibleResticLiveCommand(args) {
		// Only the user-facing commands that show live progress get Restic's progress
		// rate. Internal probes and setup commands must not inherit it, and user
		// options can't override this environment value.
		env = append(env, "RESTIC_PROGRESS_FPS=0.5")
	}
	commandArgs := append(append([]string{}, global...), "--repo", repository)
	commandArgs = append(commandArgs, connectorArgs...)
	commandArgs = append(commandArgs, args...)
	if len(args) > 0 && args[0] == "backup" {
		if admissionErr := admitSourceBackup(ctx); admissionErr != nil {
			if closeStorage != nil {
				admissionErr = errors.Join(admissionErr, closeStorage())
				closeStorage = nil
			}
			return "", resticPreparationFailure(admissionErr)
		}
	}
	if len(args) > 0 && args[0] == "forget" {
		if admissionErr := admitNativeDeletion(ctx); admissionErr != nil {
			if closeStorage != nil {
				admissionErr = errors.Join(admissionErr, closeStorage())
				closeStorage = nil
			}
			return "", resticPreparationFailure(admissionErr)
		}
	}
	if len(args) > 0 && args[0] == "prune" {
		if admissionErr := admitResticMaintenancePrune(ctx); admissionErr != nil {
			if closeStorage != nil {
				admissionErr = errors.Join(admissionErr, closeStorage())
				closeStorage = nil
			}
			return "", resticPreparationFailure(admissionErr)
		}
	}
	if len(args) > 0 && args[0] == "check" {
		// Storage preparation, including the private rclone-config path check,
		// precedes this final protected-root owner read. Keep it immediately
		// before the no-lock Restic child so a takeover during preparation cannot
		// launch the check.
		if admissionErr := admitIntegrityCheck(ctx); admissionErr != nil {
			if closeStorage != nil {
				admissionErr = errors.Join(admissionErr, closeStorage())
				closeStorage = nil
			}
			return "", resticPreparationFailure(admissionErr)
		}
	}
	trackedContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	if len(args) > 1 && args[0] == "key" && args[1] == "passwd" {
		// Marked here rather than by the caller so storage preparation (rclone
		// config and obscure runs) still ends with Replicaro. Killed partway,
		// `key passwd` leaves only the old password opening the vault, both
		// (the new key is written before the old one is removed), or only the
		// new one. Its exclusive lock is usually left behind too: always when
		// both open, when only the old one opens once the command has run for
		// about half a second, and now and then when only the new one does.
		// Password-change recovery handles all of those, but each one costs a
		// rerun or a stale-lock unlock, and left alone the command finishes in
		// a few seconds. Recovery waits for it through the change's
		// native-process fence rather than racing it.
		trackedContext = command.ContextOutlivingReplicaro(trackedContext)
	}
	if resticLiveOutputEnabled(repo, args) {
		trackedContext = command.ContextWithLiveOutputEnabled(trackedContext)
	}
	readSuccessfulStderr := func() string { return "" }
	if eligibleResticLiveCommand(args) && invoke == nil {
		trackedContext, readSuccessfulStderr = command.ContextWithSuccessfulStderrCapture(trackedContext)
	}
	privateConfigObservation := false
	run := e.run
	if _, ok := ctx.Value(resticRawConfigObserverKey{}).(func(string) error); ok {
		privateConfigObservation = true
		run = e.runPrivate
		trackedContext = command.ContextWithoutLiveOutput(trackedContext)
	}
	output := ""
	var runErr error
	archivedObjectObserved := false
	if invoke == nil {
		output, runErr = run(trackedContext, env, commandArgs, timeout)
	} else {
		output, runErr, archivedObjectObserved = invoke(trackedContext, env, commandArgs, timeout)
	}
	nativeProcessFailed := runErr != nil
	if invoke != nil {
		nativeProcessFailed = resticCapturedNativeFailure(runErr)
	}
	if runErr == nil {
		output = combineSuccessfulNativeStreams(output, readSuccessfulStderr())
	}
	if runErr == nil {
		if observer, ok := ctx.Value(resticRawConfigObserverKey{}).(func(string) error); ok {
			if observerErr := observer(output); observerErr != nil {
				runErr = observerErr
			}
		}
	}
	if privateConfigObservation {
		// The exact successful bytes are consumed only by the fingerprint observer.
		// They never become a method result, diagnostic, or postcheck failure body.
		output = ""
	}
	started := processStarted() || runErr == nil
	if closeStorage != nil {
		closeErr := closeStorage()
		// Closing reopens the selected local config after rclone may have refreshed
		// it. A cleanup failure here is reported as a separate follow-up error; it is
		// not a provider check and doesn't change the Restic command's own result.
		if closeErr != nil {
			return output, resticCommandCleanupFailure(runErr, &privateOutputError{
				message: "local rclone session cleanup failed", cause: closeErr,
			}, started)
		}
		if runErr != nil {
			return output, resticCommandFailure(
				runErr, started,
			)
		}
		return output, nil
	}
	if nativeProcessFailed && !repo.ColdStorage && repo.Engine == ResticID && repo.Connector == "s3" &&
		(archivedObjectObserved || resticArchivedObjectDiagnostic(output)) {
		return output, resticCommandFailure(
			errors.Join(ErrColdStorageArchivedObject, runErr), started,
		)
	}
	if runErr != nil {
		return output, resticCommandFailure(runErr, started)
	}
	return output, nil
}

const (
	resticInvalidObjectState  = "InvalidObjectState"
	resticInvalidStorageClass = "not valid for the object's storage class"
)

func resticArchivedObjectDiagnostic(output string) bool {
	return strings.Contains(output, resticInvalidObjectState) &&
		strings.Contains(strings.ToLower(output), resticInvalidStorageClass)
}

func resticCapturedNativeFailure(err error) bool {
	if err == nil {
		return false
	}
	nativeErr, outputErr := command.FailureCauses(err)
	if nativeErr != nil {
		return true
	}
	// Test adapters may return a plain process error instead of the production
	// command error type. The one case that must not count as a Restic failure is
	// a typed failure that only affected output capture.
	return outputErr == nil
}

type resticArchivedObjectMatcher struct {
	invalidObjectState  bool
	invalidStorageClass bool
	tail                []byte
}

func (matcher *resticArchivedObjectMatcher) streamBoundary() { matcher.tail = nil }

func (matcher *resticArchivedObjectMatcher) Write(value []byte) (int, error) {
	written := len(value)
	window := make([]byte, 0, len(matcher.tail)+len(value))
	window = append(window, matcher.tail...)
	window = append(window, value...)
	if !matcher.invalidObjectState {
		matcher.invalidObjectState = bytes.Contains(window, []byte(resticInvalidObjectState))
	}
	if !matcher.invalidStorageClass {
		matcher.invalidStorageClass = bytes.Contains(bytes.ToLower(window), []byte(resticInvalidStorageClass))
	}
	overlap := max(len(resticInvalidObjectState), len(resticInvalidStorageClass)) - 1
	if overlap > len(window) {
		overlap = len(window)
	}
	matcher.tail = append(matcher.tail[:0], window[len(window)-overlap:]...)
	return written, nil
}

func capturedResticArchivedObject(capture *command.CapturedOutput) bool {
	matcher := &resticArchivedObjectMatcher{}
	for index, open := range []func() (*os.File, error){capture.OpenStdout, capture.OpenStderr} {
		if index > 0 {
			matcher.streamBoundary()
		}
		reader, err := open()
		if err != nil {
			continue
		}
		_, _ = io.Copy(matcher, reader)
		_ = reader.Close()
	}
	return matcher.invalidObjectState && matcher.invalidStorageClass
}

func resticFileBackedOutput(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "backup", "restore", "check", "prune", "forget", "snapshots", "ls":
		return true
	default:
		// init, unlock, key passwd, and cat config return short control results or a
		// single repository-config record. They don't list repository content, so
		// their output stays in memory instead of being staged to a file. "cat
		// tree" does list content; its only caller, resticTree, always uses
		// the file-backed capture.
		return false
	}
}

func resticOutputKind(args []string) string {
	if len(args) == 0 {
		return "native"
	}
	switch args[0] {
	case "backup":
		return "backup"
	case "restore":
		return "restore"
	case "check":
		return "check"
	case "prune":
		return "maintenance"
	case "forget":
		for index, arg := range args[:len(args)-1] {
			if arg == "--tag" && strings.HasPrefix(args[index+1], "replicaro-job:") {
				return "retention"
			}
		}
		return "snapshot_deletion"
	default:
		return ""
	}
}

func eligibleResticLiveCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "backup", "restore", "check", "prune", "forget":
		return true
	default:
		return false
	}
}

func resticStorage(repo models.Repository) (string, []string, []string, error) {
	repo = normalizedStorageRepository(repo, ResticID)
	address, err := effectiveAddress(repo)
	if err != nil {
		return "", nil, nil, err
	}
	options := repo.ConnectorOptions
	switch address.Connector {
	case "fs":
		return repo.Location, nil, nil, nil
	case "sftp":
		path := remotePath(address.Prefix)
		user := ""
		if address.Username != "" {
			user = url.User(address.Username).String() + "@"
		}
		separator := "/"
		if address.PathMode == "absolute" {
			separator = "//"
		}
		// Restic parses this argument as a URL. The effective path is already
		// literal, so escape once here; Azure/GCS colon grammars below are not URLs.
		repository := "sftp://" + user + sftpHostPort(address) + (&url.URL{Path: separator + path}).EscapedPath()
		sshArgs := []string{"-p", address.Port, "-o", externalSSHBatchMode}
		if identity := sftpIdentityFile(options); identity != "" {
			if strings.ContainsAny(identity, "\r\n\"") {
				return "", nil, nil, fmt.Errorf("Restic SFTP identity paths cannot contain quotes or newlines")
			}
			sshArgs = append(sshArgs, "-i", `"`+identity+`"`)
		}
		if boolOption(options, "insecure_ignore_host_key") {
			sshArgs = append(sshArgs, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile="+os.DevNull)
		}
		sftpOption, err := encodeResticExtendedOption("sftp.args", strings.Join(sshArgs, " "))
		if err != nil {
			return "", nil, nil, fmt.Errorf("encode Restic SFTP option: %w", err)
		}
		args := []string{"-o", sftpOption}
		env := []string{}
		if socket := strings.TrimSpace(options["ssh_auth_sock"]); socket != "" {
			env = append(env, "SSH_AUTH_SOCK="+socket)
		}
		return repository, args, env, nil
	case "s3":
		endpoint := address.Endpoint
		if endpoint == "" {
			endpoint = "https://s3.amazonaws.com"
		}
		// S3 root options are literal paths; concatenating them into the URL
		// would turn #/? into syntax and decode percent-lookalike names twice.
		storagePath := "/" + address.Bucket
		if prefix := remotePath(address.Prefix); prefix != "" {
			storagePath += "/" + prefix
		}
		repository := "s3:" + strings.TrimSuffix(endpoint, "/") + (&url.URL{Path: storagePath}).EscapedPath()
		args := []string{"-o", "s3.bucket-lookup=path"}
		if storageClass := strings.TrimSpace(options["storage_class"]); storageClass != "" && !repo.ColdStorage {
			args = append(args, "-o", "s3.storage-class="+storageClass)
		}
		if boolOption(options, "tls_insecure_no_verify") {
			args = append(args, "--insecure-tls")
		}
		env := []string{"AWS_ACCESS_KEY_ID=" + options["access_key"], "AWS_SECRET_ACCESS_KEY=" + options["secret_access_key"]}
		if region := strings.TrimSpace(options["region"]); region != "" {
			env = append(env, "AWS_REGION="+region, "AWS_DEFAULT_REGION="+region)
		}
		return repository, args, env, nil
	case "azblob":
		repository := "azure:" + address.Bucket + ":/" + remotePath(address.Prefix)
		account, key := azureCredentials(options)
		env := []string{"AZURE_ACCOUNT_NAME=" + account, "AZURE_ACCOUNT_KEY=" + key}
		if sas := azureSASToken(options); sas != "" {
			env = append(env, "AZURE_ACCOUNT_SAS="+sas)
		}
		if domain := azureResticEndpointSuffix(address.Endpoint, account); domain != "" {
			env = append(env, "AZURE_ENDPOINT_SUFFIX="+domain)
		}
		return repository, nil, env, nil
	case "gcs":
		repository := "gs:" + address.Bucket + ":/" + remotePath(address.Prefix)
		credentials, err := materializeGCSCredentials(repo)
		if err != nil {
			return "", nil, nil, err
		}
		env := []string{}
		if credentials != "" {
			env = append(env, "GOOGLE_APPLICATION_CREDENTIALS="+credentials)
		}
		if address.Endpoint != "" {
			env = append(env, "STORAGE_EMULATOR_HOST="+address.Endpoint)
		}
		return repository, nil, env, nil
	default:
		return "", nil, nil, fmt.Errorf("unsupported Restic storage connector %q", address.Connector)
	}
}

func prepareResticStorage(
	ctx context.Context,
	repo models.Repository,
) (
	string,
	[]string,
	[]string,
	func() error,
	error,
) {
	if repo.Connector == "webdav" {
		repository, args, env, cleanup, err := prepareResticWebDAVStorage(ctx, repo)
		if err != nil {
			return "", nil, nil, nil, &privateOutputError{
				message: "native Restic preparation failed",
				cause:   err,
			}
		}
		return repository, args, env, cleanup, nil
	}
	if !IsResticRcloneConnector(repo.Connector) {
		repository, args, env, err := resticStorage(repo)
		return repository, args, env, nil, err
	}
	session, err := newResticRcloneSession(ctx, repo)
	if err != nil {
		// A refused Any Rclone Remote setting, such as a saved environment
		// variable that a newer rule refuses, carries only names and fixed
		// text, so its message is shown instead of the generic one.
		var remoteErr *RcloneRemoteError
		if errors.As(err, &remoteErr) {
			return "", nil, nil, nil, &userSafeConnectorError{message: remoteErr.Message, cause: remoteErr}
		}
		return "", nil, nil, nil, &privateOutputError{
			message: "native Restic preparation failed",
			cause:   err,
		}
	}
	return session.repository, session.args, session.env, session.close, nil
}

func encodeResticExtendedOption(key, value string) (string, error) {
	var encoded bytes.Buffer
	writer := csv.NewWriter(&encoded)
	if err := writer.Write([]string{key + "=" + value}); err != nil {
		return "", err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return "", err
	}
	return strings.TrimSuffix(encoded.String(), "\n"), nil
}

func resticCacheDir(repo models.Repository) (string, error) {
	if strings.TrimSpace(repo.ID) == "" {
		return "", fmt.Errorf("restic vault ID is required for isolated cache")
	}
	directory, err := appdata.CacheDirectory(filepath.Join("engines", ResticID, repo.ID))
	if err != nil {
		return "", err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return "", err
	}
	return directory, nil
}
func (e *resticEngine) run(ctx context.Context, env, args []string, timeout time.Duration) (string, error) {
	if e.path == "" {
		return "", fmt.Errorf("bundled restic engine is unavailable")
	}
	return commandRunner(ctx, e.path, args, env, timeout, ResticID)
}

func (e *resticEngine) runCaptured(ctx context.Context, env, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
	if e.path == "" {
		return nil, "", fmt.Errorf("bundled restic engine is unavailable")
	}
	return capturedCommandRunner(ctx, e.path, args, env, timeout, ResticID)
}

func (e *resticEngine) runPrivate(ctx context.Context, env, args []string, timeout time.Duration) (string, error) {
	if e.path == "" {
		return "", fmt.Errorf("bundled restic engine is unavailable")
	}
	return privateCommandRunner(ctx, e.path, args, env, timeout, ResticID)
}

func parseResticBackupOutput(output string) models.Snapshot {
	snapshot, _ := parseResticBackupReader(strings.NewReader(output))
	return snapshot
}

func parseResticBackupReader(output io.Reader) (models.Snapshot, error) {
	var snapshot models.Snapshot
	var tags []string
	summaryCount := 0
	usableSummary := false
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var row struct {
			MessageType string          `json:"message_type"`
			ID          string          `json:"snapshot_id"`
			Time        string          `json:"backup_start"`
			TotalBytes  json.RawMessage `json:"total_bytes_processed"`
		}
		_, uniqueErr := decodeUniqueJSON([]byte(line))
		ambiguousSize := false
		if uniqueErr != nil && strings.Contains(uniqueErr.Error(), `duplicate JSON field "total_bytes_processed"`) {
			// A duplicated total_bytes_processed makes the size ambiguous. Still take the
			// snapshot ID and time from the summary, but don't report a size.
			var ignored any
			uniqueErr = json.Unmarshal([]byte(line), &ignored)
			ambiguousSize = true
		}
		if uniqueErr == nil {
			if json.Unmarshal([]byte(line), &row) == nil && row.MessageType == "summary" {
				summaryCount++
				snapshot.ID, snapshot.Timestamp = row.ID, row.Time
				canonicalID := resticSnapshotIDPattern.MatchString(row.ID)
				if value, valid := exactNonnegativeJSONInteger(row.TotalBytes); canonicalID && !ambiguousSize && valid {
					snapshot.Size = formatBytes(value)
					snapshot.LogicalSizeBytes = &value
					usableSummary = true
				} else {
					snapshot.LogicalSizeBytes = nil
				}
			}
		}
		var event struct {
			MessageType string   `json:"message_type"`
			ID          string   `json:"id"`
			Tags        []string `json:"tags"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.MessageType == "snapshot" {
			if snapshot.ID == "" {
				snapshot.ID = event.ID
			}
			tags = event.Tags
		}
	}
	if summaryCount != 1 || !usableSummary {
		snapshot.LogicalSizeBytes = nil
	}
	if err := scanner.Err(); err != nil {
		return models.Snapshot{}, fmt.Errorf("parse restic backup output: %w", err)
	}
	return models.SnapshotWithTags(snapshot, tags), nil
}
func parseResticEntries(output string, source ...string) ([]models.SnapshotEntry, error) {
	sourceRoot := ""
	if len(source) > 0 {
		sourceRoot = source[0]
	}
	return parseResticEntriesForSnapshot(output, "", sourceRoot)
}

func parseResticEntriesForSnapshot(output, expectedSnapshotID, source string) ([]models.SnapshotEntry, error) {
	return parseResticEntriesForSnapshotReader(strings.NewReader(output), expectedSnapshotID, source)
}

func parseResticEntriesForSnapshotReader(output io.Reader, expectedSnapshotID, source string) ([]models.SnapshotEntry, error) {
	var result []models.SnapshotEntry
	seen := map[string]models.SnapshotEntry{}
	sourceRoot := normalizeResticPath(source)
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	headerSeen := false
	nodesSeen := false
	matchedNodes := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row struct {
			MessageType string   `json:"message_type"`
			ID          string   `json:"id"`
			Paths       []string `json:"paths"`
			Name        string   `json:"name"`
			Path        string   `json:"path"`
			Type        string   `json:"type"`
			Size        int64    `json:"size"`
			Permissions string   `json:"permissions"`
			Mtime       string   `json:"mtime"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("parse restic listing: malformed JSON: %w", err)
		}
		modified, err := resticNodeModified(row.Mtime)
		if err != nil {
			return nil, err
		}
		switch row.MessageType {
		case "snapshot":
			if headerSeen || nodesSeen || !resticSnapshotIDPattern.MatchString(row.ID) ||
				(resticSnapshotIDPattern.MatchString(expectedSnapshotID) && row.ID != expectedSnapshotID) || len(row.Paths) == 0 {
				return nil, fmt.Errorf("parse restic listing: malformed or duplicate snapshot header")
			}
			matchedSource := sourceRoot == "" || sourceRoot == "/"
			for _, root := range row.Paths {
				if root == "" {
					return nil, fmt.Errorf("parse restic listing: snapshot header has an empty source path")
				}
				matchedSource = matchedSource || resticPathsEqual(sourceRoot, root)
			}
			headerSeen = true
			if !matchedSource {
				return nil, fmt.Errorf("parse restic listing: snapshot source does not match requested source")
			}
			continue
		case "node":
			if !headerSeen {
				return nil, fmt.Errorf("parse restic listing: node appeared before snapshot header")
			}
			nodesSeen = true
		default:
			return nil, fmt.Errorf("parse restic listing: unexpected record type %q", row.MessageType)
		}
		if row.Type == "" || (row.Path == "" && row.Name == "") {
			return nil, fmt.Errorf("parse restic listing: node is missing required path or type")
		}
		storedPath := row.Path
		if storedPath == "" {
			storedPath = row.Name
		}
		path, ok := normalizeResticEntryPath(sourceRoot, storedPath)
		if !ok {
			if sourceRoot != "" && resticPathIsAncestor(storedPath, sourceRoot) {
				continue
			}
			return nil, fmt.Errorf("parse restic listing: path %q is outside the snapshot source", storedPath)
		}
		matchedNodes = true
		if path == "" {
			// The node at the exact requested root. For a directory root it is
			// only the container: its contents are the entries, and the root
			// itself stays out of the result (an empty saved folder still counts
			// as matched above). A single-file job's snapshot has nothing below
			// its root, so its root node is the only native evidence of the
			// file's version and is returned as the one entry with an empty
			// path, carrying the name, permissions and size Restic recorded.
			// Only a regular file qualifies: a symlink or any other node type
			// at the root gives no entry, and the archive root "/" of an
			// untagged snapshot is never a file.
			if row.Type != "file" || sourceRoot == "" || sourceRoot == "/" {
				continue
			}
			if row.Name == "" || row.Name == "." || row.Name == ".." || strings.Contains(row.Name, "/") {
				return nil, fmt.Errorf("parse restic listing: file root node has an invalid name")
			}
			entry := models.SnapshotEntry{Name: row.Name, Mode: row.Permissions, Size: formatBytes(row.Size), Modified: modified}
			if previous, exists := seen[path]; exists && previous != entry {
				return nil, fmt.Errorf("parse restic listing: conflicting duplicate file root node")
			}
			if _, exists := seen[path]; !exists {
				seen[path] = entry
				result = append(result, entry)
			}
			continue
		}
		name := pathpkg.Base(path)
		if name == "" || name == "." {
			return nil, fmt.Errorf("parse restic listing: invalid entry name")
		}
		entry := models.SnapshotEntry{Name: name, Path: path, Mode: row.Permissions, Size: formatBytes(row.Size), IsDir: row.Type == "dir" || row.Type == "directory", Modified: modified}
		if previous, exists := seen[path]; exists && previous != entry {
			return nil, fmt.Errorf("parse restic listing: conflicting duplicate path %q", path)
		}
		if _, exists := seen[path]; !exists {
			seen[path] = entry
			result = append(result, entry)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("parse restic listing: %w", err)
	}
	if !headerSeen {
		return nil, fmt.Errorf("parse restic listing: snapshot header is missing")
	}
	// An exact Restic filter that does not match still exits successfully after
	// emitting only the snapshot header. A genuinely empty saved directory emits
	// its directory node, which is counted here before the selected root is
	// omitted from presentation. Requiring that positive native evidence keeps
	// an unmatched filter from becoming a falsely ready empty cache.
	if !matchedNodes {
		if !nodesSeen {
			return nil, errResticHeaderOnlyListing
		}
		return nil, fmt.Errorf("parse restic listing: exact snapshot filter matched no nodes")
	}
	return result, nil
}

// errResticHeaderOnlyListing is the failure for an exact-root listing that
// printed the snapshot header and no node at all. It keeps the wording of the
// general "matched no nodes" failure; only its identity is distinct, so the
// metadata coordinator can tell this exact case apart (see
// ResticSnapshotOmitsFileRoot). A listing that printed only ancestors of the
// root returns the general error instead.
var errResticHeaderOnlyListing = errors.New("parse restic listing: exact snapshot filter matched no nodes")

// IsResticHeaderOnlyListing reports whether err is a Restic exact-root content
// listing that succeeded but printed only the snapshot header. It is still a
// failure: Restic prints the same thing for a filter that matches nothing.
func IsResticHeaderOnlyListing(err error) bool {
	return errors.Is(err, errResticHeaderOnlyListing)
}

// ResticSnapshotOmitsFileRoot asks Restic whether a snapshot whose recorded
// source is a single file holds the folder around that file but not the file
// itself. That is what Restic saves when it can't read the file during a
// backup: it exits 3 ("at least one source file could not be read"), still
// saves a snapshot, and an exact `ls <id> <file>` of that snapshot prints only
// the header.
//
// A header-only exact listing is otherwise treated as an unmatched filter and
// stays a failure, because a wrong filter must never be published as an empty
// snapshot. This check replaces that ambiguity with positive native evidence:
// one non-recursive `ls --json <id> <parent folder>` must show the parent
// folder's node and no entry with the file's name. It returns true only in
// that case. Anything else (a parent that isn't there, the name being there,
// unexpected output, a root with no parent folder node such as "/x", or an
// engine that isn't Restic) returns false and the caller keeps the original
// failure. There is no retry. The caller decides which snapshots may be
// checked at all; this function only reads native output.
func ResticSnapshotOmitsFileRoot(ctx context.Context, engine Engine, repo models.Repository, snapshotID, source string) (bool, string, error) {
	target := engine
	if public, ok := engine.(*publicEngine); ok {
		target = public.Engine
	}
	restic, ok := target.(*resticEngine)
	if !ok {
		return false, "", nil
	}
	if err := ValidateSnapshotIDArgument(snapshotID); err != nil {
		return false, "", err
	}
	tree, err := resticSnapshotTreePath(source)
	if err != nil {
		return false, "", err
	}
	separator := strings.LastIndex(tree, "/")
	if separator <= 0 || separator == len(tree)-1 {
		return false, "", nil
	}
	parent, name := tree[:separator], tree[separator+1:]
	capture, out, err := restic.runRepoCommandCaptured(ctx, repo, nil, []string{"ls", "--json", snapshotID, resticPathFilter(parent)}, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return false, out, err
	}
	stdout, err := capture.OpenStdout()
	if err != nil {
		return false, out, resticCommandFailure(&command.OutputProcessingFailure{Err: err}, true)
	}
	omitted, err := parseResticParentListing(stdout, snapshotID, source, parent, name)
	_ = stdout.Close()
	if err != nil {
		return false, out, resticCommandFailure(&command.OutputProcessingFailure{Err: err}, true)
	}
	return omitted, out, nil
}

// parseResticParentListing reads the non-recursive listing of a file root's
// parent folder. Only the snapshot header (for this snapshot and file root),
// the parent folder's own node and its direct children may appear; anything
// else is unexpected and refused. It reports whether the parent node is there
// and no child carries the file's name.
func parseResticParentListing(output io.Reader, snapshotID, source, parent, name string) (bool, error) {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	headerSeen, parentSeen, nameSeen := false, false, false
	childPrefix := parent + "/"
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row struct {
			MessageType string   `json:"message_type"`
			ID          string   `json:"id"`
			Paths       []string `json:"paths"`
			Path        string   `json:"path"`
			Type        string   `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return false, fmt.Errorf("parse restic parent listing: malformed JSON: %w", err)
		}
		switch row.MessageType {
		case "snapshot":
			if headerSeen || row.ID != snapshotID || !slices.Contains(row.Paths, source) {
				return false, fmt.Errorf("parse restic parent listing: unexpected snapshot header")
			}
			headerSeen = true
		case "node":
			if !headerSeen {
				return false, fmt.Errorf("parse restic parent listing: node appeared before snapshot header")
			}
			switch {
			case row.Path == parent:
				if row.Type != "dir" {
					return false, fmt.Errorf("parse restic parent listing: parent is not a directory")
				}
				parentSeen = true
			case strings.HasPrefix(row.Path, childPrefix) && !strings.Contains(row.Path[len(childPrefix):], "/"):
				if row.Path[len(childPrefix):] == name {
					nameSeen = true
				}
			default:
				return false, fmt.Errorf("parse restic parent listing: node outside the parent folder")
			}
		default:
			return false, fmt.Errorf("parse restic parent listing: unexpected record type %q", row.MessageType)
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("parse restic parent listing: %w", err)
	}
	if !headerSeen {
		return false, fmt.Errorf("parse restic parent listing: snapshot header is missing")
	}
	return parentSeen && !nameSeen, nil
}

func parseResticDirectoryEntries(output, expectedSnapshotID, source, requestedPath string, recursive bool) ([]models.SnapshotEntry, error) {
	return parseResticDirectoryEntriesReader(strings.NewReader(output), expectedSnapshotID, source, requestedPath, recursive)
}

func parseResticDirectoryEntriesReader(output io.Reader, expectedSnapshotID, source, requestedPath string, recursive bool) ([]models.SnapshotEntry, error) {
	entries, err := parseResticEntriesForSnapshotReader(output, expectedSnapshotID, source)
	if err != nil {
		return nil, err
	}
	requestedPath = strings.Trim(normalizeResticPath(requestedPath), "/")
	prefix := ""
	if requestedPath != "" {
		prefix = requestedPath + "/"
	}
	result := make([]models.SnapshotEntry, 0, len(entries))
	for _, entry := range entries {
		// The root entry of a file root (see parseResticEntriesForSnapshotReader)
		// is kept only for the recursive listing of the whole snapshot, which is
		// what indexing asks for. Browse lists never show the root itself.
		if entry.Path == "" && !entry.IsDir && requestedPath == "" && recursive {
			result = append(result, entry)
			continue
		}
		if entry.Path == "" || entry.Name == "" || entry.Name == "." || entry.Path == requestedPath {
			continue
		}
		remainder := entry.Path
		if prefix != "" {
			if !resticPathPrefixMatch(prefix, entry.Path, source) {
				continue
			}
			remainder = strings.TrimPrefix(entry.Path, prefix)
		}
		if remainder == "" || (!recursive && strings.Contains(remainder, "/")) {
			continue
		}
		result = append(result, entry)
	}
	return result, nil
}

func resticPathPrefixMatch(prefix, value, source string) bool {
	return strings.HasPrefix(value, prefix)
}

// Native tree paths are slash-addressed on every viewer. Do not interpret
// Windows-looking node names or trim whitespace returned by Restic.
func normalizeResticPath(value string) string { return value }

func resticWindowsUNCPath(value string) bool {
	return strings.HasPrefix(value, `\\`)
}

// resticWindowsUNCTreePath preserves Restic's Windows volume node verbatim.
// Converting the leading backslashes to ordinary slashes would address a
// different archive path and Restic would return a successful header-only ls.
func resticWindowsUNCTreePath(value string) (string, error) {
	var remainder string
	switch {
	case strings.HasPrefix(value, `/\\`):
		remainder = strings.TrimPrefix(value, `/\\`)
	case strings.HasPrefix(value, `\\`):
		remainder = strings.TrimPrefix(value, `\\`)
	default:
		return "", fmt.Errorf("restic snapshot source is not a backslash UNC path")
	}
	// A trailing separator is a valid spelling of a share or directory root.
	// Remove only that suffix; leading and interior empty components below must
	// still fail rather than being collapsed into a different native address.
	remainder = strings.TrimRight(remainder, `/\`)
	// Preserve component boundaries while validating. A separator-collapsing
	// split can turn malformed roots such as \\\server\share or
	// \\server\\share into a different, valid native Restic address.
	parts := make([]string, 0, 4)
	for remainder != "" {
		separator := strings.IndexAny(remainder, `/\\`)
		if separator < 0 {
			parts = append(parts, remainder)
			remainder = ""
			break
		}
		if separator == 0 {
			return "", fmt.Errorf("restic UNC snapshot source contains an empty path component")
		}
		parts = append(parts, remainder[:separator])
		remainder = remainder[separator+1:]
	}
	if len(parts) < 2 {
		return "", fmt.Errorf("restic UNC snapshot source requires server and share components")
	}
	if parts[0] == "?" || parts[0] == "." {
		return "", fmt.Errorf("restic device namespace snapshot sources are unsupported")
	}
	for _, part := range parts {
		if part == "." || part == ".." {
			return "", fmt.Errorf("restic UNC snapshot source contains an invalid path component")
		}
	}
	result := `/\\` + parts[0] + `\` + parts[1]
	if len(parts) > 2 {
		result += "/" + strings.Join(parts[2:], "/")
	}
	return result, nil
}

// Only source-header translation may map a Windows volume. Actual tree nodes
// and restore selections never pass through this conversion. The ls parser
// additionally requires a node within that native source tree, so an unmatched source
// cannot publish a falsely empty index. Relative historical sources cannot be
// resolved against this computer's working directory.
func resticSnapshotTreePath(value string) (string, error) {
	if strings.HasPrefix(value, "/") {
		return value, nil
	}
	if resticWindowsUNCPath(value) {
		return resticWindowsUNCTreePath(value)
	}
	if isDriveAbsolutePath(value) {
		return "/" + value[:1] + "/" + strings.ReplaceAll(value[3:], `\`, "/"), nil
	}
	return "", fmt.Errorf("restic source has no unambiguous absolute native tree address")
}

func resticPathsEqual(left, right string) bool { return left == right }

func normalizeResticEntryPath(source, value string) (string, bool) {
	if source == "" {
		return strings.TrimPrefix(value, "/"), value != ""
	}
	root, err := resticSnapshotTreePath(source)
	if err != nil {
		return "", false
	}
	if value == root {
		return "", true
	}
	prefix := strings.TrimSuffix(root, "/") + "/"
	if strings.HasPrefix(value, prefix) {
		return strings.TrimPrefix(value, prefix), true
	}
	return "", false
}

func resticPathDescendant(root, candidate string) bool {
	root = normalizeResticPath(root)
	candidate = normalizeResticPath(candidate)
	if root == "/" {
		return strings.HasPrefix(candidate, "/") && candidate != "/"
	}
	prefix := strings.TrimRight(root, "/") + "/"
	return strings.HasPrefix(candidate, prefix)
}

func resticPathIsAncestor(ancestor, descendant string) bool {
	root, err := resticSnapshotTreePath(descendant)
	return err == nil && (ancestor == root || resticPathDescendant(ancestor, root))
}

func resticStoredPath(source, value string) (string, bool) {
	if source == "" || value == "" {
		return "", false
	}
	if strings.HasPrefix(value, "/") {
		_, ok := normalizeResticEntryPath(source, value)
		return value, ok
	}
	relative, err := normalizeSnapshotRelativePath(value)
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(source, "/") + "/" + relative, true
}

// resticLiteralIncludePath turns an archived path into a restic --include
// pattern that matches only that path. Restic include patterns use Go's
// filepath.Match syntax for each path component, so the metacharacters *, ?
// and [ are wrapped in one-character classes ([*], [?], [[]). Go's matcher
// treats a backslash as an escape only off Windows, so a pattern such as
// "Trip \[1].jpg" would match nothing on Windows and restic would exit 0
// having restored nothing. Character classes behave the same on every OS.
// A ] outside a class is already literal.
//
// A literal backslash in an archived name (from a Linux or macOS source) is
// escaped as \\ off Windows. On Windows a backslash in such a name cannot be
// selected by an include pattern, so validateRestoreSelectionName refuses
// that selection before any restic command runs.
func resticLiteralIncludePath(relative string) string {
	relative = strings.TrimLeft(normalizeResticPath(relative), "/")
	replacements := []string{`*`, `[*]`, `?`, `[?]`, `[`, `[[]`}
	if runtime.GOOS != "windows" {
		replacements = append(replacements, `\`, `\\`)
	}
	return "/" + strings.NewReplacer(replacements...).Replace(relative)
}

// Restic's ls positional filters and restore subfolder selectors use
// slash-rooted snapshot paths. Windows drive paths such as C:/Users/... are
// represented in the snapshot tree as the virtual path /C/Users/.... UNC
// sources are normalized earlier because their volume node must retain its
// leading backslashes.
func resticPathFilter(value string) string {
	if value == "" || strings.HasPrefix(value, "/") {
		return value
	}
	return "/" + value
}

var resticSnapshotIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{64}$`)

// FormatBytes writes a byte count in the display format the backend uses for
// the sizes it sends (Restore browse, File History, the Restore backup list):
// decimal units (1000-based B, KB, MB, GB, TB), one decimal below 10 and none
// from 10 up, plain bytes below 1000 ("512 B", "2.2 MB", "47 GB"). It is not
// Restic's own format (Restic writes binary units such as "2.100 MiB");
// engine output keeps the engine's units. The web UI's readable log lines
// (nativeLogFormat.ts) and its log page label use decimal units with rules of
// their own.
//
// The web UI formats saved byte counts with readableSize in
// frontend/src/sizeDisplay.ts, and both must give the same text for the same
// byte count (the web UI uses the page language's decimal and grouping
// separators, this does not): keep the unit steps, the digit rule and the
// rounding of the two in step. The shared cases are in TestFormatBytes and
// sizeDisplay.test.ts.
//
// This text is stored in the File History cache: Restic's listed byte counts
// are cached in this format when a backup is indexed, and a Restic entry's
// size text is part of the key of the cached file-version rows, while every
// backup's size text is compared on its snapshot header when the cache is
// reconciled. A change to this format therefore needs a new cache schema
// (CurrentMetadataCacheSchemaVersion); otherwise old and new text would sit
// side by side and every header would look changed. Kopia's entry sizes are
// cached as byte counts and formatted with this when they are sent.
func FormatBytes(value int64) string {
	return formatBytes(value)
}

func formatBytes(value int64) string {
	if value < 0 {
		value = 0
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	size := float64(value)
	unit := 0
	for size >= 1000 && unit < len(units)-1 {
		size /= 1000
		unit++
	}
	if unit == 0 {
		return strconv.FormatInt(value, 10) + " B"
	}
	decimals := 1
	if size >= 10 {
		decimals = 0
	}
	return roundHalfUp(size, decimals) + " " + units[unit]
}

// roundHalfUp writes a positive value with 0 or 1 decimals the way the
// browser's number formatting (Intl.NumberFormat) does for the web UI's sizes:
// it takes the shortest decimal text that reads back as the same float
// ("1.15" for 1150/1000, whose float is just below 1.15) and rounds that text,
// a digit 5 upwards ("1.2"; "12.5" gives "13"). fmt and strconv round the
// float's exact binary value instead and send an exact half to the even
// digit, so they give "1.1" and "12" for these and would disagree with the
// web UI. big.Rat keeps the decimal text exact while it is rounded.
func roundHalfUp(value float64, decimals int) string {
	scaled, _ := new(big.Rat).SetString(strconv.FormatFloat(value, 'f', -1, 64))
	if decimals == 1 {
		scaled.Mul(scaled, big.NewRat(10, 1))
	}
	scaled.Add(scaled, big.NewRat(1, 2))
	whole := new(big.Int).Quo(scaled.Num(), scaled.Denom()).Int64()
	if decimals == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strconv.FormatInt(whole/10, 10) + "." + strconv.FormatInt(whole%10, 10)
}
func binaryName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}
