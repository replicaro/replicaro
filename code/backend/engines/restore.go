package engines

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/local/replicaro/models"
)

// ErrRestoreDestinationNotAbsolute refuses a destination that is not an
// absolute path for this computer. A relative destination would resolve
// against the process working directory, which is not something the user
// chose (in the Docker image it is the container's unmounted "/"), and Kopia
// would read a destination such as "--shallow=1" as a flag and "~/x" as a
// literal "~" folder.
var ErrRestoreDestinationNotAbsolute = errors.New("The restore destination must be a full path, not a relative one.")

// ErrRestoreSelectionNameInvalid refuses a selected item whose listed path
// cannot be handed back to the engine as the name it archived.
var ErrRestoreSelectionNameInvalid = errors.New("Replicaro cannot restore just this one file because the file name contains invalid characters. To restore this file, select to restore the folder that contains the file.")

// ValidateRestoreRequest runs every check that can refuse a restore before
// any work is queued: the engine's declared restore capability, the
// destination and selection grammar the engine adapters enforce again, and
// the selected-name check below.
func ValidateRestoreRequest(descriptor Descriptor, options RestoreOptions) error {
	if err := ValidateRestoreCapability(descriptor, options); err != nil {
		return err
	}
	if _, err := validateRestoreOptions(options); err != nil {
		return err
	}
	return validateRestoreSelectionName(descriptor.ID, options.Selection, runtime.GOOS)
}

