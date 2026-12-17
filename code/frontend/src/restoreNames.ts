import { resticNativeAddress } from "./nativePathDisplay";

// Where each item of one File History restore ends up under its destination,
// and which same-named files Restic can't restore together.
//
// This mirrors the naming the backend applies when it runs the restore (the
// backend's result is the one that counts). The page works it out too so it can
// list the items that get another name, and block a Restic selection, before
// anything is sent. Both sides are tested against the same examples in
// backend/engines/testdata/restore_names.json: change them together.
//
// The rules:
//   - One item, or one destination per item: a folder's contents go straight
//     into the destination, and a file lands there under its own name.
//   - Several items in one destination: each folder gets a subfolder with its
//     own name, so files with the same name in different folders can't
//     overwrite each other; files go directly into the destination.
//   - Two items that would share a name are numbered: folders after the whole
//     name (my.photos_1) with either engine, Kopia files before the extension
//     (notes_1.txt). Files are named first, so a folder that shares a file's
//     name is the one that changes.
//   - Two Restic files with one name are refused. Restic writes a file under
//     the name it was backed up with and can't be given another one, so the
//     second file would overwrite the first or be skipped, and Restic would
//     still report both as restored.
export interface RestoreNameItem {
	// The item's own name: the last element of its path, or of the recorded
	// source for a version of a single-file source.
	name: string;
	isDir: boolean;
	// Set on every item (one destination per item) or on none. An empty one is a
	// destination the user hasn't entered yet, which no other item shares.
	targetPath?: string;
}

export interface RestoreNames {
	// The name each item restores under, in the order of the items. "" is a
	// folder whose contents go straight into its destination.
	names: string[];
	// The indexes of the items that are numbered because another selected item
	// has the same name. A name that only had to be made valid for Windows is
	// not listed.
	renamed: number[];
	// The first two Restic files that would land on one name.
	conflict?: [number, number];
}

// serverOS is the operating system Replicaro runs on, as /api/platform names it
// (Go's GOOS: "windows", "darwin", "linux"). The browser's own system says
// nothing about the destination: the page can be opened from another computer.
export function restoreNames(engine: string, serverOS: string, items: RestoreNameItem[]): RestoreNames {
	const perItem = items.some((item) => item.targetPath !== undefined);
	const ownSubfolders = !perItem && items.length > 1;
	const own = items.map((item) => item.isDir || engine === "kopia" ? validName(item.name, serverOS) : item.name);
	// Only names in the same folder can meet. With one destination per item that
	// is decided by the destinations, and only for files: folders that are given
	// the same destination merge there, which is what was asked for.
	const named = (index: number) => perItem ? !items[index].isDir && items[index].targetPath !== "" : !items[index].isDir || ownSubfolders;
	const folderOf = (index: number) => cleanDestination(items[index].targetPath ?? "", serverOS);
	const together = (left: number, right: number) => named(left) && named(right) &&
		sameName(folderOf(left), folderOf(right), serverOS);

	const names = items.map(() => "");
	const renamed: number[] = [];
	const assigned: number[] = [];
	const order = items.map((_, index) => index).filter(named);
	for (const index of [...order.filter((item) => !items[item].isDir), ...order.filter((item) => items[item].isDir)]) {
		const isDir = items[index].isDir;
		const neighbours = assigned.filter((other) => together(index, other));
		const taken = (candidate: string) => neighbours.find((other) => sameName(names[other], candidate, serverOS));
		names[index] = own[index];
		const holder = taken(own[index]);
		if (holder !== undefined) {
			if (!isDir && engine !== "kopia") return { names, renamed, conflict: [holder, index] };
			// A generated name also keeps away from the own name of every other
			// item, or photos_1 could be taken from a folder really called that.
			const reserved = (candidate: string) => order.some((other) => together(index, other) && sameName(own[other], candidate, serverOS));
			const dot = isDir ? -1 : own[index].lastIndexOf(".");
			const stem = dot < 0 ? own[index] : own[index].slice(0, dot);
			const extension = dot < 0 ? "" : own[index].slice(dot);
			let number = 1;
			const numbered = () => `${stem}_${number}${extension}`;
			while (taken(numbered()) !== undefined || reserved(numbered())) number++;
			names[index] = numbered();
			renamed.push(index);
		}
		assigned.push(index);
	}
	return { names, renamed: renamed.sort((left, right) => left - right) };
}

// The name as Windows can hold it, wherever Replicaro spells the name itself
// (Kopia files, and folder subfolders with either engine). Mirrors
// kopiaDestinationBasename in the backend, character for character.
function validName(name: string, serverOS: string): string {
	if (serverOS !== "windows") return name;
	const mapped = Array.from(name, (character) => character < " " || '<>:"/\\|?*'.includes(character) ? "_" : character).join("")
		.replace(/[. ]+$/, (end) => "_".repeat(end.length));
	const stem = mapped.split(".")[0].replace(/ +$/, "").toUpperCase();
	return /^(?:CON|PRN|AUX|NUL|CONIN\$|CONOUT\$|(?:COM|LPT)[1-9¹²³])$/.test(stem) ? `_${mapped}` : mapped;
}

