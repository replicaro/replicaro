package engines

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/local/replicaro/appdata"
	"github.com/local/replicaro/command"
	"github.com/local/replicaro/models"
	"github.com/local/replicaro/vaultidentity"
)

type kopiaEngine struct {
	path, statusError string
	custom            bool
}

func kopiaPreparationFailure(err error) error {
	if err == nil {
		return nil
	}
	return requestedOperationPreparationFailure(KopiaID, err)
}

func kopiaFollowupFailure(err error) error {
	if err == nil {
		return nil
	}
	return requestedOperationFollowupFailure(KopiaID, err)
}

func kopiaOutputProcessingFailure(err error) error {
	if err == nil {
		return nil
	}
	return kopiaFollowupFailure(&command.OutputProcessingFailure{Err: err})
}

type kopiaInitializationGate struct {
	locked chan struct{}
}

var kopiaInitializationGates sync.Map

func acquireKopiaInitialization(ctx context.Context, repositoryID string) (func(), error) {
	value, _ := kopiaInitializationGates.LoadOrStore(repositoryID, &kopiaInitializationGate{locked: make(chan struct{}, 1)})
	gate := value.(*kopiaInitializationGate)
	select {
	case gate.locked <- struct{}{}:
		return func() { <-gate.locked }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func newKopia(custom string) Engine {
	path, statusError := detectBinary(KopiaID, custom, binaryName("kopia"))
	return &kopiaEngine{path: path, statusError: statusError, custom: custom != ""}
}
func (e *kopiaEngine) ID() string { return KopiaID }
func (e *kopiaEngine) version(ctx context.Context) (string, error) {
	out, err := e.run(ctx, nil, []string{"--version"}, engineVersionTimeout)
	return strings.TrimSpace(out), err
}
func (e *kopiaEngine) Descriptor() Descriptor {
	return e.descriptor(context.Background())
}
func (e *kopiaEngine) descriptor(ctx context.Context) Descriptor {
	d := Descriptor{ID: KopiaID, Name: "Kopia", Compression: "Zstandard", Encryption: "AES-256", Installed: e.path != "", Path: e.path, Operations: operationNames(), JobSettings: []string{"additionalOptions"}, Providers: storageProviderDescriptors(KopiaID), Capabilities: capabilitiesFor(KopiaID)}
	if e.statusError != "" {
		d.Error = e.statusError
	}
	if e.path != "" {
		if version, err := e.version(ctx); err == nil {
			parsedVersion, parseErr := parseEngineVersion(KopiaID, version)
			if parseErr != nil {
				d.Installed = false
				d.Error = "Kopia version output is not parseable"
			} else {
				d.Version = parsedVersion.String()
				if e.custom && !semanticVersionEqual(version, "0.23.1") {
					d.CompatibilityWarning = "Custom Kopia version is outside the tested 0.23.1 range."
				}
			}
		} else {
			d.Installed = false
			d.Error = "Kopia executable is not working: " + err.Error()
		}
	}
	return d
}
func (e *kopiaEngine) config(repo models.Repository) (string, string, error) {
	if strings.TrimSpace(repo.ID) == "" {
		return "", "", fmt.Errorf("kopia vault ID is required for isolated configuration")
	}
	_, err := appdata.Directory(filepath.Join("engines", KopiaID, repo.ID))
	if err != nil {
		return "", "", err
	}
	configDir, err := appdata.Directory(filepath.Join("engines", KopiaID, repo.ID, "config"))
	if err != nil {
		return "", "", err
	}
	cacheDir, err := appdata.CacheDirectory(filepath.Join("engines", KopiaID, repo.ID, "cache"))
	if err != nil {
		return "", "", err
	}
	logDir, err := appdata.CacheDirectory(filepath.Join("engines", KopiaID, repo.ID, "logs"))
	if err != nil {
		return "", "", err
	}
	// This runs for every Kopia command. On Windows these folders inherit the
	// application folder's protected DACL and nothing re-applies it here:
	// doing that on each call rewrites the ACL of every file in the Kopia
	// cache. The chmod only keeps the Unix mode at 0700.
	for _, directory := range []string{configDir, cacheDir, logDir} {
		if err := os.Chmod(directory, 0o700); err != nil {
			return "", "", err
		}
	}
	return filepath.Join(configDir, "repository.config"), cacheDir + "\x00" + logDir, nil
}
func (e *kopiaEngine) baseArgs(repo models.Repository) ([]string, []string, error) {
	config, cacheAndLog, err := e.config(repo)
	if err != nil {
		return nil, nil, err
	}
	parts := strings.SplitN(cacheAndLog, "\x00", 2)
	env := []string{"KOPIA_PASSWORD=" + repo.Passphrase, "KOPIA_CACHE_DIRECTORY=" + parts[0], "KOPIA_CHECK_FOR_UPDATES=false", "KOPIA_USE_KEYRING=false", "KOPIA_PERSIST_CREDENTIALS_ON_CONNECT=false", "KOPIA_LOG_DIR=" + parts[1]}
	switch repo.Connector {
	case "s3":
		env = append(env, "AWS_ACCESS_KEY_ID="+repo.ConnectorOptions["access_key"], "AWS_SECRET_ACCESS_KEY="+repo.ConnectorOptions["secret_access_key"])
	case "azblob":
		account, key := azureCredentials(repo.ConnectorOptions)
		env = append(env, "AZURE_STORAGE_ACCOUNT="+account, "AZURE_STORAGE_KEY="+key)
		if sas := azureSASToken(repo.ConnectorOptions); sas != "" {
			env = append(env, "AZURE_STORAGE_SAS_TOKEN="+sas)
		}
	case "webdav":
		// Kopia reads these only for create and connect, then keeps the WebDAV
		// password in its own per-vault repository.config like S3 and Azure keys.
		// Passing them in the environment keeps them out of the process list; the
		// --webdav-username/--webdav-password flags would put them on argv.
		env = append(env, "KOPIA_WEBDAV_USERNAME="+repo.ConnectorOptions["username"],
			"KOPIA_WEBDAV_PASSWORD="+repo.ConnectorOptions["password"])
	}
	if socket := strings.TrimSpace(repo.ConnectorOptions["ssh_auth_sock"]); socket != "" {
		env = append(env, "SSH_AUTH_SOCK="+socket)
	}
	return []string{"--config-file", config, "--disable-file-logging", "--disable-content-log", "--no-persist-credentials", "--no-progress", "--log-dir", parts[1]}, env, nil
}

type kopiaRepositorySession struct {
	engine *kopiaEngine
	repo   models.Repository
	base   []string
	env    []string
}

type kopiaOperationSessionScopeKey struct{}

type kopiaOperationSessionScope struct {
	mu       sync.Mutex
	sessions map[string]*kopiaRepositorySession
}

// WithOperationSessionScope allows related synchronous commands in one backup
// operation to reuse a repository binding validation. The scope must not be
// shared between unrelated operations.
func WithOperationSessionScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, kopiaOperationSessionScopeKey{}, &kopiaOperationSessionScope{
		sessions: map[string]*kopiaRepositorySession{},
	})
}

