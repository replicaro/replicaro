import { formatDisplayDate, formatDisplayDateTime, formatDisplayNumber, formatDisplayTime, renderMessage, t } from "../i18n";
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useParams } from "react-router-dom";

import { displayPath, resticArchiveDisplayPath, resticNativeAddress } from "../nativePathDisplay";
import { firstStrongIsolate, ltrIsolate } from "../services/rcloneRemote";
import { jobCurrentSource, jobSourceTooltip, managedSnapshotJob, pathWithinJob } from "../jobSourceDisplay";
import { isWindowsPath, originalLocation, originalLocations, pathName, snapshotRootIsFile, snapshotSourcePaths, type OriginalItem } from "../originalLocation";
import { JobSourceLabel } from "../components/JobSourceLabel";
import { CompareBackupsDialog } from "../components/CompareBackupsDialog";
import { DirectoryField } from "../components/DirectoryPicker";
import { FileDownloadButton } from "../components/FileDownloadButton";
import { PaginationControls } from "../components/ListControls";
import { MetadataIndexNotice } from "../components/MetadataIndexNotice";
import { MetadataCacheNotice } from "../components/MetadataCacheNotice";
import { metadataCacheProblemOf, useMetadataCacheProblem } from "../components/metadataCacheProblem";
import { EmptyState, Icon, Loading, Modal, parseTime, RestoredToLine, Tooltip, useToast } from "../components/ui";
import {
	APIError,
	getActiveOperations,
	getEngines,
	getJobs,
	getMetadataStatus,
	getPlatform,
	getRepositories,
	deleteSnapshot,
	listCachedSnapshots,
	listSnapshotFiles,
	prepareMetadata,
	refreshRestoreSnapshots,
	restoreSnapshot,
} from "../services/api";
import { activeSnapshotDeletions, followTrackedOperation, onTrackedOperationFinished, operationFailureReason } from "../services/trackedOperations";
import type { MetadataPreparationStatus, SnapshotFilesPage } from "../services/api";
import { defaultConflictMode, restorableContainingFolder, RESTORE_SELECTION_NAME_INVALID, restoreCapability, restoreConflictModeLabel } from "../restoreCapabilities";
import { restoreNames, selectedItemRestoredTo, wholeBackupRestoredTo, type RestoredTo } from "../restoreNames";
import type { BackupJob, EngineDescriptor, Repository, Snapshot, SnapshotEntry } from "../types";
import type { MetadataIndexState } from "../types";

const PAGE_SIZE = 6;
const PAGE_SIZE_OPTIONS = [PAGE_SIZE, 9, 18, 36, 1000] as const;
const PAGE_SIZE_STORAGE_KEY = "replicaro.restore.snapshots.pageSize";
const SNAPSHOT_HISTORY_TOOLTIP = () => t("ui.snapshotHistory.refreshHelp");

type SnapshotRoot = NonNullable<Snapshot["sourceRoots"]>[number];
type BrowseMoreState = { hasMore: boolean; nextOffset: number; loading: boolean };
const noMoreBrowseEntries: BrowseMoreState = { hasMore: false, nextOffset: 0, loading: false };

// Reads the paging fields of a snapshot folder response. A response without
// them, or with an offset that doesn't move forward, counts as the last page.
const browsePageState = (result: SnapshotFilesPage, offset: number, count: number): BrowseMoreState => {
	const nextOffset = Number.isSafeInteger(result.nextOffset) ? Number(result.nextOffset) : offset + count;
	return { hasMore: result.hasMore === true && nextOffset > offset, nextOffset, loading: false };
};
// folder marks the containing folder restored after a refused file name;
// every other non-empty path is a file chosen in Browse.
type RestoreChoice = { kind: "snapshot"; repositoryId: string; snapshot: Snapshot; path: string; nativeRootId?: string; folder?: boolean };

// What the destination picker's Original location row opens (see
// originalLocation.ts). A file chosen in Browse opens the folder that held
// it. A whole backup opens its source folder, or the folder that held a
// single-file source; a backup that recorded several sources has several
// original locations.
function restoreOriginalItems(choice: RestoreChoice, job: BackupJob | undefined): OriginalItem[] {
	const { snapshot } = choice;
	const jobSource = job ? jobCurrentSource(job) : undefined;
	if (choice.path) {
		const root = snapshot.sourceRoots?.find((item) => item.nativeRootId === choice.nativeRootId);
		return root ? [{ root: root.path, path: choice.path, isFile: !choice.folder, jobSource, nativeSourcePaths: snapshotSourcePaths(snapshot) }] : [];
	}
	const sources = snapshotSourcePaths(snapshot);
	if (job) return [{ root: sources[0] ?? "", path: "", isFile: job.sourceKind === "file" || snapshotRootIsFile(snapshot, sources[0] ?? ""), jobSource }];
	return sources.map((source) => ({ root: source, path: "", isFile: snapshotRootIsFile(snapshot, source) }));
}

// Whether a source the backup recorded is a single file, or undefined when the
// page can't know: it belongs to a job whose kind isn't known here, or it isn't
// indexed yet. Once indexed, a backup that isn't managed counts as a folder
// unless its entries say it is a file. That doesn't hold for a Restic backup
// made outside Replicaro: it is indexed beneath "/" instead of its sources (see
// BeginSnapshotIndex in backend/engines/restic.go), so nothing here says what a
// source is, except that "/" itself is a folder.
function restoredSourceIsFile(snapshot: Snapshot, source: string, job: BackupJob | undefined, indexed: boolean): boolean | undefined {
	if (snapshotRootIsFile(snapshot, source) || job?.sourceKind === "file") return true;
	if (snapshot.nativeRootType === "d" || (job && job.sourceKind !== "unknown")) return false;
	if (source === "/") return false;
	const indexedBeneathSource = (snapshot.sourceRoots ?? []).some((root) => root.path === source);
	return snapshot.presentation !== "managed" && indexed && indexedBeneathSource ? false : undefined;
}

interface RestoreReview {
	rows: Array<{ source: string; isDir: boolean; to: RestoredTo }>;
	severalSources: boolean;
	// Restic only: the folders inside this backup may not match the source it
	// recorded, so the restored files can land elsewhere in the destination.
	layoutMayDiffer: boolean;
}

// What the "Review restore" step shows for a choice and a destination: each
// source with the place it ends up at (see wholeBackupRestoredTo).
//
// A backup made outside Replicaro with a relative path records the absolute
// source but stores the files from the relative path on. The backend finds that
// out with Restic when the restore runs and then keeps the stored folders, so
// the path shown here for a whole backup can be wrong for such a backup. An item
// chosen in Browse was listed from the stored folders, and "/" holds everything
// in either form, so for those the path is right.
function restoreReview(choice: RestoreChoice, job: BackupJob | undefined, engine: string, destination: string, serverOS: string, indexed: boolean): RestoreReview {
	const { snapshot } = choice;
	const sources = [...new Set(snapshotSourcePaths(snapshot))];
	if (choice.path) {
		const root = snapshot.sourceRoots?.find((item) => item.nativeRootId === choice.nativeRootId)?.path ?? snapshot.source;
		const isDir = Boolean(choice.folder);
		const name = choice.path.slice(choice.path.lastIndexOf("/") + 1);
		return {
			rows: [{
				// The item's own original path; isFile would give the folder that held it.
				source: displayPath(originalLocation({ root, path: choice.path, isFile: false, nativeSourcePaths: sources })),
				isDir,
				to: selectedItemRestoredTo(destination, restoreNames(engine, serverOS, [{ name, isDir }]).names[0], serverOS),
			}],
			severalSources: false,
			layoutMayDiffer: false,
		};
	}
	const recorded = sources.map((path) => ({ path, isFile: restoredSourceIsFile(snapshot, path, job, indexed) }));
	const restoredTo = wholeBackupRestoredTo(engine, destination, recorded, serverOS);
	return {
		rows: recorded.map(({ path, isFile }, index) => ({ source: displayPath(path), isDir: !isFile, to: restoredTo[index] })),
		severalSources: engine === "restic" && sources.length > 1,
		layoutMayDiffer: engine === "restic" && snapshot.presentation !== "managed" && !(sources.length === 1 && sources[0] === "/"),
	};
}

function readPageSize() {
	try {
		const stored = Number(window.localStorage.getItem(PAGE_SIZE_STORAGE_KEY));
		return PAGE_SIZE_OPTIONS.includes(stored as typeof PAGE_SIZE_OPTIONS[number]) ? stored : PAGE_SIZE;
	} catch {
		return PAGE_SIZE;
	}
}

function dateKey(value: string | Date) {
    const date = typeof value === "string" ? parseTime(value) : value;
    if (!date) return "";
    return [date.getFullYear(), String(date.getMonth() + 1).padStart(2, "0"), String(date.getDate()).padStart(2, "0")].join("-");
}

function friendlyDate(value: string) {
    const date = parseTime(value);
    if (!date) return t("ui.date.unknown");
    const today = new Date();
    const current = new Date(today.getFullYear(), today.getMonth(), today.getDate()).getTime();
    const then = new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
    const days = Math.round((current - then) / 86400000);
    if (days === 0) return t("ui.date.today");
    if (days === 1) return t("ui.date.yesterday");
    if (days > 1 && days < 7) return formatDisplayDate(date, { weekday: "long" });
    return formatDisplayDate(date, { month: "long", day: "numeric" });
}

function fullDate(value: string) {
    const date = parseTime(value);
    return date ? formatDisplayDate(date, { month: "short", day: "numeric", year: "numeric" }) : "—";
}

function snapshotTime(value: string) {
    const date = parseTime(value);
    return date ? formatDisplayTime(date, { hour: "2-digit", minute: "2-digit" }) : "—";
}

