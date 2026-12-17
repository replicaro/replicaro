import type {
    BackupJob,
    JobSourceUpdateResult,
    DashboardStats,
    DashboardIssues,
    DashboardSearch,
    DashboardTimeline,
    DashboardTimelineFilter,
    EngineInfo,
    EngineDescriptor,
    OperationEntry,
	OperationLiveResponse,
	OperationLogResponse,
    Repository,
    Settings,
    IntegrationCatalog,
    DirectoryListing,
	SourcePathKind,
    FileSearchResult,
	FileBrowseEntry,
    FileVersion,
    FileHistoryVersion,
    MetadataIndexState,
    Snapshot,
    SnapshotEntry,
	ExistingVaultPreview,
	DormantRecoveryJob,
	PlatformInfo,
	AppUpdateStatus,
	SupportReport,
	ObjectLockSettings,
} from "../types";
import { t } from "../i18n";
import { holdLeavePagePrompt } from "./leavePagePrompt";
import { ltrIsolate, rcloneRemoteErrorMessage } from "./rcloneRemote";
import { RESTORE_SELECTION_NAME_INVALID } from "../restoreCapabilities";

export class APIError extends Error {
	readonly status: number;
	readonly code?: string;
	readonly activation?: RcloneConfigActivation;
	readonly attached?: boolean;
	readonly usable?: boolean;
	readonly failureStage?: RcloneApplicationFailureStage;
	// The saved vault an existing_vault_attachment_changed refusal is about.
	readonly vaultId?: string;

	constructor(message: string, status: number, code?: string, lifecycle?: RcloneLifecycleOutcome, vaultId?: string) {
		super(message);
		this.name = "APIError";
		this.status = status;
		this.code = code;
		this.activation = lifecycle?.activation;
		this.attached = lifecycle?.attached;
		this.usable = lifecycle?.usable;
		this.failureStage = lifecycle?.failureStage;
		this.vaultId = vaultId;
	}
}

export const isOperationNotFound = (reason: unknown) =>
	reason instanceof APIError && reason.status === 404;

// Retired Advanced options flags, each with the label of the job setting that
// replaced it. The refusal quotes that label from the same catalog entry the
// checkbox shows, so the quote can't drift from the box in any language. A
// flag missing here keeps the backend's English text.
const retiredBackupOptionLabels: Record<string, () => string> = {
	"--exclude-caches": () => t("ui.protect.markerFiles.cacheDirLabel"),
};

// A job save refused because its Advanced options still use a retired flag.
// The backend sends the flag next to the code; it stays in left-to-right order
// inside a right-to-left sentence.
function retiredBackupOptionMessage(body: unknown): string | undefined {
	const flag = body && typeof body === "object" ? (body as Record<string, unknown>).flag : undefined;
	if (typeof flag !== "string" || !Object.hasOwn(retiredBackupOptionLabels, flag)) return undefined;
	return t("ui.protect.retiredBackupOption", { flag: ltrIsolate(flag), label: retiredBackupOptionLabels[flag]() });
}

// Refusals the backend sends with a code get the catalog's text instead of
// the backend's English. Both the ordinary requests and the vault requests
// that stream progress read them here, so every code is translated the same
// way on either path. Undefined means the backend's own text stays.
function codedErrorMessage(code: string | undefined, body: unknown): string | undefined {
	switch (code) {
		// Any work on a job whose deletion is queued or running.
		case "job_being_deleted": return t("ui.protect.jobBeingDeleted");
		// What the request names was deleted or removed in the meantime.
		case "item_not_found": return t("ui.app.itemNotFound");
		// The entered password opens the vault, but not the whole recovery
		// profile, and this computer has nothing saved that tells damage from
		// another computer's unfinished password change.
		// The Connect form shows the same two paragraphs in place.
		case "recovery_profile_corrupt": return `${t("ui.protect.recoveryProfileCorrupt")}\n\n${t("ui.protect.recoveryProfileCorruptImport")}`;
		// New work for a vault whose removal is pending, and a second password
		// change, settings save or removal of a vault.
		case "vault_being_removed": return t("ui.protect.vaultBeingRemoved");
		case "vault_change_active": return t("ui.protect.vaultChangeActive");
		// Restore refusals made before any work is queued.
		case "restore_destination_not_absolute": return t("ui.restore.destinationNotAbsolute");
		case RESTORE_SELECTION_NAME_INVALID: return t("ui.restore.selectionNameInvalid");
		case "restic_same_name_files": return t("ui.restore.resticSameNameFiles", { label: t("ui.findFile.oneDestinationPerItem") });
		// Browse of a snapshot root that is a single file. The Restore page
		// disables Browse for these, but a snapshot list read before the root
		// was indexed doesn't know yet, so the server's refusal can still reach
		// a toast.
		case "snapshot_root_is_file": return t("ui.restore.fileSourceBrowseUnavailable");
		// The vault's backup data is still being indexed; the request can be retried shortly.
		case "metadata_not_ready": return t("ui.restore.metadataNotReady");
		// The vault's File History cache can't be used. File History and
		// Restore show their notice for these codes; anywhere else the toast
		// names the reason.
		case "metadata_cache_damaged": return t("ui.metadataCache.damagedTitle");
		case "metadata_cache_newer": return t("ui.metadataCache.newerTitle");
		case "metadata_cache_other_connection": return t("ui.metadataCache.otherConnectionTitle");
		case "metadata_cache_upgrade_failed": return t("ui.metadataCache.upgradeFailedTitle");
		case "metadata_cache_unavailable":
		case "metadata_cache_blocked": return t("ui.metadataCache.unavailableTitle");
		// A job edit made from an outdated copy of the job; nothing was saved.
		case "job_definition_changed": return t("ui.protect.jobDefinitionChanged");
		// Creating, editing or bulk editing a single-file job with exclusion,
		// skip-folder or cloud-only options. The page sends them empty for a source it knows
		// is a file, so this comes back only when it didn't know yet (a typed
		// path whose kind lookup hadn't answered, or a job list read before an
		// adopted job's kind settled); nothing was saved.
		case "file_source_options_unavailable": return t("ui.protect.singleFileFiltersUnavailable");
		// Creating a job, adding a vault to a job, Update job source and enabling
		// a job again, when the source folder is itself a link the job's engines
		// can't back up: a symbolic link for a Restic vault, a Windows junction or
		// a drive mounted in a folder for any vault. Nothing was saved.
		case "restic_linked_source": return t("ui.protect.resticLinkedSource");
		case "junction_source": return t("ui.protect.junctionSource");
		// Creating, copying, editing or bulk editing a job with a retired flag
		// in Advanced options; nothing was saved.
		case "retired_backup_option": return retiredBackupOptionMessage(body);
	}
	// An Any Rclone Remote setting or check refused with a code gets the
	// catalog's text, filled in from the values sent next to the code.
	return rcloneRemoteErrorMessage(code, body);
}