func scopedKopiaSession(ctx context.Context, repo models.Repository) *kopiaRepositorySession {
	scope, _ := ctx.Value(kopiaOperationSessionScopeKey{}).(*kopiaOperationSessionScope)
	if scope == nil {
		return nil
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	session := scope.sessions[repo.ID]
	if session == nil || !sameOperationRepository(session.repo, normalizedStorageRepository(repo, KopiaID)) {
		return nil
	}
	return session
}

func rememberKopiaSession(ctx context.Context, session *kopiaRepositorySession) {
	scope, _ := ctx.Value(kopiaOperationSessionScopeKey{}).(*kopiaOperationSessionScope)
	if scope == nil || session == nil {
		return
	}
	scope.mu.Lock()
	scope.sessions[session.repo.ID] = session
	scope.mu.Unlock()
}

func sameOperationRepository(left, right models.Repository) bool {
	return left.ID == right.ID &&
		left.Connector == right.Connector && left.Location == right.Location &&
		left.Passphrase == right.Passphrase && mapsEqual(left.ConnectorOptions, right.ConnectorOptions)
}

func mapsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func (e *kopiaEngine) openRepositorySession(ctx context.Context, repo models.Repository, probeMissing bool) (*kopiaRepositorySession, string, error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	if session := scopedKopiaSession(ctx, repo); session != nil {
		return session, "", nil
	}
	base, env, err := e.baseArgs(repo)
	if err != nil {
		return nil, "", err
	}
	output, err := e.ensureKopiaRepository(ctx, repo, base, env, probeMissing)
	if err != nil {
		return nil, output, err
	}
	session := &kopiaRepositorySession{engine: e, repo: repo, base: base, env: env}
	rememberKopiaSession(ctx, session)
	return session, output, nil
}

func (s *kopiaRepositorySession) run(ctx context.Context, args []string, timeout time.Duration) (string, error) {
	if kopiaFileBackedOutput(args) {
		capture, output, err := s.runCaptured(ctx, args, timeout)
		if capture != nil {
			defer capture.Close()
		}
		return output, err
	}
	commandContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	if eligibleKopiaLiveCommand(args) {
		commandContext = command.ContextWithLiveOutputEnabled(commandContext)
	}
	readSuccessfulStderr := func() string { return "" }
	if eligibleKopiaLiveCommand(args) {
		commandContext, readSuccessfulStderr = command.ContextWithSuccessfulStderrCapture(commandContext)
	}
	output, err := s.engine.run(commandContext, s.env, kopiaCommandArgs(s.base, args), timeout)
	if err == nil {
		output = combineSuccessfulNativeStreams(output, readSuccessfulStderr())
	}
	started := processStarted() || err == nil
	return output, requestedOperationCommandFailure(KopiaID, err, nil, started)
}

func (s *kopiaRepositorySession) runCaptured(ctx context.Context, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
	commandContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	if eligibleKopiaLiveCommand(args) {
		commandContext = command.ContextWithLiveOutputEnabled(commandContext)
	}
	commandContext = command.ContextWithCapturedOutputKind(commandContext, kopiaOutputKind(args))
	capture, output, err := s.engine.runCaptured(commandContext, s.env, kopiaCommandArgs(s.base, args), timeout)
	started := processStarted() || err == nil
	return capture, output, requestedOperationCommandFailure(KopiaID, err, nil, started)
}

func kopiaFileBackedOutput(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if eligibleKopiaLiveCommand(args) {
		return true
	}
	return args[0] == "list" || args[0] == "show" || args[0] == "policy"
}

func eligibleKopiaLiveCommand(args []string) bool {
	if len(args) < 2 {
		return false
	}
	return args[0] == "snapshot" && (args[1] == "create" || args[1] == "restore" || args[1] == "verify" || args[1] == "delete") ||
		args[0] == "maintenance" && args[1] == "run"
}

func kopiaOutputKind(args []string) string {
	if len(args) < 2 {
		return "native"
	}
	if args[0] == "maintenance" && args[1] == "run" {
		return "maintenance"
	}
	if args[0] != "snapshot" {
		return args[0]
	}
	switch args[1] {
	case "create":
		return "backup"
	case "restore":
		return "restore"
	case "verify":
		return "check"
	case "delete":
		return "snapshot_deletion"
	default:
		return args[1]
	}
}

func kopiaCommandArgs(base, args []string) []string {
	result := append([]string(nil), base...)
	if eligibleKopiaLiveCommand(args) {
		// Pinned Kopia has a native progress toggle but no interval control. Only
		// requested user-facing commands replace the default suppression; probes,
		// bootstrap, listing, policy, and configuration commands retain it.
		for index := range result {
			if result[index] == "--no-progress" {
				result[index] = "--progress"
			}
		}
	}
	return append(result, args...)
}
func (e *kopiaEngine) Info(ctx context.Context, repo models.Repository) (output string, err error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	base, env, err := e.baseArgs(repo)
	if err != nil {
		return "", err
	}
	output, err = e.ensureKopiaRepository(ctx, repo, base, env, true)
	if err != nil {
		return output, err
	}
	status, statusErr := e.run(ctx, env, append(base, "repository", "status", "--json"), command.NoTotalDeadline)
	if statusErr != nil {
		return status, statusErr
	}
	if err := validateKopiaBinding(repo, status); err != nil {
		return status, err
	}
	return status, nil
}

// validateRepository connects only to an isolated local Kopia configuration
// and reads repository status. Unlike Info, it deliberately leaves repository
// maintenance settings unchanged so connect previews remain non-mutating.
func (e *kopiaEngine) validateRepository(ctx context.Context, repo models.Repository) (string, error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	base, env, err := e.baseArgs(repo)
	if err != nil {
		return "", err
	}
	output, err := e.ensureKopiaRepository(ctx, repo, base, env, true)
	return output, err
}
func (e *kopiaEngine) Create(ctx context.Context, repo models.Repository) (output string, err error) {
	// Only the native storage-create command streams live output to the user.
	// The client and policy commands that follow are internal setup and do not.
	repo = normalizedStorageRepository(repo, KopiaID)
	args, err := kopiaStorageArgs(repo, "create")
	if err != nil {
		return "", err
	}
	out, err := e.repoRun(command.ContextWithLiveOutputEnabled(ctx), repo, args, command.NoTotalDeadline)
	if err != nil {
		return out, err
	}
	_, status, statusErr := e.openRepositorySession(ctx, repo, true)
	if statusErr != nil {
		return out + "\n" + status, statusErr
	}
	return out + "\n" + status, nil
}

func (e *kopiaEngine) MaintenanceInfo(ctx context.Context, repo models.Repository) (string, error) {
	out, err := e.repoRun(ctx, repo, []string{"maintenance", "info"}, command.NoTotalDeadline)
	return out, err
}

type kopiaExportedPolicy struct {
	Retention struct {
		KeepLatest  *int `json:"keepLatest"`
		KeepHourly  *int `json:"keepHourly"`
		KeepDaily   *int `json:"keepDaily"`
		KeepWeekly  *int `json:"keepWeekly"`
		KeepMonthly *int `json:"keepMonthly"`
		KeepAnnual  *int `json:"keepAnnual"`
	} `json:"retention"`
	Files struct {
		Ignore          []string `json:"ignore"`
		IgnoreDotFiles  []string `json:"ignoreDotFiles"`
		IgnoreCacheDirs *bool    `json:"ignoreCacheDirs"`
	} `json:"files"`
	Compression struct {
		CompressorName string `json:"compressorName"`
	} `json:"compression"`
	Scheduling struct {
		Manual bool `json:"manual"`
	} `json:"scheduling"`
}

func normalizedKopiaExcludes(excludes []string) []string {
	result := make([]string, 0, len(excludes))
	for _, exclude := range excludes {
		if exclude = strings.TrimSpace(exclude); exclude != "" {
			result = append(result, exclude)
		}
	}
	return result
}

func (e *kopiaEngine) Backup(ctx context.Context, repo models.Repository, source string, options BackupOptions) (snapshot models.Snapshot, output string, err error) {
	extra, err := normalizedOptions(options.Settings)
	if err != nil {
		return models.Snapshot{}, "", kopiaPreparationFailure(err)
	}
	if err := validateOptions(KopiaID, extra); err != nil {
		return models.Snapshot{}, "", kopiaPreparationFailure(err)
	}
	concurrency, err := kopiaConcurrency(repo)
	if err != nil {
		return models.Snapshot{}, "", kopiaPreparationFailure(err)
	}
	session, sessionOutput, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return models.Snapshot{}, sessionOutput, kopiaPreparationFailure(err)
	}
	tag := options.Tag
	if tag != "" && !strings.Contains(tag, ":") {
		tag = "replicaro:" + tag
	}
	args := []string{"snapshot", "create", source, "--json", "--parallel", strconv.Itoa(concurrency.backup)}
	if tag != "" {
		// One argument, so a tag that starts with "-" (such as "-env:prod")
		// stays the flag's value. Kopia's parser rejects "--tags -env:prod".
		args = append(args, "--tags="+tag)
	}
	if options.OwnerProfileID != "" {
		args = append(args, "--tags", "replicaro-profile:"+options.OwnerProfileID)
	}
	if options.OwnerJobID != "" {
		args = append(args, "--tags", "replicaro-job:"+options.OwnerJobID)
		logicalSource := options.LogicalSource
		if logicalSource == "" {
			logicalSource = source
		}
		args = append(args, "--override-source", options.OwnerJobID+"@replicaro:"+logicalSource)
	}
	if options.FullSourceRead {
		// Kopia compares each file with the previous snapshots of the same
		// SourceInfo and reuses the stored content when name, size, mtime, mode
		// and owner match. With --override-source that SourceInfo still points
		// at snapshots of the previous folder after Update job source, or at
		// snapshots of another folder in a vault that already held this job's
		// history when it was added or re-attached, so a file whose metadata
		// happens to match would be recorded with that folder's bytes. Hashing
		// 100% of the files for this snapshot makes it reflect the folder
		// actually read; later snapshots compare against it and are correct
		// again. Content is still deduplicated, nothing is stored twice.
		args = append(args, "--force-hash=100")
	}
	if options.OwnerProfileID != "" && options.OwnerJobID != "" {
		for _, tag := range backupPresentationTags(repo) {
			args = append(args, "--tags", tag)
		}
	}
	args = append(args, extra...)
	if admissionErr := admitSourceBackup(ctx); admissionErr != nil {
		return models.Snapshot{}, sessionOutput, kopiaPreparationFailure(admissionErr)
	}
	capture, out, runErr := session.runCaptured(ctx, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if runErr != nil {
		if partial, confirmed := kopiaPartialSnapshot(capture, runErr, source); confirmed {
			return partial, out, &BackupSourceReadFailure{SnapshotID: partial.ID, Err: runErr,
				LockedFiles: kopiaLockedFiles(capture, source, lockedFilesOS)}
		}
		reportBackupStorageFull(ctx, repo, capture, source, options.LogicalSource)
		return models.Snapshot{}, out, runErr
	}
	// Kopia progress and warnings are stderr diagnostics. Only the exact stdout
	// stream is eligible for strict snapshot-result parsing.
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		return models.Snapshot{}, out, kopiaFollowupFailure(&command.OutputProcessingFailure{Err: openErr})
	}
	snapshot, parseErr := parseKopiaSnapshotReader(stdout)
	_ = stdout.Close()
	if parseErr != nil {
		return models.Snapshot{}, out, kopiaFollowupFailure(&command.OutputProcessingFailure{Err: parseErr})
	}
	return snapshot, out, nil
}
func (e *kopiaEngine) ListSnapshots(ctx context.Context, repo models.Repository) (snapshots []models.Snapshot, output string, err error) {
	rows, out, err := e.snapshotRows(ctx, repo)
	if err != nil {
		return nil, out, err
	}
	result := make([]models.Snapshot, 0, len(rows))
	for _, row := range rows {
		result = append(result, models.SnapshotWithTags(models.Snapshot{NativeRootType: row.RootEntry.Type, ID: row.ID, Timestamp: row.StartTime,
			Source: row.Source.Path, TotalFileCount: kopiaNativeFileCount(row.RootEntry.Summary), NativeSourceUser: row.Source.UserName, NativeSourceHost: row.Source.Host,
			SourceRoots: []models.SnapshotSourceRoot{models.WithSnapshotNativeRootIdentity(models.SnapshotSourceRoot{Path: row.Source.Path, User: row.Source.UserName, Host: row.Source.Host})},
			Size:        formatBytes(row.Stats.TotalSize)}, kopiaSnapshotTags(row.Tags)))
	}
	return result, out, nil
}

type kopiaSnapshotRow struct {
	ID        string `json:"id"`
	StartTime string `json:"startTime"`
	Source    struct {
		Path     string `json:"path"`
		Host     string `json:"host"`
		UserName string `json:"userName"`
	} `json:"source"`
	RootEntry struct {
		Obj     string          `json:"obj"`
		Type    string          `json:"type"`
		Summary json.RawMessage `json:"summ"`
	} `json:"rootEntry"`
	Tags  map[string]string `json:"tags"`
	Stats struct {
		TotalSize int64 `json:"totalSize"`
	} `json:"stats"`
	// fileRootEntry is the native rootEntry object of a file-root snapshot,
	// kept as Kopia printed it. It is decoded only when that snapshot is
	// indexed (kopiaFileRootEntry), so an unusual field in one file root can
	// fail only that snapshot and never the inventory every other snapshot,
	// including every folder snapshot, is read from. Directory rows leave it
	// empty.
	fileRootEntry json.RawMessage
}

func kopiaSnapshotTags(tags map[string]string) []string {
	result := make([]string, 0, len(tags))
	for key, value := range tags {
		key = strings.TrimPrefix(key, "tag:")
		result = append(result, key+":"+value)
	}
	sort.Strings(result)
	return result
}

func (e *kopiaEngine) snapshotRows(ctx context.Context, repo models.Repository) ([]kopiaSnapshotRow, string, error) {
	session, sessionOutput, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return nil, sessionOutput, err
	}
	capture, out, err := session.runCaptured(ctx, []string{"snapshot", "list", "--all", "--show-identical", "--json"}, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return nil, out, err
	}
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		return nil, out, kopiaOutputProcessingFailure(openErr)
	}
	rows, parseErr := parseKopiaSnapshotRowsReader(stdout)
	_ = stdout.Close()
	return rows, sessionOutput + out, kopiaOutputProcessingFailure(parseErr)
}

