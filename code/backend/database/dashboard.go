package database

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/local/replicaro/models"
)

const dashboardIssuesReviewedAtKey = "dashboardIssuesReviewedAt"

var (
	ErrInvalidDashboardIssueCursor = errors.New("invalid dashboard issue cursor")
	ErrInvalidDashboardSearch      = errors.New("invalid dashboard search")
)

// DashboardSearch narrows a dashboard feed (a timeline tab or Issues) to the
// entries that match. Text is matched as File History search matches (case
// and accents ignored, * and ? as wildcards) against an operation's stored
// title, the name of the vault its repository_id points to and its engine,
// and against a log entry's message. Kinds are operation kinds: an operation
// of one of them matches whatever its title, vault name and engine.
//
// The kinds are chosen by the page, not derived here from Text. Users search
// for the job type by the word they see ("Integrity check", "Space
// reclamation", or the same in their language), and that word is a translated
// label that appears nowhere in the database: stored titles say "Check:" or
// "Maintenance:" in English. Only the page knows the labels of the language
// it shows, so it sends the kinds whose label matches the text.
//
// A search needs text. The kinds are only the page's reading of that text
// (the job types whose label matches it), so without text they stand for
// nothing: an empty or blank Text is no search at all, whatever Kinds came
// with it, and the feed is exactly the unsearched one. That also means the
// queries never see an empty pattern, which would have to be kept from
// matching the empty engine of a job deletion or an empty log message.
type DashboardSearch struct {
	Text  string
	Kinds []string
}

// MaxDashboardSearchTextLength bounds the search text, in characters. It is
// far above anything a title or vault name needs and only stops a request
// from making every row fold and compare an arbitrarily long pattern.
const MaxDashboardSearchTextLength = 200

// A search may name at most maxDashboardSearchKinds kinds of at most
// maxDashboardSearchKindLength bytes each. The page sends about ten short
// ones; the bounds only keep a request small.
//
// There is deliberately no list of known kinds here. The kinds are matched
// against the stored kind column, so a name that no operation has simply
// matches nothing. A list here would have to be kept in step with the page's,
// and a kind the page learns before the server does would turn every search
// whose text matches that kind's label into a refused request.
const (
	maxDashboardSearchKinds      = 32
	maxDashboardSearchKindLength = 64
)

// dashboardSearchQuery is a validated DashboardSearch in the form the feed
// queries bind: active is 0 for no search, pattern is the folded LIKE
// pattern of the text and kinds is a JSON array for json_each. Every value is
// bound as a parameter, never written into SQL.
type dashboardSearchQuery struct {
	active  int
	pattern string
	kinds   string
}

func newDashboardSearchQuery(search DashboardSearch) (dashboardSearchQuery, error) {
	text := strings.TrimSpace(search.Text)
	// SQLite's LIKE stops reading its pattern at a NUL, so a NUL would cut the
	// search short ("abc\x00" would match anything ending in "abc", and "\x00"
	// everything). No title, name or message is searched for with one.
	if utf8.RuneCountInString(text) > MaxDashboardSearchTextLength || strings.ContainsRune(text, 0) ||
		len(search.Kinds) > maxDashboardSearchKinds {
		return dashboardSearchQuery{}, ErrInvalidDashboardSearch
	}
	for _, kind := range search.Kinds {
		if len(kind) > maxDashboardSearchKindLength {
			return dashboardSearchQuery{}, ErrInvalidDashboardSearch
		}
	}
	query := dashboardSearchQuery{kinds: "[]"}
	if text == "" {
		return query, nil
	}
	kinds, err := json.Marshal(append([]string{}, search.Kinds...))
	if err != nil {
		return dashboardSearchQuery{}, err
	}
	query.active = 1
	query.kinds = string(kinds)
	// The timeline search follows File History search on purpose, so the two
	// searches of the app behave alike: the same folding (case and accents are
	// ignored) and the same wildcards, * for any run of characters and ? for
	// exactly one, while %, _ and \ match only themselves. The page matches
	// the job-type labels by the same rule (searchForText in Overview.tsx);
	// change both together, or a text would find a job type by its label in
	// one half and not in the other.
	query.pattern = searchLikePattern(foldMetadataSearchText(text))
	return query, nil
}

// dashboardOperationSearchSQL is the condition that a row of operations
// matches the search; it takes dashboardSearchQuery.operationArgs. A row whose
// repository_id names no vault (none, or one since removed) has no vault name
// to match.
const dashboardOperationSearchSQL = `(? = 0
	OR replicaro_search_fold(title) LIKE ? ESCAPE char(92)
	OR replicaro_search_fold((SELECT name FROM repositories WHERE repositories.id = operations.repository_id)) LIKE ? ESCAPE char(92)
	OR replicaro_search_fold(engine) LIKE ? ESCAPE char(92)
	OR kind IN (SELECT value FROM json_each(?)))`

