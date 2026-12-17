package engines

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/local/replicaro/command"
	"github.com/local/replicaro/models"
)

// SnapshotChangeKind is what the engine's own diff said about one path.
type SnapshotChangeKind string

const (
	SnapshotChangeAdded   SnapshotChangeKind = "added"
	SnapshotChangeRemoved SnapshotChangeKind = "removed"
	SnapshotChangeChanged SnapshotChangeKind = "changed"
	// SnapshotChangeMetadata means the contents are the same (or it is a
	// folder) and something else differs. Neither engine says what in a usable
	// form, and it can be something Replicaro doesn't show, such as the owner.
	// For Restic it can also be a symlink with another target.
	SnapshotChangeMetadata SnapshotChangeKind = "metadata"
	// SnapshotChangeDiffers is Kopia's answer for a path it calls different
	// without saying more: a folder, usually because of what is in it, or an
	// item that is not a regular file on both sides, such as a symlink with
	// another target. Only the indexed listing tells the two apart: for a
	// folder it means no more than SnapshotChangeMetadata, for anything else it
	// is a change.
	SnapshotChangeDiffers SnapshotChangeKind = "differs"
)

// SnapshotChange is one path the engine reported. Path is relative to the
// backed-up source, the way Restore's browse shows it; it is empty for the
// source itself.
type SnapshotChange struct {
	Path string
	Kind SnapshotChangeKind
}

// CompareSnapshots runs the engine's own comparison of two backups and
// returns what it reported, in the engine's order: `restic diff --json
// --metadata`, or `kopia diff` with its debug log. Replicaro compares nothing
// itself. The result is always complete: a line that can't be understood, or
// output that doesn't add up, fails the whole comparison, because a missing
// line would look like an unchanged file.
//
// Errors can carry the engine's raw output (Restic) and must not be shown or
// logged as they are.
func CompareSnapshots(ctx context.Context, engine Engine, repo models.Repository, older, newer models.Snapshot) ([]SnapshotChange, error) {
	if public, ok := engine.(*publicEngine); ok {
		engine = public.Engine
	}
	switch native := engine.(type) {
	case *resticEngine:
		if repo.Engine == ResticID {
			return native.compareSnapshots(ctx, repo, older, newer)
		}
	case *kopiaEngine:
		if repo.Engine == KopiaID {
			return native.compareSnapshots(ctx, repo, older.ID, newer.ID)
		}
	}
	return nil, requestedOperationPreparationFailure(repo.Engine,
		fmt.Errorf("%w: comparing backups needs a Restic or Kopia vault", ErrUnsupported))
}

// compareSnapshots maps what resticSnapshotDiff returned below the one source
// root both backups share. "T" (another type) and "?" (the same file reads
// differently) count as changed, like "M". Restic also reports the folders
// above the source, which are not part of it.
func (e *resticEngine) compareSnapshots(ctx context.Context, repo models.Repository, older, newer models.Snapshot) ([]SnapshotChange, error) {
	if len(newer.SourceRoots) != 1 || newer.SourceRoots[0].Path == "" {
		return nil, resticPreparationFailure(fmt.Errorf("restic comparison requires one exact native source root"))
	}
	root := newer.SourceRoots[0].Path
	reported, _, err := resticSnapshotDiff(ctx, e, repo, older.ID, newer.ID, true)
	if err != nil {
		return nil, err
	}
	changes := make([]SnapshotChange, 0, len(reported))
	for _, change := range reported {
		path, ok := ResticRelativePath(root, change.Path)
		if !ok {
			continue
		}
		// The source folder itself is never listed. A backup made without
		// Replicaro is indexed from the archive root, so there the folders above
		// its sources map to paths too.
		if change.Modifier == "U" && change.IsDir && resticAboveOrAtAnySource(change.Path, newer.NativeSourcePaths) {
			continue
		}
		kind := SnapshotChangeMetadata
		switch {
		case change.Removed():
			kind = SnapshotChangeRemoved
		case strings.Contains(change.Modifier, "+"):
			kind = SnapshotChangeAdded
		case strings.ContainsAny(change.Modifier, "MT?"):
			kind = SnapshotChangeChanged
		}
		changes = append(changes, SnapshotChange{Path: path, Kind: kind})
	}
	return changes, nil
}

