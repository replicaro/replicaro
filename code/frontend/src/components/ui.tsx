import { formatDisplayDateTime, getEffectiveLocale, t } from "../i18n";
import type { RestoredTo } from "../restoreNames";
import {
    cloneElement,
    createContext,
    useCallback,
    useContext,
    useEffect,
    useId,
    useRef,
    useState,
    type ReactElement,
    type ReactNode,
    type MouseEvent,
    type FocusEvent,
} from "react";
import { createPortal } from "react-dom";

/* ------------------------------------------------------------------ */
/* Icons (inline, stroke-based)                                        */
/* ------------------------------------------------------------------ */

const paths: Record<string, ReactNode> = {
    dashboard: (
        <>
            <rect x="3" y="3" width="7" height="9" rx="1.5" />
            <rect x="14" y="3" width="7" height="5" rx="1.5" />
            <rect x="14" y="12" width="7" height="9" rx="1.5" />
            <rect x="3" y="16" width="7" height="5" rx="1.5" />
        </>
    ),
    vault: (
        <>
            <rect x="3" y="4" width="18" height="16" rx="2" />
            <circle cx="12" cy="12" r="3.5" />
            <path d="M12 8.5v-2M12 17.5v-2M8.5 12h-2M17.5 12h-2" />
        </>
    ),
    camera: (
        <>
            <circle cx="12" cy="12" r="8.5" />
            <path d="M12 7.5V12l3 2" />
        </>
    ),
    calendar: (
        <>
            <rect x="3" y="5" width="18" height="16" rx="2" />
            <path d="M8 3v4M16 3v4M3 10h18" />
        </>
    ),
    jobs: (
        <>
            <path d="M8 6h13M8 12h13M8 18h13" />
            <path d="M3.5 6l1 1 2-2M3.5 12l1 1 2-2M3.5 18l1 1 2-2" />
        </>
    ),
    history: (
        <>
            <path d="M3.5 12a8.5 8.5 0 1 0 2.5-6L3.5 8.5" />
            <path d="M3.5 4v4.5H8" />
            <path d="M12 8v4.5l3 1.5" />
        </>
    ),
    logs: (
        <>
            <path d="M6 3h9l4 4v14H6z" />
            <path d="M15 3v4h4" />
            <path d="M9 12h6M9 16h6" />
        </>
    ),
    settings: (
        <>
            <circle cx="12" cy="12" r="3" />
            <path d="M19.4 15a1.6 1.6 0 0 0 .32 1.77l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.6 1.6 0 0 0-1.77-.32 1.6 1.6 0 0 0-1 1.47V21a2 2 0 1 1-4 0v-.09a1.6 1.6 0 0 0-1-1.47 1.6 1.6 0 0 0-1.77.32l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.6 1.6 0 0 0 .32-1.77 1.6 1.6 0 0 0-1.47-1H3a2 2 0 1 1 0-4h.09a1.6 1.6 0 0 0 1.47-1 1.6 1.6 0 0 0-.32-1.77l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.6 1.6 0 0 0 1.77.32h.09a1.6 1.6 0 0 0 1-1.47V3a2 2 0 1 1 4 0v.09a1.6 1.6 0 0 0 1 1.47 1.6 1.6 0 0 0 1.77-.32l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.6 1.6 0 0 0-.32 1.77V9a1.6 1.6 0 0 0 1.47 1H21a2 2 0 1 1 0 4h-.09a1.6 1.6 0 0 0-1.47 1z" />
        </>
    ),
    engine: (
        <>
            <rect x="4" y="7" width="16" height="12" rx="2" />
            <path d="M8 7V5a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" />
            <path d="M9 13h.01M12 13h.01M15 13h.01" />
        </>
    ),
    play: <path d="M7 5l12 7-12 7z" />,
    copy: (
        <>
            <rect x="8" y="8" width="11" height="11" rx="2" />
            <path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2" />
        </>
    ),
    arrowUp: <path d="M12 19V5M6.5 10.5L12 5l5.5 5.5" />,
    plus: <path d="M12 5v14M5 12h14" />,
    search: (
        <>
            <circle cx="11" cy="11" r="6.5" />
            <path d="M16 16l4.5 4.5" />
        </>
    ),
    trash: (
        <>
            <path d="M4 7h16M9 7V4h6v3M6.5 7l1 13h9l1-13" />
            <path d="M10 11v5M14 11v5" />
        </>
    ),
    folder: (
        <path d="M3 6a2 2 0 0 1 2-2h4l2 2.5h8a2 2 0 0 1 2 2V18a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" />
    ),
    file: (
        <>
            <path d="M6 3h9l4 4v14H6z" />
            <path d="M15 3v4h4" />
        </>
    ),
    restore: (
        <>
            <path d="M3.5 12a8.5 8.5 0 1 0 2.5-6L3.5 8.5" />
            <path d="M3.5 4v4.5H8" />
        </>
    ),
    shield: (
        <>
            <path d="M12 3l7.5 3v6c0 4.5-3 8-7.5 9.5C7.5 20 4.5 16.5 4.5 12V6z" />
            <path d="M9 12l2 2 4-4.5" />
        </>
    ),
    broom: (
        <>
            <path d="M14 4l6 6" />
            <path d="M16.5 6.5L9 14l-5 6 6-5 7.5-7.5" />
        </>
    ),
    edit: (
        <path d="M4 20h4l11-11a2.1 2.1 0 0 0-3-3L5 17zM13.5 7.5l3 3" />
    ),
    chevron: <path d="M9 6l6 6-6 6" />,
    menu: <path d="M4 7h16M4 12h16M4 17h16" />,
    x: <path d="M6 6l12 12M18 6L6 18" />,
	checkCircle: (
		<>
			<circle cx="12" cy="12" r="8.5" />
			<path d="M8.5 12l2.3 2.3 4.8-5" />
		</>
	),
	xCircle: (
		<>
			<circle cx="12" cy="12" r="8.5" />
			<path d="M9 9l6 6M15 9l-6 6" />
		</>
	),
    info: (
        <>
            <circle cx="12" cy="12" r="8.5" />
            <path d="M12 11v5M12 8h.01" />
        </>
    ),
    lock: (
        <>
            <rect x="5" y="11" width="14" height="9" rx="2" />
            <path d="M8 11V8a4 4 0 0 1 8 0v3" />
        </>
    ),
};

