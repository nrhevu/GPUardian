package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxSearchGroups      = 8
	maxSearchRulesGroup  = 8
	maxSearchRules       = 32
	maxSearchStringBytes = 1024
)

var ErrInvalidSearchFilter = errors.New("invalid history filter")

// sessionFactsCTE derives the per-session facts that search predicates and
// sorts refer to as f.*. Its three placeholders are the evaluation time in
// milliseconds. Job facts are the costliest to derive, so job_count is only
// present when a rule or sort refers to it; list pages load job facts for the
// returned rows with loadSessionJobStats.
func sessionFactsCTE(withJobCount bool) string {
	jobCount := ""
	if withJobCount {
		jobCount = sessionJobCountColumn
	}
	return sessionFactsHead + jobCount + sessionFactsTail
}

// sessionJobCountColumn counts the jobs linked through jobs.session_id plus
// those linked only through job_sessions, so a job linked both ways counts
// once and both terms are indexed lookups.
const sessionJobCountColumn = `
		((SELECT COUNT(*) FROM jobs j WHERE j.session_id=r.session_id)+
			(SELECT COUNT(*) FROM job_sessions js JOIN jobs j ON j.node_id=js.node_id AND j.job_id=js.job_id
				WHERE js.session_id=r.session_id AND j.session_id<>r.session_id)) AS job_count,`

const sessionFactsHead = `WITH session_facts AS (
	SELECT r.*,
		CASE WHEN r.kind='claimed_run' THEN COALESCE(r.finalized_at_ms,r.updated_at_ms)
			ELSE MIN(r.expires_at_ms,COALESCE(r.revoked_at_ms,r.expires_at_ms)) END AS effective_end_ms,
		MAX(0,CASE WHEN r.kind='claimed_run' THEN COALESCE(r.finalized_at_ms,r.updated_at_ms)
			ELSE MIN(r.expires_at_ms,COALESCE(r.revoked_at_ms,r.expires_at_ms),?) END-r.starts_at_ms) AS duration_ms,
		CASE WHEN r.kind='claimed_run' AND r.finalized_at_ms IS NULL THEN 'active'
			WHEN r.kind='claimed_run' THEN 'completed'
			WHEN r.revoked_at_ms IS NOT NULL THEN 'revoked'
			WHEN r.starts_at_ms>? THEN 'scheduled'
			WHEN r.expires_at_ms>? THEN 'active' ELSE 'completed' END AS derived_status,
		(SELECT COUNT(*) FROM session_gpus g WHERE g.session_id=r.session_id) AS gpu_count,
		(SELECT MIN(g.gpu) FROM session_gpus g WHERE g.session_id=r.session_id) AS first_gpu,`

const sessionFactsTail = `
		COALESCE((SELECT SUM(s.observed_ms) FROM session_gpu_summaries s WHERE s.session_id=r.session_id),0) AS observed_ms,
		COALESCE((SELECT SUM(s.busy_ms) FROM session_gpu_summaries s WHERE s.session_id=r.session_id),0) AS busy_ms,
		(SELECT SUM(s.utilization_integral) FROM session_gpu_summaries s WHERE s.session_id=r.session_id) AS utilization_integral,
		(SELECT SUM(s.memory_integral) FROM session_gpu_summaries s WHERE s.session_id=r.session_id) AS memory_integral,
		COALESCE((SELECT SUM(s.memory_observed_ms) FROM session_gpu_summaries s WHERE s.session_id=r.session_id),0) AS memory_observed_ms,
		(SELECT MAX(s.peak_memory_bytes) FROM session_gpu_summaries s WHERE s.session_id=r.session_id) AS peak_memory_bytes,
		(SELECT sr.outcome FROM session_results sr WHERE sr.session_id=r.session_id) AS result_outcome
	FROM reservation_sessions r WHERE r.provisioning=0
)`

// Search is the compatibility entry point for callers that need both parts.
// The web UI requests SearchPage and SearchSummary independently so the list
// can render before an uncached filtered summary finishes.
func (s *Store) Search(ctx context.Context, expression SearchExpression, sort SearchSort, limit int, cursor SearchCursor) (DashboardSummary, []Session, SearchCursor, error) {
	summary, err := s.SearchSummary(ctx, expression)
	if err != nil {
		return DashboardSummary{}, nil, SearchCursor{}, err
	}
	sessions, next, err := s.SearchPage(ctx, expression, sort, limit, cursor)
	if err != nil {
		return DashboardSummary{}, nil, SearchCursor{}, err
	}
	return summary, sessions, next, nil
}