func resticAboveOrAtAnySource(path string, sources []string) bool {
	for _, source := range sources {
		if resticPathIsAncestor(path, source) {
			return true
		}
	}
	return false
}

// compareSnapshots runs `kopia diff <older root object> <newer root object>`.
//
// The debug log is needed: for a file whose contents stayed the same but whose
// date or permissions changed, Kopia writes nothing to standard output, only
// the debug line "content unchanged but metadata has been modified: <path>",
// and counts it in the statistics. The log is asked for as JSON
// (--json-log-console), so each message comes with the part of Kopia it is
// from and a path can't be mixed up with another message.
//
// When Kopia is upgraded, check that line and the standard output lines in
// kopiaDiffOutput again (internal/diff/diff.go in Kopia's source, and
// TestRealCompareSnapshots). A change there makes every comparison fail rather
// than lose rows, because the counts below no longer match. Kopia's master
// branch already words both debug messages read here differently, so the next
// upgrade from 0.23.1 needs a change in kopiaDiffDebugLog.
//
// The debug log can also hold repository and connection details, so it is
// read line by line and never kept, stored, logged or shown.
func (e *kopiaEngine) compareSnapshots(ctx context.Context, repo models.Repository, olderID, newerID string) ([]SnapshotChange, error) {
	if e.path == "" {
		return nil, kopiaPreparationFailure(fmt.Errorf("bundled kopia engine is unavailable"))
	}
	// The listing and the comparison share one repository session, so the
	// binding check runs once.
	ctx = WithOperationSessionScope(ctx)
	rows, _, err := e.snapshotRows(ctx, repo)
	if err != nil {
		return nil, kopiaPreparationFailure(err)
	}
	objects := map[string]string{}
	for _, row := range rows {
		if row.ID != olderID && row.ID != newerID {
			continue
		}
		// Kopia's diff only takes folders: for two files it answers "comparing
		// files not implemented yet".
		if row.RootEntry.Type != "d" {
			return nil, kopiaPreparationFailure(fmt.Errorf("%w: Kopia can't compare backups of a single file", ErrUnsupported))
		}
		if row.RootEntry.Obj == "" || strings.HasPrefix(row.RootEntry.Obj, "-") || strings.ContainsAny(row.RootEntry.Obj, "/\x00") {
			return nil, kopiaPreparationFailure(fmt.Errorf("Kopia snapshot root object is invalid"))
		}
		objects[row.ID] = row.RootEntry.Obj
	}
	if objects[olderID] == "" || objects[newerID] == "" {
		return nil, kopiaPreparationFailure(fmt.Errorf("kopia snapshot was not found"))
	}
	session, _, err := e.openRepositorySession(ctx, repo, false)
	if err != nil {
		return nil, kopiaPreparationFailure(err)
	}
	args := []string{"diff", objects[olderID], objects[newerID], "--log-level=debug", "--json-log-console"}
	output, debug := newKopiaDiffOutput(), &kopiaDiffDebugLog{}
	stdout, stderr := &outputLines{line: output.read}, &outputLines{line: debug.read}
	commandContext, processStarted := command.ContextWithProcessStartTracking(ctx)
	runErr := command.RunPrivateStreams(commandContext, e.path, kopiaCommandArgs(session.base, args), session.env, command.NoTotalDeadline, KopiaID, stdout, stderr)
	if runErr != nil {
		return nil, requestedOperationCommandFailure(KopiaID, runErr, nil, processStarted())
	}
	if err := errors.Join(stdout.finish(), stderr.finish()); err != nil {
		return nil, kopiaOutputProcessingFailure(err)
	}
	changes, err := kopiaDiffChanges(output, debug.unchangedContent)
	return changes, kopiaOutputProcessingFailure(err)
}

// maxOutputLineBytes is far above any line either engine writes about a path;
// it only bounds memory when the output isn't what is expected.
const maxOutputLineBytes = 1 << 20

// outputLines hands complete lines to line, without the line feed. Only "\n"
// ends a line: a carriage return before it belongs to the name (macOS has
// files called "Icon\r"), so bufio.ScanLines, which drops it, can't be used.
type outputLines struct {
	line    func([]byte) error
	pending []byte
}