export function Icon({
    name,
    size = 17,
}: {
    name: string;
    size?: number;
}) {
    return (
        <svg
            width={size}
            height={size}
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.7"
            strokeLinecap="round"
            strokeLinejoin="round"
            aria-hidden="true"
        >
            {paths[name] ?? paths.info}
        </svg>
    );
}

export function Tooltip({
    content,
    children,
}: {
    // Content that isn't plain text (such as a <bdi> around a path) needs an
    // aria-label on the child, because it can't name the control itself.
    content: ReactNode;
    children: ReactElement;
}) {
    const id = useId();
    const props = children.props as {
        "aria-describedby"?: string;
        "aria-label"?: string;
        children?: ReactNode;
        className?: string | ((value: unknown) => string);
        tabIndex?: number;
        onMouseEnter?: (event: MouseEvent<HTMLElement>) => void;
        onFocus?: (event: FocusEvent<HTMLElement>) => void;
    };
    const describedBy = [props["aria-describedby"], id].filter(Boolean).join(" ");
    const originalClassName = props.className;
    const className = typeof originalClassName === "function"
        ? (value: unknown) => `${originalClassName(value)} tooltip-trigger`.trim()
        : `${originalClassName ?? ""} tooltip-trigger`.trim();

    const fitTooltip = (trigger: HTMLElement, refitWhenFontsLoad = true) => {
        const popup = trigger.querySelector<HTMLElement>(":scope > .tooltip-popup");
        if (!popup) return;
        popup.style.left = "0px";
        popup.style.right = "auto";
        const bounds = popup.getBoundingClientRect();
        const rightLimit = document.documentElement.clientWidth - 16;
        const shift = Math.max(16 - bounds.left, Math.min(0, rightLimit - bounds.right));
        popup.style.left = `${shift}px`;
        // The popup's JetBrains Mono is only downloaded once the first tooltip
        // on a page is laid out (often by the measurement just above), so that
        // tooltip was measured in the narrower fallback font and can run past
        // the window's edge when the font swaps in. Fit it once more when the
        // fonts have loaded. Keep the placement above immediate: waiting for the
        // font first would delay the first tooltip on every page. If the pointer
        // has left by then, the hidden popup is placed harmlessly and the next
        // hover fits it again.
        if (refitWhenFontsLoad && document.fonts?.status === "loading") void document.fonts.ready.then(() => fitTooltip(trigger, false));
    };

    return cloneElement(children, {
        onMouseEnter: (event: MouseEvent<HTMLElement>) => {
            props.onMouseEnter?.(event);
            fitTooltip(event.currentTarget);
        },
        onFocus: (event: FocusEvent<HTMLElement>) => {
            props.onFocus?.(event);
            fitTooltip(event.currentTarget);
        },
        "aria-describedby": describedBy,
        "aria-label": props["aria-label"] ?? (typeof content === "string" ? content : undefined),
        children: (
            <>
                {props.children}
                <span id={id} className="tooltip-popup" role="tooltip">{content}</span>
            </>
        ),
        className,
        tabIndex: props.tabIndex ?? 0,
    } as never);
}