func parseKopiaSnapshotRowsReader(reader io.Reader) ([]kopiaSnapshotRow, error) {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, fmt.Errorf("parse kopia snapshots: snapshot inventory is not a JSON array")
	}
	var rows []kopiaSnapshotRow
	for decoder.More() {
		unique, ambiguousCount, uniqueErr := readUniqueJSONValueAtPath(decoder, nil, []string{"rootEntry", "summ", "files"})
		if uniqueErr != nil {
			return nil, fmt.Errorf("parse kopia snapshots: %w", uniqueErr)
		}
		encoded, marshalErr := json.Marshal(unique)
		if marshalErr != nil {
			return nil, fmt.Errorf("parse kopia snapshots: %w", marshalErr)
		}
		var row kopiaSnapshotRow
		if err := json.Unmarshal(encoded, &row); err != nil {
			return nil, fmt.Errorf("parse kopia snapshots: %w", err)
		}
		// An ambiguous optional file count is unusable for sizing or long-list
		// framing. Keep the header, and let the existing directory fallback
		// establish exact contents when the summary is unavailable.
		if ambiguousCount {
			row.RootEntry.Summary = nil
		}
		if row.RootEntry.Type == "f" {
			var root struct {
				RootEntry json.RawMessage `json:"rootEntry"`
			}
			if err := json.Unmarshal(encoded, &root); err != nil {
				return nil, fmt.Errorf("parse kopia snapshots: %w", err)
			}
			row.fileRootEntry = root.RootEntry
		}
		rows = append(rows, row)
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim(']') {
		return nil, fmt.Errorf("parse kopia snapshots: snapshot inventory has an incomplete JSON array")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("parse kopia snapshots: snapshot inventory has trailing JSON")
	}
	seen := map[string]bool{}
	for i := range rows {
		row := &rows[i]
		if strings.TrimSpace(row.ID) == "" || strings.TrimSpace(row.StartTime) == "" || row.Source.Path == "" || strings.TrimSpace(row.RootEntry.Obj) == "" {
			return nil, fmt.Errorf("parse kopia snapshots: snapshot is missing id, time, source, or root object")
		}
		if err := ValidateSnapshotIDArgument(row.ID); err != nil {
			return nil, fmt.Errorf("parse kopia snapshots: snapshot id %q is not canonical", row.ID)
		}
		parsedTime, err := time.Parse(time.RFC3339Nano, row.StartTime)
		if err != nil {
			return nil, fmt.Errorf("parse kopia snapshots: snapshot %q has malformed startTime", row.ID)
		}
		row.StartTime = parsedTime.UTC().Format(time.RFC3339Nano)
		if seen[row.ID] {
			return nil, fmt.Errorf("parse kopia snapshots: duplicate snapshot id %q", row.ID)
		}
		seen[row.ID] = true
	}
	return rows, nil
}
func (e *kopiaEngine) ListPath(ctx context.Context, repo models.Repository, id, path string) ([]models.SnapshotEntry, string, error) {
	return e.listPath(ctx, repo, id, path, false)
}
func (e *kopiaEngine) ListPathRecursive(ctx context.Context, repo models.Repository, id, path string) ([]models.SnapshotEntry, string, error) {
	return e.listPath(ctx, repo, id, path, true)
}
func (e *kopiaEngine) listPath(ctx context.Context, repo models.Repository, id, path string, recursive bool) (entries []models.SnapshotEntry, output string, err error) {
	session, statusOutput, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return nil, statusOutput, kopiaPreparationFailure(err)
	}
	snapshotCapture, snapshotOutput, err := session.runCaptured(ctx, []string{"snapshot", "list", "--all", "--show-identical", "--json"}, command.NoTotalDeadline)
	if snapshotCapture != nil {
		defer snapshotCapture.Close()
	}
	if err != nil {
		return nil, snapshotOutput, kopiaPreparationFailure(err)
	}
	snapshotStdout, openErr := snapshotCapture.OpenStdout()
	if openErr != nil {
		return nil, snapshotOutput, kopiaPreparationFailure(&command.OutputProcessingFailure{Err: openErr})
	}
	rows, err := parseKopiaSnapshotRowsReader(snapshotStdout)
	_ = snapshotStdout.Close()
	if err != nil {
		return nil, snapshotOutput, kopiaPreparationFailure(&command.OutputProcessingFailure{Err: err})
	}
	objectPath := ""
	var summary json.RawMessage
	for _, row := range rows {
		if row.ID == id {
			objectPath = row.RootEntry.Obj
			if strings.TrimSpace(objectPath) == "" || strings.TrimSpace(objectPath) != objectPath {
				return nil, snapshotOutput, kopiaPreparationFailure(fmt.Errorf("snapshot %q has an invalid root object identity", row.ID))
			}
			if recursive && path == "" && row.RootEntry.Type == "f" {
				// Entry-only resume/retry has no index session. The one entry
				// comes from the fresh native header, exactly as in the index
				// session; never issue list/show for file payload.
				entry, err := kopiaFileRootEntry(row.fileRootEntry)
				if err != nil {
					return nil, snapshotOutput, kopiaOutputProcessingFailure(err)
				}
				return []models.SnapshotEntry{entry}, snapshotOutput, nil
			}
			if row.RootEntry.Type != "d" {
				return nil, snapshotOutput, kopiaPreparationFailure(fmt.Errorf("Kopia snapshot root is not a directory"))
			}
			summary = row.RootEntry.Summary
			break
		}
	}
	if objectPath == "" {
		return nil, snapshotOutput, kopiaPreparationFailure(fmt.Errorf("Kopia snapshot %s was not found", id))
	}
	run := func(ctx context.Context, _ models.Repository, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
		return session.runCaptured(ctx, args, timeout)
	}
	entries, output, err = e.listPathFromObject(ctx, repo, objectPath, path, recursive, run, summary)
	return entries, output, err
}

type kopiaCapturedCommandRunner func(context.Context, models.Repository, []string, time.Duration) (*command.CapturedOutput, string, error)

// appendKopiaIndexDiagnostic keeps the diagnostic text collected across a
// traversal under 256 KiB, dropping the oldest text first. The native commands
// and their captured output are not affected.
func appendKopiaIndexDiagnostic(previous, next string) string {
	const limit = 256 << 10
	const omitted = "\n[earlier indexing diagnostics omitted]\n"
	if len(previous)+len(next) <= limit {
		return previous + next
	}
	previous = strings.TrimPrefix(previous, omitted)
	keep := limit - len(omitted)
	if len(next) >= keep {
		return omitted + next[len(next)-keep:]
	}
	tail := keep - len(next)
	if len(previous) > tail {
		previous = previous[len(previous)-tail:]
	}
	return omitted + previous + next
}

func (e *kopiaEngine) listPathFromObject(ctx context.Context, repo models.Repository, objectPath, path string, recursive bool, run kopiaCapturedCommandRunner, summaries ...json.RawMessage) ([]models.SnapshotEntry, string, error) {
	relative, err := normalizeSnapshotRelativePath(path)
	if err != nil {
		return nil, "", kopiaPreparationFailure(err)
	}
	var summary json.RawMessage
	if len(summaries) > 0 {
		summary = summaries[0]
	}
	var output string
	// Resolve only directory entries before using show. Unlike list, show also
	// accepts file objects; probing an unchecked path would read backup payload.
	for _, component := range strings.Split(relative, "/") {
		if component == "" {
			continue
		}
		manifest, out, err := readKopiaDirectory(ctx, repo, objectPath, run)
		output = appendKopiaIndexDiagnostic(output, out)
		if err != nil {
			return nil, output, err
		}
		found := false
		for _, entry := range manifest.Entries {
			if entry.Name == component && entry.Type == "d" {
				objectPath = entry.Object
				summary = entry.Summary
				found = true
				break
			}
		}
		if !found {
			return nil, output, kopiaOutputProcessingFailure(fmt.Errorf("Kopia path component %q is not a directory", component))
		}
	}
	if recursive {
		capture, out, err := run(ctx, repo, []string{"list", objectPath, "--long", "--recursive"}, command.NoTotalDeadline)
		output = appendKopiaIndexDiagnostic(output, out)
		if capture != nil {
			defer capture.Close()
		}
		// A failed native command is still a failure. JSON traversal only replaces
		// an unusable successful text representation, never authentication or I/O.
		if err != nil {
			return nil, output, err
		}
		stdout, err := capture.OpenStdout()
		if err != nil {
			return nil, output, kopiaOutputProcessingFailure(err)
		}
		entries, parseErr := parseCheckedKopiaEntries(stdout, summary)
		_ = stdout.Close()
		if parseErr == nil {
			return entries, output, nil
		}
	}
	// Raw LF names can imitate another valid long-list record. Do not try to
	// repair individual lines or guess the damaged directory: discard the entire
	// candidate and traverse the requested tree from its known directory object.
	type pendingDirectory struct{ object, prefix string }
	pending := []pendingDirectory{{objectPath, ""}}
	var entries []models.SnapshotEntry
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, output, err
		}
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		manifest, out, err := readKopiaDirectory(ctx, repo, next.object, run)
		output = appendKopiaIndexDiagnostic(output, out)
		if err != nil {
			return nil, output, err
		}
		for _, entry := range manifest.Entries {
			converted, err := entry.snapshotEntry(next.prefix)
			if err != nil {
				return nil, output, kopiaOutputProcessingFailure(err)
			}
			entries = append(entries, converted)
			if recursive && entry.Type == "d" {
				pending = append(pending, pendingDirectory{entry.Object, converted.Path + "/"})
			}
		}
	}
	return entries, output, nil
}

type kopiaSnapshotIndexSession struct {
	repository *kopiaRepositorySession
	snapshots  []SnapshotIndexItem
	summaries  map[string]json.RawMessage
	// fileRoots holds the native rootEntry of each file-root snapshot, by
	// snapshot ID, for kopiaFileRootEntry.
	fileRoots map[string]json.RawMessage
}

// kopiaFileRootEntry builds the single index entry of a file-root snapshot
// from the rootEntry that `snapshot list --json` printed for it: the file's
// mode, size, modified time and object ID, with an empty path because the
// file is the root itself. The cache stores no name for a root entry, so the
// name is only validated.
//
// The entry can't come from a listing: `kopia list <file object>` fails with
// "is not a directory object", and `show` on a file object would read the
// backed-up payload. The snapshot list already carries every field the cache
// stores, so no extra native command runs. The name checked here is the one
// Kopia recorded (rootEntry.name), not one derived from the job's source
// path. Because the cache does not keep it, a restore reads it again from the
// snapshot list, while search and the restore duplicate check use the last
// element of the recorded source.
func kopiaFileRootEntry(raw json.RawMessage) (models.SnapshotEntry, error) {
	var entry kopiaDirectoryEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return models.SnapshotEntry{}, fmt.Errorf("parse Kopia file root entry: %w", err)
	}
	if entry.Type != "f" {
		return models.SnapshotEntry{}, fmt.Errorf("parse Kopia file root entry: root is not a regular file")
	}
	if entry.Name == "" || entry.Name == "." || entry.Name == ".." || strings.ContainsAny(entry.Name, "/\x00") {
		return models.SnapshotEntry{}, fmt.Errorf("parse Kopia file root entry: invalid name")
	}
	// The same converter as directory entries, because Kopia prints the
	// root entry's mode in the same octal form.
	converted, err := entry.snapshotEntry("")
	if err != nil {
		return models.SnapshotEntry{}, err
	}
	converted.Path = ""
	return converted, nil
}