// SearchSummary calculates a live summary for the supplied search expression.
func (s *Store) SearchSummary(ctx context.Context, expression SearchExpression) (DashboardSummary, error) {
	return s.searchSummary(ctx, expression, time.Now().UTC())
}

func (s *Store) searchSummary(ctx context.Context, expression SearchExpression, at time.Time) (DashboardSummary, error) {
	predicate, predicateArgs, err := compileSearchExpression(expression)
	if err != nil {
		return DashboardSummary{}, err
	}
	now := at.UTC().UnixMilli()
	cteArgs := []any{now, now, now}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return DashboardSummary{}, err
	}
	defer tx.Rollback()

	var summary DashboardSummary
	var reserved, reservationObserved, observed, busy int64
	var integral sql.NullFloat64
	summaryArgs := append(append([]any{}, cteArgs...), predicateArgs...)
	if err := tx.QueryRowContext(ctx, searchSummarySQL(predicate, searchExpressionUsesJobCount(expression)), summaryArgs...).Scan(
		&summary.Sessions, &summary.Reservations, &summary.ClaimedRuns, &reserved, &reservationObserved, &observed, &busy, &integral, &summary.Jobs); err != nil {
		return DashboardSummary{}, err
	}
	if reserved > 0 {
		summary.ReservedGPUHours = float64(reserved) / float64(time.Hour/time.Millisecond)
		summary.TelemetryCoverage = float64(reservationObserved) / float64(reserved)
	}
	if !searchExpressionFiltered(expression) {
		var globalObserved, globalBusy int64
		var globalIntegral sql.NullFloat64
		var hasGlobalMetrics bool
		globalObserved, globalBusy, globalIntegral, hasGlobalMetrics, err = nodeWideGPUMetrics(ctx, tx, expression.ServerID)
		if err != nil {
			return DashboardSummary{}, err
		}
		if hasGlobalMetrics {
			observed, busy, integral = globalObserved, globalBusy, globalIntegral
		}
	}
	summary.BusyGPUHours = float64(busy) / float64(time.Hour/time.Millisecond)
	if observed > 0 {
		summary.BusyRatio = float64(busy) / float64(observed)
		value := integral.Float64 / float64(observed)
		summary.AverageUtilization = &value
	}
	if err := tx.Commit(); err != nil {
		return DashboardSummary{}, err
	}
	return summary, nil
}

// searchSummarySQL evaluates the session facts once: the matched sessions are
// materialized and feed both the session aggregates and the job count. CROSS
// JOIN keeps the matched sessions as the outer loop so jobs are reached through
// jobs_session_idx and job_sessions_session_idx; otherwise the planner prefers
// scanning jobs against an automatic index on matched.
func searchSummarySQL(predicate string, withJobCount bool) string {
	return sessionFactsCTE(withJobCount) + `, matched AS MATERIALIZED (
		SELECT f.session_id,f.kind,f.duration_ms,f.gpu_count,f.observed_ms,f.busy_ms,f.utilization_integral
		FROM session_facts f WHERE ` + predicate + `
	) SELECT COUNT(*),
		COUNT(CASE WHEN kind='reservation' THEN 1 END),COUNT(CASE WHEN kind='claimed_run' THEN 1 END),
		COALESCE(SUM(CASE WHEN kind='reservation' THEN duration_ms*gpu_count ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN kind='reservation' THEN observed_ms ELSE 0 END),0),
		COALESCE(SUM(observed_ms),0),COALESCE(SUM(busy_ms),0),
		SUM(utilization_integral),` + matchedJobCountSQL("") + ` FROM matched`
}

