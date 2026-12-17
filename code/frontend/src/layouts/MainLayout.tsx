import { t } from "../i18n";
import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import type { ReactNode } from "react";
import { flushSync } from "react-dom";
import { Link, NavLink, Outlet, useLocation } from "react-router-dom";

import { getAppUpdateStatus, getEngineInfo, getJobs, openAppUpdateDownload, runJob, skipAppUpdateVersion } from "../services/api";
import { BackupRunPicker } from "../components/BackupRunPicker";
import { backupTargetIsActive, manualRunNotice } from "../services/backupJobs";
import { jobCurrentSource } from "../jobSourceDisplay";
import { displayPath } from "../nativePathDisplay";
import { Icon, Modal, Tooltip, useToast } from "../components/ui";
import type { AppUpdateStatus, BackupJob, EngineInfo } from "../types";

const navItems = [
    { to: "/", label: () => t("ui.navigation.dashboard"), end: true },
    { to: "/protect", label: () => t("ui.navigation.protect") },
    { to: "/restore", label: () => t("ui.navigation.restore"), restore: true },
    { to: "/file-history", label: () => t("ui.navigation.fileHistory") },
];

type RunDialog = "backup" | null;

// Tells whether the header's links and buttons still fit on one row beside the
// logo. When they don't, the layout shows them in a single menu button instead.
//
// This is measured rather than done with a media query because the width the
// row needs depends on the language and the font: the French header needs about
// 400 pixels more than the Chinese one, so any fixed width folds the header too
// early in one language or lets the labels overlap in another.
//
// The folded row stays in the page, invisible but laid out exactly as before
// (see .topbar-row.folded in index.css), and the menu button takes no room
// from it. Keep it that way. It means the same boxes are measured whether the
// header is folded or not, so folding can't change the answer and the header
// can't flip back and forth at the threshold. It also means a font that
// finishes loading, or new labels, are noticed while the header is folded.
function useFoldedRow() {
    const rowRef = useRef<HTMLDivElement>(null);
    const [folded, setFolded] = useState(false);
    useLayoutEffect(() => {
        const row = rowRef.current;
        if (!row) return;
        const parts = Array.from(row.children);
        // The parts don't shrink, so when there is too little room one of them
        // sticks out of the row: on the right, or on the left in a
        // right-to-left language. Half a pixel allows for rounding.
        const measure = () => {
            const room = row.getBoundingClientRect();
            setFolded(parts.some((part) => {
                const box = part.getBoundingClientRect();
                return box.left < room.left - 0.5 || box.right > room.right + 0.5;
            }));
        };
        measure();
        // The links' part fills the space that is left over, so its size (or
        // the row's) changes whenever the row starts or stops fitting. The
        // observer runs before the browser paints; flushSync applies the
        // result in that same frame instead of showing one with the labels
        // overlapping.
        const observer = new ResizeObserver(() => flushSync(measure));
        [row, ...parts].forEach((element) => observer.observe(element));
        return () => observer.disconnect();
    }, []);
    return { rowRef, folded };
}