// kopiaFileRootIdentity is the entry-set reuse key of a file-root snapshot:
// the root object plus the native mode and modified time. Kopia keeps the
// same object ID when only the file's permissions or modified time change, so
// the object alone would reuse an entry set carrying the old mode, or the old
// time that File History shows for the file's version. The name is not part of the key because
// the cache does not store it. A missing mode gives an empty mode here, and
// kopiaFileRootEntry indexes that file with mode 0. A mode that isn't a JSON
// string also gives an empty mode here, and a string that isn't octal is kept
// as it is; kopiaFileRootEntry refuses both, so indexing that snapshot fails.
//
// The key also never equals the "f:<object>" key that file-root snapshots
// indexed by earlier versions were stored under (with no entry), so a new
// snapshot of an unchanged file gets its entry instead of reusing that empty
// set. Those earlier snapshots keep their ready, empty sets; nothing
// re-indexes them.
func kopiaFileRootIdentity(object string, raw json.RawMessage) string {
	var root struct {
		Mode  string `json:"mode"`
		Mtime string `json:"mtime"`
	}
	_ = json.Unmarshal(raw, &root)
	return "f:" + object + ":" + root.Mode + ":" + root.Mtime
}

func (s *kopiaSnapshotIndexSession) Snapshots() []SnapshotIndexItem { return s.snapshots }
func (s *kopiaSnapshotIndexSession) Close() error                   { return nil }
func (s *kopiaSnapshotIndexSession) ListPathRecursive(ctx context.Context, snapshot SnapshotIndexItem, path string) ([]models.SnapshotEntry, string, error) {
	object, ok := snapshot.NativeReference.(string)
	if !ok || strings.TrimSpace(object) == "" {
		return nil, "", kopiaPreparationFailure(fmt.Errorf("kopia snapshot %q has no reusable root object", snapshot.Snapshot.ID))
	}
	// A file root has no directory content to list. Its one entry is the
	// file itself, built from the snapshot list (kopiaFileRootEntry). It stays
	// whole-snapshot restorable and is never browsed.
	if snapshot.Snapshot.NativeRootType == "f" {
		if path != "" {
			return nil, "", kopiaPreparationFailure(fmt.Errorf("Kopia snapshot root is not a directory"))
		}
		entry, err := kopiaFileRootEntry(s.fileRoots[snapshot.Snapshot.ID])
		if err != nil {
			return nil, "", kopiaOutputProcessingFailure(err)
		}
		entry.SourceRoot = snapshot.Snapshot.Source
		return []models.SnapshotEntry{entry}, "", nil
	}
	if snapshot.Snapshot.NativeRootType != "d" {
		return nil, "", kopiaPreparationFailure(fmt.Errorf("Kopia snapshot has an unsupported root type"))
	}
	run := func(ctx context.Context, _ models.Repository, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
		return s.repository.runCaptured(ctx, args, timeout)
	}
	entries, output, err := s.repository.engine.listPathFromObject(ctx, s.repository.repo, object, path, true, run, s.summaries[snapshot.Snapshot.ID])
	for index := range entries {
		entries[index].SourceRoot = snapshot.Snapshot.Source
	}
	return entries, output, err
}

func (e *kopiaEngine) BeginSnapshotIndex(ctx context.Context, repo models.Repository) (SnapshotIndexSession, string, error) {
	session, statusOutput, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return nil, statusOutput, kopiaPreparationFailure(err)
	}
	capture, out, err := session.runCaptured(ctx, []string{"snapshot", "list", "--all", "--show-identical", "--json"}, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	if err != nil {
		return nil, out, err
	}
	stdout, openErr := capture.OpenStdout()
	if openErr != nil {
		return nil, out, kopiaOutputProcessingFailure(openErr)
	}
	rows, err := parseKopiaSnapshotRowsReader(stdout)
	_ = stdout.Close()
	if err != nil {
		return nil, out, kopiaOutputProcessingFailure(err)
	}
	items := make([]SnapshotIndexItem, 0, len(rows))
	summaries := make(map[string]json.RawMessage, len(rows))
	fileRoots := map[string]json.RawMessage{}
	for _, row := range rows {
		snapshot := models.SnapshotWithTags(models.Snapshot{NativeRootType: row.RootEntry.Type, ID: row.ID, Timestamp: row.StartTime, Source: row.Source.Path,
			SourceRoots:    []models.SnapshotSourceRoot{{Path: row.Source.Path, User: row.Source.UserName, Host: row.Source.Host}},
			TotalFileCount: kopiaNativeFileCount(row.RootEntry.Summary), NativeSourceUser: row.Source.UserName, NativeSourceHost: row.Source.Host, Size: formatBytes(row.Stats.TotalSize)}, kopiaSnapshotTags(row.Tags))
		identity := row.RootEntry.Obj
		if row.RootEntry.Type != "d" && row.RootEntry.Type != "f" {
			return nil, out, kopiaOutputProcessingFailure(fmt.Errorf("Kopia snapshot has an unsupported root type"))
		}
		summaries[row.ID] = row.RootEntry.Summary
		if strings.TrimSpace(identity) == "" || strings.TrimSpace(identity) != identity {
			return nil, out, kopiaOutputProcessingFailure(fmt.Errorf("snapshot %q has an invalid root object identity", row.ID))
		}
		contentIdentity := row.RootEntry.Type + ":" + identity
		if row.RootEntry.Type == "f" {
			contentIdentity = kopiaFileRootIdentity(identity, row.fileRootEntry)
			fileRoots[row.ID] = row.fileRootEntry
		}
		items = append(items, SnapshotIndexItem{Snapshot: snapshot, NativeContentIdentity: contentIdentity, NativeReference: identity})
	}
	return &kopiaSnapshotIndexSession{repository: session, snapshots: items, summaries: summaries, fileRoots: fileRoots}, statusOutput + "\n" + out, nil
}
func (e *kopiaEngine) Restore(ctx context.Context, repo models.Repository, id string, options RestoreOptions) (output string, err error) {
	concurrency, err := kopiaConcurrency(repo)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	selection, err := validateRestoreOptions(options)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	rows, _, err := e.snapshotRows(ctx, repo)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	source := ""
	var fileRoot json.RawMessage
	for _, row := range rows {
		if row.ID == id {
			source = row.RootEntry.Obj
			if selection != "" && row.RootEntry.Type != "d" {
				return "", kopiaPreparationFailure(fmt.Errorf("Kopia snapshot root is not a directory"))
			}
			// The cache said this snapshot recorded a file; the fresh native
			// root has to say so too, or a whole-snapshot restore of a folder
			// would run in its place.
			if options.FileRootVersion && row.RootEntry.Type != "f" {
				return "", kopiaPreparationFailure(fmt.Errorf("Kopia snapshot root is not a regular file"))
			}
			fileRoot = row.fileRootEntry
			break
		}
	}
	if source == "" {
		return "", kopiaPreparationFailure(fmt.Errorf("kopia snapshot %q was not found", id))
	}
	if options.OriginalLocation {
		return "", kopiaPreparationFailure(fmt.Errorf("kopia original-location restore is unsupported"))
	}
	// A content object can be shared by manifests with different root attributes.
	// Pinned Kopia resolves an ambiguous object to the newest manifest; the exact
	// selected manifest ID is required to restore its historical root metadata.
	// Selected-entry metadata traversal below still needs the content object.
	restoreSource := id
	destination := options.Destination
	if options.FileRootVersion {
		// A single-file snapshot is restored whole, by its manifest ID, but to
		// <destination>/<name> like a selected file, so it gets the same
		// naming and the same "destination folder must exist" rule. The name
		// is the one the fresh root entry carries, which for a source alias
		// can differ from the last element of the recorded path.
		if selection != "" {
			return "", kopiaPreparationFailure(fmt.Errorf("kopia file version restore cannot also select a path"))
		}
		entry, entryErr := kopiaFileRootEntry(fileRoot)
		if entryErr != nil {
			return "", kopiaPreparationFailure(&command.OutputProcessingFailure{Err: entryErr})
		}
		if RestoreDestinationMissing(options.Destination) {
			return "", kopiaPreparationFailure(ErrKopiaSelectedFileDestinationMissing)
		}
		basename := kopiaDestinationBasename(entry.Name, runtime.GOOS)
		if options.KopiaFileNames != nil {
			basename = options.KopiaFileNames.assign(basename)
		}
		var destinationErr error
		destination, destinationErr = kopiaSelectedFileDestination(options.Destination, basename)
		if destinationErr != nil {
			return "", kopiaPreparationFailure(destinationErr)
		}
		if basename != entry.Name && options.ReportDestination != nil {
			options.ReportDestination(fmt.Sprintf("Replicaro destination naming: selected file %q will use %q. Native overwrite policy remains %q.", entry.Name, destination, options.ConflictMode))
		}
	} else if selection != "" {
		// Pass the archived spelling unchanged. Source separator interpretation
		// belongs to Kopia, including its Windows literal-backslash limitation.
		restoreSource = source + "/" + selection
		parent := pathpkg.Dir(selection)
		if parent == "." {
			parent = ""
		}
		session, sessionOutput, metadataErr := e.openRepositorySession(ctx, repo, false)
		if metadataErr != nil {
			return sessionOutput, kopiaPreparationFailure(metadataErr)
		}
		run := func(ctx context.Context, _ models.Repository, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
			return session.runCaptured(ctx, args, timeout)
		}
		parentObject := source
		metadata := sessionOutput
		var manifest *kopiaDirectoryManifest
		for _, component := range append(strings.Split(parent, "/"), "") {
			if manifest != nil && component == "" {
				break
			}
			var out string
			manifest, out, metadataErr = readKopiaDirectory(ctx, repo, parentObject, run)
			metadata += out
			if metadataErr != nil {
				return metadata, kopiaPreparationFailure(metadataErr)
			}
			if component == "" {
				break
			}
			found := false
			for _, entry := range manifest.Entries {
				if entry.Name == component && entry.Type == "d" {
					parentObject = entry.Object
					found = true
					break
				}
			}
			if !found {
				return metadata, kopiaPreparationFailure(fmt.Errorf("Kopia selected parent %q is not a directory", component))
			}
			manifest = nil
		}
		entryType, metadataErr := manifest.selectedType(pathpkg.Base(selection))
		if metadataErr != nil {
			return metadata, kopiaPreparationFailure(&command.OutputProcessingFailure{Err: metadataErr})
		}

		switch entryType {
		case kopiaSelectedRegularFile:
			// The request handler refuses this from the cached entry types;
			// this is the native check for when the cache couldn't tell.
			if RestoreDestinationMissing(options.Destination) {
				return sessionOutput + metadata, kopiaPreparationFailure(ErrKopiaSelectedFileDestinationMissing)
			}
			basename := kopiaDestinationBasename(pathpkg.Base(selection), runtime.GOOS)
			if options.KopiaFileNames != nil {
				basename = options.KopiaFileNames.assign(basename)
			}
			destination, metadataErr = kopiaSelectedFileDestination(options.Destination, basename)
			if metadataErr == nil && basename != pathpkg.Base(selection) && options.ReportDestination != nil {
				options.ReportDestination(fmt.Sprintf("Replicaro destination naming: selected file %q will use %q. Native overwrite policy remains %q.", selection, destination, options.ConflictMode))
			}
			if metadataErr != nil {
				return sessionOutput + metadata, kopiaPreparationFailure(metadataErr)
			}
		case kopiaSelectedDirectory:
			// The request handler already refuses a multi-item request with a
			// folder, using the cached entry types. This is the native check
			// for when the cache could not place an item or disagreed with
			// Kopia: Kopia would restore the folder's contents straight into
			// the shared destination (see ErrKopiaSelectionIncludesFolder).
			// The items run one after another, so this item only knows the
			// request's size, not the other items' types; earlier regular
			// files may already be restored, but no folder ever merges.
			if options.KopiaFileNames.selections() > 1 {
				return sessionOutput + metadata, kopiaPreparationFailure(ErrKopiaSelectionIncludesFolder)
			}
		default:
			return sessionOutput + metadata, kopiaPreparationFailure(fmt.Errorf("kopia selected path %q has unsupported native object type %q", selection, entryType))
		}
	}
	// Kopia's default auto mode treats archive suffixes as output-format requests
	// and uses os.Create, bypassing filesystem no-overwrite flags. This feature
	// always requests native filesystem output, including filenames ending .zip.
	//
	// --ignore-errors is passed on purpose. Without it Kopia stops at the first
	// file it cannot write and leaves a partly restored destination, with no
	// word on how much was restored. With it Kopia restores everything else,
	// prints one "ignored error" line per failure and a final "ignored N
	// errors" summary, and exits 0. Restic also carries on past failed files,
	// but it ends such a restore with exit code 1; Kopia's exit code does not
	// change. That means exit 0 proves nothing on its own, so the result is
	// read from the output in kopiaRestoreOutcome. Other native failures (for
	// example the repository cannot be opened) still exit non-zero and stay
	// failed.
	args := []string{"snapshot", "restore", "--mode=local", "--parallel", strconv.Itoa(concurrency.restore), "--ignore-errors"}
	switch options.ConflictMode {
	case "overwrite":
	case "no-overwrite":
		args = append(args, "--no-overwrite-files", "--no-overwrite-directories", "--no-overwrite-symlinks")
	default:
		return "", kopiaPreparationFailure(fmt.Errorf("unsupported Kopia conflict mode %q", options.ConflictMode))
	}
	// Kopia parses flags anywhere on its command line, so "--" ends them
	// before the two positional arguments. Pinned Kopia 0.23.1 accepts it, and
	// a destination such as "--shallow=1" then stays a path. Destinations are
	// already required to be absolute; this keeps the arguments positional
	// whatever the restore source spells.
	args = append(args, "--", restoreSource, destination)
	session, sessionOutput, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return sessionOutput, kopiaPreparationFailure(err)
	}
	capture, out, err := session.runCaptured(ctx, args, command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	return out, kopiaRestoreResult(capture, err)
}