// A browsed item's modified time, with the same date and time fields as the
// backup times above it. It is the modified time the engine lists for the
// item; for a folder, Restic's is the folder's own time and Kopia's is the
// newest time within it. An empty or unreadable one shows nothing.
function entryModified(value: string) {
	const date = value ? parseTime(value) : null;
	return date ? formatDisplayDateTime(date, { month: "short", day: "numeric", year: "numeric", hour: "2-digit", minute: "2-digit" }) : "";
}

// A managed snapshot's source is shown as its job's name (see
// jobSourceDisplay.ts); unmanaged snapshots keep their recorded paths. The
// size, like a path, reads left to right on a right-to-left page ("2.2 MB").
// A job name can be in any script, so it is isolated in the direction of its
// own text; left open, a Latin name would pull the Latin time marker before it
// ("AM") into its run on a Hebrew page.
//
// The review lists a backup's recorded sources itself, so its line leaves them
// out (takenLine).
function takenLine(snapshot: Snapshot) {
	return t("ui.restore.snapshotTaken", { date: fullDate(snapshot.timestamp), time: snapshotTime(snapshot.timestamp), size: snapshot.size ? ltrIsolate(snapshot.size) : t("ui.restore.sizeUnknown") });
}

function snapshotMeta(snapshot: Snapshot, job?: BackupJob) {
	const sources = job ? firstStrongIsolate(job.name) : ltrIsolate(snapshotSourceLabel(snapshot));
    return t("ui.restore.snapshotMeta", { date: fullDate(snapshot.timestamp), time: snapshotTime(snapshot.timestamp), size: snapshot.size ? ltrIsolate(snapshot.size) : t("ui.restore.sizeUnknown"), sources });
}

// The backup ID that ends the browse dialog's header line. It is Latin
// letters and digits, isolated left to right on a right-to-left page so it
// stays one piece and does not join the text before it into one run.
function snapshotShortID(snapshot: Snapshot) {
	return ltrIsolate(snapshot.id.slice(0, 12));
}

function snapshotSourceLabel(snapshot: Snapshot) {
	return snapshot.sourceRoots?.length
		? snapshot.sourceRoots.map(snapshotRootLabel).join("; ")
		: displayPath(snapshot.source);
}

function snapshotRoots(snapshot: Snapshot): SnapshotRoot[] {
	return snapshot.sourceRoots ?? [];
}

function snapshotRootLabel(root: SnapshotRoot) {
	return displayPath(root.path);
}

// Each metadata status poll (every 250 ms while backup data is prepared)
// returns the full list of ready snapshot IDs. Keep the current Set when it
// holds the same IDs, so a poll that changed nothing doesn't count as a
// change.
function readySnapshotSet(current: Set<string>, ids: readonly string[] | undefined): Set<string> {
	const next = ids ?? [];
	if (next.length === current.size && next.every((id) => current.has(id))) return current;
	return new Set(next);
}

// Whether a backup can be compared: "none" without a second backup of the same
// source, "kopiaFile" for a single-file source in a Kopia vault, which Kopia's
// diff doesn't take.
type CompareChoice = "ready" | "none" | "kopiaFile";

// The backups that can be compared with each other, newest first, by the group
// the backend gave them. The server checks the same group again.
function comparableSnapshots(snapshots: Snapshot[]): Map<string, Snapshot[]> {
	const groups = new Map<string, Snapshot[]>();
	for (const snapshot of snapshots) {
		if (!snapshot.compareGroup || snapshot.nativeRootType === "f") continue;
		const group = groups.get(snapshot.compareGroup);
		if (group) group.push(snapshot);
		else groups.set(snapshot.compareGroup, [snapshot]);
	}
	for (const group of groups.values()) group.sort((left, right) => (parseTime(right.timestamp)?.getTime() ?? 0) - (parseTime(left.timestamp)?.getTime() ?? 0));
	return groups;
}

// A path of a compared backup as the snapshot browser shows it: below the
// source, or the original path for a backup that is browsed beneath "/". The
// empty path is a single-file source itself.
function comparedPathLabel(snapshot: Snapshot, path: string): string {
	const root = snapshot.sourceRoots?.[0]?.path ?? "";
	if (path === "") return pathName(snapshotSourcePaths(snapshot)[0] ?? root);
	return root === "/" ? resticArchiveDisplayPath(resticNativeAddress(root, path), snapshot.source) : pathWithinJob(path, root);
}

interface SnapshotRowActions {
	browse(snapshot: Snapshot, root: SnapshotRoot): void;
	compare(snapshot: Snapshot): void;
	restoreFile(snapshot: Snapshot, path: string): void;
	restore(snapshot: Snapshot): void;
	remove(snapshot: Snapshot): void;
}

interface SnapshotRowProps {
	snapshot: Snapshot;
	// The managed snapshot's job; unmanaged snapshots (and managed ones whose
	// job isn't known here) show their recorded paths instead.
	job?: BackupJob;
	ready: boolean;
	compare: CompareChoice;
	actions: SnapshotRowActions;
}

// One row of the snapshot list. The page re-renders on every metadata status
// poll while backup data is prepared, and with the 1,000-row page size
// re-rendering every row each time kept the main thread busy. The row only
// re-renders when what it shows changes. The snapshot list is fetched again
// on each poll, so the snapshot is compared by value rather than by
// reference. Everything the row shows must come from these props (or from
// t(), which only changes with a page reload); anything else would go stale.
const SnapshotRow = memo(function SnapshotRow({ snapshot, job, ready, compare, actions }: SnapshotRowProps) {
	return <article className="snapshot-row" data-snapshot-id={snapshot.id}>
		<span className="snapshot-machine" title={snapshot.machineLabel || undefined}>{snapshot.machineLabel || t("ui.restore.unknownComputer")}</span>
		<time>{snapshotTime(snapshot.timestamp)}</time>
		{job ? <JobSourceLabel job={job} className="snapshot-source" /> : <span className="snapshot-source"><bdi dir="ltr">{snapshotSourceLabel(snapshot)}</bdi></span>}
		<span className="snapshot-size">{snapshot.size ? <bdi dir="ltr">{snapshot.size}</bdi> : "—"}</span>
		<span className="snapshot-actions">{snapshotRoots(snapshot).map((root) => {
			const label = `${t("ui.pages.restore.browse")}${snapshotRoots(snapshot).length > 1 ? ` ${ltrIsolate(snapshotRootLabel(root))}` : ""}`;
			// A root that is a single file has no folder to browse; the whole
			// restore below restores it. Kopia's header says so for its one
			// root, and the indexed entries say so for every root (Restic's
			// header doesn't). The server refuses the browse either way.
			return snapshot.nativeRootType === "f" || snapshot.fileRootIds?.includes(root.nativeRootId)
				? <Tooltip key={root.nativeRootId} content={t("ui.restore.fileSourceBrowseUnavailable")}><button className="btn sm snapshot-browse-unavailable" aria-label={label} aria-disabled="true">{label}</button></Tooltip>
				: <button key={root.nativeRootId} className="btn sm" disabled={!ready} onClick={() => actions.browse(snapshot, root)}>{label}</button>;
		})}{compare === "ready"
			? <button className="btn sm" disabled={!ready} onClick={() => actions.compare(snapshot)}>{t("ui.compare.action")}</button>
			: <Tooltip content={compare === "kopiaFile" ? t("ui.compare.kopiaFile") : t("ui.compare.nothingToCompare")}><button className="btn sm snapshot-compare-unavailable" aria-label={t("ui.compare.action")} aria-disabled="true">{t("ui.compare.action")}</button></Tooltip>
		}<button className="btn sm restore-button" onClick={() => actions.restore(snapshot)}>{t("ui.pages.restore.restore")}</button><Tooltip content={t("ui.pages.restore.delete.snapshot")}><button className="btn ghost-icon danger-hover" aria-label={t("ui.pages.restore.delete")} onClick={() => actions.remove(snapshot)}><Icon name="trash" size={15} /></button></Tooltip></span>
	</article>;
}, (previous, next) => previous.ready === next.ready && previous.compare === next.compare && previous.job === next.job && previous.actions === next.actions &&
	(previous.snapshot === next.snapshot || JSON.stringify(previous.snapshot) === JSON.stringify(next.snapshot)));

export default function Restore() {
    return <RestoreRoute />;
}