// The HTTP status goes in as text so it stays in ASCII digits in every language.
const requestFailedMessage = (status: number) => t("ui.app.requestFailed", { status: String(status) });

async function request<T>(
    path: string,
    init?: RequestInit
): Promise<T> {
    let response: Response;
	// Public installation identity comes from the backend's HTML shell. Keep it
	// out of user settings/localStorage: a stale or separately configured value
	// could address the wrong installation. This is intentionally not a token.
	const clientUUID = document.querySelector<HTMLMetaElement>('meta[name="replicaro-client-uuid"]')?.content;
	if (!clientUUID) throw new Error(t("ui.app.installationIdUnavailable"));

    try {
        const headers = new Headers(init?.headers);
        headers.set("X-Replicaro-Client-UUID", clientUUID);
        response = await fetch(path, { ...init, headers });
    } catch (reason) {
        if (reason instanceof DOMException && reason.name === "AbortError") throw reason;
        throw new Error(t("ui.app.appClosed"), { cause: reason });
    }

    if (!response.ok) {
        let message = requestFailedMessage(response.status);
		let code: string | undefined;
		let lifecycle: RcloneLifecycleOutcome | undefined;
		let vaultId: string | undefined;

        try {
            const body = await response.json();
            if (body && typeof body.error === "string") {
                message = body.error;
            }
			if (body && typeof body.code === "string") code = body.code;
			if (body && typeof body.vaultId === "string") vaultId = body.vaultId;
			message = codedErrorMessage(code, body) ?? message;
			if (body && body.activation && typeof body.activation.disposition === "string") {
				lifecycle = {
					activation: body.activation,
					attached: Boolean(body.attached),
					...(typeof body.usable === "boolean" ? { usable: body.usable } : {}),
					...(typeof body.failureStage === "string" ? { failureStage: body.failureStage as RcloneApplicationFailureStage } : {}),
				};
			}
        } catch {
            /* non-JSON error body */
        }

		throw new APIError(message, response.status, code, lifecycle, vaultId);
    }

    if (response.status === 204) {
        return undefined as T;
    }

    const text = await response.text();

    return (text ? JSON.parse(text) : undefined) as T;
}

function post<T = void>(path: string, body?: unknown, method = "POST"): Promise<T> {
    return request<T>(path, {
        method,
        headers: { "Content-Type": "application/json" },
        body: body === undefined ? undefined : JSON.stringify(body),
    });
}

// Foreground actions (vault creation and connection, the existing-vault
// Check, ownership takeover, credential and cloud sign-in changes, job and
// app settings saves, and the pending-intent and dormant-job actions) run
// inside their HTTP request, so closing or reloading the page while one is in
// flight can stop it partway. Each one holds the browser's leave-page prompt
// for exactly as long as its request runs. Background operations (restore,
// check, maintenance, deletions, and the vault card changes) must not use
// this: their request only queues the work.
let foregroundRequestCount = 0;

async function foreground<T>(send: () => Promise<T>): Promise<T> {
	const release = holdLeavePagePrompt(`foreground-request-${++foregroundRequestCount}`);
	try {
		return await send();
	} finally {
		release();
	}
}

// A foreground action whose change committed but left a cleanup step
// unfinished answers with status "completed_with_issues" and the issue text;
// a clean success carries neither field.
export interface ForegroundOutcome {
	status?: "completed_with_issues";
	issues?: string[];
}

export interface VaultProgressRecord {
	type: "stage" | "native";
	text: string;
	stream?: "stdout" | "stderr";
}

// The endpoint keeps its normal JSON contract for every other caller. Only
// this opt-in request receives transient stage/native records followed by the
// original result envelope, including its exact coded failure status.
async function postWithVaultProgress<T>(path: string, body: unknown, onProgress?: (record: VaultProgressRecord) => void, signal?: AbortSignal): Promise<T> {
	if (!onProgress) return post<T>(path, body);
	const clientUUID = document.querySelector<HTMLMetaElement>('meta[name="replicaro-client-uuid"]')?.content;
	if (!clientUUID) throw new Error(t("ui.app.installationIdUnavailable"));
	let response: Response;
	try {
		response = await fetch(path, {
			method: "POST", signal, body: JSON.stringify(body),
			headers: { "Content-Type": "application/json", "X-Replicaro-Client-UUID": clientUUID, "X-Replicaro-Vault-Progress": "1" },
		});
	} catch (reason) {
		if (reason instanceof DOMException && reason.name === "AbortError") throw reason;
		throw new Error(t("ui.app.appClosed"), { cause: reason });
	}
	if (!response.ok || !response.body || !response.headers.get("Content-Type")?.includes("application/x-ndjson")) {
		const payload = await response.json().catch(() => ({}));
		if (!response.ok) throw vaultProgressError(response.status, payload);
		return payload as T;
	}
	const reader = response.body.getReader();
	const decoder = new TextDecoder();
	let pending = "";
	let completed = false;
	let result: T | undefined;
	const processLine = (line: string) => {
		if (!line.trim()) return;
		const record = JSON.parse(line) as { type: "stage" | "native" | "result"; text?: string; stream?: "stdout" | "stderr"; status?: number; body?: unknown };
		if (record.type === "result") {
			completed = true;
			if ((record.status ?? 500) >= 400) throw vaultProgressError(record.status ?? 500, record.body);
			result = record.body as T;
		} else if (!completed && (record.type === "stage" || record.type === "native") && typeof record.text === "string") {
			onProgress({ type: record.type, text: record.text, stream: record.stream });
		}
	};
	while (true) {
		const { value, done } = await reader.read();
		if (done) break;
		pending += decoder.decode(value, { stream: true });
		let newline = pending.indexOf("\n");
		while (newline >= 0) {
			processLine(pending.slice(0, newline));
			// The terminal envelope is the authoritative completed request.
			// A delayed EOF or later transport loss cannot undo that result.
			if (completed) {
				void reader.cancel().catch(() => {});
				return result as T;
			}
			pending = pending.slice(newline + 1);
			newline = pending.indexOf("\n");
		}
	}
	pending += decoder.decode();
	if (pending.trim()) processLine(pending);
	if (!completed) throw new Error(t("ui.protect.vaultOperationResultMissing"));
	return result as T;
}