// kopiaRestoreResult turns a finished Kopia restore (always run with
// --ignore-errors) into its requested-operation result. A non-zero exit keeps
// its ordinary failure; an exit 0 is read from the output by
// kopiaRestoreOutcome.
func kopiaRestoreResult(capture *command.CapturedOutput, err error) error {
	var captureErr error
	if err != nil {
		status, _, _, _, followupErr, known := RequestedOperationOutcome(err)
		if !known || status != RequestedOperationSucceeded {
			return err
		}
		// Exit 0, but the output could not be captured completely, so the
		// summary below cannot be trusted either.
		captureErr = followupErr
	}
	ignored, recognized := kopiaRestoreOutcome(capture)
	switch {
	case !recognized || captureErr != nil:
		// Kopia exited 0 but its final summary was not found, was repeated, or
		// was not fully captured. The requested child stays succeeded, because
		// that is what Kopia reported, so the native restore step and the log
		// header agree with the exit code. Reading the result is what failed,
		// so it is reported as a typed output-processing follow-up.
		//
		// A native success with a failed follow-up is normally completed with
		// issues. Not here: Kopia carries on past errors, so exit 0 is no
		// evidence that anything was restored, and the summary we could not
		// read was the only evidence there is. RestoreOutcomeUnknown tells the
		// restore outcome code to keep the operation failed. It must never be
		// success or completed with issues. The output is kept unchanged for
		// the log.
		return &RequestedOperationFailure{
			Engine: KopiaID, Status: RequestedOperationSucceeded, ProcessStarted: true,
			FollowupError: errors.Join(&command.OutputProcessingFailure{
				Err: &RestoreOutcomeUnknown{
					Detail: "Kopia restore exited 0 but its final restore summary was not recognized, so the restore result is unknown",
				},
			}, captureErr),
		}
	case ignored > 0:
		return &RestoreCompletedWithErrors{Engine: KopiaID, Errors: ignored}
	}
	return nil
}

type kopiaSelectedEntryType string

const (
	kopiaSelectedRegularFile kopiaSelectedEntryType = "regular_file"
	kopiaSelectedDirectory   kopiaSelectedEntryType = "directory"
	kopiaSelectedSymlink     kopiaSelectedEntryType = "symlink"
	kopiaSelectedUnsupported kopiaSelectedEntryType = "unsupported"
)

func parseKopiaLongEntry(line string) (mode, name string, err error) {
	mode, _, name, err = parseKopiaLongRecord(line)
	return mode, name, err
}

// parseKopiaLongRecord also returns the record's native object ID.
func parseKopiaLongRecord(line string) (mode, object, name string, err error) {
	position := 0
	var fields [6]string
	for index := range fields {
		for position < len(line) && (line[position] == ' ' || line[position] == '\t') {
			position++
		}
		start := position
		for position < len(line) && line[position] != ' ' && line[position] != '\t' {
			position++
		}
		if start == position {
			return "", "", "", fmt.Errorf("parse kopia listing: malformed long-list record")
		}
		fields[index] = line[start:position]
	}
	// Kopia renders the object ID in a minimum-width 34-byte column followed
	// by one mandatory separator. A 34-byte indirect ID (the native "Ix..."
	// form) consumes all column padding and therefore has exactly one space
	// before the name. Keep that separator distinct from leading name spaces.
	separatorWidth := 1
	if len(fields[5]) < 34 {
		separatorWidth += 34 - len(fields[5])
	}
	if position+separatorWidth > len(line) {
		return "", "", "", fmt.Errorf("parse kopia listing: malformed name separator")
	}
	for index := 0; index < separatorWidth; index++ {
		if line[position+index] != ' ' {
			return "", "", "", fmt.Errorf("parse kopia listing: malformed name separator")
		}
	}
	name = line[position+separatorWidth:]
	// Kopia appends its error summary after a directory's mandatory slash.
	// That framing distinguishes diagnostics from a real name ending in
	// " (N errors)" (which still has its slash after the closing parenthesis).
	// Raw stdout/stderr remain unchanged for native result presentation.
	if strings.HasPrefix(fields[0], "d") && strings.HasSuffix(name, " errors)") {
		if suffix := strings.LastIndex(name, "/ ("); suffix >= 0 {
			count := name[suffix+3 : len(name)-len(" errors)")]
			if _, err := strconv.ParseUint(count, 10, 64); err == nil {
				name = name[:suffix+1]
			}
		}
	}
	if fields[0] == "" || name == "" {
		return "", "", "", fmt.Errorf("parse kopia listing: missing mode or name")
	}
	return fields[0], fields[5], name, nil
}

func kopiaSelectedFileDestination(directory, basename string) (string, error) {
	if basename == "" || basename == "." || basename == ".." || filepath.Base(basename) != basename || filepath.IsAbs(basename) {
		return "", fmt.Errorf("kopia selected file has an unsafe destination basename")
	}
	base, err := filepath.Abs(directory)
	if err != nil {
		return "", fmt.Errorf("resolve kopia restore destination: %w", err)
	}
	target := filepath.Join(base, basename)
	relative, err := filepath.Rel(base, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("kopia selected file destination escapes the chosen directory")
	}
	return filepath.Join(directory, basename), nil
}
func (e *kopiaEngine) DeleteSnapshot(ctx context.Context, repo models.Repository, id string) (output string, err error) {
	return e.DeleteSnapshots(ctx, repo, []string{id})
}
func (e *kopiaEngine) DeleteSnapshots(ctx context.Context, repo models.Repository, ids []string) (output string, err error) {
	for _, id := range ids {
		if err := ValidateSnapshotIDArgument(id); err != nil {
			return "", kopiaPreparationFailure(err)
		}
	}
	args := append([]string{"snapshot", "delete"}, ids...)
	args = append(args, "--delete")
	out, err := e.repoRun(ctx, repo, args, command.NoTotalDeadline)
	return out, err
}

func (e *kopiaEngine) prepareIntegrityCheckCache(ctx context.Context, repo models.Repository) (output string, err error) {
	operationConfig := integrityCheckKopiaConfig(ctx)
	if operationConfig == "" {
		return "", fmt.Errorf("operation-owned Kopia integrity configuration is unavailable")
	}
	base, verifyEnv, err := e.kopiaIntegrityBase(repo, operationConfig)
	if err != nil {
		return "", err
	}
	operationRoot := filepath.Dir(operationConfig)
	preparationCache := filepath.Join(operationRoot, "cache")
	if err := os.Mkdir(preparationCache, 0o700); err != nil {
		return "", fmt.Errorf("create operation-owned Kopia preparation cache: %w", err)
	}
	if err := os.Chmod(preparationCache, 0o700); err != nil {
		return "", fmt.Errorf("secure operation-owned Kopia preparation cache: %w", err)
	}

	// `cache set` opens the repository before its action changes the copied
	// configuration. Give that setup process a private cache inside the same
	// cleanup-owned directory; otherwise a relative cache path from the copied
	// config can resolve beside the copy and leave unbounded residue. This
	// override is deliberately limited to setup and is absent from verification.
	preparationEnv := replaceEnvironment(verifyEnv, "KOPIA_CACHE_DIRECTORY", preparationCache)

	// In pinned Kopia 0.23.1, a zero content soft limit is the switch that
	// clears the complete caching configuration. A zero hard limit alone means
	// "no hard limit", while a zero metadata soft limit can inherit the content
	// size. Keep all four flags together, with the content soft limit at zero,
	// so the native command records the intended content and metadata policy.
	cacheArgs := []string{
		"cache", "set",
		"--content-cache-size-mb=0",
		"--content-cache-size-limit-mb=0",
		"--metadata-cache-size-mb=0",
		"--metadata-cache-size-limit-mb=0",
	}
	// No total deadline, like the verification that follows. `cache set`
	// opens the repository first, and with a download limit on the vault
	// Kopia's limiter can make that open wait for minutes before any data
	// moves (pinned 0.23.1 reserves 20 MB of allowance for every index blob
	// it reads with an empty cache). The operation's own context still ends
	// it on cancel or shutdown.
	output, err = e.run(ctx, preparationEnv, append(base, cacheArgs...), command.NoTotalDeadline)
	if err != nil {
		return output, err
	}
	if err := secureIntegrityKopiaConfig(operationConfig); err != nil {
		return output, err
	}
	return output, nil
}