function RestoreRoute() {
    const { repoId = "" } = useParams();
    const navigate = useNavigate();
    const toast = useToast();
    const [repos, setRepos] = useState<Repository[] | null>(null);
    const [engines, setEngines] = useState<EngineDescriptor[]>([]);
	// The system Replicaro runs on, which decides how a destination and the
	// names in it are written (see restoreNames.ts).
	const [serverOS, setServerOS] = useState("");
	// Jobs only supply names and current sources for managed-snapshot labels.
	// A failed load falls back to recorded paths; it never blocks Restore.
	const [jobs, setJobs] = useState<BackupJob[] | null>(null);
    const [selected, setSelected] = useState(repoId);
    const selectedRef = useRef(repoId);
    const [snapshots, setSnapshots] = useState<Snapshot[] | null>(null);
    const [snapshotsFor, setSnapshotsFor] = useState("");
    const [error, setError] = useState("");
    const [dateFilter, setDateFilter] = useState("");
    const [calendarOpen, setCalendarOpen] = useState(false);
    const [calendarMonth, setCalendarMonth] = useState(() => new Date());
    const [managedPage, setManagedPage] = useState(0);
    const [unmanagedPage, setUnmanagedPage] = useState(0);
	const [pageSize, setPageSize] = useState(readPageSize);

    const [browsing, setBrowsing] = useState<{ snapshot: Snapshot; root: SnapshotRoot } | null>(null);
    const [browsePath, setBrowsePath] = useState("");
    const [entries, setEntries] = useState<SnapshotEntry[] | null>(null);
    const [browseRaw, setBrowseRaw] = useState("");
	// Large folders arrive in pages, the way File History pages its browser.
	const [browseMore, setBrowseMore] = useState<BrowseMoreState>(noMoreBrowseEntries);
	const browseRequestRef = useRef<{ controller: AbortController; generation: number } | null>(null);
	const browseGenerationRef = useRef(0);
	const repositoryGenerationRef = useRef(0);
	const snapshotRequestGenerationRef = useRef(0);
	const refreshingVaultsRef = useRef(new Map<string, AbortController>());
	const snapshotSessionCacheRef = useRef(new Map<string, Snapshot[]>());
	const snapshotRequestControllerRef = useRef<{ repositoryID: string; controller: AbortController } | null>(null);
	const directlySelectedRouteRef = useRef("");
	// The backup whose Compare was pressed, with the backups it can be compared
	// with as they were then, so a refresh of the list doesn't move the pickers.
	const [comparing, setComparing] = useState<{ snapshot: Snapshot; group: Snapshot[] } | null>(null);
    const [restoring, setRestoring] = useState<RestoreChoice | null>(null);
    const [restoreTarget, setRestoreTarget] = useState("");
    const [conflictMode, setConflictMode] = useState("always");
	// The restore dialog has two steps: the destination, then the review that
	// names where everything will end up. Only the review sends the restore.
	// That confirmation is a product decision; don't let the first step send it.
	const [reviewingRestore, setReviewingRestore] = useState(false);
    const [restoreBusy, setRestoreBusy] = useState(false);
	// Set when the backend refused the selected item's name: the clean folder
	// to offer instead, or "" when there is none to offer.
	const [nameRefusalFolder, setNameRefusalFolder] = useState<string | null>(null);
	const [deleting, setDeleting] = useState<{ readonly repositoryId: string; readonly snapshot: Snapshot; readonly session: number } | null>(null);
	const deleteReviewOwner = useRef<{ review: NonNullable<typeof deleting> } | null>(null);
	const [metadataState, setMetadataState] = useState<MetadataIndexState | null>(null);
	const [readySnapshotIDs, setReadySnapshotIDs] = useState<Set<string>>(() => new Set());
	const [metadataBusy, setMetadataBusy] = useState(false);
	const [metadataPaused, setMetadataPaused] = useState(false);
	const [metadataStage, setMetadataStage] = useState<MetadataPreparationStatus["stage"]>("");
	const [completeHeaderListing, setCompleteHeaderListing] = useState(false);
	const [forcingMetadata, setForcingMetadata] = useState(false);
	// The selected vault's File History cache can't be used (see
	// MetadataCacheNotice). cacheRetryRef marks the load started by the
	// notice's Retry, the only one that counts towards offering the delete.
	const cache = useMetadataCacheProblem(selected);
	const { failed: cacheFailed, answered: cacheAnswered, loaded: cacheLoaded } = cache;
	const cacheRetryRef = useRef(false);
	const [cacheRetrying, setCacheRetrying] = useState(false);
	const mountedRef = useRef(false);
	useEffect(() => {
		mountedRef.current = true;
		return () => { mountedRef.current = false; };
	}, []);
	const restoreReviewSession = useRef(0);
	const restoreSubmissionGeneration = useRef(0);
	const restoreSubmissionOwner = useRef<{ session: number; generation: number } | null>(null);
	// Snapshots of the selected vault whose deletion is queued or running. They
	// are hidden from the list. The set is rebuilt from the backend's active
	// operations, so a reload or another browser hides the same snapshots;
	// pendingSnapshotDeletions covers a deletion this page sent, from the click
	// until its operation finishes. It is kept past the 202 on purpose: an
	// active-operations refresh sent before the backend queued the deletion can
	// land after the 202 and would otherwise show the snapshot again.
	const [deletingSnapshots, setDeletingSnapshots] = useState<{ repositoryId: string; ids: Set<string> }>(() => ({ repositoryId: "", ids: new Set() }));
	const pendingSnapshotDeletions = useRef(new Set<string>());

	const cancelBrowse = useCallback(() => {
		browseGenerationRef.current += 1;
		browseRequestRef.current?.controller.abort();
		browseRequestRef.current = null;
	}, []);
	const cancelSnapshotRequest = useCallback(() => {
		const active = snapshotRequestControllerRef.current;
		if (!active) return;
		active.controller.abort();
		if (refreshingVaultsRef.current.get(active.repositoryID) === active.controller) {
			refreshingVaultsRef.current.delete(active.repositoryID);
		}
		snapshotRequestControllerRef.current = null;
	}, []);

	useEffect(() => cancelBrowse, [cancelBrowse]);

	useEffect(() => () => {
		cancelSnapshotRequest();
		snapshotRequestGenerationRef.current++;
		restoreReviewSession.current++;
		deleteReviewOwner.current = null;
		restoreSubmissionGeneration.current++;
		restoreSubmissionOwner.current = null;
	}, [cancelSnapshotRequest]);

	useEffect(() => {
		cancelBrowse();
	}, [cancelBrowse, selected]);

    useEffect(() => {
		const controller = new AbortController();
		const generation = ++repositoryGenerationRef.current;
		getJobs()
			.then((nextJobs) => {
				if (!controller.signal.aborted && repositoryGenerationRef.current === generation) setJobs(nextJobs);
			})
			.catch(() => undefined);
		Promise.all([getRepositories(controller.signal), getEngines(), getPlatform()])
            .then(([nextRepos, engineResponse, platform]) => {
				if (controller.signal.aborted || repositoryGenerationRef.current !== generation) return;
                setRepos(nextRepos);
                setEngines(engineResponse.engines);
				setServerOS(platform.os);
            })
            .catch((reason: Error) => {
				if (controller.signal.aborted || reason.name === "AbortError" || repositoryGenerationRef.current !== generation) return;
				// repos stays null: an empty list would say "No vaults yet".
                setError(reason.message);
            });
		return () => controller.abort();
    }, []);

    useEffect(() => {
        if (repos === null) return;
        const routeRepo = repos.find((repo) => repo.id === repoId);
        const nextSelected = routeRepo?.id ?? "";
        if (nextSelected === selectedRef.current) return;
		cancelSnapshotRequest();
		snapshotRequestGenerationRef.current++;
        cancelBrowse();
        restoreReviewSession.current++;
        restoreSubmissionGeneration.current++;
        restoreSubmissionOwner.current = null;
        setRestoreBusy(false);
        setRestoring(null);
		deleteReviewOwner.current = null;
		setDeleting(null);
        setBrowsing(null);
        setComparing(null);
        selectedRef.current = nextSelected;
        setSelected(nextSelected);
        setSnapshotsFor("");
        setDateFilter("");
        setCalendarOpen(false);
        setManagedPage(0);
        setUnmanagedPage(0);
		setError("");
		setMetadataState(null);
		setReadySnapshotIDs(new Set());
		setMetadataBusy(false);
		setMetadataPaused(false);
		setMetadataStage("");
		setCompleteHeaderListing(false);
		setForcingMetadata(false);
		const cached = snapshotSessionCacheRef.current.get(nextSelected);
		if (cached) {
			setSnapshots(cached);
			setSnapshotsFor(nextSelected);
		}
    }, [cancelBrowse, cancelSnapshotRequest, repoId, repos]);

	const commitSnapshots = useCallback((repositoryID: string, nextSnapshots: Snapshot[]) => {
		const sorted = [...nextSnapshots].sort((a, b) =>
			(parseTime(b.timestamp)?.getTime() ?? 0) - (parseTime(a.timestamp)?.getTime() ?? 0));
		snapshotSessionCacheRef.current.set(repositoryID, sorted);
		setSnapshots(sorted);
		setSnapshotsFor(repositoryID);
		const newest = parseTime(sorted[0]?.timestamp ?? "");
		if (newest) setCalendarMonth(new Date(newest.getFullYear(), newest.getMonth(), 1));
	}, []);

	const loadSelectedVault = useCallback(async (repositoryID: string, action: "access" | "retry" | "force" = "access") => {
		if (!repositoryID) return;
		const fromCacheRetry = cacheRetryRef.current;
		cacheRetryRef.current = false;
		const activeController = refreshingVaultsRef.current.get(repositoryID);
		if (activeController) {
			// The load already running answers the Retry.
			if (fromCacheRetry) setCacheRetrying(false);
			if (action !== "access") {
				if (action === "force") setForcingMetadata(true);
				try {
					let status = await prepareMetadata(repositoryID, action);
					while (!activeController.signal.aborted && (status.running || status.pending)) {
						if (selectedRef.current === repositoryID) cacheAnswered(repositoryID);
						setMetadataState(status.index);
						setReadySnapshotIDs((current) => readySnapshotSet(current, status.readySnapshotIds));
						setMetadataBusy(status.running || status.pending);
						setMetadataPaused(Boolean(status.paused));
						setMetadataStage(status.stage);
						setCompleteHeaderListing(status.completeHeaderListing);
						await new Promise((resolve) => window.setTimeout(resolve, 250));
						status = await getMetadataStatus(repositoryID, activeController.signal);
					}
					if (!activeController.signal.aborted && selectedRef.current === repositoryID) {
						cacheAnswered(repositoryID);
						const finalSnapshots = await refreshRestoreSnapshots(repositoryID, activeController.signal);
						if (activeController.signal.aborted || selectedRef.current !== repositoryID) return;
						commitSnapshots(repositoryID, finalSnapshots);
						cacheLoaded(repositoryID);
						setMetadataState(status.index);
						setReadySnapshotIDs((current) => readySnapshotSet(current, status.readySnapshotIds));
						setMetadataBusy(status.running || status.pending);
						setMetadataPaused(Boolean(status.paused));
						setMetadataStage(status.stage);
						setCompleteHeaderListing(status.completeHeaderListing);
						if (status.index.repositoryFailed) setError(t("ui.restore.refreshFailedExistingAvailable"));
						else setError("");
						if (action === "force") {
							const succeeded = !status.index.repositoryFailed && status.index.complete;
							toast(succeeded ? "ok" : "error", succeeded ? t("ui.restore.snapshotHistoryRefreshed") : t("ui.restore.backupDataRefreshFailed"));
						}
					}
				} catch (reason) {
					if (!activeController.signal.aborted && selectedRef.current === repositoryID && (reason as Error).name !== "AbortError") {
						const problem = metadataCacheProblemOf(reason);
						if (problem) cacheFailed(repositoryID, problem);
						else setError((reason as Error).message);
					}
				} finally {
					if (action === "force" && selectedRef.current === repositoryID) setForcingMetadata(false);
				}
			}
			return;
		}
		cancelSnapshotRequest();
		const controller = new AbortController();
		refreshingVaultsRef.current.set(repositoryID, controller);
		snapshotRequestControllerRef.current = { repositoryID, controller };
		const generation = ++snapshotRequestGenerationRef.current;
		const current = () => !controller.signal.aborted &&
			snapshotRequestGenerationRef.current === generation &&
			selectedRef.current === repositoryID;
		let cached: Snapshot[] = [];
		if (action === "force") setForcingMetadata(true);
		try {
			cached = await listCachedSnapshots(repositoryID, controller.signal);
			if (!current()) return;
			if (cached.length > 0) commitSnapshots(repositoryID, cached);
		} catch (reason) {
			if (!current() || (reason as Error).name === "AbortError") return;
		}
		try {
			let status = await prepareMetadata(repositoryID, action);
			if (!current()) return;
			// Each of these answers came from the cache, so it can be read. Its
			// notice goes now, not when indexing ends, or it would hide the
			// progress.
			cacheAnswered(repositoryID);
			setMetadataState(status.index);
			setReadySnapshotIDs((current) => readySnapshotSet(current, status.readySnapshotIds));
			setMetadataBusy(status.running || status.pending);
			setMetadataPaused(Boolean(status.paused));
			setMetadataStage(status.stage);
			setCompleteHeaderListing(status.completeHeaderListing);
			while (status.running || status.pending) {
				await new Promise((resolve) => window.setTimeout(resolve, 250));
				if (!current()) return;
				status = await getMetadataStatus(repositoryID, controller.signal);
				if (!current()) return;
				cacheAnswered(repositoryID);
				setMetadataState(status.index);
				setReadySnapshotIDs((current) => readySnapshotSet(current, status.readySnapshotIds));
				setMetadataBusy(status.running || status.pending);
				setMetadataPaused(Boolean(status.paused));
				setMetadataStage(status.stage);
				setCompleteHeaderListing(status.completeHeaderListing);
				cached = await refreshRestoreSnapshots(repositoryID, controller.signal);
				if (!current()) return;
				commitSnapshots(repositoryID, cached);
			}
			cached = await refreshRestoreSnapshots(repositoryID, controller.signal);
			if (!current()) return;
			commitSnapshots(repositoryID, cached);
			cacheLoaded(repositoryID);
			if (status.index.repositoryFailed) setError(t("ui.restore.refreshFailedExistingAvailable"));
			else setError("");
			if (action === "force") {
				const succeeded = !status.index.repositoryFailed && status.index.complete;
				toast(succeeded ? "ok" : "error", succeeded ? t("ui.restore.snapshotHistoryRefreshed") : t("ui.restore.backupDataRefreshFailed"));
			}
		} catch (reason) {
			if (!current() || (reason as Error).name === "AbortError") return;
			if (cached.length === 0) commitSnapshots(repositoryID, []);
			const problem = metadataCacheProblemOf(reason);
			if (problem) cacheFailed(repositoryID, problem, fromCacheRetry);
			else setError((reason as Error).message);
		} finally {
			if (current()) {
				setMetadataBusy(false);
				setForcingMetadata(false);
				setCacheRetrying(false);
			}
			if (refreshingVaultsRef.current.get(repositoryID) === controller) {
				refreshingVaultsRef.current.delete(repositoryID);
			}
			if (snapshotRequestControllerRef.current?.controller === controller) {
				snapshotRequestControllerRef.current = null;
			}
		}
	}, [cacheAnswered, cacheFailed, cacheLoaded, cancelSnapshotRequest, commitSnapshots, toast]);

	useEffect(() => {
		if (repos === null) return;
		const routeRepository = repos.find((repository) => repository.id === repoId);
		if (!routeRepository || selected !== routeRepository.id) return;
		if (directlySelectedRouteRef.current === routeRepository.id) {
			directlySelectedRouteRef.current = "";
			return;
		}
		void loadSelectedVault(routeRepository.id);
	}, [loadSelectedVault, repoId, repos, selected]);

    const chooseVault = (id: string) => {
		if (!id) return;
		if (id === selectedRef.current) {
			void loadSelectedVault(id);
			return;
		}
		cancelSnapshotRequest();
		snapshotRequestGenerationRef.current++;
		cancelBrowse();
		restoreReviewSession.current++;
		restoreSubmissionGeneration.current++;
		restoreSubmissionOwner.current = null;
		setRestoreBusy(false);
		setRestoring(null);
		deleteReviewOwner.current = null;
		setDeleting(null);
		setBrowsing(null);
		setComparing(null);
        selectedRef.current = id;
        setSelected(id);
        setSnapshotsFor("");
        setDateFilter("");
        setManagedPage(0);
        setUnmanagedPage(0);
        setError("");
		directlySelectedRouteRef.current = id;
        navigate(`/restore/${encodeURIComponent(id)}`, { replace: true });
		void loadSelectedVault(id);
    };

	const forceRefresh = () => {
		if (selected) void loadSelectedVault(selected, "force");
	};

	const retryEntries = () => {
		if (selected) void loadSelectedVault(selected, "retry");
	};

	// The notice's Retry loads the vault again the usual way.
	const retryCache = () => {
		if (!selected || cacheRetrying) return;
		cacheRetryRef.current = true;
		setCacheRetrying(true);
		void loadSelectedVault(selected, "access");
	};
	const cacheReset = (result: "deleted" | "usable" | "blocked") => {
		if (!selected) return;
		if (result === "blocked") {
			cache.blocked();
			return;
		}
		// A deleted cache takes its snapshot list with it: drop the list this
		// page kept for the vault, so the new indexing fills it from scratch.
		if (result === "deleted") snapshotSessionCacheRef.current.delete(selected);
		cache.cleared();
		// The page may have been closed or moved to another vault meanwhile.
		if (!mountedRef.current || selectedRef.current !== selected) return;
		if (result === "deleted") commitSnapshots(selected, []);
		void loadSelectedVault(selected, "access");
	};

	const hiddenSnapshotIDs = deletingSnapshots.repositoryId === selected ? deletingSnapshots.ids : null;
    const displayedSnapshots = snapshotsFor === selected ? snapshots?.filter((snapshot) => !hiddenSnapshotIDs?.has(snapshot.id)) ?? null : null;
	const selectedRepository = repos?.find((repository) => repository.id === selected);
	const selectedEngineLabel = selectedRepository?.engine === "kopia" ? "Kopia" : selectedRepository?.engine === "restic" ? "Restic" : "native";
	const unmanagedSnapshotsTooltip = t("ui.restore.unmanagedSnapshotsHelp", { engine: selectedEngineLabel });
    const vaultBusy = error.trim().replace(/\s+/g, " ").toLowerCase() === "vault is busy with another operation";
    const availableDays = useMemo(() => new Set((displayedSnapshots ?? []).map((snapshot) => dateKey(snapshot.timestamp))), [displayedSnapshots]);
	// Not limited to the day the calendar filters by: the neighbouring backup is
	// often from another day.
	const compareGroups = useMemo(() => comparableSnapshots(displayedSnapshots ?? []), [displayedSnapshots]);
	const compareChoice = (snapshot: Snapshot): CompareChoice => snapshot.nativeRootType === "f" ? "kopiaFile"
		: (compareGroups.get(snapshot.compareGroup ?? "")?.length ?? 0) > 1 ? "ready" : "none";
	const dateFiltered = (displayedSnapshots ?? []).filter((snapshot) => !dateFilter || dateKey(snapshot.timestamp) === dateFilter);
	const managedSnapshots = dateFiltered.filter((snapshot) => snapshot.presentation === "managed");
	const unmanagedSnapshots = dateFiltered.filter((snapshot) => snapshot.presentation !== "managed");
	const managedPageCount = Math.max(1, Math.ceil(managedSnapshots.length / pageSize));
	const unmanagedPageCount = Math.max(1, Math.ceil(unmanagedSnapshots.length / pageSize));
	const safeManagedPage = Math.min(managedPage, managedPageCount - 1);
	const safeUnmanagedPage = Math.min(unmanagedPage, unmanagedPageCount - 1);
	const managedPageItems = managedSnapshots.slice(safeManagedPage * pageSize, (safeManagedPage + 1) * pageSize);
	const unmanagedPageItems = unmanagedSnapshots.slice(safeUnmanagedPage * pageSize, (safeUnmanagedPage + 1) * pageSize);

	const changePageSize = (value: number) => {
		if (!PAGE_SIZE_OPTIONS.includes(value as typeof PAGE_SIZE_OPTIONS[number])) return;
		setPageSize(value);
		setManagedPage(0);
		setUnmanagedPage(0);
		try {
			window.localStorage.setItem(PAGE_SIZE_STORAGE_KEY, String(value));
		} catch {
			// Browser-local persistence is optional when storage is unavailable.
		}
	};

    const snapshotGroups = (items: Snapshot[], presentation: "managed" | "unmanaged") => {
		const result: Array<{ key: string; snapshot: Snapshot; items: Snapshot[] }> = [];
        for (const snapshot of items) {
			const key = `${presentation}:${dateKey(snapshot.timestamp)}`;
            const current = result[result.length - 1];
            if (current?.key === key) current.items.push(snapshot);
			else result.push({ key, snapshot, items: [snapshot] });
        }
        return result;
	};
	const managedGroups = snapshotGroups(managedPageItems, "managed");
	const unmanagedGroups = snapshotGroups(unmanagedPageItems, "unmanaged");

    const firstDay = new Date(calendarMonth.getFullYear(), calendarMonth.getMonth(), 1);
    const daysInMonth = new Date(calendarMonth.getFullYear(), calendarMonth.getMonth() + 1, 0).getDate();
    const leading = (firstDay.getDay() + 6) % 7;
    const calendarCells = [
        ...Array.from({ length: leading }, () => null),
        ...Array.from({ length: daysInMonth }, (_, index) => index + 1),
    ];

    const pickDate = (day: number) => {
        const next = dateKey(new Date(calendarMonth.getFullYear(), calendarMonth.getMonth(), day));
        setDateFilter((current) => current === next ? "" : next);
        setManagedPage(0);
        setUnmanagedPage(0);
    };

    const clearDate = () => {
        setDateFilter("");
        setManagedPage(0);
        setUnmanagedPage(0);
    };

	const openBrowse = (snapshot: Snapshot, root: SnapshotRoot, path = "") => {
		cancelBrowse();
		const controller = new AbortController();
		const generation = ++browseGenerationRef.current;
		browseRequestRef.current = { controller, generation };
		setBrowsing({ snapshot, root });
        setBrowsePath(path);
        setEntries(null);
        setBrowseRaw("");
		setBrowseMore(noMoreBrowseEntries);
		listSnapshotFiles(selected, snapshot.id, root.nativeRootId, path, controller.signal)
            .then((result) => {
				if (browseGenerationRef.current !== generation || controller.signal.aborted) return;
				const page = result.entries ?? [];
                setEntries(page);
                setBrowseRaw(result.raw ?? "");
				setBrowseMore(browsePageState(result, 0, page.length));
            })
			.catch((reason: Error) => {
				if (browseGenerationRef.current !== generation || controller.signal.aborted || reason.name === "AbortError") return;
                setEntries([]);
				const problem = metadataCacheProblemOf(reason);
				if (problem) {
					setBrowsing(null);
					cacheFailed(selected, problem);
				} else toast("error", reason.message);
			})
			.finally(() => {
				if (browseRequestRef.current?.generation === generation) browseRequestRef.current = null;
			});
    };

	// The next page belongs to the folder on screen: navigating or closing bumps
	// the browse generation and aborts it, so a late page never lands in
	// another folder.
	const loadMoreBrowseEntries = () => {
		if (!browsing || !browseMore.hasMore || browseMore.loading || browseRequestRef.current) return;
		const controller = new AbortController();
		const generation = browseGenerationRef.current;
		const offset = browseMore.nextOffset;
		browseRequestRef.current = { controller, generation };
		setBrowseMore((current) => ({ ...current, loading: true }));
		listSnapshotFiles(selected, browsing.snapshot.id, browsing.root.nativeRootId, browsePath, controller.signal, offset)
			.then((result) => {
				if (browseGenerationRef.current !== generation || controller.signal.aborted) return;
				const page = result.entries ?? [];
				setEntries((current) => {
					const seen = new Set((current ?? []).map((entry) => entry.name));
					return [...(current ?? []), ...page.filter((entry) => !seen.has(entry.name))];
				});
				setBrowseMore(browsePageState(result, offset, page.length));
			})
			.catch((reason: Error) => {
				if (browseGenerationRef.current !== generation || controller.signal.aborted || reason.name === "AbortError") return;
				setBrowseMore((current) => ({ ...current, loading: false }));
				toast("error", reason.message);
			})
			.finally(() => {
				if (browseRequestRef.current?.generation === generation && browseRequestRef.current.controller === controller) browseRequestRef.current = null;
			});
	};

	const closeBrowse = () => {
		cancelBrowse();
		setBrowsing(null);
	};

	const openRestore = (snapshot: Snapshot, path = "", nativeRootId?: string) => {
        if (!selected) return;
		restoreReviewSession.current++;
		restoreSubmissionOwner.current = null;
		setRestoreBusy(false);
		setNameRefusalFolder(null);
		setReviewingRestore(false);
		setRestoring({ kind: "snapshot", repositoryId: selected, snapshot, path, nativeRootId });
        setRestoreTarget("");
        setConflictMode(defaultConflictMode(selectedRepository, engines));
    };

	const dismissRestore = () => {
		if (restoreSubmissionOwner.current?.session === restoreReviewSession.current) return false;
		restoreReviewSession.current++;
		restoreSubmissionOwner.current = null;
		setRestoreBusy(false);
		setNameRefusalFolder(null);
		setRestoring(null);
		return true;
	};

	const backToRestoreDestination = () => {
		setNameRefusalFolder(null);
		setReviewingRestore(false);
	};

	// The restore runs in the background once the backend has queued it. The
	// dialog closes and the dashboard opens the live log for the returned
	// operation, where it is followed and, if needed, cancelled (cold storage
	// included). Closing the browser does not stop it.
    const doRestore = async (choice = restoring) => {
        if (!choice) return;
		if (restoreSubmissionOwner.current) return;
        // Whitespace belongs to the chosen filesystem route. Trimming here would
        // submit a different destination from the one reviewed in the dialog.
        const targetPath = restoreTarget;
        if (!targetPath) {
            toast("error", t("ui.restore.chooseDestination"));
            return;
        }
		const owner = { session: restoreReviewSession.current, generation: ++restoreSubmissionGeneration.current };
		restoreSubmissionOwner.current = owner;
		const ownsSubmission = () => restoreReviewSession.current === owner.session &&
			restoreSubmissionGeneration.current === owner.generation && restoreSubmissionOwner.current === owner;
        setRestoreBusy(true);
		setNameRefusalFolder(null);
        try {
			const { operationId } = await restoreSnapshot({
				repositoryId: choice.repositoryId,
				snapshotId: choice.snapshot.id,
				path: choice.path,
				nativeRootId: choice.nativeRootId,
				targetPath,
				conflictMode,
				originalLocation: false,
			});
			if (!ownsSubmission()) return;
			setRestoring(null);
			navigate(`/?operation=${encodeURIComponent(operationId)}`);
        } catch (reason) {
			if (!ownsSubmission()) return;
			if (reason instanceof APIError && reason.code === RESTORE_SELECTION_NAME_INVALID) {
				setNameRefusalFolder(restorableContainingFolder(choice.path));
				return;
			}
			toast("error", (reason as Error).message);
        } finally {
			if (ownsSubmission()) {
				restoreSubmissionOwner.current = null;
				setRestoreBusy(false);
			}
        }
    };

	const openCompare = (snapshot: Snapshot) => {
		const group = compareGroups.get(snapshot.compareGroup ?? "");
		if (selected && group && group.length > 1) setComparing({ snapshot, group });
	};
	const comparingSnapshot = comparing?.snapshot;
	const comparingPathLabel = useCallback((path: string) => comparingSnapshot ? comparedPathLabel(comparingSnapshot, path) : path, [comparingSnapshot]);

	const openDelete = (snapshot: Snapshot) => {
		if (!selected) return;
		const review = { repositoryId: selected, snapshot, session: restoreReviewSession.current };
		deleteReviewOwner.current = { review };
		setDeleting(review);
	};

	// The snapshot rows are memoized (see SnapshotRow), so they get one
	// action object that never changes and always calls the current handlers.
	const snapshotRowHandlers = useRef<SnapshotRowActions | null>(null);
	useLayoutEffect(() => {
		snapshotRowHandlers.current = {
			browse: openBrowse, compare: openCompare, restore: openRestore, remove: openDelete,
			restoreFile: (snapshot, path) => openRestore(snapshot, path, snapshot.sourceRoots?.[0]?.nativeRootId),
		};
	});
	const snapshotRowActions = useMemo<SnapshotRowActions>(() => ({
		browse: (snapshot, root) => snapshotRowHandlers.current?.browse(snapshot, root),
		compare: (snapshot) => snapshotRowHandlers.current?.compare(snapshot),
		restoreFile: (snapshot, path) => snapshotRowHandlers.current?.restoreFile(snapshot, path),
		restore: (snapshot) => snapshotRowHandlers.current?.restore(snapshot),
		remove: (snapshot) => snapshotRowHandlers.current?.remove(snapshot),
	}), []);
	const dismissDelete = () => {
		deleteReviewOwner.current = null;
		setDeleting(null);
	};
	const removeDeletedSnapshot = useCallback((repositoryId: string, snapshotId: string) => {
		if (selectedRef.current === repositoryId) setSnapshots((current) => current?.filter((snapshot) => snapshot.id !== snapshotId) ?? current);
		snapshotSessionCacheRef.current.set(repositoryId,
			(snapshotSessionCacheRef.current.get(repositoryId) ?? []).filter((snapshot) => snapshot.id !== snapshotId));
	}, []);

	// followSnapshotDeletion reports a queued snapshot deletion once it
	// finishes: the success toast, or the reason it failed (the snapshot then
	// shows again because its deletion is no longer active). Completed with
	// issues means the native deletion itself succeeded, so it reads as deleted;
	// the dashboard carries the issue.
	const followSnapshotDeletion = useCallback((operationId: string) => {
		followTrackedOperation(operationId, async (operation) => {
			// Before anything awaits: the finished listeners run right after this
			// and recompute the hidden snapshots from the active operations.
			pendingSnapshotDeletions.current.delete(`${operation.repositoryId}\u0000${operation.title.replace(/^Delete snapshot: /, "")}`);
			if (operation.status === "success" || operation.status === "completed_with_issues") {
				toast("ok", t("ui.restore.snapshotDeleted"));
			} else {
				toast("error", await operationFailureReason(operation));
			}
		});
	}, [toast]);

	const refreshSnapshotDeletions = useCallback(async (repositoryId: string) => {
		if (!repositoryId) return;
		try {
			const operations = await getActiveOperations();
			if (selectedRef.current !== repositoryId) return;
			const active = activeSnapshotDeletions(operations, repositoryId);
			const pending = [...pendingSnapshotDeletions.current]
				.filter((key) => key.startsWith(`${repositoryId}\u0000`))
				.map((key) => key.slice(repositoryId.length + 1));
			setDeletingSnapshots({ repositoryId, ids: new Set([...active, ...pending]) });
			for (const operation of operations) {
				if (operation.kind === "delete" && operation.repositoryId === repositoryId &&
					(operation.status === "queued" || operation.status === "running")) followSnapshotDeletion(operation.id);
			}
		} catch {
			// Keep what is hidden now; the next refresh or finished operation corrects it.
		}
	}, [followSnapshotDeletion]);

	useEffect(() => {
		void refreshSnapshotDeletions(selected);
	}, [refreshSnapshotDeletions, selected]);

	useEffect(() => onTrackedOperationFinished((operation) => {
		if (operation.kind !== "delete") return;
		if (operation.status === "success" || operation.status === "completed_with_issues") {
			removeDeletedSnapshot(operation.repositoryId, operation.title.replace(/^Delete snapshot: /, ""));
		}
		void refreshSnapshotDeletions(selectedRef.current);
	}), [refreshSnapshotDeletions, removeDeletedSnapshot]);

	// Confirming closes the dialog at once and hides the snapshot. The deletion
	// itself waits for a busy vault in the background; a refused request shows
	// the snapshot again with the reason, unless the refusal is that a deletion
	// of it is already active.
	const confirmDelete = async () => {
		const owner = deleteReviewOwner.current;
		if (!owner) return;
		const review = owner.review;
		if (deleteReviewOwner.current !== owner || restoreReviewSession.current !== review.session ||
			selectedRef.current !== review.repositoryId) return;
		deleteReviewOwner.current = null;
		setDeleting(null);
		const key = `${review.repositoryId}\u0000${review.snapshot.id}`;
		pendingSnapshotDeletions.current.add(key);
		setDeletingSnapshots((current) => ({
			repositoryId: review.repositoryId,
			ids: new Set(current.repositoryId === review.repositoryId ? current.ids : []).add(review.snapshot.id),
		}));
		toast("info", t("ui.restore.snapshotBeingSentForDeletion"));
		try {
			const { operationId } = await deleteSnapshot(review.repositoryId, review.snapshot.id);
			// The snapshot stays in pendingSnapshotDeletions until this operation finishes.
			followSnapshotDeletion(operationId);
		} catch (reason) {
			pendingSnapshotDeletions.current.delete(key);
			// A deletion of this snapshot is already queued or running (another tab
			// or a stale page). Keep it hidden and follow that deletion by reading
			// the active deletions again, rather than showing the snapshot.
			if (reason instanceof APIError && reason.status === 409 && reason.code === "snapshot_deletion_active") {
				toast("error", reason.message);
				void refreshSnapshotDeletions(review.repositoryId);
				return;
			}
			setDeletingSnapshots((current) => {
				if (current.repositoryId !== review.repositoryId) return current;
				const ids = new Set(current.ids);
				ids.delete(review.snapshot.id);
				return { repositoryId: current.repositoryId, ids };
			});
			toast("error", (reason as Error).message);
		}
	};
	// The refused item's folder is restored instead, with the same destination
	// and overwrite choice.
	const restoreContainingFolder = () => {
		if (!restoring || !nameRefusalFolder) return;
		const folderChoice = { ...restoring, path: nameRefusalFolder, folder: true };
		setRestoring(folderChoice);
		void doRestore(folderChoice);
	};
	// Whole file-root Kopia restore addresses the target itself. The native root
	// header is a UI hint here; backend fresh discovery remains authoritative.
	const restoringFileRoot = restoring?.path === "" && restoring.snapshot.nativeRootType === "f" &&
		repos?.find((repo) => repo.id === restoring.repositoryId)?.engine === "kopia";

	const crumbs = browsePath.split("/").filter(Boolean);
	// Only the native source association can make an archive breadcrumb Windows-like.
	// Keep crumbs and click arguments untouched: display conversion is not navigation.
	const breadcrumbNativePath = browsing ? resticNativeAddress(browsing.root.path, browsePath) : "";
	const breadcrumbDisplayPath = browsing?.root.path === "/" && repos?.find((repo) => repo.id === selected)?.engine === "restic"
		? resticArchiveDisplayPath(breadcrumbNativePath, browsing.snapshot.source) : breadcrumbNativePath;
	const associatedWindowsBreadcrumb = breadcrumbDisplayPath !== breadcrumbNativePath;
	const browseSeparator = associatedWindowsBreadcrumb || browsing && isWindowsPath(browsing.root.path) ? "\\" : "/";
    const selectedDate = dateFilter ? new Date(`${dateFilter}T12:00:00`) : null;
	// Presentation only: breadcrumbs, navigation, and restore requests below
	// keep the native root and paths.
	const browsingJob = browsing ? managedSnapshotJob(browsing.snapshot, jobs) : undefined;
	// Names the folder on screen the way its last breadcrumb shows it.
	const lastCrumb = crumbs[crumbs.length - 1];
	const browseFolderLabel = !browsing ? ""
		: lastCrumb === undefined ? browsingJob ? browsingJob.name : displayPath(browsing.root.path) || "/"
		: associatedWindowsBreadcrumb && crumbs.length === 1 && !browsingJob ? `${lastCrumb}:` : lastCrumb;
	const comparingJob = comparing ? managedSnapshotJob(comparing.snapshot, jobs) : undefined;
	const restoringJob = restoring ? managedSnapshotJob(restoring.snapshot, jobs) : undefined;
	const restoringOriginalItems = restoring ? restoreOriginalItems(restoring, restoringJob) : [];
	const restoringOriginalLocations = restoringOriginalItems.length ? originalLocations(restoringOriginalItems) : undefined;
	const restoringEngine = restoring ? repos?.find((repo) => repo.id === restoring.repositoryId)?.engine ?? "" : "";
	const restoringConflictModes = restoring ? restoreCapability(repos?.find((repo) => repo.id === restoring.repositoryId), engines)?.conflictModes ?? [] : [];
	const restoringConflictMode = restoringConflictModes.find((mode) => mode.id === conflictMode);
	const review = restoring && reviewingRestore ? restoreReview(restoring, restoringJob, restoringEngine, restoreTarget, serverOS, readySnapshotIDs.has(restoring.snapshot.id)) : null;
	// The place the folder offered after a refused name would be restored to.
	const offeredFolder = restoring && nameRefusalFolder
		? restoreReview({ ...restoring, path: nameRefusalFolder, folder: true }, restoringJob, restoringEngine, restoreTarget, serverOS, readySnapshotIDs.has(restoring.snapshot.id)).rows[0] : undefined;
	// Browse for a whole file root picks a folder; the box then gets the
	// file's own name after it.
	const restoringFileName = restoringFileRoot && restoring
		? pathName(restoringJob ? jobCurrentSource(restoringJob) : snapshotSourcePaths(restoring.snapshot)[0] ?? "")
		: undefined;

    return (
        <div className="page restore-page">
            <header className="page-header simple">
                <h1 className="page-title">{t("ui.pages.restore.restore")}</h1>
                <p className="page-desc">{t("ui.pages.restore.find.the.snapshot.you.need.then.browse.or.restore.it")}</p>
            </header>

            {repos === null && (error
				? <div className="inline-error" role="alert">{error}</div>
				: <div className="inline-notice" role="status"><span className="spinner" /> {t("ui.pages.restore.loading.vaults")}</div>)}
            {repos !== null && repos.length === 0 && (
                <EmptyState icon="camera" title={t("ui.pages.restore.no.vaults.yet")}>
                    <p>{renderMessage("ui.restore.addVaultBeforeBrowsing", { link: <Link to="/protect">{t("ui.pages.restore.add.a.vault")}</Link> })}</p>
                </EmptyState>
            )}

            {(repos?.length ?? 0) > 0 && (
                <>
                    <div className="restore-controls">
                        <div className="vault-tabs" role="tablist" aria-label={t("ui.pages.restore.vaults")}>
                            {(repos ?? []).map((repo) => (
                                <button key={repo.id} role="tab" aria-selected={selected === repo.id} className={selected === repo.id ? "active" : ""} onClick={() => chooseVault(repo.id)}>{repo.name}</button>
                            ))}
                        </div>
                        {selected && <>
                            <span className="control-divider" />
	                            <button className={`btn date-filter${dateFilter ? " active" : ""}`} onClick={() => setCalendarOpen((open) => !open)}>
                                <Icon name="calendar" size={13} />
                                {selectedDate ? formatDisplayDate(selectedDate, { month: "short", day: "numeric", year: "numeric" }) : t("ui.restore.filterByDate")}
                            </button>
	                            {dateFilter && <button className="text-button clear-filter" onClick={clearDate}>{t("ui.pages.restore.clear")}</button>}
							<Tooltip content={SNAPSHOT_HISTORY_TOOLTIP()}><button className="btn" aria-label={t("ui.pages.restore.refresh.snapshot.history")} disabled={forcingMetadata || cache.problem !== null} onClick={forceRefresh}>
								{forcingMetadata && <span className="spinner" />}{t("ui.pages.restore.refresh.snapshot.history")}
							</button></Tooltip>
	                        </>}
                    </div>

                    {!selected && <EmptyState icon="vault" title={t("ui.pages.restore.choose.a.vault")}><p>{t("ui.pages.restore.select.a.vault.above.to.browse.its.snapshots")}</p></EmptyState>}

                    {selected && calendarOpen && (
                        <div className="calendar-popover">
                            <div className="calendar-header">
                                <button onClick={() => setCalendarMonth(new Date(calendarMonth.getFullYear(), calendarMonth.getMonth() - 1, 1))} aria-label={t("ui.pages.restore.previous.month")}>←</button>
                                <strong>{formatDisplayDate(calendarMonth, { month: "long", year: "numeric" })}</strong>
                                <button onClick={() => setCalendarMonth(new Date(calendarMonth.getFullYear(), calendarMonth.getMonth() + 1, 1))} aria-label={t("ui.pages.restore.next.month")}>→</button>
                            </div>
							<div className="calendar-weekdays">{[1, 2, 3, 4, 5, 6, 0].map((day) => <span key={day}>{formatDisplayDate(new Date(2024, 0, 7 + day), { weekday: "short" })}</span>)}</div>
                            <div className="calendar-grid">
                                {calendarCells.map((day, index) => {
                                    if (day === null) return <span key={`empty-${index}`} />;
                                    const key = dateKey(new Date(calendarMonth.getFullYear(), calendarMonth.getMonth(), day));
                                    const hasSnapshot = availableDays.has(key);
                                    const isSelected = key === dateFilter;
                                    return (
                                        <button key={key} disabled={!hasSnapshot} className={isSelected ? "selected" : ""} onClick={() => pickDate(day)}>
                                            {formatDisplayNumber(day)}{hasSnapshot && <span />}
                                        </button>
                                    );
                                })}
                            </div>
                            <div className="calendar-legend"><span />{t("ui.restore.daysWithSnapshots")}</div>
                        </div>
                    )}

			                    {selected && cache.problem && <>
									<MetadataCacheNotice repositoryId={selected} vaultName={selectedRepository?.name ?? ""} problem={cache.problem} failedRetries={cache.failedRetries} retrying={cacheRetrying} onRetry={retryCache} onReset={cacheReset} />
									<EmptyState icon="camera" title={t("ui.metadataCache.restoreUnavailableTitle")}><p>{t("ui.metadataCache.restoreUnavailableBody")}</p></EmptyState>
								</>}
			                    {selected && !cache.problem && <>
			                        {displayedSnapshots === null && <div className="inline-notice" role="status"><span className="spinner" /> {t("ui.pages.restore.preparing.backup.data")}</div>}
							{displayedSnapshots !== null && <MetadataIndexNotice active={metadataBusy} paused={metadataPaused} stage={metadataStage} completeHeaderListing={completeHeaderListing} state={metadataState} />}
							{metadataState?.repositoryFailed && <div className="inline-notice" role="status">{t("ui.restore.refreshFailedExistingAvailable")} <Tooltip content={SNAPSHOT_HISTORY_TOOLTIP()}><button className="btn" aria-label={t("ui.pages.restore.refresh.snapshot.history")} disabled={forcingMetadata} onClick={forceRefresh}>{t("ui.pages.restore.refresh.snapshot.history")}</button></Tooltip></div>}
							{metadataState?.headerValid && (metadataState.failedSnapshots ?? 0) > 0 && <div className="inline-notice" role="status">{t("ui.restore.contentsNotIndexed")} <button className="btn" disabled={metadataBusy} onClick={retryEntries}>{t("ui.pages.restore.retry")}</button></div>}
	                        {displayedSnapshots !== null && displayedSnapshots.length > 0 && error && (
	                            <div className="inline-notice" role="status">{error}</div>
	                        )}
	                        {displayedSnapshots !== null && displayedSnapshots.length === 0 && (
                            <EmptyState icon="camera" title={vaultBusy ? t("ui.restore.tryAgainLater") : t("ui.restore.noSnapshotsHere")}>
                                <p>{vaultBusy
                                    ? t("ui.pages.restore.vault.is.busy.with.another.operation.and.currently.cannot")
                                    : error || t("ui.pages.restore.run.a.backup.job.to.create.the.first.point")}</p>
                            </EmptyState>
                        )}
                        {displayedSnapshots !== null && displayedSnapshots.length > 0 && dateFiltered.length === 0 && (
                            <EmptyState icon="calendar" title={t("ui.pages.restore.no.snapshots.on.this.date")}><button className="btn" onClick={clearDate}>{t("ui.pages.restore.clear.date.filter")}</button></EmptyState>
                        )}

                        {displayedSnapshots !== null && <div className="snapshot-groups">
							{managedGroups.map((group) => (<div key={`${group.key}-${safeManagedPage}`}>
                                <section className="snapshot-day">
                                    <header><strong>{friendlyDate(group.snapshot.timestamp)}</strong><span>{fullDate(group.snapshot.timestamp)}</span></header>
                                    <div>
                                        <div className="snapshot-table-header">
											<span>{t("ui.pages.restore.computer")}</span>
                                            <span>{t("ui.pages.restore.time")}</span>
                                            <span>{t("ui.pages.restore.source")}</span>
                                            <span>{t("ui.pages.restore.size")}</span>
                                            <span className="snapshot-header-spacer" />
                                        </div>
                                        {group.items.map((snapshot) => (
											<SnapshotRow key={snapshot.id} snapshot={snapshot} job={managedSnapshotJob(snapshot, jobs)} ready={readySnapshotIDs.has(snapshot.id)} compare={compareChoice(snapshot)} actions={snapshotRowActions} />
                                        ))}
                                    </div>
                                </section>
							</div>))}
							{managedSnapshots.length > 0 && <PaginationControls
								label={t("ui.pages.restore.managed.snapshots")}
								total={managedSnapshots.length}
								defaultPageSize={PAGE_SIZE}
								page={safeManagedPage}
								pageSize={pageSize}
								pageSizeOptions={PAGE_SIZE_OPTIONS}
								onPage={setManagedPage}
								onPageSize={changePageSize}
							/>}
							{unmanagedSnapshots.length > 0 && <section className="restore-unmanaged-section" aria-labelledby="restore-unmanaged-heading">
								<div className="find-presentation-heading" id="restore-unmanaged-heading">
									<h2>{t("ui.pages.restore.snapshots.not.managed.by.replicaro")}</h2>
									<Tooltip content={unmanagedSnapshotsTooltip}><button type="button" className="icon-btn" aria-label={t("ui.pages.restore.about.snapshots.not.managed.by.replicaro")}><Icon name="info" size={16} /></button></Tooltip>
								</div>
								{unmanagedGroups.map((group) => (<div key={`${group.key}-${safeUnmanagedPage}`}>
									<section className="snapshot-day">
										<header><strong>{friendlyDate(group.snapshot.timestamp)}</strong><span>{fullDate(group.snapshot.timestamp)}</span></header>
										<div>
											<div className="snapshot-table-header"><span>{t("ui.pages.restore.computer")}</span><span>{t("ui.pages.restore.time")}</span><span>{t("ui.pages.restore.source")}</span><span>{t("ui.pages.restore.size")}</span><span className="snapshot-header-spacer" /></div>
											{group.items.map((snapshot) => <SnapshotRow key={snapshot.id} snapshot={snapshot} ready={readySnapshotIDs.has(snapshot.id)} compare={compareChoice(snapshot)} actions={snapshotRowActions} />)}
										</div>
									</section>
								</div>))}
								<PaginationControls label={t("ui.pages.restore.snapshots.not.managed.by.replicaro.2")} total={unmanagedSnapshots.length} defaultPageSize={PAGE_SIZE} page={safeUnmanagedPage} pageSize={pageSize} pageSizeOptions={PAGE_SIZE_OPTIONS} onPage={setUnmanagedPage} onPageSize={changePageSize} />
							</section>}
                        </div>}
                    </>}
                </>
            )}
			{deleting && <Modal title={t("ui.pages.restore.delete.snapshot")} onClose={dismissDelete}>
				<p>{t("ui.pages.restore.delete.this.snapshot.from.the.vault.deletion.cannot.be.undone")}</p>
				<p>{t("ui.pages.restore.physical.space.is.reclaimed.only.by.later.vault.maintenance")}</p>
				<div className="modal-footer"><button className="btn" onClick={dismissDelete}>{t("ui.pages.restore.cancel")}</button><button className="btn danger" onClick={() => void confirmDelete()}>{t("ui.pages.restore.delete")}</button></div>
			</Modal>}

            {browsing && (
                <Modal title={t("ui.pages.restore.snapshot")} wide onClose={closeBrowse}>
					{browsingJob
						? <Tooltip content={jobSourceTooltip(browsingJob)}><div className="snapshot-modal-meta mono" aria-label={snapshotMeta(browsing.snapshot, browsingJob)}>{snapshotMeta(browsing.snapshot, browsingJob)} · {snapshotShortID(browsing.snapshot)}</div></Tooltip>
						: <div className="snapshot-modal-meta mono">{snapshotMeta(browsing.snapshot)} · {snapshotShortID(browsing.snapshot)}</div>}
                    <div className="browse-crumbs">
						{browsingJob
							? <Tooltip content={jobSourceTooltip(browsingJob)}><button aria-label={browsingJob.name} onClick={() => openBrowse(browsing.snapshot, browsing.root, "")}><span className="job-source-name">{browsingJob.name}</span></button></Tooltip>
							: <button onClick={() => openBrowse(browsing.snapshot, browsing.root, "")}>{displayPath(browsing.root.path) || "/"}</button>}
						{crumbs.map((crumb, index) => <span key={`${crumb}-${index}`}>{associatedWindowsBreadcrumb && index === 0 && !browsingJob ? "" : browseSeparator}<button onClick={() => openBrowse(browsing.snapshot, browsing.root, crumbs.slice(0, index + 1).join("/"))}>{associatedWindowsBreadcrumb && index === 0 && !browsingJob ? `${crumb}:` : crumb}</button></span>)}
                    </div>
                    <div className="file-list">
						{browsePath && <button className="file-up" onClick={() => openBrowse(browsing.snapshot, browsing.root, crumbs.slice(0, -1).join("/"))}><Icon name="arrowUp" size={16} /><span>{t("ui.pages.restore.up.one.directory")}</span></button>}
                        {entries === null && <Loading />}
                        {entries !== null && entries.length === 0 && <p className="muted file-empty">{t("ui.pages.restore.this.directory.is.empty")}</p>}
						{/* A static ARIA table, so screen readers announce each cell's
						    column; it adds no keyboard model of its own, and Tab still
						    moves through the folder, Restore file and Download buttons. The
						    actions column has no visible header and is left out of the
						    header row for assistive technology. */}
						{entries !== null && entries.length > 0 && <div className="file-table" role="table">
							<div className="file-header" role="row">
								<span role="columnheader">{t("ui.restore.columnName")}</span>
								<span role="columnheader">{t("ui.restore.columnModified")}</span>
								<span role="columnheader">{t("ui.pages.restore.size")}</span>
								<span aria-hidden="true" />
							</div>
                        {entries.map((entry) => {
                            const childPath = browsePath ? `${browsePath}/${entry.name}` : entry.name;
							const nativePath = repos?.find((repo) => repo.id === selected)?.engine === "restic" ? resticNativeAddress(browsing.root.path, childPath) : childPath;
							const displayNative = browsing.root.path === "/" && repos?.find((repo) => repo.id === selected)?.engine === "restic"
								? resticArchiveDisplayPath(nativePath, browsing.snapshot.source) : nativePath;
							const displayName = displayNative !== nativePath && !childPath.includes("/") ? displayNative : entry.name;
							const restoreFile = <button className="restore-file" onClick={() => { openRestore(browsing.snapshot, childPath, browsing.root.nativeRootId); closeBrowse(); }}>{t("ui.pages.restore.restore.file")}</button>;
							// "Restore file | Download": Download is offered for a regular
							// file only (a symlink keeps "Restore file" alone) and never in a
							// Cold Storage vault; SnapshotEntry in types.ts says why. It names
							// the file the way the restore does: this backup, this native root
							// and the path under it.
							const downloadable = entry.regularFile && !selectedRepository?.coldStorage;
                            return (
                                <div key={childPath} role="row" title={browsingJob ? ltrIsolate(pathWithinJob(childPath, browsing.root.path)) : `${ltrIsolate(displayNative)}\n${t("ui.restore.backupSourceTooltip", { source: ltrIsolate(browsing.root.path) })}\n${t("ui.restore.snapshotPathTooltip", { path: ltrIsolate(nativePath) })}`} className={`file-row ${entry.isDir ? "folder" : "file"}`}>
									<span role="cell" className="file-name">
										<Icon name={entry.isDir ? "folder" : "file"} size={15} />
										{entry.isDir ? <button onClick={() => openBrowse(browsing.snapshot, browsing.root, childPath)}>{displayName}</button> : <span>{displayName}</span>}
									</span>
									<span role="cell" className="file-modified">{entryModified(entry.modified)}</span>
									<span role="cell" className="file-size">{entry.isDir ? "" : <bdi dir="ltr">{entry.size}</bdi>}</span>
									<div role="cell" className="file-actions">
										{!entry.isDir && !downloadable && restoreFile}
										{!entry.isDir && downloadable && <div className="file-row-actions">
											{restoreFile}
											<span className="file-row-actions-separator" aria-hidden="true">|</span>
											<FileDownloadButton
												className="restore-file"
												target={{ repositoryId: selected, snapshotId: browsing.snapshot.id, nativeRootId: browsing.root.nativeRootId, path: childPath }}
												label={t("ui.download.actionNamed", { name: displayName })}
											/>
										</div>}
									</div>
                                </div>
                            );
                        })}
						</div>}
						{browseMore.hasMore && <button type="button" className="btn browse-load-more" disabled={browseMore.loading} onClick={loadMoreBrowseEntries}>{browseMore.loading && <span className="spinner" />}{t("ui.fileHistory.loadMoreIn", { folder: ltrIsolate(browseFolderLabel) })}</button>}
                    </div>
                    <div className="modal-footer browse-footer">
						{/* While more pages remain, the loaded count isn't the folder total; the Load more button says more exist. */}
                        <span className="mono">{browseMore.hasMore ? "" : browseRaw ? t("ui.restore.itemCountListingLoaded", { count: entries?.length ?? 0 }) : t("ui.restore.itemCount", { count: entries?.length ?? 0 })}</span>
						<button className="btn primary" onClick={() => { openRestore(browsing.snapshot); closeBrowse(); }}>{t("ui.pages.restore.restore.entire.snapshot")}</button>
                    </div>
                </Modal>
            )}

			{/* Before the restore dialog, which opens on top of it: closing that
			    one returns to the comparison instead of running it again. */}
			{comparing && selectedRepository && <CompareBackupsDialog
				repositoryId={selectedRepository.id}
				engineName={selectedEngineLabel}
				vaultName={selectedRepository.name}
				title={t("ui.compare.subject", {
					source: comparingJob ? firstStrongIsolate(comparingJob.name) : ltrIsolate(snapshotSourceLabel(comparing.snapshot)),
					vault: firstStrongIsolate(selectedRepository.name),
				})}
				snapshots={comparing.group}
				snapshot={comparing.snapshot}
				downloads={!selectedRepository.coldStorage}
				pathLabel={comparingPathLabel}
				onRestoreFile={snapshotRowActions.restoreFile}
				onClose={() => setComparing(null)}
			/>}

            {restoring && !review && (
                <Modal key="destination" title={t("ui.pages.restore.restore.snapshot")} onClose={dismissRestore}>
					<fieldset className="modal-workflow-fields" disabled={restoreBusy}>
                    <><div className="snapshot-modal-id">{restoring.snapshot.id.slice(0, 12)}</div>{restoringJob
						? <Tooltip content={jobSourceTooltip(restoringJob)}><div className="snapshot-modal-meta mono" aria-label={snapshotMeta(restoring.snapshot, restoringJob)}>{snapshotMeta(restoring.snapshot, restoringJob)}</div></Tooltip>
						: <div className="snapshot-modal-meta mono">{snapshotMeta(restoring.snapshot)}</div>}</>
                    <div className="modal-section-label">{t("ui.pages.restore.restore.to")}</div>
					<label className="field">
						<span>{restoringFileRoot ? t("ui.pages.restore.destination.file") : t("ui.pages.restore.destination.folder")}</span>
						{restoringFileRoot
							? <DirectoryField value={restoreTarget} onChange={setRestoreTarget} ariaLabel={t("ui.pages.restore.destination.file")} originalLocations={restoringOriginalLocations} fileName={restoringFileName} />
							: <DirectoryField value={restoreTarget} onChange={setRestoreTarget} ariaLabel={t("ui.pages.restore.destination.folder")} placeholder={t("ui.pages.findfile.choose.a.new.or.existing.destination")} originalLocations={restoringOriginalLocations} />}
						{restoringFileRoot && <small>{t("ui.pages.restore.enter.the.full.destination.path.including.the.filename")}</small>}
                    </label>
                    {restoringConflictModes.length > 1 &&
						<label className="field restore-conflict-field"><span>{t("ui.pages.restore.should.existing.files.in.destination.be.overwritten")}</span><select value={conflictMode} onChange={(event) => setConflictMode(event.target.value)}>{restoringConflictModes.map((mode) => <option key={mode.id} value={mode.id}>{restoreConflictModeLabel(mode)}</option>)}</select></label>}
					</fieldset>
					<div className="modal-footer"><button className="btn" disabled={restoreBusy} onClick={dismissRestore}>{t("ui.pages.restore.cancel")}</button><button className="btn primary" disabled={restoreBusy || !restoreTarget} onClick={() => setReviewingRestore(true)}><Icon name="restore" size={14} />{t("ui.pages.restore.restore")}</button></div>
                </Modal>
            )}
			{/* A dialog of its own (its key), so the focus moves into it as it
			    does for every dialog that opens. */}
			{restoring && review && <Modal key="review" title={t("ui.pages.findfile.review.restore")} wide onClose={dismissRestore}>
				<div className="restore-review-id">{restoring.snapshot.id.slice(0, 12)}</div>
				<div className="snapshot-modal-meta mono">{takenLine(restoring.snapshot)}</div>
				{review.severalSources && <p className="muted modal-intro">{t("ui.restore.severalSourcesKeepPaths")}</p>}
				{review.layoutMayDiffer && <p className="muted modal-intro">{t("ui.restore.layoutMayDiffer")}</p>}
				<div className="find-confirm-list">{review.rows.map((row, index) => <div className="find-confirm-row" key={index}><Icon name={row.isDir ? "folder" : "file"} size={15} /><span><strong className="find-confirm-source"><bdi dir="ltr">{row.source}</bdi></strong><RestoredToLine to={row.to} /></span></div>)}</div>
				{restoringConflictModes.length > 1 && restoringConflictMode && <p className="muted restore-review-overwrite">{t("ui.pages.findfile.should.existing.files.be.overwritten")} <strong>{restoreConflictModeLabel(restoringConflictMode)}</strong></p>}
				{nameRefusalFolder !== null && <div className="inline-error" role="alert">{t("ui.restore.selectionNameInvalid")}{offeredFolder && <> <button type="button" className="btn" disabled={restoreBusy} onClick={restoreContainingFolder}>{t("ui.restore.restoreContainingFolder")}</button> <strong className="mono"><bdi dir="ltr">/{nameRefusalFolder}</bdi></strong><RestoredToLine to={offeredFolder.to} /></>}</div>}
				{/* The second click of a double-click on the first step's Restore can
				    land on this button; it must not confirm what nobody has read. */}
				<div className="modal-footer"><button className="btn" disabled={restoreBusy} onClick={backToRestoreDestination}>{t("ui.findFile.back")}</button><button className="btn primary" disabled={restoreBusy} onClick={(event) => { if (event.detail < 2) void doRestore(); }}>{restoreBusy && <span className="spinner" />}<Icon name="restore" size={14} />{t("ui.pages.restore.restore")}</button></div>
			</Modal>}
        </div>
    );
}