function vaultProgressError(status: number, payload: unknown): APIError {
	const body = payload && typeof payload === "object" ? payload as Record<string, unknown> : {};
	const code = typeof body.code === "string" ? body.code : undefined;
	const message = codedErrorMessage(code, body) ?? (typeof body.error === "string" ? body.error : requestFailedMessage(status));
	return new APIError(message, status, code,
		body.activation && typeof body.activation === "object" ? {
			activation: body.activation as RcloneConfigActivation,
			attached: Boolean(body.attached),
			...(typeof body.usable === "boolean" ? { usable: body.usable } : {}),
			...(typeof body.failureStage === "string" ? { failureStage: body.failureStage as RcloneApplicationFailureStage } : {}),
		} : undefined, typeof body.vaultId === "string" ? body.vaultId : undefined);
}

/* ------------------------------------------------------------------ */
/* Dashboard                                                           */
/* ------------------------------------------------------------------ */

export const getDashboard = () =>
    request<DashboardStats>("/api/dashboard");

export const getPlatform = () => request<PlatformInfo>("/api/platform");

export const markDashboardIssuesReviewed = () =>
    post<DashboardStats>("/api/dashboard/issues/review");

// The search text goes in "search" and each operation kind in its own "kind"
// parameter; no search adds nothing to the address.
const dashboardSearchQuery = (search: DashboardSearch | null) => search
    ? `&search=${encodeURIComponent(search.text)}${search.kinds.map((kind) => `&kind=${encodeURIComponent(kind)}`).join("")}`
    : "";

export const getDashboardIssues = (limit = 10, cursor = "", search: DashboardSearch | null = null) =>
    request<DashboardIssues>(`/api/dashboard/issues?limit=${limit}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}${dashboardSearchQuery(search)}`);

export const getDashboardTimeline = (filter: DashboardTimelineFilter, cursor = "", search: DashboardSearch | null = null) =>
    request<DashboardTimeline>(`/api/dashboard/timeline?filter=${filter}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}${dashboardSearchQuery(search)}`);

// The newest operation of each vault, of any kind and status or, with kind,
// of that kind only.
export const getLatestVaultOperations = (kind = "") =>
    request<OperationEntry[]>(`/api/operations/latest-by-vault${kind ? `?kind=${encodeURIComponent(kind)}` : ""}`);

export const getOperation = (id: string, signal?: AbortSignal) =>
    request<OperationEntry[]>(`/api/operations?id=${encodeURIComponent(id)}`, { signal });

export function requireExactOperation(operationId: string, operations: OperationEntry[]) {
	const exact = operations.find((operation) => operation.id === operationId);
	if (!exact) throw new Error(t("ui.overview.operationLookupUnexpected"));
	return exact;
}

export const getActiveOperations = () =>
    request<OperationEntry[]>("/api/operations/active");

export const getOperationLive = (id: string, signal?: AbortSignal) =>
	request<OperationLiveResponse>(`/api/operations/live?id=${encodeURIComponent(id)}`, { signal });

// The files a "locked_files" backup skipped. The backend reads them from the
// operation's saved log on each request, so nothing extra is stored per run.
export const getOperationLockedFiles = (id: string, signal?: AbortSignal) =>
	request<{ files: string[] }>(`/api/operations/locked-files?id=${encodeURIComponent(id)}`, { signal });

type OperationLogWireResponse = Omit<OperationLogResponse, "output" | "rawBytes" | "readableBody" | "readableDiagnostics"> & {
	outputBase64: string;
	rawOutputBase64?: string;
};

function decodeOperationLogOutput(value: string) {
	const binary = window.atob(value);
	const bytes = Uint8Array.from(binary, (character) => character.charCodeAt(0));
	return new TextDecoder("utf-8").decode(bytes);
}

export const getOperationLog = async (id: string, signal?: AbortSignal, offset = 0) => {
	// The response already carries Cache-Control: no-store. A request-side cache
	// mode is unnecessary and can make an otherwise ordinary local fetch fail in
	// browser-specific networking paths.
	const response = await request<OperationLogWireResponse>(`/api/operations/output?id=${encodeURIComponent(id)}${offset > 0 ? `&offset=${offset}` : ""}`, { signal });
	const { outputBase64, rawOutputBase64, ...page } = response;
	const rawBytes = rawOutputBase64 === undefined ? undefined : Uint8Array.from(window.atob(rawOutputBase64), character => character.charCodeAt(0));
	return { ...page, output: decodeOperationLogOutput(outputBase64), ...(rawBytes ? { rawBytes } : {}) };
};

export const cancelOperation = (operationId: string) =>
	post<{ accepted: boolean }>("/api/operations/cancel", { operationId });

/* ------------------------------------------------------------------ */
/* Repositories                                                        */
/* ------------------------------------------------------------------ */

export const getRepositories = (signal?: AbortSignal) =>
    request<Repository[]>("/api/repositories", { signal });

export const getRepository = (id: string) =>
    request<Repository>(`/api/repository?id=${encodeURIComponent(id)}`);

