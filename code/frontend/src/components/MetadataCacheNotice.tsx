import { useId, useState } from "react";
import { t } from "../i18n";
import { APIError, resetMetadataCache } from "../services/api";
import { isTemporary, offersDeleteAtOnce, RETRIES_BEFORE_DELETE_OFFER, type MetadataCacheProblem } from "./metadataCacheProblem";
import { Modal, useToast } from "./ui";

type DialogStep = "confirm" | "deleting" | "deleteFailed" | "usable" | "busy";

export function MetadataCacheNotice({
	repositoryId,
	vaultName,
	problem,
	failedRetries,
	retrying = false,
	onRetry,
	onReset,
}: {
	repositoryId: string;
	vaultName: string;
	problem: MetadataCacheProblem;
	failedRetries: number;
	retrying?: boolean;
	onRetry: () => void;
	// "deleted" after the cache was deleted and indexing queued, "usable"
	// when the check found nothing wrong and kept the cache, "blocked" when
	// the delete found the cache blocked.
	onReset: (result: "deleted" | "usable" | "blocked") => void;
}) {
	const toast = useToast();
	const [step, setStep] = useState<DialogStep | null>(null);
	const [error, setError] = useState("");
	const resultId = useId();
	const stillFailing = isTemporary(problem) && failedRetries >= RETRIES_BEFORE_DELETE_OFFER;
	const offersDelete = offersDeleteAtOnce(problem) || stillFailing && problem === "unavailable";
	let title: string;
	let body: string;
	switch (problem) {
		case "damaged":
			title = t("ui.metadataCache.damagedTitle");
			body = t("ui.metadataCache.damagedBody");
			break;
		case "newer":
			title = t("ui.metadataCache.newerTitle");
			body = t("ui.metadataCache.newerBody");
			break;
		case "other_connection":
			title = t("ui.metadataCache.otherConnectionTitle");
			body = t("ui.metadataCache.otherConnectionBody");
			break;
		case "upgrade_failed":
			title = t("ui.metadataCache.upgradeFailedTitle");
			body = t("ui.metadataCache.upgradeFailedBody");
			break;
		default:
			title = stillFailing ? t("ui.metadataCache.stillUnavailableTitle") : t("ui.metadataCache.unavailableTitle");
			body = !stillFailing ? t("ui.metadataCache.unavailableBody")
				: problem === "blocked" ? t("ui.metadataCache.stillBlockedBody") : t("ui.metadataCache.stillUnavailableBody");
	}

	const close = () => {
		if (step === "deleting") return;
		const kept = step === "usable";
		setStep(null);
		setError("");
		if (kept) onReset("usable");
	};
	const remove = async () => {
		if (step === "deleting") return;
		setStep("deleting");
		setError("");
		try {
			const response = await resetMetadataCache(repositoryId);
			if (response.result === "usable") {
				setStep("usable");
				return;
			}
			setStep(null);
			toast("ok", t("ui.metadataCache.deletedToast", { vault: vaultName }));
			onReset("deleted");
		} catch (reason) {
			const code = reason instanceof APIError ? reason.code : undefined;
			if (code === "metadata_cache_reset_busy") setStep("busy");
			else if (code === "metadata_cache_delete_failed") setStep("deleteFailed");
			else if (code === "metadata_cache_blocked") {
				setStep(null);
				onReset("blocked");
			} else {
				setStep("confirm");
				setError((reason as Error).message);
			}
		}
	};

	const result = step === "usable" ? { title: t("ui.metadataCache.usableTitle"), body: t("ui.metadataCache.usableBody") }
		: step === "busy" ? { title: t("ui.metadataCache.busyTitle"), body: t("ui.metadataCache.busyBody") }
			: step === "deleteFailed" ? { title: t("ui.metadataCache.deleteFailedTitle"), body: t("ui.metadataCache.deleteFailedBody") }
				: null;

	return <>
		<div className="inline-notice metadata-cache-notice" role="alert">
			<div className="metadata-cache-notice-text">
				<strong>{title}</strong>
				<p>{body}</p>
			</div>
			<div className="metadata-cache-notice-actions">
				{isTemporary(problem) && <button type="button" className="btn" onClick={onRetry} disabled={retrying}>{retrying && <span className="spinner" />}{retrying ? t("ui.fileHistory.retrying") : t("ui.fileHistory.retry")}</button>}
				{offersDelete && <button type="button" className="btn danger-outline" onClick={() => setStep("confirm")} disabled={retrying}>{t("ui.metadataCache.deleteButton")}</button>}
			</div>
		</div>
		{/* The result is a dialog of its own (its own key), not new text in the
		    confirmation: it takes the focus and screen readers read it out. */}
		{step !== null && (result ? <Modal key={step} title={result.title} onClose={close} describedBy={resultId}>
			<p className="muted modal-intro" id={resultId}>{result.body}</p>
			<div className="modal-footer"><button type="button" className="btn" onClick={close}>{t("ui.components.ui.close")}</button></div>
		</Modal> : <Modal key="confirm" title={t("ui.metadataCache.dialogTitle")} onClose={close}>
			<p className="muted modal-intro">{t("ui.metadataCache.dialogText", { vault: vaultName })}</p>
			<ul className="metadata-cache-dialog-points">
				<li>{t("ui.metadataCache.dialogSafe")}</li>
				<li>{t("ui.metadataCache.dialogTime")}</li>
				<li>{t("ui.metadataCache.dialogUnavailable")}</li>
			</ul>
			{problem === "newer" && <p className="metadata-cache-dialog-warning">{t("ui.metadataCache.dialogNewerWarning")}</p>}
			{error && <div className="inline-error" role="alert">{error}</div>}
			{/* Always here, so screen readers read the text out when it appears. */}
			<p className="metadata-cache-dialog-progress" role="status">{step === "deleting" && t("ui.metadataCache.deletingText")}</p>
			<div className="modal-footer">
				<button type="button" className="btn" onClick={close} disabled={step === "deleting"}>{t("ui.components.ui.cancel")}</button>
				{/* aria-disabled while deleting, so the focus stays in the dialog. */}
				<button type="button" className="btn danger" onClick={() => void remove()} aria-disabled={step === "deleting" || undefined}>{step === "deleting" && <span className="spinner" />}{step === "deleting" ? t("ui.metadataCache.deletingButton") : t("ui.metadataCache.confirmButton")}</button>
			</div>
		</Modal>)}
	</>;
}