// The button that stands in for the header's links and buttons when they don't
// fit. It is a plain show/hide button with ordinary links after it in the tab
// order, not an ARIA "menu", which would need its own arrow-key handling.
function HeaderMenu({ healthy, children }: { healthy: boolean; children: ReactNode }) {
    const panelId = useId();
    const location = useLocation();
    const rootRef = useRef<HTMLDivElement>(null);
    const buttonRef = useRef<HTMLButtonElement>(null);
    // The menu is open only for the page view it was opened on, so every
    // navigation closes it, including Back and the ones that go through the
    // System page's "Save changes?" dialog, which keeps the click from us.
    const [openOn, setOpenOn] = useState<string | null>(null);
    const open = openOn === location.key;

    // After a navigation the page it was opened on is forgotten as well.
    // Otherwise the menu would open by itself when Back or Forward returns to
    // that page. The focused link may have gone with the menu: the "Save
    // changes?" dialog gives focus back to it just before the page changes.
    // Then focus goes to the button, unless something else already has it.
    useEffect(() => {
        if (openOn === null || open) return;
        // One extra render per navigation with the menu open; the panel is
        // already gone in the first one.
        // eslint-disable-next-line react-hooks/set-state-in-effect
        setOpenOn(null);
        if (document.activeElement === document.body) buttonRef.current?.focus();
    }, [openOn, open]);

    // Focus goes to the button before the panel disappears. Besides keeping
    // the keyboard position, it gives the "Run backups now" dialog something
    // that still exists to return focus to.
    const closeToButton = () => {
        setOpenOn(null);
        buttonRef.current?.focus();
    };

    useEffect(() => {
        if (!open) return;
        // A press in a dialog is not a press outside the menu: when the dialog
        // closes, it returns focus to the link it was opened from, so that link
        // has to stay. A press on the backdrop around the dialog does count as
        // outside. It closes the dialog and leaves focus on the page, where the
        // menu wouldn't hear Escape any more, so the menu closes with it.
        const closeOutside = (event: PointerEvent) => {
            const target = event.target as Element;
            if (!rootRef.current?.contains(target) && !target.closest("[role='dialog']")) setOpenOn(null);
        };
        document.addEventListener("pointerdown", closeOutside, true);
        return () => document.removeEventListener("pointerdown", closeOutside, true);
    }, [open]);

    return <div ref={rootRef} className="topbar-menu"
        onKeyDown={(event) => { if (open && event.key === "Escape") closeToButton(); }}
        onBlur={(event) => {
            // Tabbing on into the page closes the menu so it doesn't cover
            // what has focus. A dialog opening over it doesn't: the dialog
            // returns focus to the link it was opened from.
            const next = event.relatedTarget;
            if (next && !event.currentTarget.contains(next) && !next.closest("[role='dialog']")) setOpenOn(null);
        }}>
        <button ref={buttonRef} type="button" className="btn topbar-menu-button" aria-expanded={open} aria-controls={open ? panelId : undefined}
            onClick={() => {
                // Safari doesn't focus a clicked button, and Escape is only
                // heard while focus is in the menu.
                buttonRef.current?.focus();
                setOpenOn(open ? null : location.key);
            }}>
            <span className={`engine-dot${healthy ? " ok" : ""}`} />{t("ui.navigation.menu")}<Icon name="menu" size={15} />
        </button>
        {/* tabIndex keeps focus, and with it Escape, in the menu when the
            space between the links is clicked. */}
        {open && <div id={panelId} className="topbar-menu-panel" tabIndex={-1}
            onClick={(event) => { if ((event.target as Element).closest("a, button")) closeToButton(); }}>
            {children}
        </div>}
    </div>;
}

export interface AppUpdateOutletContext {
    presentManualUpdateResult: (status: AppUpdateStatus) => void;
    dismissUpdateVersion: (version: string) => void;
}