/* ------------------------------------------------------------------ */
/* Modal                                                               */
/* ------------------------------------------------------------------ */

// Open modals in mount order; the last entry is the one on top. Every Modal
// listens on window, so without this a single Escape reached every open
// dialog at once: pressing it in a DirectoryPicker opened from a job dialog
// closed the picker and the job dialog behind it, and the Tab focus trap of
// every open dialog ran on each key press. Only the topmost Modal may act on
// a key; the ones underneath ignore keys until they are on top again.
// Entries are removed by identity, not popped, because a dialog lower in the
// stack can close first (for example when the page that opened it unmounts).
// Nested dialogs are portals rather than DOM descendants, so the order is
// tracked here instead of being read from the DOM tree.
const openModalStack: object[] = [];

export function Modal({
    title,
    onClose,
    children,
    wide,
	topAction,
	lang,
	dir,
	describedBy,
	closeLabel,
}: {
    title: string;
    onClose: () => void;
    children: ReactNode;
    wide?: boolean;
	topAction?: ReactNode;
	// For a dialog whose text is in another language than the page, such as
	// an English-only dialog on a translated page. closeLabel replaces the
	// translated Close label so the whole dialog is in that language.
	lang?: string;
	dir?: "ltr" | "rtl";
	// id of the element that describes the dialog, read out after its title.
	describedBy?: string;
	closeLabel?: string;
}) {
	const dialogRef = useRef<HTMLDivElement>(null);
	const onCloseRef = useRef(onClose);
	useEffect(() => {
		onCloseRef.current = onClose;
	}, [onClose]);

    useEffect(() => {
		const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
		const dialog = dialogRef.current;
		const focusable = () => Array.from(dialog?.querySelectorAll<HTMLElement>(
			'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
		) ?? []).filter((element) => !element.hidden);
		const preferred = dialog?.querySelector<HTMLElement>("[autofocus]") ?? focusable()[0] ?? dialog;
		preferred?.focus();
		const stackEntry = {};
		openModalStack.push(stackEntry);
        const onKey = (e: KeyboardEvent) => {
			if (openModalStack[openModalStack.length - 1] !== stackEntry) return;
			if (e.key === "Escape") onCloseRef.current();
			if (e.key !== "Tab") return;
			const items = focusable();
			if (items.length === 0) {
				e.preventDefault();
				dialog?.focus();
				return;
			}
			const first = items[0];
			const last = items[items.length - 1];
			if (e.shiftKey && document.activeElement === first) {
				e.preventDefault();
				last.focus();
			} else if (!e.shiftKey && document.activeElement === last) {
				e.preventDefault();
				first.focus();
			}
        };
        window.addEventListener("keydown", onKey);
		return () => {
			window.removeEventListener("keydown", onKey);
			const index = openModalStack.indexOf(stackEntry);
			if (index !== -1) openModalStack.splice(index, 1);
			previousFocus?.focus();
		};
	}, []);

    return createPortal(
        <div
            className="modal-overlay"
            onMouseDown={(e) => {
                if (e.target === e.currentTarget) onClose();
            }}
        >
            <div
				ref={dialogRef}
                className={"modal" + (wide ? " wide" : "")}
                role="dialog"
				aria-modal="true"
				aria-label={title}
				aria-describedby={describedBy}
				lang={lang}
				dir={dir}
				tabIndex={-1}
            >
				{/* Optional actions precede the title and body so callers can keep a
				    critical control outside content that grows or scrolls. */}
				{topAction && <div className="modal-top-action">{topAction}</div>}
                <div className="row spread" style={{ marginBottom: 4 }}>
                    <h3 style={{ margin: 0 }}>{title}</h3>
                    <button className="modal-close" onClick={onClose} aria-label={closeLabel ?? t("ui.components.ui.close")}>
                        {closeLabel ?? t("ui.components.ui.close")} <Icon name="x" size={13} />
                    </button>
                </div>
                <div style={{ marginTop: 12 }}>{children}</div>
            </div>
        </div>,
        document.body
    );
}