func (e *kopiaEngine) Check(ctx context.Context, repo models.Repository) (output string, err error) {
	concurrency, err := kopiaConcurrency(repo)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	// Always the whole repository: `snapshot verify` with no snapshot ID. The
	// snapshot-scoped form went away with the unused snapshot check endpoint,
	// and it was also the only form that verified through the canonical config.
	// Every caller now has to prepare the operation-owned copy first
	// (PrepareIntegrityCheck).
	args := []string{"snapshot", "verify", "--verify-files-percent=100",
		"--parallel", strconv.Itoa(concurrency.verify),
		"--file-parallelism", strconv.Itoa(concurrency.verifyFiles)}
	operationConfig := integrityCheckKopiaConfig(ctx)
	if operationConfig == "" {
		return "", kopiaPreparationFailure(fmt.Errorf("operation-owned Kopia integrity configuration is unavailable"))
	}
	base, env, err := e.kopiaIntegrityBase(repo, operationConfig)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}

	// The canonical configuration must not be resized and restored around the
	// check: a crash between those operations could leave ordinary Kopia work
	// with a changed cache policy. The operation copy is disposable, so the
	// native cache mutation cannot escape this integrity check.
	if readyOutput, readyErr := e.ensureKopiaRepository(ctx, repo, base, env, false); readyErr != nil {
		return readyOutput, kopiaPreparationFailure(readyErr)
	}
	if admissionErr := admitIntegrityCheck(ctx); admissionErr != nil {
		return "", kopiaPreparationFailure(admissionErr)
	}
	commandContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	commandContext = command.ContextWithLiveOutputEnabled(commandContext)
	commandContext = command.ContextWithCapturedOutputKind(commandContext, "check")
	capture, output, runErr := e.runCaptured(commandContext, env, kopiaCommandArgs(base, args), command.NoTotalDeadline)
	if capture != nil {
		defer capture.Close()
	}
	started := processStarted() || runErr == nil
	return output, requestedOperationCommandFailure(
		KopiaID, runErr, nil, started,
	)
}

func (e *kopiaEngine) kopiaIntegrityBase(repo models.Repository, operationConfig string) ([]string, []string, error) {
	base, env, err := e.baseArgs(repo)
	if err != nil {
		return nil, nil, err
	}
	if len(base) < 2 || base[0] != "--config-file" || strings.TrimSpace(operationConfig) == "" {
		return nil, nil, fmt.Errorf("Kopia integrity configuration arguments are invalid")
	}
	base = append([]string(nil), base...)
	base[1] = operationConfig

	// Do not leave KOPIA_CACHE_DIRECTORY in this environment. Kopia applies the
	// environment override after loading the now-empty caching configuration;
	// pinned 0.23.1 then constructs an invalid persistent-cache path and panics.
	// With no override, content reads use Kopia's pass-through implementation
	// and committed indexes use its in-memory cache.
	return base, removeEnvironment(env, "KOPIA_CACHE_DIRECTORY"), nil
}
func (e *kopiaEngine) Maintenance(ctx context.Context, repo models.Repository) (output string, err error) {
	out, err := e.repoRun(ctx, repo, []string{"maintenance", "run", "--full"}, command.NoTotalDeadline)
	return out, err
}

func (e *kopiaEngine) changeRepositoryPassword(ctx context.Context, repo models.Repository, newPassword, _ string, nativeInputPath string) (output string, err error) {
	if err := models.ValidateVaultPassword(newPassword); err != nil {
		return "", requestedOperationPreparationFailure(KopiaID, err)
	}
	if nativeInputPath != "" {
		return "", requestedOperationPreparationFailure(KopiaID, fmt.Errorf("Kopia does not accept a password file"))
	}
	output, err = e.repoRunWithEnvironment(ctx, repo, []string{"repository", "change-password"},
		command.NoTotalDeadline, "KOPIA_NEW_PASSWORD", newPassword)
	return output, err
}

// Kopia's two format blobs, by the IDs `kopia blob show` takes.
// kopia.repository holds the repository format (with its stable uniqueID),
// encrypted with a key derived from the password; kopia.blobcfg holds the
// storage configuration, encrypted the same way.
const (
	KopiaRepositoryBlob = "kopia.repository"
	KopiaBlobcfgBlob    = "kopia.blobcfg"
)

// showFormatBlob prints one format blob's raw bytes with native `kopia blob
// show`, opening the repository with repo.Passphrase. Like other repository
// commands it has no total deadline: opening the repository reads every index
// blob first, which a download limit on the vault can stretch to many minutes
// although the blob itself is small. The caller's context ends it.
func (e *kopiaEngine) showFormatBlob(ctx context.Context, repo models.Repository, blobID string) ([]byte, error) {
	if blobID != KopiaRepositoryBlob && blobID != KopiaBlobcfgBlob {
		return nil, fmt.Errorf("invalid Kopia format blob")
	}
	output, err := e.repoRun(ctx, repo, []string{"blob", "show", blobID}, command.NoTotalDeadline)
	if err != nil {
		return nil, err
	}
	return []byte(output), nil
}