export default function MainLayout() {
    const toast = useToast();
    const location = useLocation();
    const [engine, setEngine] = useState<EngineInfo | null>(null);
    const [jobs, setJobs] = useState<BackupJob[]>([]);
    const [runDialog, setRunDialog] = useState<RunDialog>(null);
    const [selectedJobID, setSelectedJobID] = useState("");
    const [runningSelection, setRunningSelection] = useState("");
    const [runPending, setRunPending] = useState(false);
    const [updateStatus, setUpdateStatus] = useState<AppUpdateStatus | null>(null);
    const [dismissedUpdateVersion, setDismissedUpdateVersion] = useState<string | null>(null);
    const [otherModalOpen, setOtherModalOpen] = useState(false);
    const { rowRef, folded } = useFoldedRow();
    const runSession = useRef(0);
    const runGeneration = useRef(0);
    const runOwner = useRef<{ session: number; generation: number } | null>(null);

    useLayoutEffect(() => {
        // Explicit section links keep their page-owned anchor navigation.
        if (!location.hash) window.scrollTo({ top: 0, left: 0, behavior: "instant" });
    }, [location.pathname, location.hash]);

    useEffect(() => {
        let active = true;
        const loadInitial = () => {
            void Promise.all([getEngineInfo(), getJobs()])
            .then(([info, nextJobs]) => {
                if (!active) return;
                setEngine(info);
                setJobs(nextJobs);
            })
            .catch(() => active && setEngine(null));
            void getAppUpdateStatus().then((status) => {
                if (active) setUpdateStatus(status);
            }).catch(() => undefined);
        };
        const refreshJobs = () => {
            if (document.visibilityState === "hidden") return;
            void getJobs().then((nextJobs) => active && setJobs(nextJobs)).catch(() => undefined);
            void getAppUpdateStatus().then((status) => active && setUpdateStatus(status)).catch(() => undefined);
        };
        loadInitial();
        const timer = window.setInterval(refreshJobs, 30000);
        return () => { active = false; window.clearInterval(timer); };
    }, []);

    useEffect(() => () => {
        runSession.current++;
        runGeneration.current++;
        runOwner.current = null;
    }, []);

    const dismissRun = useCallback(() => {
        if (runOwner.current?.session === runSession.current) return false;
        runSession.current++;
        runOwner.current = null;
        setRunDialog(null);
        setSelectedJobID("");
        setRunningSelection("");
        setRunPending(false);
        return true;
    }, []);

    const startBackup = useCallback(async (job: BackupJob, repositoryId?: string) => {
        if (runOwner.current) return;
        const owner = { session: runSession.current, generation: ++runGeneration.current };
        runOwner.current = owner;
        const owns = () => runSession.current === owner.session && runGeneration.current === owner.generation && runOwner.current === owner;
        setRunningSelection(repositoryId ?? "all");
        setRunPending(true);
        try {
            const result = await runJob(job.id, repositoryId);
            // Each destination vault is admitted separately, so the notice is
            // built from the per-vault results rather than from what was asked for.
            const notice = manualRunNotice(job.name, job.targets, result.results);
            toast(notice.kind, notice.message);
            if (owns()) { setRunDialog(null); setSelectedJobID(""); }
        } catch (error) {
            if (owns()) toast("error", (error as Error).message);
        } finally {
            if (owns()) { runOwner.current = null; setRunningSelection(""); setRunPending(false); }
        }
    }, [toast]);

    const selectedJob = jobs.find((job) => job.id === selectedJobID) ?? null;
    const presentManualUpdateResult = useCallback((status: AppUpdateStatus) => {
        setUpdateStatus(status);
        if (status.result === "update_available" && status.availableVersion) {
            setDismissedUpdateVersion((dismissed) => dismissed === status.availableVersion ? null : dismissed);
        }
    }, []);
    const noticeVersion = updateStatus?.availableVersion && !updateStatus.availableVersionSkipped &&
        dismissedUpdateVersion !== updateStatus.availableVersion ? updateStatus.availableVersion : null;
    const updateDialogTitle = noticeVersion ? t("ui.update.availableTitle", { version: noticeVersion }) : null;

    useEffect(() => {
        const refreshOtherModal = () => {
            const hasOtherModal = Array.from(document.querySelectorAll<HTMLElement>(".modal-overlay [role='dialog']"))
                .some((dialog) => dialog.querySelector(".app-update-copy") === null);
            setOtherModalOpen(hasOtherModal);
        };
        refreshOtherModal();
        const observer = new MutationObserver(refreshOtherModal);
        observer.observe(document.body, { childList: true, subtree: true });
        return () => observer.disconnect();
    }, []);

    const dismissUpdateVersion = useCallback((version: string) => setDismissedUpdateVersion(version), []);

    const dismissUpdate = () => {
        if (noticeVersion) setDismissedUpdateVersion(noticeVersion);
    };
    const openUpdate = async () => {
        if (!noticeVersion) return;
        const displayedVersion = noticeVersion;
        setDismissedUpdateVersion(displayedVersion);
        try {
            await openAppUpdateDownload(displayedVersion);
        } catch (error) {
            toast("error", (error as Error).message);
        }
    };
    const skipUpdate = async () => {
        if (!noticeVersion) return;
        const displayedVersion = noticeVersion;
        try {
            const status = await skipAppUpdateVersion(displayedVersion);
            setUpdateStatus(status);
            if (status.stored) setDismissedUpdateVersion(displayedVersion);
        } catch (error) {
            toast("error", (error as Error).message);
        }
    };
    const openLauncher = () => {
        if (runOwner.current) return;
        runSession.current++;
        setSelectedJobID("");
        setRunningSelection("");
        setRunPending(false);
        setRunDialog("backup");
    };

    // Shown in the header's row, or in the menu when the row doesn't fit.
    const pageLinks = navItems.map((item) => <NavLink key={item.to} to={item.to} end={item.end}
        className={({ isActive }) => isActive || (item.restore && location.pathname.startsWith("/restore")) ? "active" : undefined}>
        {item.label()}
    </NavLink>);
    const systemLink = <NavLink to="/system" className={({ isActive }) => `btn system-link${isActive ? " active" : ""}`}><span className={`engine-dot${engine?.healthy ? " ok" : ""}`} />{t("ui.navigation.system")}</NavLink>;
    const runJobsButton = <button className="btn primary topbar-backup" disabled={runPending} onClick={openLauncher}><Icon name="play" size={14} />{t("ui.backup.runJobsNow")}</button>;

    return <div className="shell">
        <header className="topbar"><div className="topbar-inner">
            <Link to="/" className="brand" aria-label={t("ui.layouts.mainlayout.replicaro.dashboard")}>
                <img className="brand-wordmark brand-wordmark-dark" src="/replicaro-wordmark-white.png" alt="" />
                <img className="brand-wordmark brand-wordmark-light" src="/replicaro-wordmark-teal.png" alt="" />
            </Link>
            <div ref={rowRef} className={`topbar-row${folded ? " folded" : ""}`}>
                <nav className="topnav" aria-label={t("ui.layouts.mainlayout.primary.navigation")}>{pageLinks}</nav>
                <div className="topbar-actions">
                    <Tooltip content={t("ui.navigation.settings")}>{systemLink}</Tooltip>
                    {runJobsButton}
                </div>
            </div>
            {folded && <HeaderMenu healthy={Boolean(engine?.healthy)}>
                <nav aria-label={t("ui.layouts.mainlayout.primary.navigation")}>{pageLinks}{systemLink}</nav>
                {runJobsButton}
            </HeaderMenu>}
        </div></header>
        <main className="content"><Outlet context={{ presentManualUpdateResult, dismissUpdateVersion } satisfies AppUpdateOutletContext} /></main>

        {noticeVersion && updateStatus && updateDialogTitle && !otherModalOpen && <Modal title={updateDialogTitle} onClose={dismissUpdate}>
            <div className="app-update-copy">
                <p>{t("ui.update.runningVersionAdvice", { version: updateStatus.runningVersion })}</p>
            </div>
            <div className="app-update-actions">
                <button type="button" className="btn primary" onClick={() => void openUpdate()}>{t("ui.layouts.mainlayout.open.download.page")}</button>
                <button type="button" className="btn" onClick={dismissUpdate}>{t("ui.layouts.mainlayout.not.now")}</button>
                <button type="button" className="btn" onClick={() => void skipUpdate()}>{t("ui.layouts.mainlayout.skip.this.version")}</button>
            </div>
        </Modal>}

        {runDialog === "backup" && <Modal title={selectedJob ? t("ui.backup.runNamedJob", { jobName: selectedJob.name }) : t("ui.backup.runBackupsNow")} onClose={dismissRun}>
            {selectedJob ? <>
                <button type="button" className="btn sm modal-back" disabled={Boolean(runningSelection)} onClick={() => setSelectedJobID("")}>{t("ui.layouts.mainlayout.back.to.jobs")}</button>
                <p className="muted modal-intro">{t("ui.layouts.mainlayout.choose.which.destination.vault.to.back.up.to")}</p>
                <BackupRunPicker job={selectedJob} busy={runningSelection} onRun={(repositoryId) => void startBackup(selectedJob, repositoryId)} />
            </> : <>
                <p className="muted modal-intro">{t("ui.layouts.mainlayout.choose.a.backup.job.to.run")}</p>
                {/* The job's current source is shown: its "Update job source" alias when set, as on the job card. Display only; running a job never sends a source. */}
                {jobs.length === 0 ? <p className="muted">{t("ui.layouts.mainlayout.create.an.enabled.backup.job.first")}</p> : <div className="job-picker">{jobs.map((job) => {
                    const allActive = job.targets.length > 0 && job.targets.every(backupTargetIsActive);
                    const row = <button type="button" key={job.id} className="job-picker-row" aria-label={!job.enabled ? job.name : undefined} disabled={!job.enabled || Boolean(runningSelection) || allActive} onClick={() => {
                        if (!job.enabled || runOwner.current) return;
                        if (job.targets.length > 1) setSelectedJobID(job.id); else void startBackup(job);
                    }}><span><strong>{job.name}</strong><span className="mono faint"><bdi dir="ltr">{displayPath(jobCurrentSource(job))}</bdi> · {t("ui.backup.destinationVaultCount", { count: job.targets.length })}</span></span><Icon name="play" size={14} /></button>;
                    return job.enabled ? row : <Tooltip key={job.id} content={t("ui.backup.disabledJobHelp")}><span className="job-picker-disabled-tooltip" tabIndex={0} aria-label={t("ui.backup.disabledNamedJobHelp", { jobName: job.name })}>{row}</span></Tooltip>;
                })}</div>}
            </>}
        </Modal>}
    </div>;
}