export function ConfirmDialog({
    title,
    message,
    confirmLabel,
    onConfirm,
    onCancel,
    busy,
}: {
    title: string;
    message: ReactNode;
    confirmLabel: string;
    onConfirm: () => void;
    onCancel: () => void;
    busy?: boolean;
}) {
    const cancel = () => {
        if (!busy) onCancel();
    };
    return (
        <Modal title={title} onClose={cancel}>
            <p className="muted" style={{ marginTop: 0 }}>
                {message}
            </p>
            <div className="modal-footer">
                <button className="btn" onClick={cancel} disabled={busy}>
                    {t("ui.components.ui.cancel")}</button>
                <button
                    className="btn danger"
                    onClick={onConfirm}
                    disabled={busy}
                >
                    {busy && <span className="spinner" />}
                    {confirmLabel}
                </button>
            </div>
        </Modal>
    );
}

export function SaveChangesDialog({
    onSave,
    onDiscard,
    onCancel,
    busy,
}: {
    onSave: () => void;
    onDiscard: () => void;
    onCancel: () => void;
    busy?: boolean;
}) {
    return (
        <Modal title={t("ui.components.ui.save.changes")} onClose={onCancel}>
            <p className="muted" style={{ marginTop: 0 }}>
                {t("ui.components.ui.you.have.unsaved.changes.would.you.like.to.save.them.before.closing")}</p>
            <div className="modal-footer">
                <button className="btn" onClick={onCancel} disabled={busy}>
                    {t("ui.components.ui.cancel")}</button>
                <button className="btn" onClick={onDiscard} disabled={busy}>
                    {t("ui.components.ui.discard.changes")}</button>
                <button className="btn primary" onClick={onSave} disabled={busy}>
                    {busy && <span className="spinner" />}
                    {t("ui.components.ui.saveChangesButton")}
                </button>
            </div>
        </Modal>
    );
}

// Where an item of a restore review ends up (see RestoredTo). The path keeps
// its exact spacing and reads left to right on every page.
export function RestoredToLine({ to }: { to: RestoredTo }) {
    return (
        <span className="restored-to">
            {to.as === "contents" ? t("ui.restore.contentsRestoredTo") : to.as === "item" ? t("ui.restore.itemRestoredTo") : t("ui.pages.findfile.destination")}{" "}
            <strong className="mono"><bdi dir="ltr">{to.path}</bdi></strong>
        </span>
    );
}

/* ------------------------------------------------------------------ */
/* Toasts                                                              */
/* ------------------------------------------------------------------ */

interface Toast {
    id: number;
    kind: "ok" | "error" | "info";
    message: string;
}

const ToastContext = createContext<(kind: Toast["kind"], message: string) => void>(
    () => undefined
);

export function useToast() {
    return useContext(ToastContext);
}

let toastId = 0;

export function ToastProvider({ children }: { children: ReactNode }) {
    const [toasts, setToasts] = useState<Toast[]>([]);

    const push = useCallback((kind: Toast["kind"], message: string) => {
        const id = ++toastId;
        setToasts((current) => [...current, { id, kind, message }]);
        window.setTimeout(() => {
            setToasts((current) => current.filter((t) => t.id !== id));
        }, kind === "error" ? 30_000 : 5_200);
    }, []);

    // Brief toast overlap with controls is accepted behavior to avoid reserving
    // space on small screens.
    // The dismiss button lets users clear them immediately; automatic dismissal
    // timers still apply.
    return (
        <ToastContext.Provider value={push}>
            {children}
            <div className="toasts">
                {toasts.map((toast) => (
					<div key={toast.id} className={`toast ${toast.kind}`} role={toast.kind === "error" ? "alert" : "status"}>
						<span className="toast-icon"><Icon name={toast.kind === "error" ? "xCircle" : "checkCircle"} size={18} /></span>
						<span className="toast-message">{toast.message}</span>
						<button type="button" className="toast-dismiss" aria-label={t("ui.components.ui.dismiss.notification")} onClick={() => setToasts((current) => current.filter((item) => item.id !== toast.id))}><Icon name="x" size={16} /></button>
                    </div>
                ))}
            </div>
        </ToastContext.Provider>
    );
}