func (query dashboardSearchQuery) operationArgs() []any {
	return []any{query.active, query.pattern, query.pattern, query.pattern, query.kinds}
}

// dashboardLogSearchSQL is the condition that an activity_log row matches the
// search; it takes dashboardSearchQuery.logArgs. A log entry has no kind, so
// only its message can match.
const dashboardLogSearchSQL = `(? = 0
	OR replicaro_search_fold(message) LIKE ? ESCAPE char(92))`

func (query dashboardSearchQuery) logArgs() []any {
	return []any{query.active, query.pattern}
}

// matchesStuckKopiaPolicy reports whether a stuck Kopia policy matches the
// search. That issue is a current condition, not a stored row, so the feed
// query can't filter it and it is filtered here. Its title is the vault's
// name and its engine is always Kopia (the page says "A Kopia process for
// this vault is stuck"); it has no operation kind. The comparison is still
// SQLite's own LIKE over replicaro_search_fold with the same pattern, the
// expression the stored rows are matched with, so the two can't come to
// disagree about case, accents or wildcards. Keep it in SQL for that reason.
func (query dashboardSearchQuery) matchesStuckKopiaPolicy(db queryer, policy StuckKopiaPolicy) (bool, error) {
	if query.active == 0 {
		return true, nil
	}
	var matches bool
	err := db.QueryRow(`SELECT replicaro_search_fold(?) LIKE ? ESCAPE char(92) OR replicaro_search_fold(?) LIKE ? ESCAPE char(92)`,
		policy.Name, query.pattern, "kopia", query.pattern).Scan(&matches)
	return matches, err
}

// matchesMetadataCacheIssue reports whether a vault's unusable File History
// cache matches the search. Like a stuck Kopia policy it is a current
// condition, not a stored row; its title is the vault's name, matched with the
// same SQL expression as the stored rows.
func (query dashboardSearchQuery) matchesMetadataCacheIssue(db queryer, issue MetadataCacheIssue) (bool, error) {
	if query.active == 0 {
		return true, nil
	}
	var matches bool
	err := db.QueryRow(`SELECT replicaro_search_fold(?) LIKE ? ESCAPE char(92)`, issue.Name, query.pattern).Scan(&matches)
	return matches, err
}