// SearchPage returns one keyset-paginated list page. The common unfiltered,
// newest-first views bypass sessionFactsCTE.
func (s *Store) SearchPage(ctx context.Context, expression SearchExpression, sort SearchSort, limit int, cursor SearchCursor) ([]Session, SearchCursor, error) {
	if _, _, err := compileSearchExpression(expression); err != nil {
		return nil, SearchCursor{}, err
	}
	sortSpec, err := compileSearchSort(sort)
	if err != nil {
		return nil, SearchCursor{}, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	if !searchExpressionFiltered(expression) && (sortSpec.field == "starts_at" || sortSpec.field == activeFirstField) && sortSpec.direction == "desc" {
		return s.searchDefaultPage(ctx, expression.ServerID, sortSpec.field, limit, cursor)
	}
	return s.searchAdvancedPage(ctx, expression, sortSpec, limit, cursor)
}

func (s *Store) searchDefaultPage(ctx context.Context, serverID, field string, limit int, cursor SearchCursor) ([]Session, SearchCursor, error) {
	if cursor.ID != "" && (cursor.Field != field || cursor.Direction != "desc" || cursor.Number == nil) {
		return nil, SearchCursor{}, invalidFilter("cursor does not match sort")
	}
	now := time.Now().UTC()
	key := "r.starts_at_ms"
	if field == activeFirstField {
		key = fmt.Sprintf(`(r.starts_at_ms+CASE WHEN (r.kind='claimed_run' AND r.finalized_at_ms IS NULL)
			OR (r.kind<>'claimed_run' AND r.revoked_at_ms IS NULL AND r.starts_at_ms<=%[1]d AND r.expires_at_ms>%[1]d)
			THEN %[2]d ELSE 0 END)`, now.UnixMilli(), activeFirstOffsetMS)
	}
	query := `SELECT r.session_id,r.kind,r.server_id,r.server_name,r.node_id,r.owner_username,r.owner_editable,r.purpose,r.source,
		r.created_at_ms,r.starts_at_ms,r.expires_at_ms,r.revoked_at_ms,r.finalized_at_ms,r.history_quality,0,NULL,NULL
		FROM reservation_sessions r WHERE r.provisioning=0`
	var args []any
	if strings.TrimSpace(serverID) != "" {
		query += " AND r.server_id=?"
		args = append(args, strings.TrimSpace(serverID))
	}
	if cursor.ID != "" {
		query += " AND (" + key + "<? OR (" + key + "=? AND r.session_id<?))"
		args = append(args, *cursor.Number, *cursor.Number, cursor.ID)
	}
	query += " ORDER BY " + key + " DESC,r.session_id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, SearchCursor{}, err
	}
	var sessions []Session
	for rows.Next() {
		item, scanErr := scanSession(rows)
		if scanErr != nil {
			rows.Close()
			return nil, SearchCursor{}, scanErr
		}
		sessions = append(sessions, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, SearchCursor{}, err
	}
	if err := rows.Close(); err != nil {
		return nil, SearchCursor{}, err
	}
	if err := s.enrichSearchSessions(ctx, sessions, true); err != nil {
		return nil, SearchCursor{}, err
	}
	next := SearchCursor{Field: field, Direction: "desc"}
	if len(sessions) > 0 {
		last := sessions[len(sessions)-1]
		next.ID = last.ID
		value := float64(last.StartsAt.UnixMilli())
		if field == activeFirstField && sessionStatus(last, now) == "active" {
			value += activeFirstOffsetMS
		}
		next.Number = &value
	}
	return sessions, next, nil
}

func (s *Store) searchAdvancedPage(ctx context.Context, expression SearchExpression, sortSpec searchSortSpec, limit int, cursor SearchCursor) ([]Session, SearchCursor, error) {
	predicate, predicateArgs, err := compileSearchExpression(expression)
	if err != nil {
		return nil, SearchCursor{}, err
	}
	now := time.Now().UTC().UnixMilli()
	cteArgs := []any{now, now, now}

	pagePredicate := predicate
	pageArgs := append([]any{}, predicateArgs...)
	if cursor.ID != "" {
		if cursor.Field != sortSpec.field || cursor.Direction != sortSpec.direction {
			return nil, SearchCursor{}, invalidFilter("cursor does not match sort")
		}
		value, valueErr := sortSpec.cursorValue(cursor)
		if valueErr != nil {
			return nil, SearchCursor{}, valueErr
		}
		comparison := ">"
		if sortSpec.direction == "desc" {
			comparison = "<"
		}
		pagePredicate += fmt.Sprintf(" AND (%s%s? OR (%s=? AND f.session_id%s?))", sortSpec.expression, comparison, sortSpec.expression, comparison)
		pageArgs = append(pageArgs, value, value, cursor.ID)
	}
	facts := sessionFactsCTE(searchExpressionUsesJobCount(expression) || sortSpec.field == "job_count")
	listQuery := searchAdvancedPageSQL(facts, pagePredicate, sortSpec)
	listArgs := append(append([]any{}, cteArgs...), pageArgs...)
	listArgs = append(listArgs, limit)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, SearchCursor{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, listQuery, listArgs...)
	if err != nil {
		return nil, SearchCursor{}, err
	}
	var sessions []Session
	for rows.Next() {
		item, scanErr := scanSession(rows)
		if scanErr != nil {
			rows.Close()
			return nil, SearchCursor{}, scanErr
		}
		sessions = append(sessions, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, SearchCursor{}, err
	}
	if err := rows.Close(); err != nil {
		return nil, SearchCursor{}, err
	}
	if err := loadSessionJobStats(ctx, tx, sessions); err != nil {
		return nil, SearchCursor{}, err
	}
	next := SearchCursor{Field: sortSpec.field, Direction: sortSpec.direction}
	if len(sessions) > 0 {
		next.ID = sessions[len(sessions)-1].ID
		cursorQuery := facts + " SELECT " + sortSpec.expression + " FROM session_facts f WHERE f.session_id=?"
		cursorArgs := append(append([]any{}, cteArgs...), next.ID)
		if sortSpec.kind == "text" {
			var value string
			if err := tx.QueryRowContext(ctx, cursorQuery, cursorArgs...).Scan(&value); err != nil {
				return nil, SearchCursor{}, err
			}
			next.Text = &value
		} else {
			var value float64
			if err := tx.QueryRowContext(ctx, cursorQuery, cursorArgs...).Scan(&value); err != nil {
				return nil, SearchCursor{}, err
			}
			next.Number = &value
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, SearchCursor{}, err
	}
	if err := s.enrichSearchSessions(ctx, sessions, false); err != nil {
		return nil, SearchCursor{}, err
	}
	return sessions, next, nil
}

// searchAdvancedPageSQL selects one sorted page from facts. Job facts are left
// empty here and loaded for the page rows afterwards.
func searchAdvancedPageSQL(facts, predicate string, sortSpec searchSortSpec) string {
	direction := strings.ToUpper(sortSpec.direction)
	return facts + ` SELECT f.session_id,f.kind,f.server_id,f.server_name,f.node_id,f.owner_username,f.owner_editable,f.purpose,f.source,
		f.created_at_ms,f.starts_at_ms,f.expires_at_ms,f.revoked_at_ms,f.finalized_at_ms,f.history_quality,
		0,NULL,NULL FROM session_facts f WHERE ` + predicate +
		" ORDER BY " + sortSpec.expression + " " + direction + ",f.session_id " + direction + " LIMIT ?"
}

func searchExpressionFiltered(expression SearchExpression) bool {
	return len(expression.Groups) > 0 || strings.TrimSpace(expression.Query) != ""
}

// searchExpressionUsesJobCount reports whether a rule refers to f.job_count.
func searchExpressionUsesJobCount(expression SearchExpression) bool {
	for _, group := range expression.Groups {
		for _, rule := range group.Rules {
			if strings.TrimSpace(rule.Field) == "job_count" {
				return true
			}
		}
	}
	return false
}

// activeFirstField, sorted descending, lists active sessions before all others
// and each part by newest start. Its sort value is the start time, raised by
// activeFirstOffsetMS while the session is active. The offset exceeds any real
// start time, and the sum still fits a float64 exactly.
const (
	activeFirstField    = "active_first"
	activeFirstOffsetMS = 100_000_000_000_000
)

type searchSortSpec struct {
	field      string
	direction  string
	expression string
	kind       string
}

func compileSearchSort(sort SearchSort) (searchSortSpec, error) {
	field := strings.TrimSpace(sort.Field)
	if field == "" {
		field = "starts_at"
	}
	fields := map[string]searchSortSpec{
		"purpose":                     {expression: "LOWER(COALESCE(f.purpose,''))", kind: "text"},
		"owner":                       {expression: "LOWER(COALESCE(f.owner_username,''))", kind: "text"},
		"kind":                        {expression: "f.kind", kind: "text"},
		"starts_at":                   {expression: "CAST(f.starts_at_ms AS REAL)", kind: "number"},
		activeFirstField:              {expression: fmt.Sprintf("CAST(f.starts_at_ms+CASE WHEN f.derived_status='active' THEN %d ELSE 0 END AS REAL)", activeFirstOffsetMS), kind: "number"},
		"gpu":                         {expression: "CAST(COALESCE(f.first_gpu,-1) AS REAL)", kind: "number"},
		"average_utilization_percent": {expression: "COALESCE(f.utilization_integral/NULLIF(f.observed_ms,0),-1)", kind: "number"},
		"job_count":                   {expression: "CAST(f.job_count AS REAL)", kind: "number"},
		"status":                      {expression: "LOWER(f.derived_status)", kind: "text"},
	}
	spec, ok := fields[field]
	if !ok {
		return searchSortSpec{}, invalidFilter("unsupported sort field %q", field)
	}
	direction := strings.ToLower(strings.TrimSpace(sort.Direction))
	if direction == "" {
		direction = "asc"
		if field == "starts_at" {
			direction = "desc"
		}
	}
	if direction != "asc" && direction != "desc" {
		return searchSortSpec{}, invalidFilter("sort direction must be asc or desc")
	}
	spec.field = field
	spec.direction = direction
	return spec, nil
}

func (s searchSortSpec) cursorValue(cursor SearchCursor) (any, error) {
	if s.kind == "text" {
		if cursor.Text == nil {
			return nil, invalidFilter("cursor is missing text sort value")
		}
		return *cursor.Text, nil
	}
	if cursor.Number == nil {
		return nil, invalidFilter("cursor is missing numeric sort value")
	}
	return *cursor.Number, nil
}

func compileSearchExpression(expression SearchExpression) (string, []any, error) {
	if len(expression.Groups) > maxSearchGroups {
		return "", nil, invalidFilter("at most %d groups are allowed", maxSearchGroups)
	}
	var groups []string
	var args []any
	if serverID := strings.TrimSpace(expression.ServerID); serverID != "" {
		groups = append(groups, "f.server_id=?")
		args = append(args, serverID)
	}
	queryPredicate, queryArgs, err := compileFreeTextSearch(expression.Query)
	if err != nil {
		return "", nil, invalidFilter("%v", err)
	}
	if queryPredicate != "" {
		groups = append(groups, queryPredicate)
		args = append(args, queryArgs...)
	}
	total := 0
	for groupIndex, group := range expression.Groups {
		if len(group.Rules) == 0 {
			return "", nil, invalidFilter("group %d must contain a rule", groupIndex+1)
		}
		if len(group.Rules) > maxSearchRulesGroup {
			return "", nil, invalidFilter("group %d exceeds %d rules", groupIndex+1, maxSearchRulesGroup)
		}
		total += len(group.Rules)
		if total > maxSearchRules {
			return "", nil, invalidFilter("at most %d rules are allowed", maxSearchRules)
		}
		var rules []string
		for ruleIndex, rule := range group.Rules {
			sqlText, values, err := compileSearchRule(rule)
			if err != nil {
				return "", nil, invalidFilter("group %d rule %d: %v", groupIndex+1, ruleIndex+1, err)
			}
			rules = append(rules, sqlText)
			args = append(args, values...)
		}
		groups = append(groups, "("+strings.Join(rules, " OR ")+")")
	}
	if len(groups) == 0 {
		return "1=1", nil, nil
	}
	return strings.Join(groups, " AND "), args, nil
}

func compileFreeTextSearch(value string) (string, []any, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil, nil
	}
	if len(value) > maxSearchStringBytes {
		return "", nil, fmt.Errorf("search query must be at most %d bytes", maxSearchStringBytes)
	}
	if utf8.RuneCountInString(value) < 3 {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
		return `f.purpose LIKE ? ESCAPE '\' COLLATE NOCASE`, []any{escaped + "%"}, nil
	}
	phrase := `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
	// session_id is unindexed in the FTS table, so run the match once and probe
	// its result; a correlated EXISTS would repeat the match for every session.
	return "f.session_id IN (SELECT session_id FROM session_purpose_fts WHERE purpose MATCH ?)", []any{phrase}, nil
}

func compileSearchRule(rule SearchRule) (string, []any, error) {
	field := strings.TrimSpace(rule.Field)
	op := strings.TrimSpace(rule.Operator)
	if field == "session_window" {
		values, err := timestampRange(rule.Value)
		if err != nil || op != "overlaps" {
			return "", nil, errors.New("session_window requires overlaps with two RFC3339 values")
		}
		return "(f.effective_end_ms>=? AND f.starts_at_ms<?)", []any{values[0], values[1]}, nil
	}
	if field == "gpu" {
		if op == "is_empty" {
			return "NOT EXISTS (SELECT 1 FROM session_gpus g WHERE g.session_id=f.session_id)", nil, nil
		}
		if op == "is_not_empty" {
			return "EXISTS (SELECT 1 FROM session_gpus g WHERE g.session_id=f.session_id)", nil, nil
		}
		return compileExistsNumberRule("SELECT 1 FROM session_gpus g WHERE g.session_id=f.session_id AND ", "g.gpu", op, rule.Value)
	}
	if strings.HasPrefix(field, "job.") {
		return compileJobRule(strings.TrimPrefix(field, "job."), op, rule.Value)
	}
	if column, ok := searchTextFields[field]; ok {
		return compileTextRule(column, op, rule.Value)
	}
	if column, ok := searchNumberFields[field]; ok {
		return compileNumberRule(column, op, rule.Value)
	}
	if column, ok := searchTimeFields[field]; ok {
		return compileTimeRule(column, op, rule.Value)
	}
	return "", nil, fmt.Errorf("unsupported field %q", field)
}

var searchTextFields = map[string]string{
	"purpose": "f.purpose", "owner": "f.owner_username", "node": "f.server_id", "source": "f.source",
	"kind": "f.kind", "status": "f.derived_status", "history_quality": "f.history_quality", "result_outcome": "f.result_outcome",
}

var searchNumberFields = map[string]string{
	"duration_ms": "f.duration_ms", "gpu_count": "f.gpu_count", "reserved_ms": "(CASE WHEN f.kind='reservation' THEN f.duration_ms*f.gpu_count ELSE 0 END)",
	"busy_ms": "f.busy_ms", "average_utilization_percent": "(f.utilization_integral/NULLIF(f.observed_ms,0))",
	"busy_ratio": "(1.0*f.busy_ms/NULLIF(f.observed_ms,0))", "coverage": "(1.0*f.observed_ms/NULLIF(f.duration_ms*f.gpu_count,0))",
	"average_vram_bytes": "(f.memory_integral/NULLIF(f.memory_observed_ms,0))", "peak_vram_bytes": "f.peak_memory_bytes",
	"job_count": "f.job_count",
}

var searchTimeFields = map[string]string{
	"created_at": "f.created_at_ms", "starts_at": "f.starts_at_ms", "effective_end": "f.effective_end_ms",
}

// searchSessionJobs is the FROM source of the jobs j linked to session f
// through jobs.session_id or job_sessions; it must be paired with
// searchSessionJobsJoin. The links come from two indexed lookups and CROSS
// JOIN keeps them as the outer loop, where an OR association would scan jobs
// for every session. A job linked both ways appears twice, which EXISTS
// tolerates.
const (
	searchSessionJobs = `(SELECT node_id,job_id FROM jobs WHERE session_id=f.session_id
		UNION ALL SELECT node_id,job_id FROM job_sessions WHERE session_id=f.session_id) linked CROSS JOIN jobs j`
	searchSessionJobsJoin = "j.node_id=linked.node_id AND j.job_id=linked.job_id"
)

func compileJobRule(field, op string, raw json.RawMessage) (string, []any, error) {
	textColumns := map[string]string{"source": "j.source", "mode": "j.mode", "holder": "j.holder", "end_reason": "j.end_reason", "start_precision": "j.start_precision", "finish_precision": "j.finish_precision"}
	numberColumns := map[string]string{"exit_code": "j.exit_code"}
	timeColumns := map[string]string{"started_at": "j.started_at_ms", "finished_at": "j.finished_at_ms"}
	prefix := "SELECT 1 FROM " + searchSessionJobs + " WHERE " + searchSessionJobsJoin + " AND "
	gpuPrefix := "SELECT 1 FROM " + searchSessionJobs + " JOIN job_gpus jg ON jg.node_id=j.node_id AND jg.job_id=j.job_id WHERE " + searchSessionJobsJoin
	if column, ok := textColumns[field]; ok {
		return compileExistsTextRule(prefix, column, op, raw)
	}
	if column, ok := numberColumns[field]; ok {
		return compileExistsNumberRule(prefix, column, op, raw)
	}
	if column, ok := timeColumns[field]; ok {
		return compileExistsTimeRule(prefix, column, op, raw)
	}
	if field == "gpu" {
		if op == "is_empty" {
			return "EXISTS (" + prefix + "NOT EXISTS (SELECT 1 FROM job_gpus jg WHERE jg.node_id=j.node_id AND jg.job_id=j.job_id))", nil, nil
		}
		if op == "is_not_empty" {
			return "EXISTS (" + gpuPrefix + ")", nil, nil
		}
		return compileExistsNumberRule(gpuPrefix+" AND ", "jg.gpu", op, raw)
	}
	if field == "command" {
		if op == "is_empty" || op == "is_not_empty" {
			compare := "COALESCE(json_array_length(j.command_json),0)=0"
			if op == "is_not_empty" {
				compare = "COALESCE(json_array_length(j.command_json),0)>0"
			}
			return "EXISTS (" + prefix + compare + ")", nil, nil
		}
		negative := op == "not_contains" || op == "not_equals"
		positiveOp := map[string]string{"not_contains": "contains", "not_equals": "equals"}[op]
		if !negative {
			positiveOp = op
		}
		if positiveOp != "contains" && positiveOp != "equals" {
			return "", nil, errors.New("job.command supports equals, not_equals, contains, or not_contains")
		}
		value, err := stringValue(raw)
		if err != nil {
			return "", nil, err
		}
		compare := "LOWER(CAST(a.value AS TEXT))=LOWER(?)"
		if positiveOp == "contains" {
			compare = "INSTR(LOWER(CAST(a.value AS TEXT)),LOWER(?))>0"
		}
		query := "EXISTS (SELECT 1 FROM " + searchSessionJobs + ", json_each(j.command_json) a WHERE " + searchSessionJobsJoin + " AND " + compare + ")"
		if negative {
			query = "NOT " + query
		}
		return query, []any{value}, nil
	}
	return "", nil, fmt.Errorf("unsupported job field %q", field)
}

func compileTextRule(column, op string, raw json.RawMessage) (string, []any, error) {
	switch op {
	case "is_empty":
		return "(" + column + " IS NULL OR " + column + "='')", nil, nil
	case "is_not_empty":
		return "(" + column + " IS NOT NULL AND " + column + "!='')", nil, nil
	case "in", "not_in":
		values, err := stringValues(raw)
		if err != nil {
			return "", nil, err
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
		verb := " IN "
		if op == "not_in" {
			verb = " NOT IN "
		}
		// NOCASE folds ASCII only, exactly like SQLite's LOWER, and the
		// operands are pre-lowered with strings.ToLower as before, so this
		// matches LOWER(column) IN (...) while letting NOCASE indexes
		// (sessions_owner_idx, sessions_purpose_idx) serve the lookup.
		return column + " COLLATE NOCASE" + verb + "(" + placeholders + ")", lowerAny(values), nil
	case "equals", "not_equals", "contains", "not_contains":
		value, err := stringValue(raw)
		if err != nil {
			return "", nil, err
		}
		var expression string
		switch op {
		case "equals":
			// Same result as LOWER(column)=LOWER(?) but index-friendly.
			expression = column + " COLLATE NOCASE=?"
		case "not_equals":
			expression = "(" + column + " IS NULL OR " + column + " COLLATE NOCASE!=?)"
		case "contains":
			expression = "INSTR(LOWER(COALESCE(" + column + ",'')),LOWER(?))>0"
		case "not_contains":
			expression = "INSTR(LOWER(COALESCE(" + column + ",'')),LOWER(?))=0"
		}
		return expression, []any{value}, nil
	default:
		return "", nil, fmt.Errorf("unsupported text operator %q", op)
	}
}

func compileNumberRule(column, op string, raw json.RawMessage) (string, []any, error) {
	switch op {
	case "is_empty":
		return column + " IS NULL", nil, nil
	case "is_not_empty":
		return column + " IS NOT NULL", nil, nil
	case "between":
		values, err := numberRange(raw)
		if err != nil {
			return "", nil, err
		}
		return column + " BETWEEN ? AND ?", []any{values[0], values[1]}, nil
	}
	symbols := map[string]string{"equals": "=", "not_equals": "!=", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="}
	symbol, ok := symbols[op]
	if !ok {
		return "", nil, fmt.Errorf("unsupported number operator %q", op)
	}
	value, err := numberValue(raw)
	if err != nil {
		return "", nil, err
	}
	return column + symbol + "?", []any{value}, nil
}

func compileTimeRule(column, op string, raw json.RawMessage) (string, []any, error) {
	switch op {
	case "is_empty":
		return column + " IS NULL", nil, nil
	case "is_not_empty":
		return column + " IS NOT NULL", nil, nil
	case "between":
		values, err := timestampRange(raw)
		if err != nil {
			return "", nil, err
		}
		return column + " BETWEEN ? AND ?", []any{values[0], values[1]}, nil
	case "before", "after":
		value, err := timestampValue(raw)
		if err != nil {
			return "", nil, err
		}
		symbol := "<"
		if op == "after" {
			symbol = ">"
		}
		return column + symbol + "?", []any{value}, nil
	default:
		return "", nil, fmt.Errorf("unsupported time operator %q", op)
	}
}

func compileExistsTextRule(prefix, column, op string, raw json.RawMessage) (string, []any, error) {
	negative := op == "not_equals" || op == "not_contains" || op == "not_in"
	positive := map[string]string{"not_equals": "equals", "not_contains": "contains", "not_in": "in"}[op]
	if !negative {
		positive = op
	}
	predicate, args, err := compileTextRule(column, positive, raw)
	if err != nil {
		return "", nil, err
	}
	query := "EXISTS (" + prefix + predicate + ")"
	if negative {
		query = "NOT " + query
	}
	return query, args, nil
}

func compileExistsNumberRule(prefix, column, op string, raw json.RawMessage) (string, []any, error) {
	negative := op == "not_equals"
	positive := op
	if negative {
		positive = "equals"
	}
	predicate, args, err := compileNumberRule(column, positive, raw)
	if err != nil {
		return "", nil, err
	}
	query := "EXISTS (" + prefix + predicate + ")"
	if negative {
		query = "NOT " + query
	}
	return query, args, nil
}

func compileExistsTimeRule(prefix, column, op string, raw json.RawMessage) (string, []any, error) {
	predicate, args, err := compileTimeRule(column, op, raw)
	if err != nil {
		return "", nil, err
	}
	return "EXISTS (" + prefix + predicate + ")", args, nil
}

func stringValue(raw json.RawMessage) (string, error) {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || len(value) > maxSearchStringBytes {
		return "", errors.New("value must be a string up to 1024 bytes")
	}
	return value, nil
}

func stringValues(raw json.RawMessage) ([]string, error) {
	var values []string
	if json.Unmarshal(raw, &values) != nil || len(values) == 0 || len(values) > 20 {
		return nil, errors.New("value must be an array of 1 to 20 strings")
	}
	for _, value := range values {
		if len(value) > maxSearchStringBytes {
			return nil, errors.New("string value exceeds 1024 bytes")
		}
	}
	return values, nil
}

func numberValue(raw json.RawMessage) (float64, error) {
	var value float64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return 0, errors.New("value must be a number")
	}
	return value, nil
}

func numberRange(raw json.RawMessage) ([2]float64, error) {
	var values []float64
	if json.Unmarshal(raw, &values) != nil || len(values) != 2 || values[0] > values[1] {
		return [2]float64{}, errors.New("value must be an ordered pair of numbers")
	}
	return [2]float64{values[0], values[1]}, nil
}

func timestampValue(raw json.RawMessage) (int64, error) {
	value, err := stringValue(raw)
	if err != nil {
		return 0, errors.New("value must be an RFC3339 timestamp")
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0, errors.New("value must be an RFC3339 timestamp")
	}
	return parsed.UTC().UnixMilli(), nil
}

func timestampRange(raw json.RawMessage) ([2]int64, error) {
	values, err := stringValues(raw)
	if err != nil || len(values) != 2 {
		return [2]int64{}, errors.New("value must contain two RFC3339 timestamps")
	}
	first, err := time.Parse(time.RFC3339, values[0])
	if err != nil {
		return [2]int64{}, errors.New("value must contain two RFC3339 timestamps")
	}
	second, err := time.Parse(time.RFC3339, values[1])
	if err != nil || first.After(second) {
		return [2]int64{}, errors.New("timestamp range must be ordered")
	}
	return [2]int64{first.UTC().UnixMilli(), second.UTC().UnixMilli()}, nil
}

func lowerAny(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = strings.ToLower(value)
	}
	return result
}

func invalidFilter(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSearchFilter, fmt.Sprintf(format, args...))
}