/* ------------------------------------------------------------------ */
/* Empty state, spinner                                                */
/* ------------------------------------------------------------------ */

export function EmptyState({
    icon,
    title,
    children,
}: {
    icon: string;
    title: string;
    children?: ReactNode;
}) {
    return (
        <div className="empty">
            <div className="icon">
                <Icon name={icon} size={34} />
            </div>
            <h4>{title}</h4>
            {children}
        </div>
    );
}

export function Loading({ label = t("ui.loading") }: { label?: string }) {
    return (
        <div className="row muted loading" style={{ padding: "18px 4px" }} aria-live="polite">
            <span className="spinner" />
            <span className="loading-label">{label}<span className="loading-dots" aria-hidden="true">...</span></span>
        </div>
    );
}

/* ------------------------------------------------------------------ */
/* Time helpers                                                        */
/* ------------------------------------------------------------------ */

export function parseTime(value: string): Date | null {
    if (!value) return null;

    // SQLite datetime('now') produces "YYYY-MM-DD HH:MM:SS" in UTC.
    const normalized =
        value.includes("T") || value.includes("Z")
            ? value
            : value.replace(" ", "T") + "Z";

    const date = new Date(normalized);

    return isNaN(date.getTime()) ? null : date;
}

export function timeAgo(value: string): string {
    const date = parseTime(value);

    if (!date) return "—";

    const seconds = Math.round((Date.now() - date.getTime()) / 1000);
    const future = seconds < 0;
    const s = Math.abs(seconds);

    let text: string;

    if (s < 60) text = t("ui.time.justNow");
    else if (s < 3600) text = t("ui.time.minutesShort", { count: Math.floor(s / 60) });
    else if (s < 86400) text = t("ui.time.hoursShort", { count: Math.floor(s / 3600) });
    else text = t("ui.time.daysShort", { count: Math.floor(s / 86400) });

    if (s < 60) return future ? t("ui.time.inUnderMinute") : text;

    return future ? t("ui.time.in", { time: text }) : t("ui.time.ago", { time: text });
}

export function formatTime(value: string): string {
    const date = parseTime(value);

    if (!date) return "—";

    return formatDisplayDateTime(date, {
        year: "numeric",
        month: "short",
        day: "numeric",
        hour: "2-digit",
        minute: "2-digit",
    });
}

export function duration(start: string, end: string): string {
    const a = parseTime(start);
    const b = parseTime(end);

    if (!a || !b) return "—";

    const seconds = Math.max(0, Math.round((b.getTime() - a.getTime()) / 1000));

    const number = new Intl.NumberFormat(getEffectiveLocale());
    if (seconds < 60) return t("ui.duration.seconds", { count: number.format(seconds) });
    if (seconds < 3600)
        return t("ui.duration.minutesSeconds", { minutes: number.format(Math.floor(seconds / 60)), seconds: number.format(seconds % 60) });

    return t("ui.duration.hoursMinutes", { hours: number.format(Math.floor(seconds / 3600)), minutes: number.format(Math.floor((seconds % 3600) / 60)) });
}

export function scheduleLabel(schedule: string): string {
    switch (schedule) {
        case "manual":
        case "":
            return t("ui.schedule.manual");
        case "hourly":
            return t("ui.schedule.everyHour");
        case "daily":
            return t("ui.care.daily");
        case "weekly":
            return t("ui.care.weekly");
        case "monthly":
            return t("ui.care.monthly");
    }

	if (schedule.startsWith("every-months:")) {
		const count = schedule.slice(13);
		// Only the label changes; the saved schedule string stays exact.
		return t("ui.schedule.everyMonths", { count: /^\d+$/.test(count) && Number.isSafeInteger(Number(count)) && Number(count) > 0 ? Number(count) : count });
	}

    if (schedule.startsWith("every:")) {
        const minutes = schedule.slice(6);
        return t("ui.schedule.everyMinutesShort", { count: /^\d+$/.test(minutes) && Number.isSafeInteger(Number(minutes)) && Number(minutes) > 0 ? Number(minutes) : minutes });
    }
	if (schedule.startsWith("cron:")) {
		return t("ui.schedule.cronExpression", { expression: schedule.slice(5) });
	}

    return schedule;
}