export interface CreateRepositoryInput {
	creationIntentId?: string;
    engine: "restic" | "kopia";
    name: string;
    connector: string;
	coldStorage: boolean;
	archiveWriteClass?: "DEEP_ARCHIVE" | "GLACIER";
    location: string;
    description: string;
    password: string;
    passwordConfirmation: string;
    options: Record<string, string>;
	rcloneAuthSessionId?: string;
    checkSchedule: string;
    maintenanceSchedule: string;
	concurrencyMode: "reduced" | "native" | "increased" | "maximum";
	objectLock: ObjectLockSettings;
	// Requested Kopia error correction overhead; absent or 0 is off.
	eccOverheadPercent?: number;
	// Bandwidth limits in whole bytes per second; absent or 0 is no limit.
	uploadLimitBytesPerSecond?: number;
	downloadLimitBytesPerSecond?: number;
}

export interface ProfileMutationResult {
	profilePending?: boolean;
	warning?: string;
}

export interface JobSaveResult extends ProfileMutationResult {
	job: BackupJob;
}

export interface JobEnabledResult extends ProfileMutationResult {
	enabled: boolean;
	changed: boolean;
}

export interface RepositoryMutationResult extends ProfileMutationResult, ForegroundOutcome {
	id: string;
	name?: string;
	created?: boolean;
}

export interface VaultProfileSyncStatus {
	repositoryId: string;
	revision: number;
	lastError?: string;
	attemptCount: number;
	nextAttemptAt?: string;
	updatedAt: string;
}

export interface RepositoryConnectionIntent {
	id: string;
	connector: string;
	coldStorage: boolean;
	archiveWriteClass?: "DEEP_ARCHIVE" | "GLACIER";
	location: string;
	reviewedOptions?: Record<string, string>;
	mode: string;
	previewDigest: string;
	state: string;
	error?: string;
	createdAt: string;
	updatedAt: string;
}

export interface RepositoryCreationIntent {
	id: string;
	engine: "restic" | "kopia";
	connector: string;
	coldStorage: boolean;
	archiveWriteClass?: "DEEP_ARCHIVE" | "GLACIER";
	location: string;
	name: string;
	description: string;
	checkSchedule: string;
	maintenanceSchedule: string;
	concurrencyMode: "reduced" | "native" | "increased" | "maximum";
	objectLock?: ObjectLockSettings;
	// Requested Kopia error correction overhead; absent or 0 is off.
	eccOverheadPercent?: number;
	// The bandwidth limits the creation was prepared with, in bytes per
	// second (0 for none). A retry has to send the same values.
	uploadLimitBytesPerSecond?: number;
	downloadLimitBytesPerSecond?: number;
	canonicalIdentity: string;
	reviewedOptions?: Record<string, string>;
	phase: "prepared" | "native_started" | "native_ready";
	lastError?: string;
}

export const getVaultProfileSyncStatuses = () =>
	request<VaultProfileSyncStatus[]>("/api/vault-profile-sync");

// Retry only queues the pending recovery-profile update (202). The profile
// queue publishes it in the background, and getVaultProfileSyncStatuses keeps
// reporting it as pending until that finishes, so there is no sync result or
// warning to show from this call.
export const retryVaultProfileSync = (repositoryId: string) =>
	post<{ profilePending: true }>("/api/vault-profile-sync", { repositoryId });

export const createRepository = (input: CreateRepositoryInput, onProgress?: (record: VaultProgressRecord) => void) =>
	foreground(() => postWithVaultProgress<RepositoryMutationResult>("/api/repositories", input, onProgress));

export interface ExistingVaultStorageInput {
	connector: string;
	coldStorage: boolean;
	archiveWriteClass?: "DEEP_ARCHIVE" | "GLACIER";
	location: string;
	password: string;
	options: Record<string, string>;
	rcloneAuthSessionId?: string;
	profile_uuid?: string;
	// The saved vault that Reconnect was opened for. When the vault's recovery
	// profile can't be read, this is the only way the server can tell which of
	// this computer's vaults a new recovery profile would be for.
	reconnectRepositoryId?: string;
}

export interface RepositoryReconnectFields extends ExistingVaultStorageInput {
	passwordConfirmation: string;
	name: string;
	description: string;
	checkSchedule: string;
	maintenanceSchedule: string;
	concurrencyMode: "reduced" | "native" | "increased" | "maximum";
	objectLock: ObjectLockSettings;
	// The saved bandwidth limits in bytes per second, 0 for none.
	uploadLimitBytesPerSecond?: number;
	downloadLimitBytesPerSecond?: number;
}

export interface RcloneAuthStatus {
	sessionId: string;
	provider: string;
	status: "waiting_browser" | "question" | "ready";
	authorizationUrl?: string;
	question?: {
		id: string;
		prompt: string;
		defaultValue: string;
		choices: Array<{ value: string; label: string }>;
	};
}

export interface RcloneConfigActivation {
	path?: string;
	disposition: "retained" | "activated" | "indeterminate";
}

export interface RcloneLifecycleOutcome extends ForegroundOutcome {
	activation: RcloneConfigActivation;
	attached: boolean;
	usable?: boolean;
	failureStage?: RcloneApplicationFailureStage;
}

export type RcloneApplicationFailureStage =
	| "admission"
	| "saved_vault_validation"
	| "native_validation"
	| "protected_record_validation"
	| "config_activation"
	| "artifact_work"
	| "database_credential_update";

export const startRcloneAuthorization = (provider: string) =>
	foreground(() => post<RcloneAuthStatus>("/api/rclone/auth/start", { provider }));

export const continueRcloneAuthorization = (sessionId: string, answer: string) =>
	foreground(() => post<RcloneAuthStatus>("/api/rclone/auth/continue", { sessionId, answer }));

export const statusRcloneAuthorization = (sessionId: string) =>
	post<RcloneAuthStatus>("/api/rclone/auth/status", { sessionId });

export const closeRcloneAuthorization = (sessionId: string) =>
	post<void>(`/api/rclone/auth/session?id=${encodeURIComponent(sessionId)}`, undefined, "DELETE");

export const applyRcloneAuthorization = (sessionId: string, repositoryId: string) =>
	foreground(() => post<RcloneLifecycleOutcome>("/api/rclone/auth/apply", { sessionId, repositoryId }));