// Whether the file system of the computer Replicaro runs on would treat two
// names as one: exact on Linux, without case on Windows and macOS, and with
// composed and decomposed letters equal on macOS. The "iu" comparison uses
// Unicode's simple case folding, as Go's strings.EqualFold does in the backend;
// comparing toLowerCase() or toUpperCase() results differs from it for some
// letters (ß, dotless i).
function sameName(left: string, right: string, serverOS: string): boolean {
	if (serverOS !== "windows" && serverOS !== "darwin") return left === right;
	const [a, b] = serverOS === "darwin" ? [left.normalize("NFC"), right.normalize("NFC")] : [left, right];
	return a === b || new RegExp(`^(?:${a.replace(/[\\^$.*+?()[\]{}|/]/g, "\\$&")})$`, "iu").test(b);
}

// A destination without repeated or trailing separators and "." parts, so
// /restore and /restore/ count as one folder, as Go's filepath.Clean does for
// the backend. ".." needs no handling: such a destination is refused.
function cleanDestination(path: string, serverOS: string): string {
	const separator = serverOS === "windows" ? "\\" : "/";
	const value = serverOS === "windows" ? path.replace(/\//g, "\\") : path;
	const share = serverOS === "windows" && value.startsWith("\\\\") ? "\\" : "";
	return `${share}${value.startsWith(separator) ? separator : ""}${value.split(separator).filter((part) => part !== "" && part !== ".").join(separator)}`;
}

// Where one source or item of a restore ends up, for the review shown before
// the restore is sent:
//   - "contents": what is inside a folder lands directly in path;
//   - "item": path is the file itself, or the folder under its own name;
//   - "destination": only the chosen destination is known, not what the item is
//     called there. The review then names the destination and claims no more.
//
// The review has to show the place the backend really writes to, so these
// functions follow restoreLayout in backend/engines/restic.go and Restore in
// backend/engines/kopia.go. Change them together.
export interface RestoredTo {
	as: "contents" | "item" | "destination";
	path: string;
}

// A path below a destination in the form of the computer Replicaro runs on.
// below is slash-separated, as archive paths are. The destination is written
// the way that computer reads it (no repeated or trailing separators); the
// request still carries it exactly as it was entered.
function pathBelow(destination: string, below: string, serverOS: string): string {
	const separator = serverOS === "windows" ? "\\" : "/";
	const cleaned = cleanDestination(destination, serverOS);
	// Without its separator "C:" would be the drive's current folder, not its top.
	const folder = serverOS === "windows" && /^(?:\\\\[?.]\\)?[A-Za-z]:$/.test(cleaned) ? `${cleaned}${separator}` : cleaned;
	const rest = below.split("/").filter((part) => part !== "").join(separator);
	return rest ? `${folder}${folder.endsWith(separator) ? "" : separator}${rest}` : folder;
}

// A selected file or folder, with the name restoreNames gave it.
export function selectedItemRestoredTo(destination: string, name: string, serverOS: string): RestoredTo {
	return { as: name ? "item" : "contents", path: pathBelow(destination, name, serverOS) };
}

// A whole backup, with the sources it recorded. isFile is undefined when the
// page can't tell whether a source is a file or a folder.
//
// Kopia records one source per backup. A folder's contents go into the
// destination, and for a single file the destination is the file itself, with
// its name. Restic restores a backup of one source the same way, except that a
// file keeps its recorded name inside the destination. With several sources
// Restic keeps each one's full recorded path below the destination, where
// C:\x is stored as C/x.
export function wholeBackupRestoredTo(engine: string, destination: string, sources: Array<{ path: string; isFile: boolean | undefined }>, serverOS: string): RestoredTo[] {
	const into = pathBelow(destination, "", serverOS);
	if (engine !== "restic" || sources.length === 1) {
		return sources.map(({ path, isFile }) => {
			if (isFile === undefined) return { as: "destination", path: into };
			if (!isFile) return { as: "contents", path: into };
			const address = resticNativeAddress(path, "");
			return { as: "item", path: engine === "restic" ? pathBelow(destination, address.slice(address.lastIndexOf("/") + 1), serverOS) : into };
		});
	}
	return sources.map(({ path, isFile }) => {
		const address = resticNativeAddress(path, "");
		// Restic stores a Windows network folder below one folder called
		// \\server\share. Windows can't create that name, so what Restic
		// makes of it there isn't something to promise.
		if (serverOS === "windows" && address.startsWith("/\\\\")) return { as: "destination", path: into };
		// "item" fits a source of unknown kind too: it is at that path either way.
		return { as: isFile === false ? "contents" : "item", path: pathBelow(destination, address, serverOS) };
	});
}