func GetDashboardStats(db *sql.DB) (models.DashboardStats, error) {
	stats := models.DashboardStats{}
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()

	reviewedAt, err := dashboardIssuesReviewedAt(tx)
	if err != nil {
		return stats, err
	}
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM repositories`,
	).Scan(&stats.RepositoryCount); err != nil {
		return stats, err
	}

	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM backup_jobs`,
	).Scan(&stats.JobCount); err != nil {
		return stats, err
	}

	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM backup_jobs WHERE enabled = 1`,
	).Scan(&stats.EnabledJobs); err != nil {
		return stats, err
	}

	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM operations
		 WHERE kind = 'backup' AND job_id != '' AND status = 'success'`,
	).Scan(&stats.SuccessfulRuns); err != nil {
		return stats, err
	}

	// FailedRuns is intentionally the count of all unreviewed system issues,
	// including failed/interrupted/partial restores, checks, maintenance, and WARN/ERROR
	// activity entries. It powers the dashboard's global “Issues” state;
	// do not narrow it to backup targets. Target protection health is calculated
	// separately from each enabled job target's latest status in the frontend.
	// WarningRuns is the subset at the same review cutoff, so severity does not
	// require renaming the existing serialized issue-count field or another read.
	// The cutoff is the same condition the Issues list uses for its "new" marker.
	if err := tx.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(warning), 0) FROM (
			SELECT CASE WHEN status = 'completed_with_issues' THEN 1 ELSE 0 END AS warning FROM operations
			 WHERE status IN ('failed', 'interrupted', 'partial', 'completed_with_issues', 'reconnect_required')
			   AND `+dashboardNewSinceReview(issueOperationTime)+`
			 UNION ALL
			SELECT CASE WHEN level = 'WARN' THEN 1 ELSE 0 END AS warning FROM activity_log
			 WHERE level IN ('ERROR', 'WARN')
			   AND `+dashboardNewSinceReview("timestamp")+`
		)`,
		reviewedAt, reviewedAt, reviewedAt,
		reviewedAt, reviewedAt, reviewedAt,
	).Scan(&stats.FailedRuns, &stats.WarningRuns); err != nil {
		return stats, err
	}
	stuck, err := StuckKopiaPolicies(tx, time.Now())
	if err != nil {
		return stats, err
	}
	for _, policy := range stuck {
		if issueNewSince(policy.StuckAt, reviewedAt) {
			stats.FailedRuns++
		}
	}
	cacheIssues, err := MetadataCacheIssues(db, tx)
	if err != nil {
		return stats, err
	}
	for _, issue := range cacheIssues {
		if issueNewSince(issue.Since, reviewedAt) {
			stats.FailedRuns++
			stats.WarningRuns++
		}
	}

	if err := tx.QueryRow(
		`SELECT COALESCE((SELECT operation_steps.finished_at
		 FROM operations
		 JOIN operation_steps
		   ON operation_steps.operation_id = operations.id
		  AND operation_steps.domain = 'native'
		  AND operation_steps.kind = 'backup'
		  AND operation_steps.status = 'succeeded'
		 WHERE operations.kind = 'backup'
		   AND operations.job_id != ''
		   AND operations.status IN ('success', 'completed_with_issues')
		   AND julianday(operation_steps.finished_at) IS NOT NULL
		 ORDER BY julianday(operation_steps.finished_at) DESC, operations.id DESC LIMIT 1), '')`,
	).Scan(&stats.LastBackup); err != nil {
		return stats, err
	}

	if err := tx.Commit(); err != nil {
		return models.DashboardStats{}, err
	}
	return stats, nil
}

// ListDashboardIssues returns issue events independently from the general
// operation history, so newer successful operations cannot displace failures
// from the dashboard's Issues view. Issues whose time is missing or unreadable
// come first (after any stuck Kopia policy), so they are never lost among the
// rest. A log entry's missing (NULL) timestamp or message is returned as an
// empty string.
func ListDashboardIssues(db *sql.DB, limit int, cursor string) (models.DashboardIssues, error) {
	return SearchDashboardIssues(db, DashboardSearch{}, limit, cursor)
}

// SearchDashboardIssues is ListDashboardIssues narrowed to the issues that
// match search. The search only removes rows; order and cursors are those of
// the unsearched feed, so a later page continues where the last one ended.
func SearchDashboardIssues(db *sql.DB, search DashboardSearch, limit int, cursor string) (models.DashboardIssues, error) {
	searchQuery, err := newDashboardSearchQuery(search)
	if err != nil {
		return models.DashboardIssues{}, err
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 200 {
		limit = 200
	}
	beforeSeconds, beforeNanos, beforeID, err := decodeDashboardCursor(cursor, ErrInvalidDashboardIssueCursor)
	if err != nil {
		return models.DashboardIssues{}, err
	}
	var reviewedAt string
	err = db.QueryRow(
		`SELECT COALESCE((SELECT value FROM settings WHERE key = ?), '')`,
		dashboardIssuesReviewedAtKey,
	).Scan(&reviewedAt)
	if err != nil {
		return models.DashboardIssues{}, err
	}

	// A stuck Kopia policy process is a current condition, not an event, so it
	// leads the first page while it lasts and is gone once the process ends.
	// It is read before the main query, which holds its connection until the
	// rows are closed.
	var current []models.DashboardIssue
	if cursor == "" {
		stuck, err := StuckKopiaPolicies(db, time.Now())
		if err != nil {
			return models.DashboardIssues{}, err
		}
		for _, policy := range stuck {
			matches, err := searchQuery.matchesStuckKopiaPolicy(db, policy)
			if err != nil {
				return models.DashboardIssues{}, err
			}
			if !matches {
				continue
			}
			current = append(current, models.DashboardIssue{
				ID: "kopia-policy-stuck-" + policy.RepositoryID, Timestamp: formatSortableTimestamp(policy.StuckAt),
				Kind: models.DashboardIssueKopiaPolicyStuck, IsNew: issueNewSince(policy.StuckAt, reviewedAt),
				Severity: "error", Title: policy.Name,
			})
		}
		// A File History cache that can't be used is a current condition
		// too. It comes only from what this process already noted while
		// opening and reading caches; the dashboard never opens one.
		cacheIssues, err := MetadataCacheIssues(db, db)
		if err != nil {
			return models.DashboardIssues{}, err
		}
		for _, issue := range cacheIssues {
			matches, err := searchQuery.matchesMetadataCacheIssue(db, issue)
			if err != nil {
				return models.DashboardIssues{}, err
			}
			if matches {
				current = append(current, metadataCacheDashboardIssue(issue, reviewedAt))
			}
		}
	}

	rows, err := db.Query(`
		WITH issue_rows AS (
			SELECT
				'operation-' || id AS id,
				`+issueOperationTime+` AS timestamp,
				'operation' AS kind,
				CASE WHEN `+dashboardNewSinceReview(issueOperationTime)+` THEN 1 ELSE 0 END AS is_new,
				kind AS operation_kind,
				id AS operation_id,
				status,
				issue_kind,
				'' AS level,
				started_at,
				finished_at,
				title,
				1 AS output_available
			FROM operations
			WHERE status IN ('failed', 'interrupted', 'partial', 'completed_with_issues', 'reconnect_required')
				AND `+dashboardOperationSearchSQL+`

			UNION ALL

			SELECT
				'log-' || id AS id,
				timestamp,
				'log' AS kind,
				CASE WHEN `+dashboardNewSinceReview("timestamp")+` THEN 1 ELSE 0 END AS is_new,
				'' AS operation_kind,
				'' AS operation_id,
				'' AS status,
				'' AS issue_kind,
				level,
				'' AS started_at,
				'' AS finished_at,
				message AS title,
				0 AS output_available
			FROM activity_log
			WHERE level IN ('ERROR', 'WARN')
				AND `+dashboardLogSearchSQL+`
		),
		ordered_issues AS (
			SELECT issue_rows.*, `+dashboardSortKeyColumns+`
			FROM issue_rows
		)
		SELECT id, timestamp, kind, is_new, operation_kind, operation_id, status, issue_kind, level,
		       started_at, finished_at, title, output_available,
		       sort_seconds, sort_nanos
		FROM ordered_issues
		WHERE (? = ''
			OR sort_seconds < ?
			OR (sort_seconds = ? AND (
				sort_nanos < ? OR (sort_nanos = ? AND id < ?)
			)))
		ORDER BY sort_seconds DESC, sort_nanos DESC, id DESC
		LIMIT ?`, slices.Concat(
		[]any{reviewedAt, reviewedAt, reviewedAt},
		searchQuery.operationArgs(),
		[]any{reviewedAt, reviewedAt, reviewedAt},
		searchQuery.logArgs(),
		[]any{beforeID, beforeSeconds, beforeSeconds, beforeNanos, beforeNanos, beforeID, limit + 1})...)
	if err != nil {
		return models.DashboardIssues{}, err
	}
	defer rows.Close()

	issues := append(make([]models.DashboardIssue, 0, limit+len(current)), current...)
	firstPageExtra := len(current)
	var lastSortSeconds int64
	var lastSortNanos int
	for rows.Next() {
		if len(issues)-firstPageExtra == limit {
			last := issues[len(issues)-1]
			return models.DashboardIssues{
				Items: issues, HasMore: true,
				NextCursor: encodeDashboardCursor(lastSortSeconds, lastSortNanos, last.ID),
			}, nil
		}

		var issue models.DashboardIssue
		var isNew int
		// A log entry's time or message can be NULL. They are scanned rather
		// than wrapped in COALESCE, which would change the column's declared
		// type and so the form a time is returned in.
		var timestamp, title sql.NullString
		if err := rows.Scan(
			&issue.ID,
			&timestamp,
			&issue.Kind,
			&isNew,
			&issue.OperationKind,
			&issue.OperationID,
			&issue.Status,
			&issue.IssueKind,
			&issue.Level,
			&issue.StartedAt,
			&issue.FinishedAt,
			&title,
			&issue.OutputAvailable,
			&lastSortSeconds,
			&lastSortNanos,
		); err != nil {
			return models.DashboardIssues{}, err
		}
		issue.Timestamp, issue.Title = timestamp.String, title.String
		issue.IsNew = isNew == 1
		issue.Severity = "error"
		if issue.Status == "completed_with_issues" || issue.Level == "WARN" {
			issue.Severity = "warning"
		}
		issues = append(issues, issue)
	}
	if err := rows.Err(); err != nil {
		return models.DashboardIssues{}, err
	}

	return models.DashboardIssues{Items: issues, HasMore: false}, nil
}

// issueNewSince reports whether an issue that started at the given time is
// newer than the last review, the way the queries above compare timestamps.
func issueNewSince(at time.Time, reviewedAt string) bool {
	if reviewedAt == "" {
		return true
	}
	reviewed, err := time.Parse(time.RFC3339Nano, reviewedAt)
	return err != nil || at.After(reviewed)
}

// issueOperationTime is the time an operation's issue is listed and reviewed
// by: when it finished, or when it started if it never recorded an end.
const issueOperationTime = `COALESCE(NULLIF(finished_at, ''), started_at)`

// dashboardTimeKnown is the SQL condition that expr holds a time the dashboard
// can place: one SQLite reads that starts with its four-digit year, as every
// format Replicaro writes does. An empty, NULL or otherwise unreadable value
// (a bare number included) is an unknown time.
func dashboardTimeKnown(expr string) string {
	return `(` + expr + ` GLOB '[0-9][0-9][0-9][0-9]-*' AND unixepoch(` + expr + `) IS NOT NULL)`
}

// dashboardNewSinceReview is the SQL condition that an issue at expr came
// after the last "Mark all as reviewed". It takes the review time three times
// as parameters. Before the first review every issue is new; after it, an
// issue with an unknown time is not, because nothing places it after the
// review, and reviewing again could never clear it otherwise. The Issues list
// and the dashboard's issue count both use it, so they always agree.
func dashboardNewSinceReview(expr string) string {
	return `(? = '' OR (` + dashboardTimeKnown(expr) + ` AND (
		(length(` + expr + `) = 30 AND ` + expr + ` > ?)
		OR (length(` + expr + `) <> 30 AND julianday(` + expr + `) > julianday(?)))))`
}

// unknownDashboardTimeSeconds is the sort_seconds of an unknown time. No real
// time reaches it, so rows with an unknown time lead their feed, ordered among
// themselves by the tie-breaking ID, and a cursor inside that group still
// pages on into the rows with real times.
const unknownDashboardTimeSeconds = "9223372036854775807"

// dashboardSortKeyColumns orders dashboard events by the instant in their
// "timestamp" column, whichever format it was written in: the fixed-width
// sortable form, RFC 3339 with or without fractions or an offset, or SQLite's
// datetime('now'), which is UTC. Whole seconds come from unixepoch and the
// fraction is padded to nanoseconds, so text order never decides.
var dashboardSortKeyColumns = `CASE WHEN ` + dashboardTimeKnown("timestamp") + `
					THEN unixepoch(timestamp) ELSE ` + unknownDashboardTimeSeconds + ` END AS sort_seconds,
				CASE WHEN ` + dashboardTimeKnown("timestamp") + ` AND substr(timestamp, 20, 1) = '.' THEN
					CAST(substr(
						substr(timestamp, 21, CASE
							WHEN substr(timestamp, -1) = 'Z' THEN length(timestamp) - 21
							WHEN substr(timestamp, -6, 1) IN ('+', '-') THEN length(timestamp) - 26
							ELSE length(timestamp) - 20
						END) || '000000000',
						1, 9
					) AS INTEGER)
				ELSE 0 END AS sort_nanos`

// A dashboard cursor is the sort key of the last row on the previous page:
// seconds, nanoseconds and the tie-breaking ID.
func encodeDashboardCursor(seconds int64, nanos int, id string) string {
	value := strconv.FormatInt(seconds, 10) + "\x00" + strconv.Itoa(nanos) + "\x00" + id
	return base64.RawURLEncoding.EncodeToString([]byte(value))
}

// decodeDashboardCursor returns invalid for a malformed cursor, so each feed
// reports its own error.
func decodeDashboardCursor(cursor string, invalid error) (int64, int, string, error) {
	if cursor == "" {
		return 0, 0, "", nil
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, 0, "", invalid
	}
	parts := strings.Split(string(data), "\x00")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return 0, 0, "", invalid
	}
	seconds, secondsErr := strconv.ParseInt(parts[0], 10, 64)
	nanos, nanosErr := strconv.Atoi(parts[1])
	if secondsErr != nil || nanosErr != nil || nanos < 0 || nanos > 999999999 {
		return 0, 0, "", invalid
	}
	return seconds, nanos, parts[2], nil
}

func MarkDashboardIssuesReviewed(db *sql.DB, reviewedAt time.Time) error {
	_, err := db.Exec(
		`INSERT INTO settings (key, value)
		 VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value
		 WHERE CASE
			WHEN settings.value = '' THEN 1
			WHEN length(settings.value) = 30 THEN settings.value < excluded.value
			ELSE julianday(settings.value) < julianday(excluded.value)
		 END`,
		dashboardIssuesReviewedAtKey,
		formatSortableTimestamp(reviewedAt),
	)
	if err != nil {
		return err
	}
	dashboardChanged()
	return nil
}

func dashboardIssuesReviewedAt(tx *sql.Tx) (string, error) {
	var reviewedAt string
	err := tx.QueryRow(
		`SELECT value FROM settings WHERE key = ?`,
		dashboardIssuesReviewedAtKey,
	).Scan(&reviewedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return reviewedAt, err
}