export const previewExistingVault = (input: ExistingVaultStorageInput, signal?: AbortSignal, onProgress?: (record: VaultProgressRecord) => void) =>
	foreground(() => onProgress ? postWithVaultProgress<ExistingVaultPreview>("/api/vaults/connect/preview", input, onProgress, signal) : request<ExistingVaultPreview>("/api/vaults/connect/preview", {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify(input),
		signal,
	}));

export const selectExistingVaultProfile = (input: ExistingVaultStorageInput, baseline: ExistingVaultPreview["baseline"], signal?: AbortSignal, onProgress?: (record: VaultProgressRecord) => void) =>
	foreground(() => onProgress ? postWithVaultProgress<ExistingVaultPreview>("/api/vaults/connect/profile", { ...input, baseline }, onProgress, signal) : request<ExistingVaultPreview>("/api/vaults/connect/profile", {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify({ ...input, baseline }),
		signal,
	}));

export const connectExistingVault = (input: ExistingVaultStorageInput & Record<string, unknown>, onProgress?: (record: VaultProgressRecord) => void) =>
	foreground(() => postWithVaultProgress<RepositoryMutationResult>("/api/vaults/connect", input, onProgress));

export const retryExistingVaultConnection = (input: {
	intentId: string;
	password: string;
	options: Record<string, string>;
	 rcloneAuthSessionId?: string;
}, onProgress?: (record: VaultProgressRecord) => void) => foreground(() => postWithVaultProgress<RepositoryMutationResult>("/api/vaults/connect/retry", input, onProgress));

export const getRepositoryConnectionIntents = () => request<RepositoryConnectionIntent[]>("/api/repository-connection-intents");
export const getRepositoryReconnectFields = (id: string) =>
	request<RepositoryReconnectFields>(`/api/repository?id=${encodeURIComponent(id)}&reconnect=true`);
export const cancelRepositoryConnectionIntent = (id: string) => foreground(() => post<void>(`/api/repository-connection-intents?id=${encodeURIComponent(id)}`, undefined, "DELETE"));
export const getRepositoryCreationIntents = () => request<RepositoryCreationIntent[]>("/api/repository-creation-intents");
export const deleteRepositoryCreationIntent = (id: string) => foreground(() => post<ProfileMutationResult | undefined>(`/api/repository-creation-intents?id=${encodeURIComponent(id)}`, undefined, "DELETE"));
export const getDormantRecoveryJobs = (repositoryId: string) => request<DormantRecoveryJob[]>(`/api/dormant-recovery-jobs?repositoryId=${encodeURIComponent(repositoryId)}`);
export const restoreDormantRecoveryJob = (repositoryId: string, jobId: string) => foreground(() => post<ProfileMutationResult>(`/api/dormant-recovery-jobs?repositoryId=${encodeURIComponent(repositoryId)}`, { jobId }));
export const discardDormantRecoveryJob = (repositoryId: string, jobId: string) => foreground(() => post<ProfileMutationResult>(`/api/dormant-recovery-jobs?repositoryId=${encodeURIComponent(repositoryId)}&jobId=${encodeURIComponent(jobId)}`, undefined, "DELETE"));
// No body on a clean success (204); a ForegroundOutcome when the new
// credentials were saved but a cleanup after that did not finish.
export const updateRepositoryCredentials = (repositoryId: string, options: Record<string, string>) => foreground(() => post<ForegroundOutcome | undefined>("/api/repository/credentials", { repositoryId, options }, "PUT"));

export interface RcloneRemoteEntry {
	name: string;
	type: string;
}

// Lists the remotes in the user's rclone.conf for the Any Rclone Remote form.
// Only the settings that decide which remotes rclone sees are sent; the rclone
// config password and the environment variables travel only in this body.
// Each call runs rclone and briefly writes a check file next to rclone.conf.
export const listRcloneRemotes = (options: Record<string, string>, signal?: AbortSignal) =>
	request<{ remotes: RcloneRemoteEntry[] }>("/api/vaults/rclone-remote/remotes", {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify({ options }),
		signal,
	});

export const getIntegrations = () =>
    request<IntegrationCatalog>("/api/integrations");

export const getEngines = () =>
    request<{ engines: EngineDescriptor[]; replicaroVersion: string }>("/api/engines");

// withFiles is the job-source picker's file mode: the listing also carries the
// folder's files, and a path that is a file opens the folder that holds it.
// Every other picker leaves it off and sends the plain folders-only request.
export const browseDirectories = (path = "", signal?: AbortSignal, withFiles = false) => {
	const query = [path ? `path=${encodeURIComponent(path)}` : "", withFiles ? "files=1" : ""].filter(Boolean).join("&");
	return request<DirectoryListing>(`/api/filesystem/directories${query ? `?${query}` : ""}`, { signal });
};

// Whether a typed job source is a file, a folder or neither. The new-job form
// uses the answer only to grey out the settings a single file can't use;
// whether the path can be a job source is decided when the job is saved.
export const lookupSourcePathKind = (path: string, signal?: AbortSignal) =>
	request<{ kind: SourcePathKind }>(`/api/filesystem/directories?path=${encodeURIComponent(path)}&kind=1`, { signal });

// Vault removal runs in the background: the answer is the queued operation.
// discardRecoveryProfile is the explicit Remove anyway after a removal failed
// because the vault's recovery profile could not be updated.
export const deleteRepository = (id: string, discardRecoveryProfile = false) =>
	post<TrackedOperationStart>(`/api/repositories?id=${encodeURIComponent(id)}${discardRecoveryProfile ? "&discardRecoveryProfile=true" : ""}`, undefined, "DELETE");

export const getVaultSizeStatus = (repositoryId: string) =>
    request<import("../types").VaultSizeStatus>(`/api/repository/vault-size?id=${encodeURIComponent(repositoryId)}`);

export const prepareVaultSize = (repositoryId: string, force = false) =>
    post<import("../types").VaultSizeStatus>(`/api/repository/vault-size/prepare?id=${encodeURIComponent(repositoryId)}&force=${force}`, {});

