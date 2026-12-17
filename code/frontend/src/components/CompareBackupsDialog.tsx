import { memo, useDeferredValue, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";

import { formatDisplayDateTime, formatDisplayNumber, renderMessage, t } from "../i18n";
import { APIError, compareSnapshots } from "../services/api";
import type { BackupComparisonRow, BackupComparisonSide } from "../services/api";
import { firstStrongIsolate } from "../services/rcloneRemote";
import type { Snapshot } from "../types";
import { FileDownloadButton } from "./FileDownloadButton";
import { Icon, Modal, parseTime } from "./ui";

// A comparison can have a hundred thousand rows. All of them are here (the
// counts and the filter cover everything), but only this many more are drawn
// at a time: drawing them all would freeze the page.
const ROWS_PER_STEP = 200;

const dateTimeFields = { month: "short", day: "numeric", year: "numeric", hour: "2-digit", minute: "2-digit" } as const;

function backupTime(snapshot: Snapshot) {
	const date = parseTime(snapshot.timestamp);
	return date ? formatDisplayDateTime(date, dateTimeFields) : snapshot.id.slice(0, 12);
}

// When each side of a row was modified. Two different times in the same minute
// would read the same, so then both get their seconds.
function modifiedTimes({ older, newer }: BackupComparisonRow) {
	const read = (side?: BackupComparisonSide, seconds?: { second: "2-digit" }) =>
		side?.modified ? formatDisplayDateTime(new Date(side.modified * 1000), { ...dateTimeFields, ...seconds }) : "";
	const seconds = older?.modified !== newer?.modified && read(older) === read(newer) ? { second: "2-digit" } as const : undefined;
	return { older: read(older, seconds), newer: read(newer, seconds) };
}

// The permissions as "rw-r--r--". Both engines put the item's type in front;
// the letters for a plain file and a folder say nothing new here, others
// (setuid, sticky) are part of what changed and stay.
const permissions = (mode: string) => mode.replace(/^[-d]/, "");

const changeLabels: Record<BackupComparisonRow["change"], () => string> = {
	added: () => t("ui.compare.added"),
	removed: () => t("ui.compare.removed"),
	changed: () => t("ui.compare.changed"),
	date: () => t("ui.compare.dateChanged"),
	permissions: () => t("ui.compare.permissionsChanged"),
	dateAndPermissions: () => t("ui.compare.dateAndPermissionsChanged"),
};

type ChangeFilter = "all" | "added" | "removed" | "changed" | "metadata";
const changeFilters: Array<{ value: ChangeFilter; label: () => string }> = [
	{ value: "all", label: () => t("ui.timeline.all") },
	{ value: "added", label: () => t("ui.compare.added") },
	{ value: "removed", label: () => t("ui.compare.removed") },
	{ value: "changed", label: () => t("ui.compare.changed") },
	{ value: "metadata", label: () => t("ui.compare.filterDateOrPermissions") },
];

function filterOf(change: BackupComparisonRow["change"]): ChangeFilter {
	return change === "added" || change === "removed" || change === "changed" ? change : "metadata";
}

export interface CompareBackupsDialogProps {
	repositoryId: string;
	// The engine's and the vault's name as the failure text shows them.
	engineName: string;
	vaultName: string;
	// What the backups are of, and where: "Documents on Office NAS".
	title: string;
	// Every backup that can be compared with the chosen one, itself included,
	// newest first; at least two.
	snapshots: Snapshot[];
	snapshot: Snapshot;
	// Cold Storage vaults have no download.
	downloads: boolean;
	// How a path in the backup is shown.
	pathLabel: (path: string) => string;
	onRestoreFile: (snapshot: Snapshot, path: string) => void;
	onClose: () => void;
}

// CompareBackupsDialog compares two backups of the same source with the
// engine's own diff. The comparison belongs to the open dialog: it starts when
// the dialog opens or another backup is picked, and choosing another backup,
// Cancel and Close all end it on the server too.
export function CompareBackupsDialog({ title, snapshots, snapshot, onClose, ...shared }: CompareBackupsDialogProps) {
	// Positions in snapshots, so the older backup has the larger one. The
	// chosen backup is compared with the one before it, or the one after it
	// when it is the oldest.
	const [pair, setPair] = useState(() => {
		const index = Math.max(0, snapshots.findIndex((item) => item.id === snapshot.id));
		return index + 1 < snapshots.length ? { older: index + 1, newer: index } : { older: index, newer: index - 1 };
	});
	const labels = useMemo(() => {
		const times = snapshots.map(backupTime);
		// Two backups in the same minute are told apart by their ID.
		return times.map((time, index) => times.indexOf(time) === times.lastIndexOf(time) ? time : `${time} · ${snapshots[index].id.slice(0, 8)}`);
	}, [snapshots]);
	const last = snapshots.length - 1;
	// The engines are always asked for the way from the older backup to the
	// newer one. Picking a backup on the wrong side of the other one moves the
	// other one next to it.
	const pickOlder = (older: number) => setPair((current) => ({ older, newer: Math.min(current.newer, older - 1) }));
	const pickNewer = (newer: number) => setPair((current) => ({ older: Math.max(current.older, newer + 1), newer }));

	return <Modal title={t("ui.compare.title")} wide onClose={onClose}>
		<div className="compare-dialog">
			<p className="compare-subject">{title}</p>
			<div className="compare-pickers">
				<label className="field"><span>{t("ui.compare.olderBackup")}</span>
					<select value={pair.older} onChange={(event) => pickOlder(Number(event.target.value))}>
						{labels.map((label, index) => index > 0 && <option key={snapshots[index].id} value={index}>{label}</option>)}
					</select>
				</label>
				<label className="field"><span>{t("ui.compare.newerBackup")}</span>
					<select value={pair.newer} onChange={(event) => pickNewer(Number(event.target.value))}>
						{labels.map((label, index) => index < last && <option key={snapshots[index].id} value={index}>{label}</option>)}
					</select>
				</label>
			</div>
			<Comparison {...shared} older={snapshots[pair.older]} newer={snapshots[pair.newer]} onCancel={onClose} />
		</div>
	</Modal>;
}

type ComparisonProps = Omit<CompareBackupsDialogProps, "title" | "snapshots" | "snapshot" | "onClose"> & {
	older: Snapshot;
	newer: Snapshot;
};

interface ComparisonFailure {
	title?: string;
	text?: string;
}

// What the page shows for a comparison that gave no result. The backend never
// sends the engine's own error text, only that the engine failed.
function failureText(reason: unknown, engineName: string, vaultName: string): ComparisonFailure {
	switch (reason instanceof APIError ? reason.code : undefined) {
		case "vault_busy": return { text: t("ui.compare.vaultBusy") };
		case "metadata_not_ready": return { text: t("ui.restore.metadataNotReady") };
		case "vault_being_removed": return { text: t("ui.protect.vaultBeingRemoved") };
		case "compare_failed": return { title: t("ui.compare.failed"), text: t("ui.compare.engineError", { engine: engineName }) };
		case "vault_unavailable": return { title: t("ui.compare.failed"), text: t("ui.jobStatus.vaultUnavailable") };
		case "vault_reconnect_required": return { title: t("ui.compare.failed"), text: t("notifications.message.vaultReconnectRequired", { vaultName: firstStrongIsolate(vaultName) }) };
	}
	const { message = "" } = (reason ?? {}) as Partial<Error>;
	// The remaining refusals come with the server's own English text, which is
	// for API clients: those show the title alone. What request() words itself
	// (no connection, an answer that isn't Replicaro's such as a proxy's 504,
	// a cache that can't be used) is in the page's language.
	const translated = !(reason instanceof APIError) || reason.code?.startsWith("metadata_cache_") ||
		message === t("ui.app.requestFailed", { status: String(reason.status) });
	return { title: t("ui.compare.failed"), text: translated ? firstStrongIsolate(message) : undefined };
}

// The counts of each kind of change, "all" included.
function changeCounts(rows: BackupComparisonRow[]) {
	const result: Record<ChangeFilter, number> = { all: rows.length, added: 0, removed: 0, changed: 0, metadata: 0 };
	for (const row of rows) result[filterOf(row.change)]++;
	return result;
}

// Comparison runs one comparison at a time: another pair of backups or another
// attempt ends the request before it and goes back to the waiting state.
//
// The status region is the same element in every state: screen readers announce
// what changes in a region they already know, and often not one that appears
// together with its text. For a list it holds the filters' counts, unseen.
function Comparison({ older, newer, onCancel, ...shared }: ComparisonProps & { onCancel: () => void }) {
	const [attempt, setAttempt] = useState(0);
	const [answer, setAnswer] = useState<{ comparison?: string; rows?: BackupComparisonRow[]; failure?: ComparisonFailure }>({});
	const box = useRef<HTMLDivElement>(null);
	const keepFocus = useRef(false);
	const { repositoryId, engineName, vaultName } = shared;
	// The answer names its comparison, so that the first render with another pair
	// already shows the waiting state. The effect below clears the answer only
	// after that render, which would draw all the old rows again first: more than
	// a second for a couple of thousand of them.
	const comparison = `${older.id} ${newer.id} ${attempt}`;
	const { rows, failure }: typeof answer = answer.comparison === comparison ? answer : {};
	// A result replaces the Cancel button. When that has the focus, the focus goes
	// to the first control of the result instead of being lost to the page behind
	// the dialog. "No differences found" has no control, so there it is the
	// dialog's Close button: the dialog keeps Tab inside only while the focus is
	// on one of its controls.
	useLayoutEffect(() => {
		if (!keepFocus.current) return;
		keepFocus.current = false;
		(box.current?.querySelector<HTMLElement>("button:not(:disabled)") ??
			box.current?.closest(".modal")?.querySelector<HTMLElement>(".modal-close"))?.focus();
	}, [answer]);
	useEffect(() => {
		const controller = new AbortController();
		const finish = (result: typeof answer) => {
			if (controller.signal.aborted) return;
			keepFocus.current = Boolean(box.current?.contains(document.activeElement));
			setAnswer({ ...result, comparison });
		};
		compareSnapshots({ repositoryId, olderSnapshotId: older.id, newerSnapshotId: newer.id }, controller.signal)
			.then((result) => finish({ rows: result.changes }), (reason) => finish({ failure: failureText(reason, engineName, vaultName) }));
		return () => {
			controller.abort();
			setAnswer({});
		};
	}, [comparison, engineName, newer.id, older.id, repositoryId, vaultName]);

	// A source that is a file has one row, with an empty path.
	const file = rows?.length === 1 && rows[0].path === "" ? rows[0] : undefined;
	return <div ref={box} className="compare-result">
		<div role="status">
			{failure ? <div className="compare-state">
				{failure.title && <strong>{failure.title}</strong>}
				{failure.text && <p>{failure.text}</p>}
				<button type="button" className="btn primary" onClick={() => setAttempt(attempt + 1)}>{t("ui.protect.vaultSizeTryAgain")}</button>
			</div> : !rows ? <div className="compare-state">
				<strong><span className="spinner" aria-hidden="true" /> {t("ui.compare.running")}</strong>
				<p>{t("ui.compare.runningHelp")}</p>
				{/* Cancel appears where "Try again" was, so the second click of a
				    double-click on that button lands here. It must not close the dialog
				    and end the comparison that the first click has just started. */}
				<button type="button" className="btn" onClick={(event) => { if (event.detail < 2) onCancel(); }}>{t("ui.pages.restore.cancel")}</button>
			</div> : rows.length === 0 ? <div className="compare-state">
				<strong>{t("ui.compare.noDifferences")}</strong>
				<p>{t("ui.compare.noDifferencesHelp")}</p>
			</div> : file ? <FileSummary change={file.change} /> : <ChangeSummary rows={rows} />}
		</div>
		{file && <FileComparison {...shared} row={file} older={older} newer={newer} />}
		{rows && rows.length > 0 && !file && <ComparisonTable {...shared} rows={rows} older={older} newer={newer} />}
	</div>;
}

function ChangeSummary({ rows }: { rows: BackupComparisonRow[] }) {
	const counts = changeCounts(rows);
	return <ul className="compare-summary">
		{changeFilters.map(({ value, label }) => counts[value] > 0 && <li key={value}>{label()} {formatDisplayNumber(counts[value])}</li>)}
	</ul>;
}

function FileSummary({ change: kind }: { change: BackupComparisonRow["change"] }) {
	const change = <strong key="change" className={`compare-change ${filterOf(kind)}`}>{changeLabels[kind]()}</strong>;
	return <p className="compare-file-summary">{filterOf(kind) === "metadata"
		? renderMessage("ui.compare.fileSameContents", { change })
		: renderMessage("ui.compare.fileDiffers", { change })}</p>;
}

function FileComparison({ row, older, newer, ...shared }: ComparisonProps & { row: BackupComparisonRow }) {
	const modified = modifiedTimes(row);
	return <div className="compare-cards">
		{([[t("ui.compare.olderBackup"), older, row.older, modified.older], [t("ui.compare.newerBackup"), newer, row.newer, modified.newer]] as const).map(([label, snapshot, side, date]) =>
			<section key={label} aria-label={label} className="compare-card">
				<span className="compare-card-label">{label}</span>
				{side && <>
					<strong>{side.isDir ? t("ui.findFile.folderType") : <bdi dir="ltr">{side.size}</bdi>}{side.mode && <> · <bdi dir="ltr">{permissions(side.mode)}</bdi></>}</strong>
					{date && <span>{t("ui.compare.modified", { date })}</span>}
					<SideActions {...shared} snapshot={snapshot} side={side} path="" />
				</>}
			</section>)}
	</div>;
}

function ComparisonTable({ rows, ...shared }: ComparisonProps & { rows: BackupComparisonRow[] }) {
	const [filter, setFilter] = useState<ChangeFilter>("all");
	const [name, setName] = useState("");
	const [shown, setShown] = useState(ROWS_PER_STEP);
	const { pathLabel } = shared;
	// Filtering a very long list takes longer than a key press. Deferring it
	// keeps the box itself immediate.
	const wanted = useDeferredValue(name).normalize("NFC").toLowerCase();
	const searchable = useMemo(() => rows.map((row) => pathLabel(row.path).normalize("NFC").toLowerCase()), [pathLabel, rows]);
	const counts = useMemo(() => changeCounts(rows), [rows]);
	const matching = useMemo(() => rows.filter((row, index) => (filter === "all" || filterOf(row.change) === filter) &&
		(!wanted || searchable[index].includes(wanted))), [filter, rows, searchable, wanted]);
	const visible = matching.slice(0, shown);

	return <>
		<div className="compare-filters">
			<div className="filter-pills" role="group" aria-label={t("ui.compare.columnChange")}>
				{changeFilters.map(({ value, label }) => <button type="button" key={value} className={filter === value ? "active" : ""} aria-pressed={filter === value}
					onClick={() => { setFilter(value); setShown(ROWS_PER_STEP); }}>{label()} {formatDisplayNumber(counts[value])}</button>)}
			</div>
			<input type="search" value={name} placeholder={t("ui.compare.filterByName")} aria-label={t("ui.compare.filterByName")} autoComplete="off" spellCheck={false}
				onChange={(event) => { setName(event.target.value); setShown(ROWS_PER_STEP); }} />
		</div>
		{visible.length === 0
			? <p className="compare-no-matches" role="status">{t("ui.compare.noMatches")}</p>
			: <div className="compare-table" role="table" aria-label={t("ui.compare.title")} aria-rowcount={matching.length + 1}>
				<div className="compare-header" role="row">
					<span role="columnheader">{t("ui.compare.columnChange")}</span>
					<span role="columnheader">{t("ui.restore.columnName")}</span>
					<span role="columnheader">{t("ui.compare.olderBackup")}</span>
					<span role="columnheader">{t("ui.compare.newerBackup")}</span>
				</div>
				{visible.map((row) => <ComparisonRow key={row.path} row={row} {...shared} />)}
			</div>}
		{matching.length > shown && <button type="button" className="btn compare-show-more" onClick={() => setShown((current) => current + ROWS_PER_STEP)}>
			{t("ui.compare.showMore", { shown, total: matching.length })}
		</button>}
		<p className="compare-note">{t("ui.compare.renameNote")}</p>
	</>;
}

// Memoized because every key press in the filter renders the table again.
const ComparisonRow = memo(function ComparisonRow({ row, older, newer, ...shared }: ComparisonProps & { row: BackupComparisonRow }) {
	const folder = Boolean((row.newer ?? row.older)?.isDir);
	const modified = modifiedTimes(row);
	return <div className="compare-row" role="row">
		<span role="cell" className={`compare-change ${filterOf(row.change)}`}>{changeLabels[row.change]()}</span>
		<span role="cell" className={`file-name${folder ? " folder" : ""}`}><Icon name={folder ? "folder" : "file"} size={15} /><span>{shared.pathLabel(row.path)}</span></span>
		<ComparisonCell {...shared} label={t("ui.compare.olderBackup")} snapshot={older} side={row.older} modified={modified.older} path={row.path} />
		<ComparisonCell {...shared} label={t("ui.compare.newerBackup")} snapshot={newer} side={row.newer} modified={modified.newer} path={row.path} />
	</div>;
});

type SideProps = Omit<ComparisonProps, "older" | "newer"> & { snapshot: Snapshot; side: BackupComparisonSide; path: string };

// On a narrow screen the column headers are gone and each side names itself.
function ComparisonCell({ label, side, modified, ...props }: Omit<SideProps, "side"> & { label: string; side?: BackupComparisonSide; modified: string }) {
	return <div role="cell" className="compare-side">
		<span className="compare-side-label" aria-hidden="true">{label}</span>
		{!side ? <span className="compare-missing">{t("ui.compare.notInBackup")}</span> : <>
			<span className="compare-size">{side.isDir ? t("ui.findFile.folderType") : <bdi dir="ltr">{side.size}</bdi>}{side.mode && <> · <bdi dir="ltr">{permissions(side.mode)}</bdi></>}</span>
			{modified && <span className="compare-date">{modified}</span>}
			<SideActions {...props} side={side} />
		</>}
	</div>;
}

// "Restore file | Download" for a regular file, as while browsing a backup.
function SideActions({ repositoryId, downloads, pathLabel, onRestoreFile, snapshot, side, path }: SideProps) {
	if (!side.file) return null;
	return <div className="file-row-actions">
		<button type="button" className="restore-file" onClick={() => onRestoreFile(snapshot, path)}>{t("ui.pages.restore.restore.file")}</button>
		{downloads && <>
			<span className="file-row-actions-separator" aria-hidden="true">|</span>
			<FileDownloadButton
				className="restore-file"
				target={{ repositoryId, snapshotId: snapshot.id, nativeRootId: snapshot.sourceRoots?.[0]?.nativeRootId ?? "", path }}
				label={t("ui.download.actionNamed", { name: path === "" ? pathLabel(path) : path.slice(path.lastIndexOf("/") + 1) })}
			/>
		</>}
	</div>;
}