// forgetKopiaCachedFormat removes the copies of the two format blobs Kopia keeps
// in the vault's own cache folder. Kopia reuses them for up to 15 minutes
// instead of reading storage, so after a password change made by another
// process, or one cut off before Kopia cleared them itself, the cached old
// format rejects the new password ("invalid repository password") until they
// expire. Kopia reads them from storage again on its next command.
func forgetKopiaCachedFormat(repo models.Repository) error {
	if strings.TrimSpace(repo.ID) == "" {
		return fmt.Errorf("kopia vault ID is required for isolated configuration")
	}
	cacheDir, err := appdata.CacheDirectory(filepath.Join("engines", KopiaID, repo.ID, "cache"))
	if err != nil {
		return err
	}
	for _, name := range []string{KopiaRepositoryBlob, KopiaBlobcfgBlob} {
		if err := os.Remove(filepath.Join(cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (e *kopiaEngine) repoRunWithEnvironment(ctx context.Context, repo models.Repository, args []string, timeout time.Duration, key, value string) (string, error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	base, env, err := e.baseArgs(repo)
	if err != nil {
		return "", kopiaPreparationFailure(err)
	}
	env = replaceEnvironment(env, key, value)
	if output, readyErr := e.ensureKopiaRepository(ctx, repo, base, env, false); readyErr != nil {
		return output, kopiaPreparationFailure(readyErr)
	}
	commandContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	// Only the password change comes through here; another command reusing
	// this helper must not inherit the next line. Kopia writes the storage
	// config blob (kopia.blobcfg) with the new password first and the format
	// blob (kopia.repository) second. Between the two writes the repository
	// opens with neither password, and password-change recovery has to put
	// back the kopia.blobcfg it saved before the launch and run the command
	// again. If Replicaro crashes or is killed, letting Kopia finish leaves a
	// repository the new password opens; recovery waits for it through the
	// change's native-process fence.
	commandContext = command.ContextOutlivingReplicaro(commandContext)
	output, runErr := e.run(commandContext, env, append(base, args...), timeout)
	started := processStarted() || runErr == nil
	return output, requestedOperationCommandFailure(KopiaID, runErr, nil, started)
}

func replaceEnvironment(env []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return append(result, prefix+value)
}

func removeEnvironment(env []string, key string) []string {
	prefix := key + "="
	result := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			result = append(result, entry)
		}
	}
	return result
}

// repoRun runs ordinary commands against the canonical Kopia config.
// Integrity checks never come through here: Check runs `snapshot verify` on an
// operation-owned config copy via runCaptured and does its own
// admitIntegrityCheck, so there is deliberately no verify admission below.
func (e *kopiaEngine) repoRun(ctx context.Context, repo models.Repository, args []string, timeout time.Duration) (string, error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	if !kopiaBootstrapCommand(args) {
		if session := scopedKopiaSession(ctx, repo); session != nil {
			if len(args) >= 2 && args[0] == "snapshot" && args[1] == "delete" {
				if admissionErr := admitNativeDeletion(ctx); admissionErr != nil {
					return "", kopiaPreparationFailure(admissionErr)
				}
			}
			return session.run(ctx, args, timeout)
		}
	}
	base, env, err := e.baseArgs(repo)
	if err != nil {
		if kopiaBootstrapCommand(args) {
			return "", err
		}
		return "", kopiaPreparationFailure(err)
	}
	if !kopiaBootstrapCommand(args) {
		if output, readyErr := e.ensureKopiaRepository(ctx, repo, base, env, false); readyErr != nil {
			return output, kopiaPreparationFailure(readyErr)
		}
	}
	var output string
	var runErr error
	if len(args) >= 2 && args[0] == "snapshot" && args[1] == "delete" {
		if admissionErr := admitNativeDeletion(ctx); admissionErr != nil {
			return "", kopiaPreparationFailure(admissionErr)
		}
	}
	commandContext := ctx
	processStarted := func() bool { return false }
	if !kopiaBootstrapCommand(args) {
		commandContext, processStarted = command.ContextWithProcessStartTracking(ctx)
		if eligibleKopiaLiveCommand(args) {
			commandContext = command.ContextWithLiveOutputEnabled(commandContext)
		}
	}
	var capture *command.CapturedOutput
	if eligibleKopiaLiveCommand(args) {
		commandContext = command.ContextWithCapturedOutputKind(commandContext, kopiaOutputKind(args))
		capture, output, runErr = e.runCaptured(commandContext, env, kopiaCommandArgs(base, args), timeout)
		if capture != nil {
			defer capture.Close()
		}
	} else {
		output, runErr = e.run(commandContext, env, kopiaCommandArgs(base, args), timeout)
	}
	if kopiaBootstrapCommand(args) {
		return output, runErr
	}
	started := processStarted() || runErr == nil
	return output, requestedOperationCommandFailure(KopiaID, runErr, nil, started)
}

func (e *kopiaEngine) ensureKopiaRepository(ctx context.Context, repo models.Repository, base, env []string, probeMissing bool) (string, error) {
	release, err := acquireKopiaInitialization(ctx, repo.ID)
	if err != nil {
		return "", err
	}
	defer release()

	config, _, err := e.config(repo)
	if err != nil {
		return "", err
	}
	_, statErr := os.Stat(config)
	if statErr != nil && !os.IsNotExist(statErr) {
		return "", statErr
	}
	markerExists := true
	if repo.Connector == "fs" {
		// This runs under the Kopia initialization lock, so the marker stat on
		// the vault folder is bounded by ctx; a hung share returns ctx's error
		// and releases the lock instead of holding it until the OS call returns.
		markerExists, err = ReadWithin(ctx, func() (bool, error) { return kopiaMarkerExists(repo.Location), nil })
		if err != nil {
			return "", err
		}
	}
	output := ""
	if os.IsNotExist(statErr) && markerExists {
		output, err = e.connect(ctx, repo)
		if err != nil {
			return output, err
		}
		statErr = nil
	}
	if statErr != nil && !probeMissing {
		return output, nil
	}
	status, err := e.run(ctx, env, append(base, "repository", "status", "--json"), command.NoTotalDeadline)
	if err != nil {
		return output + status, err
	}
	if err := validateKopiaBinding(repo, status); err != nil {
		return output + status, err
	}
	if output != "" {
		output += "\n"
	}
	return output + status, nil
}

func kopiaBootstrapCommand(args []string) bool {
	if len(args) < 2 || args[0] != "repository" {
		return false
	}
	switch args[1] {
	case "create", "connect", "status":
		return true
	default:
		return false
	}
}

func validateKopiaBinding(repo models.Repository, output string) error {
	repo = normalizedStorageRepository(repo, KopiaID)
	value, err := decodeUniqueJSON([]byte(output))
	if err != nil {
		return fmt.Errorf("kopia repository status is malformed")
	}
	document, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("kopia repository status has an invalid root")
	}
	storage, ok := document["storage"].(map[string]any)
	if !ok {
		return fmt.Errorf("kopia repository status has no storage configuration")
	}
	config, ok := storage["config"].(map[string]any)
	if !ok {
		return fmt.Errorf("kopia repository status has no storage configuration")
	}
	expected, err := vaultidentity.ResolveEffectiveAddress(repo.Connector, repo.Location, repo.ConnectorOptions)
	if err != nil {
		return err
	}
	// Kopia object backends concatenate prefix + blob ID literally. Match the
	// exact CLI value produced by kopiaStorageArgs: a nonempty root ends in one
	// slash, while an empty root stays empty. Trimming native readback would
	// incorrectly admit both vault/blob and vaultblob (or /blob and blob).
	switch expected.Connector {
	case "s3", "azblob", "gcs":
		if expected.Prefix != "" {
			expected.Prefix += "/"
		}
	}
	actual, err := kopiaStatusAddress(storage, config)
	if err != nil {
		return err
	}
	// Filesystem paths are compared lexically. Both sides have already been
	// through storageidentity.NormalizeConfiguredPath in ResolveEffectiveAddress,
	// and kopiaStorageArgs passes the saved (already normalized) location as
	// --path, which Kopia records as given, so a matching config reports the
	// identical string.
	//
	// This deliberately does not use vaultidentity.CanonicalLocation, which
	// resolves links (and on macOS reads parent directories) on the vault
	// share. The check runs in-process with no deadline on every
	// ensureKopiaRepository, Info, and reconnect status readback, so a hung NFS
	// or SMB mount would park it in the kernel indefinitely (inside
	// ensureKopiaRepository that also means holding the vault's Kopia
	// initialization lock). Whether the vault folder is reachable is decided
	// before this by the out-of-process storage helper, where a hang can be
	// timed out and killed. If Kopia reports the vault under a different
	// spelling, such as a link alias, this check fails with "bound to a different
	// repository". That is intended.
	if actual != expected {
		return fmt.Errorf("kopia configuration is bound to a different repository")
	}
	return nil
}

func kopiaStatusAddress(storage, config map[string]any) (vaultidentity.EffectiveAddress, error) {
	stringValue := func(key string) string {
		value, _ := config[key].(string)
		return value
	}
	// These status fields occupy an authority or a single bucket component in
	// the temporary location below. Reject syntax injection before resolving
	// them; the independent literal prefix must never hide an injected path.
	for _, key := range []string{"host", "endpoint", "bucket", "container"} {
		if strings.ContainsAny(stringValue(key), "/\\?#@%") {
			return vaultidentity.EffectiveAddress{}, fmt.Errorf("kopia repository status has an invalid storage address")
		}
	}
	storageType, _ := storage["type"].(string)
	// Status paths/prefixes are native literal strings, not public location URLs.
	// Resolve independent authority facts with a fixed path, then compare the
	// actual literal path separately. Escaping status into a URL and sending it
	// through input validation either rejects valid native roots or aliases a%2Fb
	// with a/b. No expected configuration may supply missing readback facts.
	actual := models.Repository{Engine: KopiaID, ConnectorOptions: map[string]string{}}
	var literalPrefix string
	switch storageType {
	case "", "filesystem":
		path := stringValue("path")
		if path == "" {
			return vaultidentity.EffectiveAddress{}, fmt.Errorf("kopia repository status did not report a storage path")
		}
		actual.Connector, actual.Location = "fs", path
	case "sftp":
		actual.Connector = "sftp"
		storagePath := stringValue("path")
		host := strings.Trim(stringValue("host"), "[]")
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		actual.Location = "sftp://" + host + "/status-path"
		literalPrefix = storagePath
		actual.ConnectorOptions["username"] = stringValue("username")
		actual.ConnectorOptions["port"] = fmt.Sprint(config["port"])
		if strings.HasPrefix(storagePath, "/") {
			actual.ConnectorOptions["path_mode"] = "absolute"
		} else {
			actual.ConnectorOptions["path_mode"] = "home"
		}
	case "s3":
		literalPrefix = stringValue("prefix")
		actual.Connector = "s3"
		actual.Location = "s3://" + stringValue("endpoint") + "/" + stringValue("bucket") + "/status-path"
		actual.ConnectorOptions["endpoint"] = schemeForKopiaS3(config) + "://" + stringValue("endpoint")
		actual.ConnectorOptions["use_tls"] = fmt.Sprint(!boolValue(config["doNotUseTLS"]))
	case "azureBlob":
		literalPrefix = stringValue("prefix")
		actual.Connector = "azblob"
		actual.Location = "azblob://" + stringValue("container") + "/status-path"
		actual.ConnectorOptions["account_name"] = stringValue("storageAccount")
		if domain := stringValue("storageDomain"); domain != "" {
			actual.ConnectorOptions["endpoint"] = "https://" + stringValue("storageAccount") + "." + domain
		}
	case "gcs":
		literalPrefix = stringValue("prefix")
		actual.Connector = "gcs"
		actual.Location = "gs://" + stringValue("bucket") + "/status-path"
	case "webdav":
		// Kopia reports the --url value exactly as kopiaStorageArgs passed it
		// (vaultidentity.WebDAVURL). Only the scheme, host, and port are resolved;
		// the path after the authority is compared literally, like the other
		// connectors' prefixes, and never goes back through the input parser.
		scheme, rest, found := strings.Cut(stringValue("url"), "://")
		authority, storagePath := rest, ""
		if index := strings.IndexByte(rest, '/'); index >= 0 {
			authority, storagePath = rest[:index], rest[index:]
		}
		if !found || storagePath == "" || strings.ContainsAny(authority, "/\\?#@%") {
			return vaultidentity.EffectiveAddress{}, fmt.Errorf("kopia repository status has an invalid storage address")
		}
		host, port := authority, ""
		if splitHost, splitPort, splitErr := net.SplitHostPort(authority); splitErr == nil {
			host, port = splitHost, splitPort
		}
		host = strings.Trim(host, "[]")
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		actual.Connector = "webdav"
		actual.Location = scheme + "://" + host + "/status-path"
		actual.ConnectorOptions["port"] = port
		literalPrefix = storagePath
	default:
		return vaultidentity.EffectiveAddress{}, fmt.Errorf("kopia repository status reported unsupported storage type %q", storageType)
	}
	address, err := vaultidentity.ResolveEffectiveAddress(actual.Connector, actual.Location, actual.ConnectorOptions)
	if err != nil {
		return vaultidentity.EffectiveAddress{}, err
	}
	if actual.Connector != "fs" {
		address.Prefix = literalPrefix
	}
	return address, nil
}

func boolValue(value any) bool {
	result, _ := value.(bool)
	return result
}

func schemeForKopiaS3(config map[string]any) string {
	if boolValue(config["doNotUseTLS"]) {
		return "http"
	}
	return "https"
}

func (e *kopiaEngine) connect(ctx context.Context, repo models.Repository) (string, error) {
	args, err := kopiaStorageArgs(repo, "connect")
	if err != nil {
		return "", err
	}
	return e.repoRun(ctx, repo, args, command.NoTotalDeadline)
}

func kopiaStorageArgs(repo models.Repository, operation string) ([]string, error) {
	repo = normalizedStorageRepository(repo, KopiaID)
	address, err := effectiveAddress(repo)
	if err != nil {
		return nil, err
	}
	common := []string{"--no-check-for-updates", "--no-enable-actions"}
	speedArgs, err := kopiaSpeedArgs(repo)
	if err != nil {
		return nil, err
	}
	common = append(common, speedArgs...)
	if operation == "create" {
		common = append(common, "--encryption", "AES256-GCM-HMAC-SHA256")
		if repo.ObjectLock.Enrolled {
			if repo.ObjectLock.Paused {
				return nil, fmt.Errorf("object lock cannot start paused during vault creation")
			}
			period, err := repo.ObjectLock.NativeRetentionPeriod()
			if err != nil {
				return nil, err
			}
			common = append(common, "--retention-mode", strings.ToUpper(repo.ObjectLock.Mode),
				"--retention-period", period)
		}
		// --ecc-overhead-percent alone turns on Kopia's error correction with
		// its only algorithm, REED-SOLOMON-CRC32; --ecc alone would not turn it
		// on, so it is never passed. Off means no flag at all, leaving Kopia's
		// default of no error correction.
		if repo.ECCOverheadPercent != 0 {
			if err := models.ValidateRequestedECCOverheadPercent(repo.Engine, repo.ECCOverheadPercent); err != nil {
				return nil, err
			}
			common = append(common, "--ecc-overhead-percent="+strconv.Itoa(repo.ECCOverheadPercent))
		}
	}
	options := repo.ConnectorOptions
	args := []string{"repository", operation}
	switch address.Connector {
	case "fs":
		args = append(args, "filesystem", "--path", repo.Location, "--dir-mode=0700", "--file-mode=0600")
	case "sftp":
		if address.Username == "" {
			return nil, fmt.Errorf("SFTP username is required for Kopia")
		}
		// Kopia stores these ssh options in repository.config when it connects,
		// so a vault connected by an earlier version keeps its old options until
		// it is reconnected or its credentials are updated; both run
		// "repository connect" again. Replicaro doesn't reconnect a working vault
		// just to refresh them, because Kopia deletes the config and cache when
		// the check after a connect fails. Don't add an automatic refresh here
		// without a product decision.
		sshArgs := []string{"-p", address.Port, "-o", externalSSHBatchMode}
		identity := sftpIdentityFile(options)
		insecure := boolOption(options, "insecure_ignore_host_key")
		if identity != "" && !insecure {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("resolve SSH known_hosts: %w", err)
			}
			args = append(args, "sftp", "--host", address.Host, "--port", address.Port,
				"--username", address.Username, "--path", address.Prefix, "--keyfile", identity,
				"--known-hosts", filepath.Join(home, ".ssh", "known_hosts"))
			break
		}
		if identity != "" {
			if err := validateKopiaSFTPIdentityPath(identity); err != nil {
				return nil, err
			}
			sshArgs = append(sshArgs, "-i", identity)
		}
		if insecure {
			sshArgs = append(sshArgs, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile="+os.DevNull)
		}
		// Keep --host and --username as separate arguments here, unlike the
		// one-argument "--flag=value" form used elsewhere. In external mode
		// Kopia passes "user@host" to ssh, so "--username=-oFoo=bar" would
		// reach ssh as the option "-oFoo=bar@host". With separate arguments,
		// Kopia's own parser refuses a value that starts with "-" first.
		args = append(args, "sftp", "--host", address.Host, "--port", address.Port,
			"--username", address.Username, "--path", address.Prefix, "--external", "--ssh-args="+strings.Join(sshArgs, " "))
	case "s3":
		endpoint := endpointHost(address.Endpoint)
		if endpoint == "" {
			endpoint = "s3.amazonaws.com"
		}
		args = append(args, "s3", "--bucket", address.Bucket, "--endpoint", endpoint)
		if region := strings.TrimSpace(options["region"]); region != "" {
			args = append(args, "--region", region)
		}
		if prefix := remotePath(address.Prefix); prefix != "" {
			args = append(args, "--prefix", prefix+"/")
		}
		if address.UseTLS == "false" {
			args = append(args, "--disable-tls")
		}
		if boolOption(options, "tls_insecure_no_verify") {
			args = append(args, "--disable-tls-verification")
		}
	case "azblob":
		account, _ := azureCredentials(options)
		if account == "" {
			return nil, fmt.Errorf("Azure account name is required for Kopia")
		}
		args = append(args, "azure", "--container", address.Bucket, "--storage-account", account)
		if prefix := remotePath(address.Prefix); prefix != "" {
			args = append(args, "--prefix", prefix+"/")
		}
		if domain := azureStorageDomain(address.Endpoint, account); domain != "" {
			args = append(args, "--storage-domain", domain)
		}
	case "webdav":
		// The WebDAV credentials come from KOPIA_WEBDAV_* in baseArgs, never argv.
		// Kopia's defaults are kept on purpose. Without --flat, blobs are sharded
		// into nested folders, so no single server folder grows huge and slow to
		// list. Without --atomic-writes, each blob is uploaded under a temporary
		// name and then MOVEd into place, so a half-uploaded blob never appears
		// under its real name on servers that don't guarantee atomic PUTs.
		vaultURL, err := vaultidentity.WebDAVURL(address)
		if err != nil {
			return nil, err
		}
		args = append(args, "webdav", "--url", vaultURL)
	case "gcs":
		if address.Endpoint != "" {
			return nil, fmt.Errorf("Kopia GCS does not support custom endpoints")
		}
		args = append(args, "gcs", "--bucket", address.Bucket)
		if prefix := remotePath(address.Prefix); prefix != "" {
			args = append(args, "--prefix", prefix+"/")
		}
		credentials, err := materializeGCSCredentials(repo)
		if err != nil {
			return nil, err
		}
		if credentials != "" {
			args = append(args, "--credentials-file", credentials)
		}
	default:
		return nil, fmt.Errorf("unsupported Kopia storage connector %q", address.Connector)
	}
	return append(args, common...), nil
}
func (e *kopiaEngine) run(ctx context.Context, env, args []string, timeout time.Duration) (string, error) {
	if e.path == "" {
		return "", fmt.Errorf("bundled kopia engine is unavailable")
	}
	return commandRunner(ctx, e.path, args, env, timeout, KopiaID)
}

func (e *kopiaEngine) runCaptured(ctx context.Context, env, args []string, timeout time.Duration) (*command.CapturedOutput, string, error) {
	if e.path == "" {
		return nil, "", fmt.Errorf("bundled kopia engine is unavailable")
	}
	return capturedCommandRunner(ctx, e.path, args, env, timeout, KopiaID)
}

func parseKopiaSnapshot(output string) (models.Snapshot, error) {
	return parseKopiaSnapshotReader(strings.NewReader(output))
}

func parseKopiaSnapshotReader(output io.Reader) (models.Snapshot, error) {
	var found models.Snapshot
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		value, ambiguousSize, err := decodeUniqueJSONAllowDuplicatePath(
			[]byte(line), []string{"rootEntry", "summ", "size"})
		if err != nil {
			return models.Snapshot{}, fmt.Errorf("kopia snapshot output is malformed")
		}
		data, err := json.Marshal(value)
		if err != nil {
			return models.Snapshot{}, fmt.Errorf("kopia snapshot output is malformed")
		}
		var row struct {
			ID        string `json:"id"`
			StartTime string `json:"startTime"`
			Source    struct {
				Path     string `json:"path"`
				Host     string `json:"host"`
				UserName string `json:"userName"`
			} `json:"source"`
			Tags      map[string]string `json:"tags"`
			RootEntry struct {
				Type    string `json:"type"`
				Summary struct {
					TotalFileSize json.RawMessage `json:"size"`
				} `json:"summ"`
			} `json:"rootEntry"`
		}
		if err := json.Unmarshal(data, &row); err != nil || row.ID == "" || row.StartTime == "" ||
			row.Source.Path == "" {
			return models.Snapshot{}, fmt.Errorf("kopia snapshot output is missing required fields")
		}
		current := models.SnapshotWithTags(models.Snapshot{NativeRootType: row.RootEntry.Type, ID: row.ID, Timestamp: row.StartTime,
			Source: row.Source.Path, NativeSourceUser: row.Source.UserName,
			NativeSourceHost: row.Source.Host}, kopiaSnapshotTags(row.Tags))
		if value, valid := exactNonnegativeJSONInteger(row.RootEntry.Summary.TotalFileSize); !ambiguousSize && valid {
			current.Size = formatBytes(value)
			current.LogicalSizeBytes = &value
		}
		if found.ID != "" && (found.ID != current.ID || found.Timestamp != current.Timestamp ||
			found.Source != current.Source || found.NativeSourceUser != current.NativeSourceUser ||
			found.NativeSourceHost != current.NativeSourceHost || !slices.Equal(found.Tags, current.Tags)) {
			return models.Snapshot{}, fmt.Errorf("kopia snapshot output contains conflicting records")
		}
		if found.ID != "" {
			current.LogicalSizeBytes = nil
		}
		found = current
	}
	if err := scanner.Err(); err != nil {
		return models.Snapshot{}, fmt.Errorf("kopia snapshot output is malformed")
	}
	if found.ID == "" {
		return models.Snapshot{}, fmt.Errorf("kopia snapshot output did not contain a snapshot ID")
	}
	return found, nil
}

