import { resticNativeAddress } from "./nativePathDisplay";
import type { Snapshot } from "./types";

// The folder an item came from, for the restore folder picker's "Original
// location" row. It is only a place for the picker to open: the user still
// confirms the folder, and the restore request is the same as for any other
// destination.
//
// root is the native root the backup recorded for the item and path is the
// item's slash-separated path below it ("" for the root itself). When the
// backup belongs to a job on this computer, jobSource is the job's current
// source (see jobCurrentSource) and replaces the recorded root, so a job moved
// with "Update job source" opens where its files are now. A file opens the
// folder that holds it. A folder opens itself, because a restored folder's
// contents go straight into the destination (see inOwnSubfolder for the
// exception).
export interface OriginalItem {
	root: string;
	path: string;
	isFile: boolean;
	// Set when a folder is restored into a subfolder of its own name, as
	// several selected items in one destination are. The folder that held it
	// then puts it back; opening the folder itself would nest it inside itself.
	inOwnSubfolder?: boolean;
	jobSource?: string;
	// The backup's own source paths. Only needed for a root of "/", where an
	// untagged Restic snapshot keeps its archive tree (C/Users/... for a
	// Windows backup); they map the item back to the path the backup read.
	nativeSourcePaths?: string[];
}

// A Windows drive (C:\ or C:/) or UNC (\\server\share) path.
export function isWindowsPath(value: string): boolean {
	return /^[A-Za-z]:[\\/]/.test(value) || value.startsWith("\\\\");
}

// Whether value is an absolute path on the computer whose folder hostPath is.
// hostPath comes from the folder listing, so it is already in that computer's
// own form. A path of the other OS is never sent to the backend: a Windows
// backend would read /Users/x as C:\Users\x. On Windows only a drive path or
// a backslash UNC share (\\server\share) counts: //server/share comes from a
// POSIX backup.
export function isAbsolutePathOnHost(value: string, hostPath: string): boolean {
	if (isWindowsPath(hostPath)) return /^[A-Za-z]:[\\/]/.test(value) || /^\\\\[^\\/]+[\\/][^\\/]+/.test(value);
	return value.startsWith("/");
}

function trimTrailingSeparators(value: string, windows: boolean): string {
	const trimmed = value.replace(windows ? /[\\/]+$/ : /\/+$/, "");
	if (!windows) return trimmed || "/";
	return /^[A-Za-z]:$/.test(trimmed) ? `${trimmed}\\` : trimmed;
}

// relative is slash-separated, as archive paths are. A Windows path gets
// backslashes, since a Windows name can't hold one.
export function joinPath(base: string, relative: string): string {
	const item = relative.replace(/^\/+|\/+$/g, "");
	if (!item) return base;
	const windows = isWindowsPath(base);
	const folder = trimTrailingSeparators(base, windows);
	if (windows) return `${folder.replace(/\\$/, "")}\\${item.replace(/\//g, "\\")}`;
	return `${folder === "/" ? "" : folder}/${item}`;
}

// The folder that holds path: C:\ for C:\f.txt, \\server\share for
// \\server\share\f.txt, / for /f.txt.
export function parentFolder(path: string): string {
	const windows = isWindowsPath(path);
	const value = trimTrailingSeparators(path, windows);
	if (!windows) {
		const index = value.lastIndexOf("/");
		return index <= 0 ? "/" : value.slice(0, index);
	}
	const drive = /^[A-Za-z]:[\\/]/.test(value);
	// The part that can't be left: the drive, or the server and share.
	const rootLength = drive ? 3 : (value.match(/^[\\/]{2}[^\\/]+[\\/][^\\/]+/)?.[0].length ?? value.length);
	const index = Math.max(value.lastIndexOf("\\"), value.lastIndexOf("/"));
	if (index < rootLength) return drive ? `${value.slice(0, 2)}\\` : value.slice(0, rootLength);
	return value.slice(0, index);
}

// The last element of a path: the file name of a file path.
export function pathName(path: string): string {
	const windows = isWindowsPath(path);
	const value = trimTrailingSeparators(path, windows);
	const index = windows ? Math.max(value.lastIndexOf("\\"), value.lastIndexOf("/")) : value.lastIndexOf("/");
	return value.slice(index + 1);
}

// The file name goes after the folder with that folder's own separator.
export function joinFileName(folder: string, name: string): string {
	const separator = isWindowsPath(folder) ? "\\" : "/";
	return folder.endsWith(separator) ? `${folder}${name}` : `${folder}${separator}${name}`;
}

// An item under an untagged Restic snapshot's "/" root, as the path the backup
// read: /C/Users/x/a.txt under the source C:\Users\x is C:\Users\x\a.txt. A
// POSIX source maps to itself, and an item under no source keeps its archive
// path.
function archiveItemPath(relative: string, sources: string[]): string {
	const archive = `/${relative.replace(/^\/+|\/+$/g, "")}`;
	for (const source of sources) {
		const address = resticNativeAddress(source, "").replace(/(.)\/$/, "$1");
		if (archive === address) return source;
		if (archive.startsWith(address === "/" ? "/" : `${address}/`)) return joinPath(source, archive.slice(address.length));
	}
	return archive;
}

export function originalLocation(item: OriginalItem): string {
	const itemPath = item.jobSource !== undefined
		? joinPath(item.jobSource, item.path)
		: item.root === "/" && item.nativeSourcePaths?.length
			? archiveItemPath(item.path, item.nativeSourcePaths)
			: joinPath(item.root, item.path);
	return item.isFile || item.inOwnSubfolder ? parentFolder(itemPath) : itemPath;
}

// Chinese list patterns for Cantonese, which uses the same separators.
const listLocaleFallbacks: Record<string, string> = { "yue-Hans": "zh-Hans", "yue-Hant": "zh-Hant" };

// The locale to format a list of paths in for the UI language, or undefined
// for plain ", " separators. Chromium has no list patterns for some UI
// languages (Irish, Nigerian Pidgin, Cantonese) and formats those in the
// browser's own language instead ("und" in a German browser), so a locale
// only counts when the formatter really resolves to its language.
export function listFormatLocale(locale: string): string | undefined {
	for (const candidate of [locale, listLocaleFallbacks[locale]]) {
		if (!candidate || Intl.ListFormat.supportedLocalesOf(candidate).length === 0) continue;
		const resolved = new Intl.ListFormat(candidate).resolvedOptions().locale;
		if (new Intl.Locale(resolved).language === new Intl.Locale(candidate).language) return candidate;
	}
	return undefined;
}

// The distinct original locations of several items, in their order. More
// than one means the picker can't choose for the user.
export function originalLocations(items: OriginalItem[]): string[] {
	return [...new Set(items.map(originalLocation))];
}

// The source paths a backup recorded. The backend sends the list it cached for
// every snapshot (the roots when the header named none); a response without
// it falls back to the source roots, which are the source paths for Kopia's
// one source path and for every tagged Restic root.
export function snapshotSourcePaths(snapshot: Snapshot): string[] {
	return snapshot.nativeSourcePaths?.length ? snapshot.nativeSourcePaths : (snapshot.sourceRoots ?? []).map((root) => root.path);
}

// Whether a backup recorded root as a single file: Kopia says so in its header,
// Restic only once the backup's entries are indexed.
export function snapshotRootIsFile(snapshot: Snapshot, rootPath: string): boolean {
	return snapshot.nativeRootType === "f" ||
		(snapshot.sourceRoots ?? []).some((root) => root.path === rootPath && snapshot.fileRootIds?.includes(root.nativeRootId));
}