// Restore, restore of selected items, manual check and maintenance, and
// snapshot and job deletion run in the background. Their request only queues
// the operation and answers with its ID; progress, cancel and the result are
// read from the operation (dashboard live log, /api/operations).
export interface TrackedOperationStart {
	operationId: string;
}

// Always a whole-vault check. The backend no longer offers a snapshot-scoped
// check and refuses a snapshotId parameter.
export const checkRepository = (id: string) =>
	post<TrackedOperationStart>(`/api/repository/check?id=${encodeURIComponent(id)}`);

export const runMaintenance = (id: string) =>
	post<TrackedOperationStart>(`/api/repository/maintenance?id=${encodeURIComponent(id)}`);

export interface VaultOwnershipStatus {
	isOwner: boolean;
	ownerProfileUUID: string;
	localProfileUUID: string;
	ownerDisplay: { computerName: string; operatingSystem: string };
	localDisplay: { computerName: string; operatingSystem: string };
	integritySchedule: string;
	maintenanceSchedule: string;
	objectLock: ObjectLockSettings;
	message: string;
	takeoverExplanation: string;
	// "unfinished": this computer started a takeover that did not complete.
	// Finish takeover sends forceVaultOwnershipTakeover again, which resumes
	// it. Another computer's unfinished takeover is not a status: the request
	// fails with the code "owner_transfer_elsewhere".
	ownerTransfer?: "unfinished";
}

export const getVaultOwnership = (id: string) =>
	request<VaultOwnershipStatus>(`/api/repository/ownership?id=${encodeURIComponent(id)}`, { cache: "no-store" });

export const forceVaultOwnershipTakeover = (id: string, reviewedOwnerProfileUUID: string) =>
	foreground(() => post<VaultOwnershipStatus>(`/api/repository/ownership?id=${encodeURIComponent(id)}`,
		{ reviewedOwnerProfileUUID, confirmed: true }));

export interface VaultPasswordChangeResult {
	repositoryId: string;
	operationUUID: string;
	phase: string;
	native: { engine: string; status: string; processStarted?: boolean; output?: string; mutationDisposition?: "unknown" | "rejected_before_mutation" };
	sidecarStatus: string;
	cleanupPending: boolean;
	message: string;
	resticKeyTruth?: string;
	// Startup recovery is finishing this change right now; a Retry would be refused.
	recovering?: boolean;
}

// The password change and its retry run in the background; the saved phase
// record, read with getVaultPasswordChangeStatus, stays the recovery authority.
export const changeVaultPassword = (repositoryId: string, newPassword: string, passwordConfirmation: string) =>
	post<TrackedOperationStart>("/api/repository/password", {
		repositoryId, newPassword, passwordConfirmation,
	});

export const getVaultPasswordChangeStatus = (repositoryId: string) =>
	request<VaultPasswordChangeResult>(`/api/repository/password?id=${encodeURIComponent(repositoryId)}`);

// Every vault's unfinished password change in one request; a vault without
// one is not listed.
export const getVaultPasswordChangeStatuses = () =>
	request<VaultPasswordChangeResult[]>("/api/repository/password/statuses");

export const retryVaultPasswordChange = (repositoryId: string) =>
	post<TrackedOperationStart>("/api/repository/password/retry", { repositoryId });

export const updateRepositorySchedules = (input: {
    repositoryId: string;
    checkSchedule: string;
    maintenanceSchedule: string;
	concurrencyMode: "reduced" | "native" | "increased" | "maximum";
	autoUnlock: boolean;
	objectLock: ObjectLockSettings;
	profilePreferencesOnly?: boolean;
	// Whole bytes per second, 0 to clear a limit. The server keeps the saved
	// limit for a field that is left out, so the settings form sends both.
	uploadLimitBytesPerSecond: number;
	downloadLimitBytesPerSecond: number;
}) => post<TrackedOperationStart>("/api/repository/schedules", input, "PUT");

/* ------------------------------------------------------------------ */
/* Snapshots                                                           */
/* ------------------------------------------------------------------ */

export const listSnapshots = (repositoryId: string, signal?: AbortSignal) =>
    request<Snapshot[]>(
        `/api/repository/snapshots?id=${encodeURIComponent(repositoryId)}`,
        { signal }
    );

export const listCachedSnapshots = (repositoryId: string, signal?: AbortSignal) =>
	request<Snapshot[]>(
		`/api/repository/snapshots?id=${encodeURIComponent(repositoryId)}&mode=cached`,
		{ signal }
	);

export const refreshRestoreSnapshots = (repositoryId: string, signal?: AbortSignal) =>
	request<Snapshot[]>(
		`/api/repository/snapshots?id=${encodeURIComponent(repositoryId)}&mode=cached`,
		{ signal }
	);

// One page of a snapshot folder, paged like File History.
export interface SnapshotFilesPage {
	entries: SnapshotEntry[];
	raw: string;
	offset?: number;
	nextOffset?: number;
	hasMore?: boolean;
}

export const listSnapshotFiles = (
    repositoryId: string,
    snapshotId: string,
	nativeRootId: string,
    path: string,
    signal?: AbortSignal,
	offset = 0
) =>
    request<SnapshotFilesPage>(
        `/api/snapshot/files?id=${encodeURIComponent(repositoryId)}` +
            `&snapshotId=${encodeURIComponent(snapshotId)}` +
			`&nativeRootId=${encodeURIComponent(nativeRootId)}` +
            `&path=${encodeURIComponent(path)}` +
			`&offset=${offset}`,
        { signal }
    );

export const deleteSnapshot = (repositoryId: string, snapshotId: string) =>
    post<TrackedOperationStart>(
        `/api/snapshot?id=${encodeURIComponent(repositoryId)}` +
            `&snapshotId=${encodeURIComponent(snapshotId)}`,
        undefined,
        "DELETE"
    );

export const restoreSnapshot = (input: {
    repositoryId: string;
    snapshotId: string;
    path: string;
	nativeRootId?: string;
    targetPath: string;
    conflictMode: string;
    originalLocation?: boolean;
}) => post<TrackedOperationStart>("/api/restore", input);