func (lines *outputLines) Write(value []byte) (int, error) {
	written := len(value)
	for {
		end := bytes.IndexByte(value, '\n')
		if end < 0 {
			break
		}
		current := value[:end]
		if len(lines.pending) != 0 {
			current = append(lines.pending, current...)
			lines.pending = lines.pending[:0]
		}
		if err := lines.line(current); err != nil {
			return 0, err
		}
		value = value[end+1:]
	}
	if len(lines.pending)+len(value) > maxOutputLineBytes {
		return 0, fmt.Errorf("engine output line is too long")
	}
	lines.pending = append(lines.pending, value...)
	return written, nil
}

// finish hands over a last line that had no line feed.
func (lines *outputLines) finish() error {
	if len(lines.pending) == 0 {
		return nil
	}
	return lines.line(lines.pending)
}

// The lines Kopia's diff writes to standard output. Every pattern is tied to
// both ends of the line and the values behind the path have a fixed form, so a
// path that itself contains such words is still read right. Nothing here keeps
// the values: sizes, dates and permissions come from the indexed listing.
var (
	kopiaDiffFolderLine = regexp.MustCompile(`(?s)^(added|removed) directory \./(.+)$`)
	kopiaDiffFileLine   = regexp.MustCompile(`(?s)^(added|removed) file \./(.+) \(-?\d+ bytes\)$`)
	// The date is Go's time text with a zone name, such as
	// "2026-01-02 03:04:05.5 +0100 CET".
	kopiaDiffContentLine = regexp.MustCompile(`(?s)^changed \./(.+) at \d+-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)? [+-]\d{4} \S+ \(size -?\d+ -> -?\d+\)$`)
	kopiaDiffTypeLine    = regexp.MustCompile(`(?s)^changed \./(.+) from (?:directory to non-directory|non-directory to a directory)$`)
	kopiaDiffDetailLine  = regexp.MustCompile(`(?s)^\.(?:/(.+))? (?:` +
		`modes differ: [-a-zA-Z?]+ [-a-zA-Z?]+|` +
		`sizes differ: -?\d+ -?\d+|` +
		`modification times differ: \d+-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)? [+-]\d{4} \S+ \d+-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)? [+-]\d{4} \S+|` +
		`owner (?:users|groups) differ: \d+ \d+)$`)
)

// kopiaDiffCounts are the statistics Kopia writes at the end. They are what
// shows that no line was lost. A missing number stays nil and fails the
// comparison.
type kopiaDiffCounts struct {
	Added            *int `json:"added"`
	Removed          *int `json:"removed"`
	Modified         *int `json:"modified"`
	UnchangedContent *int `json:"sameContentButDifferentMetadata"`
}

func (counts kopiaDiffCounts) complete() bool {
	return counts.Added != nil && counts.Removed != nil && counts.Modified != nil && counts.UnchangedContent != nil
}

type kopiaDiffOutput struct {
	added, removed map[string]bool
	addedFolders   int
	removedFolders int
	// content holds the files whose contents changed, types the paths that
	// went from folder to file or back, and details the paths with at least one
	// line about a size, date, mode or owner ("" is the source folder itself).
	content, types, details map[string]bool
	order                   []string
	files, folders          *kopiaDiffCounts
}

func newKopiaDiffOutput() *kopiaDiffOutput {
	return &kopiaDiffOutput{added: map[string]bool{}, removed: map[string]bool{}, content: map[string]bool{}, types: map[string]bool{}, details: map[string]bool{}}
}

// errKopiaDiffLine never includes the line: it holds names from the backup.
var errKopiaDiffLine = errors.New("parse kopia diff: output is not in the expected form")

