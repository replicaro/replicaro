import { useCallback, useState } from "react";
import { APIError } from "../services/api";

// Why a vault's File History cache can't be used, from the coded 409 every
// route that reads the cache answers with.
export type MetadataCacheProblem = "damaged" | "newer" | "other_connection" | "upgrade_failed" | "unavailable" | "blocked";

const problemsByCode: Record<string, MetadataCacheProblem> = {
	metadata_cache_damaged: "damaged",
	metadata_cache_newer: "newer",
	metadata_cache_other_connection: "other_connection",
	metadata_cache_upgrade_failed: "upgrade_failed",
	metadata_cache_unavailable: "unavailable",
	metadata_cache_blocked: "blocked",
};

export function metadataCacheProblemOf(reason: unknown): MetadataCacheProblem | null {
	if (!(reason instanceof APIError) || reason.status !== 409 || !reason.code) return null;
	return Object.hasOwn(problemsByCode, reason.code) ? problemsByCode[reason.code] : null;
}

// A cache that usually comes back on its own (locked, busy, disk full) only
// gets Retry. After this many Retry clicks in a row that still get that
// reason, the notice also offers the delete. A blocked cache never does:
// what's in the way isn't the cache file.
export const RETRIES_BEFORE_DELETE_OFFER = 3;

export const offersDeleteAtOnce = (problem: MetadataCacheProblem) =>
	problem === "damaged" || problem === "newer" || problem === "other_connection" || problem === "upgrade_failed";
export const isTemporary = (problem: MetadataCacheProblem) => problem === "unavailable" || problem === "blocked";

// hidden: an answer came from the cache since, but the load it belongs to
// hasn't ended. If that load still fails, the notice comes back with its count.
type ProblemState = { vault: string; problem: MetadataCacheProblem | null; hidden: boolean; failedRetries: number };

const noProblem = (vault: string): ProblemState => ({ vault, problem: null, hidden: false, failedRetries: 0 });

// What the page has seen of one vault's cache during this visit. Nothing is
// saved: the Retry count starts over with a new visit, another vault, a load
// that ends without a cache problem, or a different reason. Reads the page
// makes on its own don't count as a Retry. Once damage has been seen the notice
// stays for the visit, whatever later reads answer; the other reasons go away
// with the next successful read. Only the delete itself replaces damage: it
// deleted the cache, found it usable, or found it blocked.
//
// The vault's load calls answered for each answer that came from the cache and
// loaded when it ends without a cache problem. A cache with an unreadable part
// can answer the first reads of every load and fail a later one, so only
// loaded starts the count over.
//
// failed, answered and loaded take the vault they are about. Restore starts the
// load of a newly picked vault before it has rendered with it, so "the vault
// on screen" would still be the previous one there.
export function useMetadataCacheProblem(vault: string) {
	const [state, setState] = useState<ProblemState>(() => noProblem(vault));
	const current = state.vault === vault ? state : noProblem(vault);
	const failed = useCallback((id: string, problem: MetadataCacheProblem, fromRetry = false) => setState((previous) => {
		const base = previous.vault === id ? previous : noProblem(id);
		if (base.problem === "damaged") return base;
		const counted = fromRetry && isTemporary(problem) ? 1 : 0;
		return { vault: id, problem, hidden: false, failedRetries: (base.problem === problem ? base.failedRetries : 0) + counted };
	}), []);
	const answered = useCallback((id: string) => setState((previous) => {
		if (previous.vault !== id) return noProblem(id);
		return previous.problem === null || previous.problem === "damaged" || previous.hidden ? previous : { ...previous, hidden: true };
	}), []);
	const loaded = useCallback((id: string) => setState((previous) =>
		previous.vault === id && (previous.problem === null || previous.problem === "damaged") ? previous : noProblem(id)), []);
	// The delete can end after the page moved to another vault, whose problem
	// cleared and blocked must leave alone.
	// After the cache was deleted, or found usable by the delete's own check.
	const cleared = useCallback(() => setState((previous) => previous.vault === vault ? noProblem(vault) : previous), [vault]);
	// After the delete found the cache blocked. Deleting can't help then, so
	// this replaces damage seen earlier, which would offer the delete again.
	const blocked = useCallback(() => setState((previous) => previous.vault === vault ? { ...noProblem(vault), problem: "blocked" } : previous), [vault]);
	return { problem: current.hidden ? null : current.problem, failedRetries: current.failedRetries, failed, answered, loaded, cleared, blocked };
}