export interface IndexedResult<T> {
    items: T[];
    indexing: boolean;
    index: MetadataIndexState;
    offset: number;
    nextOffset: number;
    hasMore: boolean;
	revision: number;
	storageModel?: "snapshot_repository";
}

// File History keeps one item per backup date in items (paged), and gives the
// file's complete list of versions in versions on every page. A folder has no
// versions: folders stay per backup date.
export interface FileHistoryResult extends IndexedResult<FileVersion> {
	versions: FileHistoryVersion[];
}

export const retryFileIndex = (repositoryId: string) =>
    post<{ admitted: boolean }>(`/api/files/index/retry?id=${encodeURIComponent(repositoryId)}`);

export interface MetadataPreparationStatus {
	index: MetadataIndexState;
	readySnapshotIds: string[];
	running: boolean;
	pending: boolean;
	paused: boolean;
	stage: "" | "queued" | "preparing" | "refreshing_headers" | "indexing_entries";
	completeHeaderListing: boolean;
	admitted?: boolean;
}

export const prepareMetadata = (repositoryId: string, action: "access" | "retry" | "force") =>
	post<MetadataPreparationStatus>(`/api/metadata/prepare?id=${encodeURIComponent(repositoryId)}`, { action });

// "Delete cache and reindex" for one vault. "usable" means the cache opened
// and passed its check, so nothing was deleted. Nothing is deleted either
// when it is refused with metadata_cache_reset_busy,
// metadata_cache_delete_failed or metadata_cache_blocked.
export const resetMetadataCache = (repositoryId: string) =>
	post<{ result: "deleted" | "usable" }>(`/api/metadata/cache/reset?id=${encodeURIComponent(repositoryId)}`);

export const getMetadataStatus = (repositoryId: string, signal?: AbortSignal) =>
	request<MetadataPreparationStatus>(`/api/metadata/status?id=${encodeURIComponent(repositoryId)}`, { signal });

export const searchFiles = (repositoryId: string, query: string, offset = 0, signal?: AbortSignal, revision?: number) =>
    request<IndexedResult<FileSearchResult>>(
        `/api/files/search?id=${encodeURIComponent(repositoryId)}` +
			`&q=${encodeURIComponent(query)}&offset=${offset}` +
			(offset > 0 && revision !== undefined ? `&revision=${revision}` : ""),
        { signal }
    );

export const browseFiles = (
	repositoryId: string,
	parent = "",
	source = "",
	offset = 0,
	signal?: AbortSignal,
	revision?: number
) => request<IndexedResult<FileBrowseEntry>>(
	`/api/files/browse?id=${encodeURIComponent(repositoryId)}` +
		(source ? `&source=${encodeURIComponent(source)}` : "") +
		(parent ? `&parent=${encodeURIComponent(parent)}` : "") +
		`&offset=${offset}` +
		(offset > 0 && revision !== undefined ? `&revision=${revision}` : ""),
	{ signal }
);

export const getFileHistory = (
    repositoryId: string,
    path: string,
    source = "",
    offset = 0,
	signal?: AbortSignal,
	revision?: number
) =>
    request<FileHistoryResult>(
        `/api/files/history?id=${encodeURIComponent(repositoryId)}` +
            `&path=${encodeURIComponent(path)}` +
            (source ? `&source=${encodeURIComponent(source)}` : "") +
			`&offset=${offset}` +
			(offset > 0 && revision !== undefined ? `&revision=${revision}` : ""),
        { signal }
    );

// targetPath is the one destination for all items. For one destination per item
// it is empty and every item has its own targetPath instead.
export const restoreSelection = (input: {
    repositoryId: string;
    targetPath: string;
	items: Array<{
		snapshotId: string;
		path: string;
		nativeRootId: string;
		targetPath?: string;
	}>;
    conflictMode: string;
}) => post<TrackedOperationStart>("/api/restore-selection", input);

/* ------------------------------------------------------------------ */
/* Comparing two backups                                               */
/* ------------------------------------------------------------------ */

// What one backup holds at a path. modified is in Unix seconds and missing
// when unknown; mode is only sent when the permissions changed; file marks a
// regular file, the only kind that can be restored or downloaded by itself.
export interface BackupComparisonSide {
	size?: string;
	modified?: number;
	mode?: string;
	isDir?: boolean;
	file?: boolean;
}

// One thing that differs. A side that doesn't have the path is missing. The
// path is empty for a source that is itself a file.
export interface BackupComparisonRow {
	path: string;
	change: "added" | "removed" | "changed" | "date" | "permissions" | "dateAndPermissions";
	older?: BackupComparisonSide;
	newer?: BackupComparisonSide;
}

// Identifies this open page to the backend, which ends the page's earlier
// comparison before it starts the next one. crypto.randomUUID is missing on a
// page that isn't served over HTTPS or from this computer.
const comparisonPageId = Array.from(crypto.getRandomValues(new Uint32Array(4)), (value) => value.toString(16)).join("-");

// The comparison runs inside the request, for as long as the engine needs, and
// holds the vault meanwhile. Aborting the request ends it.
export const compareSnapshots = (input: { repositoryId: string; olderSnapshotId: string; newerSnapshotId: string }, signal: AbortSignal) =>
	request<{ changes: BackupComparisonRow[] }>("/api/snapshots/compare", {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify({ ...input, pageId: comparisonPageId }),
		signal,
	});

/* ------------------------------------------------------------------ */
/* Single-file download                                                */
/* ------------------------------------------------------------------ */

// One file in one backup, named the way a selected restore names it: the
// backup, its exact native root and the path under that root. An empty path
// is a single-file source itself.
export interface DownloadTarget {
	repositoryId: string;
	snapshotId: string;
	nativeRootId: string;
	path: string;
}

export interface DownloadTicket {
	url: string;
	fileName: string;
	expiresInSeconds: number;
	// The ID the download is recorded under once the browser's request has
	// started it (see getOperation); nothing exists under it before that.
	operationId: string;
}

// The ticket request makes every check (vault, backup, path, regular file,
// vault not busy) without taking the vault or recording anything. The
// returned url works once, for about 30 seconds, and only for the browser's
// own download; see startBrowserDownload.
export const requestDownloadTicket = (target: DownloadTarget) =>
	post<DownloadTicket>("/api/download/ticket", target);