func (output *kopiaDiffOutput) read(line []byte) error {
	if output.files != nil {
		return errKopiaDiffLine
	}
	if bytes.HasPrefix(line, []byte("{")) {
		var statistics struct {
			Files   *kopiaDiffCounts `json:"fileEntries"`
			Folders *kopiaDiffCounts `json:"directoryEntries"`
		}
		if json.Unmarshal(line, &statistics) != nil || statistics.Files == nil || statistics.Folders == nil ||
			!statistics.Files.complete() || !statistics.Folders.complete() {
			return errKopiaDiffLine
		}
		output.files, output.folders = statistics.Files, statistics.Folders
		return nil
	}
	text := string(line)
	// A path is listed once per map. Twice means two names that Kopia prints
	// the same way, which can't be told apart.
	note := func(paths map[string]bool, path string) error {
		if paths[path] {
			return errKopiaDiffLine
		}
		paths[path] = true
		output.order = append(output.order, path)
		return nil
	}
	if match := kopiaDiffFolderLine.FindStringSubmatch(text); match != nil {
		if match[1] == "added" {
			output.addedFolders++
			return note(output.added, match[2])
		}
		output.removedFolders++
		return note(output.removed, match[2])
	}
	if match := kopiaDiffFileLine.FindStringSubmatch(text); match != nil {
		if match[1] == "added" {
			return note(output.added, match[2])
		}
		return note(output.removed, match[2])
	}
	if match := kopiaDiffContentLine.FindStringSubmatch(text); match != nil {
		return note(output.content, match[1])
	}
	if match := kopiaDiffTypeLine.FindStringSubmatch(text); match != nil {
		return note(output.types, match[1])
	}
	if match := kopiaDiffDetailLine.FindStringSubmatch(text); match != nil {
		// Several lines about one path are normal here.
		if !output.details[match[1]] {
			return note(output.details, match[1])
		}
		return nil
	}
	return errKopiaDiffLine
}

// kopiaDiffDebugLog picks the paths with unchanged contents out of Kopia's
// JSON debug log and drops everything else unread.
type kopiaDiffDebugLog struct {
	unchangedContent []string
}

func (debug *kopiaDiffDebugLog) read(line []byte) error {
	var record struct {
		Module  string `json:"n"`
		Message string `json:"m"`
	}
	// Other text on standard error, such as a notice, is not from the diff. A
	// diff line that got damaged shows in the counts.
	if json.Unmarshal(line, &record) != nil || record.Module != "diff" {
		return nil
	}
	if path, ok := strings.CutPrefix(record.Message, "content unchanged but metadata has been modified: "); ok {
		if path == "." {
			debug.unchangedContent = append(debug.unchangedContent, "")
			return nil
		}
		if path, ok = strings.CutPrefix(path, "./"); !ok || path == "" {
			return errKopiaDiffLine
		}
		debug.unchangedContent = append(debug.unchangedContent, path)
		return nil
	}
	if !strings.HasPrefix(record.Message, "comparing directories ") {
		return errKopiaDiffLine
	}
	return nil
}

// kopiaDiffChanges checks the lines against Kopia's own statistics and turns
// them into changes. "Modified" counts a path once for its detail lines and a
// file once more for its content line; folders and files are added up, because
// a path's lines don't say which of the two it is.
func kopiaDiffChanges(output *kopiaDiffOutput, unchangedContent []string) ([]SnapshotChange, error) {
	files, folders := output.files, output.folders
	if files == nil {
		return nil, errors.New("parse kopia diff: the statistics are missing")
	}
	if *folders.Added != output.addedFolders || *folders.Removed != output.removedFolders ||
		*files.Added != len(output.added)-output.addedFolders || *files.Removed != len(output.removed)-output.removedFolders ||
		*files.Modified+*folders.Modified != len(output.content)+len(output.details) ||
		*files.UnchangedContent+*folders.UnchangedContent != len(unchangedContent) {
		return nil, errors.New("parse kopia diff: the output does not match Kopia's own statistics")
	}
	changes := make([]SnapshotChange, 0, len(output.order)+len(unchangedContent))
	seen := make(map[string]bool, len(output.order))
	for _, path := range output.order {
		if seen[path] {
			continue
		}
		seen[path] = true
		kind := SnapshotChangeDiffers
		switch {
		case output.added[path] && output.removed[path]:
			return nil, errKopiaDiffLine
		case output.added[path]:
			kind = SnapshotChangeAdded
		case output.removed[path]:
			kind = SnapshotChangeRemoved
		case output.content[path] || output.types[path]:
			kind = SnapshotChangeChanged
		}
		changes = append(changes, SnapshotChange{Path: path, Kind: kind})
	}
	for _, path := range unchangedContent {
		if seen[path] {
			return nil, errKopiaDiffLine
		}
		seen[path] = true
		changes = append(changes, SnapshotChange{Path: path, Kind: SnapshotChangeMetadata})
	}
	return changes, nil
}