// kopiaRepositoryExists stats the marker files directly on the vault path,
// in-process, and cannot be interrupted. Its callers (ensureKopiaRepository's
// marker check and, through RepositoryMissingContext, the missing-repository
// check) run it through ReadWithin so a hung share cannot hold their lock.
func kopiaRepositoryExists(location string) bool {
	for _, name := range []string{"kopia.repository.f", "kopia.blobcfg.f", "kopia.maintenance.f"} {
		if _, err := os.Stat(filepath.Join(location, name)); err == nil {
			return true
		}
	}
	return false
}

func KopiaRepositoryExists(location string) bool { return kopiaRepositoryExists(location) }

// kopiaMarkerExists is the marker check ensureKopiaRepository runs; tests
// replace it to simulate a read that never returns.
var kopiaMarkerExists = kopiaRepositoryExists

func decodeUniqueJSON(data []byte) (any, error) {
	value, _, err := decodeUniqueJSONAllowDuplicatePath(data, nil)
	return value, err
}

func decodeUniqueJSONAllowDuplicatePath(data []byte, optionalPath []string) (any, bool, error) {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	value, ambiguousOptional, err := readUniqueJSONValueAtPath(decoder, nil, optionalPath)
	if err != nil {
		return nil, false, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, false, fmt.Errorf("trailing JSON")
	}
	return value, ambiguousOptional, nil
}

func exactNonnegativeJSONInteger(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return value, err == nil && value >= 0
}

func readUniqueJSONValueAtPath(decoder *json.Decoder, path, optionalPath []string) (any, bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false, err
	}
	switch value := token.(type) {
	case json.Delim:
		switch value {
		case '{':
			result := map[string]any{}
			ambiguousOptional := false
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, false, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, false, fmt.Errorf("object key is not a string")
				}
				childPath := append(append([]string(nil), path...), key)
				child, childAmbiguous, err := readUniqueJSONValueAtPath(decoder, childPath, optionalPath)
				if err != nil {
					return nil, false, err
				}
				ambiguousOptional = ambiguousOptional || childAmbiguous
				if _, exists := result[key]; exists {
					if !slices.Equal(childPath, optionalPath) {
						return nil, false, fmt.Errorf("duplicate JSON field %q", key)
					}
					ambiguousOptional = true
					continue
				}
				result[key] = child
			}
			_, err = decoder.Token()
			return result, ambiguousOptional, err
		case '[':
			result := []any{}
			ambiguousOptional := false
			for decoder.More() {
				child, childAmbiguous, err := readUniqueJSONValueAtPath(decoder, path, optionalPath)
				if err != nil {
					return nil, false, err
				}
				result = append(result, child)
				ambiguousOptional = ambiguousOptional || childAmbiguous
			}
			_, err = decoder.Token()
			return result, ambiguousOptional, err
		}
	}
	return token, false, nil
}

// This is a recursive directory total. Kopia upload stats.fileCount omits cached
// files, so it cannot describe the amount of metadata a snapshot contains.
func kopiaNativeFileCount(summary json.RawMessage) *int64 {
	var row struct {
		Files json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(summary, &row); err != nil {
		return nil
	}
	return optionalNativeFileCount(row.Files)
}

func optionalNativeFileCount(raw json.RawMessage) *int64 {
	value, valid := exactNonnegativeJSONInteger(raw)
	if !valid {
		return nil
	}
	return &value
}
