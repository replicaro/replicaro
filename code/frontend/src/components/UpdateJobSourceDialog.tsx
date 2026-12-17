import { renderMessage, t } from "../i18n";
import { useEffect, useRef, useState } from "react";

import { updateJobSource } from "../services/api";
import type { BackupJob, JobSourceFolderCheck } from "../types";
import { DirectoryField } from "./DirectoryPicker";
import { Modal } from "./ui";

// "Update job source": the user picks the folder where the job's data now
// lives. The backend saves it as the job's alias and never replaces the
// immutable source (native retention and File History scope depend on it).
//
// The folder check is a warning with an override, not a gate. Picking the
// wrong folder (typically the empty folder left behind by an unmounted share)
// is the mistake it guards against, because backing that up under the job
// lets native retention expire the real snapshots; but the user may really
// have reorganized their data, and only they can tell. Cancel is the default
// action of the warning.
//
// A job whose source is a single file goes through the same dialog and flow
// with a file: the picker only returns files, the backend checks the file
// (empty means zero bytes, and there is no "items" check), and the warning
// uses the file texts. The folder texts and picker stay exactly as they are
// for every other job, including an imported job whose kind isn't known yet.
export function UpdateJobSourceDialog({
	job,
	reason,
	onClose,
	onSaved,
	onError,
}: {
	job: BackupJob;
	// Why the dialog opened by itself, when the backend refused something else
	// because of the job's source. Absent when the user opened it.
	reason?: string;
	onClose: () => void;
	onSaved: (job: BackupJob) => void;
	onError: (message: string) => void;
}) {
	// Starts empty on purpose. This dialog is offered because the current
	// source cannot be used, and the picker opens at the field's value: on a
	// dead share the first Browse would wait out the 60-second listing bound
	// before showing anything. An empty field opens the picker at its normal
	// default location instead.
	const [path, setPath] = useState("");
	const [busy, setBusy] = useState(false);
	const [check, setCheck] = useState<JobSourceFolderCheck | null>(null);
	// The backend sends a file job only "empty" or "name", never "items".
	const fileSource = job.sourceKind === "file";
	// A response that arrives after the dialog closed must not reopen it or
	// apply a result the user walked away from.
	const open = useRef(true);
	useEffect(() => {
		open.current = true;
		return () => { open.current = false; };
	}, []);
	// Cancel is the warning's default action. Modal focuses its first control
	// when it mounts; this parent effect runs after that and moves focus.
	const cancelWarning = useRef<HTMLButtonElement>(null);
	useEffect(() => {
		if (check) cancelWarning.current?.focus();
	}, [check]);

	const submit = async (confirmed: boolean) => {
		if (busy || !path) return;
		setBusy(true);
		try {
			const result = await updateJobSource(job.id, path, confirmed);
			if (!open.current) return;
			if (result.saved && result.job) {
				onSaved(result.job);
				return;
			}
			if (result.check) setCheck(result.check);
		} catch (error) {
			if (open.current) onError((error as Error).message);
		} finally {
			if (open.current) setBusy(false);
		}
	};

	const close = () => {
		if (!busy) onClose();
	};

	if (check) {
		const names = { chosenName: <strong key="chosen">{check.chosenName}</strong>, sourceName: <strong key="source">{check.sourceName}</strong> };
		const warning = fileSource
			? check.reason === "empty"
				? t("ui.protect.sourceCheck.fileEmpty")
				: renderMessage("ui.protect.sourceCheck.fileNameDiffers", names)
			: check.reason === "empty"
				? t("ui.protect.sourceCheck.empty")
				: check.reason === "name"
					? renderMessage("ui.protect.sourceCheck.nameDiffers", names)
					: t("ui.protect.sourceCheck.items", { matched: check.matched, total: check.total });
		return (
			<Modal title={fileSource ? t("ui.protect.sourceCheck.fileTitle") : t("ui.protect.sourceCheck.title")} onClose={close}>
				<p className="modal-intro">{renderMessage("ui.protect.sourceCheck.selected", {
					chosen: <strong key="chosen" className="mono"><bdi dir="ltr">{check.chosen}</bdi></strong>,
					current: <strong key="current" className="mono"><bdi dir="ltr">{check.current}</bdi></strong>,
				})}</p>
				<p className="modal-intro">{warning}</p>
				<p className="muted">{fileSource ? t("ui.protect.sourceCheck.fileGuidance") : t("ui.protect.sourceCheck.guidance")}</p>
				<div className="modal-footer">
					<button ref={cancelWarning} className="btn" disabled={busy} onClick={close}>{t("ui.pages.protect.cancel")}</button>
					<button className="btn primary" disabled={busy} onClick={() => void submit(true)}>{busy && <span className="spinner" />}{fileSource ? t("ui.protect.sourceCheck.fileContinue") : t("ui.protect.sourceCheck.continue")}</button>
				</div>
			</Modal>
		);
	}

	return (
		<Modal title={t("ui.protect.updateJobSource")} onClose={close}>
			{reason && <p className="inline-error modal-intro" role="alert">{reason}</p>}
			<fieldset className="modal-workflow-fields" disabled={busy}>
				<label className="field"><span>{t("ui.pages.protect.source.data")}</span><DirectoryField ariaLabel={t("ui.pages.protect.source.data")} value={path} onChange={setPath} pick={fileSource ? "file" : "folder"} /></label>
			</fieldset>
			<div className="modal-footer">
				<button className="btn" disabled={busy} onClick={close}>{t("ui.pages.protect.cancel")}</button>
				<button className="btn primary" disabled={busy || !path} onClick={() => void submit(false)}>{busy && <span className="spinner" />}{t("ui.pages.protect.save")}</button>
			</div>
		</Modal>
	);
}