// Engine listings come back as JSON, and Go's JSON encoder replaces bytes
// that are not valid UTF-8 with U+FFFD, so a name that is not valid text on
// the source file system is listed with U+FFFD in place of its real bytes.
// Restic archives the real bytes, so an include pattern built from the listed
// name matches nothing and restic still exits 0 having restored nothing.
// Restoring the containing folder restores the file with its original bytes.
// Such names are refused rather than renamed or guessed at: there is no
// spelling Replicaro could pass that names the archived file.
//
// Kopia is the exception. Pinned Kopia stores U+FFFD in its own directory
// manifest at backup time, so the listed name is the archived name and a
// selected restore of it restores that entry; restoring the folder would give
// the same name. A future engine is refused until it is known to behave like
// Kopia. A name that genuinely contains U+FFFD is refused too, because it
// cannot be told apart from a replaced byte.
//
// On Windows a Restic selection containing a backslash is refused as well.
// Selections are slash-separated, so a backslash there is part of a name
// archived on Linux or macOS, and restic on Windows cannot select that name
// with an include pattern (see resticLiteralIncludePath). Without this check
// the restore would restore nothing, or a sibling such as "back/slash.txt".
// goos is a parameter so tests can cover the Windows rule on any OS.
func validateRestoreSelectionName(engineID, selection, goos string) error {
	if engineID == KopiaID {
		return nil
	}
	if strings.ContainsRune(selection, utf8.RuneError) ||
		engineID == ResticID && goos == "windows" && strings.Contains(selection, `\`) {
		return ErrRestoreSelectionNameInvalid
	}
	return nil
}

// ValidateFileRootVersionRestore checks, before any work is queued, that the
// engine can name the file a single-file root recorded. For Restic that is the
// last element of its archive tree path, with the same name rule as a selected
// item. Kopia can write any name, so it restores under the recorded one, made
// valid for this computer, which the request passes as DestinationName; what it
// checks when it restores is that its fresh root entry is a file.
func ValidateFileRootVersionRestore(engineID string, root models.SnapshotSourceRoot) error {
	switch engineID {
	case ResticID:
		_, _, err := resticFileRootParentAndName(root.Path)
		return err
	case KopiaID:
		return nil
	default:
		return fmt.Errorf("%w: restoring a single-file source version is unavailable", ErrUnsupported)
	}
}

func validateRestoreOptions(options RestoreOptions) (string, error) {
	if options.Destination == "" && !options.OriginalLocation {
		return "", fmt.Errorf("restore destination is required")
	}
	if strings.ContainsRune(options.Destination, '\x00') {
		return "", fmt.Errorf("restore destination contains an invalid character")
	}
	// Restore destinations may contain valid POSIX control characters. Reject
	// NUL at the process boundary and traversal before any local path cleanup.
	if !options.OriginalLocation {
		// filepath.IsAbs follows this computer's rules: on Windows it accepts
		// C:\... and \\server\share\... and refuses the drive-relative C:foo
		// and the current-drive \foo.
		if !filepath.IsAbs(options.Destination) {
			return "", ErrRestoreDestinationNotAbsolute
		}
		grammar := options.Destination
		if runtime.GOOS == "windows" {
			grammar = strings.ReplaceAll(grammar, `\`, "/")
		}
		for _, component := range strings.Split(grammar, "/") {
			if component == ".." {
				return "", fmt.Errorf("path cannot contain '..' components; enter the direct intended route")
			}
		}
	}

	return normalizeSnapshotRelativePath(options.Selection)
}

func isDriveAbsolutePath(value string) bool {
	return len(value) >= 3 && isASCIILetter(value[0]) && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
}

func isASCIILetter(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z')
}

// Archive descendants always use slash hierarchy. A Windows viewer must not
// reinterpret literal backslashes, drive-shaped names, or case from Unix data.
func normalizeSnapshotRelativePath(value string) (string, error) {
	if value == "" || value == "." {
		return "", nil
	}
	if strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("snapshot path contains an invalid character")
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("snapshot path must use exact relative native path components")
		}
	}
	return value, nil
}

// ErrRestoreDestinationNotCreated is the failure of a restore whose
// destination folder doesn't exist and can't be created, or exists as
// something other than a folder.
var ErrRestoreDestinationNotCreated = errors.New("Replicaro couldn't create the destination folder. Create the folder or choose an existing one, then try again.")

// CreateRestoreDestination creates a restore's destination folder, with its
// missing parents, right before the engine first writes there.
//
// Both engines create a missing folder in some restores and not in others:
// pinned Kopia creates it for a folder, but writes a selected file straight to
// <folder>/<name> and fails when <folder> is missing. Creating it here gives
// every restore the same behaviour and one understandable error. The mode is
// the one the engines use for folders they create. A subfolder for one item of
// several (see RestoreNames) is still left to the engine.
//
// A folder created for a restore that then fails stays where it is: something
// else may already be using it, and Replicaro never deletes in a destination.
func CreateRestoreDestination(folder string) error {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return fmt.Errorf("%w\n%v", ErrRestoreDestinationNotCreated, err)
	}
	return nil
}

// RestoreItem is what RestoreNames needs to know about one selected item.
type RestoreItem struct {
	// Path is the item's archived path below its source, or just the file's
	// name for a version of a single-file source. Only its last element counts.
	Path  string
	IsDir bool
	// Destination is the item's own destination folder. It is set on every
	// item of a request that has one destination per item, and on none when
	// all items go to the same one.
	Destination string
}

// RestoreNameConflict means two selected files would land on one path and the
// engine can't be told to use another name. First and Second are the files'
// positions in the request.
type RestoreNameConflict struct{ First, Second int }

func (e *RestoreNameConflict) Error() string {
	return "two selected files have the same name in the same destination"
}

// RestoreNames decides where each selected item lands below its destination:
// the name to use there, or "" for a folder whose contents go directly into
// the destination. It looks only at the request, never at what is already in
// the destination; what happens to existing files is the engine's overwrite
// mode, which is passed on unchanged.
//
// Both engines restore a selected folder as its contents, without the folder
// itself. With several items in one destination, two folders would then merge:
// a file that exists in both would be overwritten, or the second folder's copy
// skipped, and both items would still be reported as restored. So each folder
// gets its own subfolder there, and a folder whose name is already taken gets
// photos_1, photos_2, and so on. Don't restore several folders directly into
// one destination, not even when their names differ: their contents can still
// clash.
//
// Files keep their own name. Kopia is given the full path of the file to
// write, so a second notes.txt becomes notes_1.txt. Restic's --target is
// always a folder and the file inside it always has its archived name, so two
// files with the same name can't both be restored there, and the request is
// refused (RestoreNameConflict). Replicaro doesn't work around that by moving
// or renaming a restored file: the engine alone writes to the destination.
// Don't change that without a product decision.
//
// Files are named before folders, each in request order, so a folder that
// shares a file's name is the one that gets a number. A numbered name never
// uses the own name of another selected item.
//
// With one destination per item, every folder goes straight into the folder
// chosen for it, also when two folders were given the same one: that is what
// was asked for. Only files that share a destination are compared.
//
// The web UI shows these names before the restore and has its own copy of
// this rule. Both are tested with testdata/restore_names.json; change them
// together. goos is a parameter so every platform's rule can be tested.
func RestoreNames(engineID, goos string, items []RestoreItem) ([]string, error) {
	perItem := len(items) > 0 && items[0].Destination != ""
	own := make([]string, len(items))
	for index, item := range items {
		own[index] = path.Base(item.Path)
		// Restic spells a restored file's name itself.
		if item.IsDir || engineID != ResticID {
			own[index] = kopiaDestinationBasename(own[index], goos)
		}
	}
	names := make([]string, len(items))
	named := make([]bool, len(items))
	// together reports whether two items get a name in the same folder.
	together := func(left, right int) bool {
		return !perItem || !items[left].IsDir && !items[right].IsDir &&
			sameRestoreName(goos, filepath.Clean(items[left].Destination), filepath.Clean(items[right].Destination))
	}
	// takenBy returns the item that already has this name there, or -1.
	takenBy := func(index int, name string) int {
		for other := range items {
			if named[other] && together(index, other) && sameRestoreName(goos, names[other], name) {
				return other
			}
		}
		return -1
	}
	reserved := func(index int, name string) bool {
		for other := range items {
			if together(index, other) && sameRestoreName(goos, own[other], name) {
				return true
			}
		}
		return false
	}
	assign := func(index int, stem, extension string) {
		name := own[index]
		for suffix := 1; takenBy(index, name) >= 0; suffix++ {
			name = fmt.Sprintf("%s_%d%s", stem, suffix, extension)
			for reserved(index, name) {
				suffix++
				name = fmt.Sprintf("%s_%d%s", stem, suffix, extension)
			}
		}
		names[index], named[index] = name, true
	}
	for index, item := range items {
		if item.IsDir {
			continue
		}
		if engineID == ResticID {
			if first := takenBy(index, own[index]); first >= 0 {
				return nil, &RestoreNameConflict{First: first, Second: index}
			}
		}
		extension := path.Ext(own[index])
		assign(index, strings.TrimSuffix(own[index], extension), extension)
	}
	for index, item := range items {
		if item.IsDir && !perItem && len(items) > 1 {
			assign(index, own[index], "")
		}
	}
	return names, nil
}

// sameRestoreName reports whether two names could be the same file in a
// destination. It is local to RestoreNames and never used for source or cache
// identity. Darwin also compares canonical Unicode equivalents: ordinary APFS
// lookup aliases NFC/NFD names, so EqualFold alone could let one selected item
// overwrite another. Only the compared copies are normalized; a name keeps its
// spelling. This stays conservative on case-sensitive Windows/macOS volumes and
// does not model every volume's equivalence rules or Linux casefold mounts.
func sameRestoreName(goos, left, right string) bool {
	if goos == "darwin" {
		left, right = norm.NFC.String(left), norm.NFC.String(right)
	}
	return left == right || (goos == "windows" || goos == "darwin") && strings.EqualFold(left, right)
}

// reportChangedFolderName tells the caller when a selected folder's subfolder
// isn't called what the folder is called.
func reportChangedFolderName(options RestoreOptions, selection, destination string) {
	if options.DestinationName != path.Base(selection) && options.ReportDestination != nil {
		options.ReportDestination(options.DestinationName, fmt.Sprintf("Replicaro destination naming: selected folder %q will use %q. Native overwrite policy remains %q.", selection, destination, options.ConflictMode))
	}
}

// restoreDestinationChild joins a destination folder and the name an item gets
// there, and refuses a name that isn't a plain child of the folder.
func restoreDestinationChild(folder, name string) (string, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || filepath.IsAbs(name) {
		return "", fmt.Errorf("selected item has an unsafe destination name")
	}
	base, err := filepath.Abs(folder)
	if err != nil {
		return "", fmt.Errorf("resolve restore destination: %w", err)
	}
	target := filepath.Join(base, name)
	relative, err := filepath.Rel(base, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("selected item's destination escapes the chosen folder")
	}
	return filepath.Join(folder, name), nil
}