// startBrowserDownload hands a ticket's url to the browser's own download
// manager: a same-origin link with the download attribute, clicked once.
// The server offers the file under its own name (a browser may change
// characters it doesn't allow in a file name: Chromium replaced a double quote
// with "_" and dropped a leading dot), the browser shows the transfer in its
// own download list, and the page stays where it is. When the address answers
// an error instead of the file (a used ticket, a vault that became busy since
// the ticket), the page can't see that answer, only that no download was
// recorded under the ticket's operation ID (see FileDownloadButton); Chromium
// lists a failed download and saves nothing (Firefox and Safari have not been
// tested). The
// file must never be fetched into the page and saved from there: the page
// would hold the whole file in memory. Don't swap this for window.location,
// window.open or a form submit either: those navigate (or open a tab) when
// the answer isn't an attachment.
export function startBrowserDownload(url: string) {
	const link = document.createElement("a");
	link.href = url;
	link.download = "";
	link.hidden = true;
	document.body.append(link);
	try {
		link.click();
	} finally {
		link.remove();
	}
}

/* ------------------------------------------------------------------ */
/* Backup jobs                                                         */
/* ------------------------------------------------------------------ */

export const getJobs = () => request<BackupJob[]>("/api/jobs");

export interface JobInput {
    id?: string;
    name: string;
    source: string;
    repositoryIds: string[];
    schedule: string;
    retention: number;
	retentionHourly?: number;
	retentionDaily?: number;
	retentionWeekly?: number;
	retentionMonthly?: number;
	retentionYearly?: number;
    excludes: string;
	skipNoBackupFolders: boolean;
	skipCacheDirFolders: boolean;
	skipMarkerFileName: string;
	skipCloudOnlyFiles: boolean;
	tag: string;
	beforeScriptPath: string;
	beforeScriptMustSucceed: boolean;
	afterScriptPath: string;
	afterScriptMustSucceed: boolean;
	    engineSettings: Record<string, { additionalOptions?: string[] }>;
	    enabled?: boolean;
	// Sent with every update: the revision of the job the edit was made from.
	// The backend refuses an update without it. A new job has no revision yet.
	revision?: string;
}

export const createJob = (input: JobInput) => foreground(() => post<JobSaveResult>("/api/jobs", input));

export const updateJob = (input: JobInput) =>
	foreground(() => post<JobSaveResult>("/api/jobs", input, "PUT"));

export const deleteJob = (id: string) =>
	post<TrackedOperationStart>(`/api/jobs?id=${encodeURIComponent(id)}`, undefined, "DELETE");

export interface ManualTargetAdmissionResult {
    repositoryId: string;
    status: "admitted" | "storage_unavailable" | "busy" | "policy_not_ready";
    reasonCode?: string;
    operationId?: string;
}

export interface ManualJobRunResult {
    status: "admission_complete";
    count: number;
    results: ManualTargetAdmissionResult[];
}

export const runJob = (id: string, repositoryId?: string) =>
    post<ManualJobRunResult>(`/api/jobs/run?id=${encodeURIComponent(id)}${repositoryId ? `&repositoryId=${encodeURIComponent(repositoryId)}` : ""}`);

export const setJobEnabled = (id: string, enabled: boolean) =>
	foreground(() => post<JobEnabledResult>(`/api/jobs/enabled?id=${encodeURIComponent(id)}`, { enabled }, "PUT"));

// "Update job source": the chosen folder becomes the job's alias. The backend
// never replaces the immutable source. Without `confirmed` the backend may
// return a folder check instead of saving; the caller shows it and resubmits
// with `confirmed: true` only when the user chooses to continue.
export const updateJobSource = (id: string, path: string, confirmed = false) =>
	foreground(() => post<JobSourceUpdateResult>("/api/jobs/source", { id, path, confirmed }));

export const getJobStatus = () =>
    request<{ running: Record<string, string>; targets: Array<{ jobId: string; repositoryId: string; repositoryName: string; operationId: string; status: string }> }>("/api/jobs/status");

/* ------------------------------------------------------------------ */
/* Engine, logs, settings                                              */
/* ------------------------------------------------------------------ */

export const getEngineInfo = () => request<EngineInfo>("/api/engine");

export const getSettings = () => request<Settings>("/api/settings");

export const getSupportReport = (signal?: AbortSignal) => request<SupportReport>("/api/support/report", { signal, cache: "no-store" });

export const saveSettings = (settings: Settings) => {
    // Both locale values are read-only backend resolutions. The settings POST
    // decoder rejects unknown fields, so neither may be echoed back.
    const writable = { ...settings };
    delete writable.effectiveLocale;
    delete writable.systemLocale;
    return foreground(() => post("/api/settings", writable));
};

export interface NotificationUrlTestResult {
	/** 1-based position in the list after blank lines are dropped. */
	index: number;
	/** "webhook" for http(s), otherwise the URL scheme. */
	type: string;
	ok: boolean;
	error?: string;
}

// The URLs and the URL title prefix go as typed, unsaved; the server cleans
// and checks them the same way it does on save and answers 400 when the list
// or the prefix itself is invalid.
export const testNotificationUrls = (urls: string[], titlePrefix: string) =>
	post<{ results: NotificationUrlTestResult[] }>("/api/settings/notification-urls/test", { urls, titlePrefix });

// The desktop title prefix goes as typed, unsaved, and is cleaned and checked
// as on save. The server answers 400 with its English error text when desktop
// notifications aren't available, the prefix is too long, or the desktop
// refused the notification.
export const testDesktopNotification = (titlePrefix: string) =>
	post<void>("/api/settings/desktop-notification/test", { titlePrefix });

export const getAppUpdateStatus = () => request<AppUpdateStatus>("/api/app-update/status");

export const checkForAppUpdate = () => post<AppUpdateStatus>("/api/app-update/check");

export const skipAppUpdateVersion = (version: string) =>
	post<AppUpdateStatus & { stored: boolean }>("/api/app-update/skip", { version });

export const openAppUpdateDownload = (version: string) =>
	post<void>("/api/app-update/open", { version });
