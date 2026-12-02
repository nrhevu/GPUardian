package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var (
	ErrNotFound        = errors.New("history session not found")
	ErrForbidden       = errors.New("history result can only be edited by its owner")
	ErrVersionConflict = errors.New("history result version conflict")
)

func (s *Store) ListSessions(ctx context.Context, filter SessionFilter) ([]Session, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	now := time.Now().UTC().UnixMilli()
	// Job facts are loaded for the returned page only, by loadSessionJobStats.
	query := `SELECT r.session_id,r.kind,r.server_id,r.server_name,r.node_id,r.owner_username,r.owner_editable,r.purpose,r.source,r.created_at_ms,r.starts_at_ms,
		r.expires_at_ms,r.revoked_at_ms,r.finalized_at_ms,r.history_quality,0,NULL,NULL
		FROM reservation_sessions r WHERE r.provisioning=0`
	args := []any{}
	if filter.ServerID != "" {
		query += " AND r.server_id=?"
		args = append(args, filter.ServerID)
	}
	if filter.Owner != "" {
		query += " AND r.owner_username=? COLLATE NOCASE"
		args = append(args, filter.Owner)
	}
	if filter.From != nil {
		query += " AND r.expires_at_ms>=?"
		args = append(args, millis(*filter.From))
	}
	if filter.To != nil {
		query += " AND r.starts_at_ms<?"
		args = append(args, millis(*filter.To))
	}
	if filter.BeforeMS > 0 {
		query += " AND (r.starts_at_ms<? OR (r.starts_at_ms=? AND r.session_id<?))"
		args = append(args, filter.BeforeMS, filter.BeforeMS, filter.BeforeID)
	}
	switch filter.Status {
	case "scheduled":
		query += " AND r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.starts_at_ms>?"
		args = append(args, now)
	case "active":
		query += " AND ((r.kind='claimed_run' AND r.finalized_at_ms IS NULL) OR (r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.starts_at_ms<=? AND r.expires_at_ms>?))"
		args = append(args, now, now)
	case "completed":
		query += " AND ((r.kind='claimed_run' AND r.finalized_at_ms IS NOT NULL) OR (r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.expires_at_ms<=?))"
		args = append(args, now)
	case "revoked":
		query += " AND r.kind='reservation' AND r.revoked_at_ms IS NOT NULL"
	}
	query += ` ORDER BY r.starts_at_ms DESC,r.session_id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var sessions []Session
	for rows.Next() {
		item, err := scanSession(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := loadSessionJobStats(ctx, s.db, sessions); err != nil {
		return nil, err
	}
	if err := s.enrichSessions(ctx, sessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

// DefaultSessionTimelineLimit caps the minute rollups GetSession returns. A
// 90-day session on eight GPUs has about a million rollups.
const DefaultSessionTimelineLimit = 20000

// GetSession returns a session with its newest DefaultSessionTimelineLimit
// timeline rollups.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	return s.GetSessionWithTimelineLimit(ctx, id, DefaultSessionTimelineLimit)
}

// GetSessionWithTimelineLimit is GetSession with an explicit timeline cap. The
// newest timelineLimit minute rollups are returned in ascending (minute, gpu)
// order; timelineLimit <= 0 selects DefaultSessionTimelineLimit.
func (s *Store) GetSessionWithTimelineLimit(ctx context.Context, id string, timelineLimit int) (Session, error) {
	if timelineLimit <= 0 {
		timelineLimit = DefaultSessionTimelineLimit
	}
	row := s.db.QueryRowContext(ctx, `SELECT r.session_id,r.kind,r.server_id,r.server_name,r.node_id,r.owner_username,r.owner_editable,r.purpose,r.source,r.created_at_ms,r.starts_at_ms,
		r.expires_at_ms,r.revoked_at_ms,r.finalized_at_ms,r.history_quality,0,NULL,NULL
		FROM reservation_sessions r WHERE r.session_id=? AND r.provisioning=0`, id)
	item, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	loaded := []Session{item}
	if err := loadSessionJobStats(ctx, s.db, loaded); err != nil {
		return Session{}, err
	}
	item = loaded[0]
	item.GPUs, err = s.sessionGPUs(ctx, id)
	if err != nil {
		return Session{}, err
	}
	item.GPUSummaries, err = s.gpuSummaries(ctx, item)
	if err != nil {
		return Session{}, err
	}
	item.Timeline, err = s.timeline(ctx, id, timelineLimit)
	if err != nil {
		return Session{}, err
	}
	item.Authorizations, err = s.authorizationScopes(ctx, id)
	if err != nil {
		return Session{}, err
	}
	item.Result, err = s.result(ctx, id)
	return item, err
}

func (s *Store) ListJobs(ctx context.Context, sessionID string, limit int, afterMS int64, afterID string) ([]Job, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 100 {
		limit = 100
	}
	args := []any{sessionID, sessionID}
	if afterMS > 0 {
		args = append(args, afterMS, afterMS, afterID)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, listJobsSQL(afterMS > 0), args...)
	if err != nil {
		return nil, err
	}
	type pendingJob struct {
		job        Job
		nodeID     string
		internalID string
	}
	var pending []pendingJob
	for rows.Next() {
		var nodeID, commandJSON string
		var internalID, internalAuthorizationID string
		var started, rootExited, finished sql.NullInt64
		var exitCode sql.NullInt64
		var runtimeUID sql.NullInt64
		var runtimeContext RuntimeContext
		var job Job
		if err := rows.Scan(&nodeID, &internalID, &internalAuthorizationID, &job.Source, &job.Mode, &job.Holder, &commandJSON, &started, &rootExited, &finished,
			&job.StartPrecision, &job.FinishPrecision, &exitCode, &job.Reason, &job.AuthorizationSelector, &runtimeUID,
			&runtimeContext.Username, &runtimeContext.ContainerID, &runtimeContext.DockerContainerName,
			&runtimeContext.KubernetesNamespace, &runtimeContext.KubernetesPodName, &runtimeContext.KubernetesContainerName); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(commandJSON), &job.Command)
		job.ID = publicJobID(nodeID, internalID)
		job.AuthorizationScopeID = publicAuthorizationScopeID(nodeID, internalAuthorizationID)
		job.CursorID = internalID
		job.StartedAt = timePtrFromNull(started)
		job.RootExitedAt = timePtrFromNull(rootExited)
		job.FinishedAt = timePtrFromNull(finished)
		if exitCode.Valid {
			value := int(exitCode.Int64)
			job.ExitCode = &value
		}
		if runtimeUID.Valid {
			value := int(runtimeUID.Int64)
			runtimeContext.UID = &value
		}
		if runtimeContext.UID != nil || runtimeContext.Username != "" || runtimeContext.ContainerID != "" ||
			runtimeContext.DockerContainerName != "" || runtimeContext.KubernetesNamespace != "" ||
			runtimeContext.KubernetesPodName != "" || runtimeContext.KubernetesContainerName != "" {
			job.RuntimeContext = &runtimeContext
		}
		pending = append(pending, pendingJob{job: job, nodeID: nodeID, internalID: internalID})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	jobs := make([]Job, 0, len(pending))
	if len(pending) == 0 {
		return jobs, nil
	}
	gpuArgs := make([]any, 0, 2*len(pending))
	for _, value := range pending {
		gpuArgs = append(gpuArgs, value.nodeID, value.internalID)
	}
	gpuRows, err := s.db.QueryContext(ctx, jobGPUsSQL(len(pending)), gpuArgs...)
	if err != nil {
		return nil, err
	}
	gpus := make(map[string][]int, len(pending))
	for gpuRows.Next() {
		var nodeID, internalID string
		var gpu int
		if err := gpuRows.Scan(&nodeID, &internalID, &gpu); err != nil {
			gpuRows.Close()
			return nil, err
		}
		key := nodeID + "\x00" + internalID
		gpus[key] = append(gpus[key], gpu)
	}
	if err := gpuRows.Err(); err != nil {
		gpuRows.Close()
		return nil, err
	}
	if err := gpuRows.Close(); err != nil {
		return nil, err
	}
	for _, value := range pending {
		job := value.job
		job.GPUs = gpus[value.nodeID+"\x00"+value.internalID]
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// listJobsSQL selects one page of a session's jobs. A job belongs to a session
// through jobs.session_id or job_sessions; the UNION of the two indexed
// lookups lists a job linked both ways once, without scanning jobs.
func listJobsSQL(withCursor bool) string {
	query := `WITH session_jobs(node_id,job_id) AS (
		SELECT node_id,job_id FROM jobs WHERE session_id=?
		UNION
		SELECT node_id,job_id FROM job_sessions WHERE session_id=?
	) SELECT j.node_id,j.job_id,j.authorization_id,j.source,j.mode,j.holder,j.command_json,j.started_at_ms,j.root_exited_at_ms,j.finished_at_ms,
		j.start_precision,j.finish_precision,j.exit_code,j.end_reason,COALESCE(a.selector,''),j.runtime_uid,j.runtime_username,
		j.runtime_container_id,j.runtime_docker_container_name,j.runtime_kubernetes_namespace,j.runtime_kubernetes_pod_name,
		j.runtime_kubernetes_container_name FROM session_jobs sj CROSS JOIN jobs j LEFT JOIN authorization_scopes a
		ON a.node_id=j.node_id AND a.authorization_id=j.authorization_id
		WHERE j.node_id=sj.node_id AND j.job_id=sj.job_id`
	if withCursor {
		query += " AND (COALESCE(j.started_at_ms,0)>? OR (COALESCE(j.started_at_ms,0)=? AND j.job_id>?))"
	}
	return query + " ORDER BY COALESCE(j.started_at_ms,0),j.job_id LIMIT ?"
}

// jobGPUsSQL loads the GPUs of count (node_id, job_id) pairs in one query.
func jobGPUsSQL(count int) string {
	values := strings.TrimSuffix(strings.Repeat("(?,?),", count), ",")
	return `WITH wanted(node_id,job_id) AS (VALUES ` + values + `)
		SELECT g.node_id,g.job_id,g.gpu FROM wanted w JOIN job_gpus g ON g.node_id=w.node_id AND g.job_id=w.job_id
		ORDER BY g.node_id,g.job_id,g.gpu`
}

func (s *Store) Summary(ctx context.Context, filter SessionFilter) (DashboardSummary, error) {
	where := " WHERE r.provisioning=0"
	args := []any{}
	if filter.ServerID != "" {
		where += " AND r.server_id=?"
		args = append(args, filter.ServerID)
	}
	if filter.Owner != "" {
		where += " AND r.owner_username=? COLLATE NOCASE"
		args = append(args, filter.Owner)
	}
	if filter.From != nil {
		where += " AND r.expires_at_ms>=?"
		args = append(args, millis(*filter.From))
	}
	if filter.To != nil {
		where += " AND r.starts_at_ms<?"
		args = append(args, millis(*filter.To))
	}
	now := time.Now().UTC().UnixMilli()
	switch filter.Status {
	case "scheduled":
		where += " AND r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.starts_at_ms>?"
		args = append(args, now)
	case "active":
		where += " AND ((r.kind='claimed_run' AND r.finalized_at_ms IS NULL) OR (r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.starts_at_ms<=? AND r.expires_at_ms>?))"
		args = append(args, now, now)
	case "completed":
		where += " AND ((r.kind='claimed_run' AND r.finalized_at_ms IS NOT NULL) OR (r.kind='reservation' AND r.revoked_at_ms IS NULL AND r.expires_at_ms<=?))"
		args = append(args, now)
	case "revoked":
		where += " AND r.kind='reservation' AND r.revoked_at_ms IS NOT NULL"
	}
	var out DashboardSummary
	var reservedMS sql.NullFloat64
	query := `SELECT COUNT(DISTINCT r.session_id),
		COUNT(DISTINCT CASE WHEN r.kind='reservation' THEN r.session_id END),
		COUNT(DISTINCT CASE WHEN r.kind='claimed_run' THEN r.session_id END),
		SUM(CASE WHEN r.kind='reservation' THEN MAX(0,MIN(r.expires_at_ms,COALESCE(r.revoked_at_ms,r.expires_at_ms),?)-r.starts_at_ms) ELSE 0 END)
		FROM reservation_sessions r LEFT JOIN session_gpus g ON g.session_id=r.session_id` + where
	summaryArgs := append([]any{now}, args...)
	if err := s.db.QueryRowContext(ctx, query, summaryArgs...).Scan(&out.Sessions, &out.Reservations, &out.ClaimedRuns, &reservedMS); err != nil {
		return out, err
	}
	var observed, busy int64
	var integral sql.NullFloat64
	metricQuery := `SELECT COALESCE(SUM(CASE WHEN r.kind='reservation' THEN s.observed_ms ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN r.kind='reservation' THEN s.busy_ms ELSE 0 END),0),
		SUM(CASE WHEN r.kind='reservation' THEN s.utilization_integral ELSE 0 END)
		FROM session_gpu_summaries s JOIN reservation_sessions r ON r.session_id=s.session_id` + where
	if err := s.db.QueryRowContext(ctx, metricQuery, args...).Scan(&observed, &busy, &integral); err != nil {
		return out, err
	}
	if err := s.db.QueryRowContext(ctx, summaryJobCountSQL(where), args...).Scan(&out.Jobs); err != nil {
		return out, err
	}
	if reservedMS.Valid && reservedMS.Float64 > 0 {
		out.ReservedGPUHours = reservedMS.Float64 / float64(time.Hour/time.Millisecond)
		out.TelemetryCoverage = float64(observed) / reservedMS.Float64
	}
	globalObserved, globalBusy, globalIntegral, hasGlobalMetrics, err := nodeWideGPUMetricsQuery(ctx, s.db, filter.ServerID, filter.From, filter.To)
	if err != nil {
		return out, err
	}
	if hasGlobalMetrics {
		observed, busy, integral = globalObserved, globalBusy, globalIntegral
	}
	out.BusyGPUHours = float64(busy) / float64(time.Hour/time.Millisecond)
	if observed > 0 {
		out.BusyRatio = float64(busy) / float64(observed)
		value := integral.Float64 / float64(observed)
		out.AverageUtilization = &value
	}
	return out, nil
}

// summaryJobCountSQL counts the jobs linked to the sessions matching where (a
// " WHERE ..." clause over reservation_sessions r).
func summaryJobCountSQL(where string) string {
	return `WITH matched AS (SELECT r.session_id FROM reservation_sessions r` + where + `) SELECT ` + matchedJobCountSQL("")
}

// matchedJobCountSQL is an expression counting, once each, the jobs linked to
// a session of the CTE matched through jobs.session_id or job_sessions and
// passing jobPredicate (" AND ..." over j, bound once per term). The second
// term takes a job only when its own session did not match, at its lowest
// matched job_sessions link. Collecting the (node_id, job_id) pairs with UNION
// or DISTINCT instead spills a temp b-tree the size of the job set, which
// overflows the gateway's 16 MB /tmp tmpfs at about 100k jobs.
func matchedJobCountSQL(jobPredicate string) string {
	return `(SELECT COUNT(*) FROM matched m CROSS JOIN jobs j WHERE j.session_id=m.session_id` + jobPredicate + `)
		+(SELECT COUNT(*) FROM matched m CROSS JOIN job_sessions js CROSS JOIN jobs j
		WHERE js.session_id=m.session_id AND j.node_id=js.node_id AND j.job_id=js.job_id` + jobPredicate + `
		AND NOT EXISTS(SELECT 1 FROM matched own WHERE own.session_id=j.session_id)
		AND NOT EXISTS(SELECT 1 FROM job_sessions e CROSS JOIN matched prior
			WHERE e.node_id=js.node_id AND e.job_id=js.job_id AND e.session_id<js.session_id AND prior.session_id=e.session_id))`
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type rowsQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func nodeWideGPUMetrics(ctx context.Context, queryer queryRower, serverID string) (int64, int64, sql.NullFloat64, bool, error) {
	return nodeWideGPUMetricsQuery(ctx, queryer, serverID, nil, nil)
}

func nodeWideGPUMetricsBetween(ctx context.Context, queryer queryRower, serverID string, from, to time.Time) (int64, int64, sql.NullFloat64, bool, error) {
	return nodeWideGPUMetricsQuery(ctx, queryer, serverID, &from, &to)
}

func nodeWideGPUMetricsQuery(ctx context.Context, queryer queryRower, serverID string, from, to *time.Time) (int64, int64, sql.NullFloat64, bool, error) {
	query := `SELECT COALESCE(SUM(r.observed_ms),0),COALESCE(SUM(r.busy_ms),0),SUM(r.utilization_integral),COUNT(*)
		FROM node_gpu_minute_rollups r JOIN nodes n ON n.node_id=r.node_id`
	var args []any
	var predicates []string
	if strings.TrimSpace(serverID) != "" {
		predicates = append(predicates, "n.last_server_id=?")
		args = append(args, serverID)
	}
	if from != nil {
		predicates = append(predicates, "r.minute_ms>=?")
		args = append(args, millis(*from))
	}
	if to != nil {
		predicates = append(predicates, "r.minute_ms<?")
		args = append(args, millis(*to))
	}
	if len(predicates) > 0 {
		query += " WHERE " + strings.Join(predicates, " AND ")
	}
	var observed, busy, rows int64
	var integral sql.NullFloat64
	if err := queryer.QueryRowContext(ctx, query, args...).Scan(&observed, &busy, &integral, &rows); err != nil {
		return 0, 0, sql.NullFloat64{}, false, err
	}
	return observed, busy, integral, rows > 0, nil
}

func (s *Store) PutResult(ctx context.Context, sessionID, user, outcome, note string, artifacts []Artifact, expectedVersion int) (Result, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	var owner string
	var ownerEditable bool
	if err := tx.QueryRowContext(ctx, "SELECT owner_username,owner_editable FROM reservation_sessions WHERE session_id=? AND provisioning=0", sessionID).Scan(&owner, &ownerEditable); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Result{}, ErrNotFound
		}
		return Result{}, err
	}
	if !ownerEditable || !strings.EqualFold(strings.TrimSpace(owner), strings.TrimSpace(user)) {
		return Result{}, ErrForbidden
	}
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, `UPDATE session_results SET outcome=?,note=?,version=version+1,updated_at_ms=?
		WHERE session_id=? AND version=?`, nullableString(outcome), note, millis(now), sessionID, expectedVersion)
	if err != nil {
		return Result{}, err
	}
	changed, _ := result.RowsAffected()
	if changed != 1 {
		return Result{}, ErrVersionConflict
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM session_artifacts WHERE session_id=?", sessionID); err != nil {
		return Result{}, err
	}
	for index, artifact := range artifacts {
		if _, err := tx.ExecContext(ctx, "INSERT INTO session_artifacts(session_id,position,label,url) VALUES(?,?,?,?)", sessionID, index, artifact.Label, artifact.URL); err != nil {
			return Result{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return s.result(ctx, sessionID)
}

func (s *Store) PrepareSession(ctx context.Context, id, nodeID, serverID, serverName, owner, purpose string, startsAt, expiresAt time.Time, gpus []int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(node_id,last_server_id,first_seen_at_ms,last_seen_at_ms) VALUES(?,?,?,?)
		ON CONFLICT(node_id) DO UPDATE SET last_server_id=excluded.last_server_id,last_seen_at_ms=excluded.last_seen_at_ms`, nodeID, serverID, millis(now), millis(now)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO reservation_sessions(session_id,node_id,server_id,server_name,group_id,owner_username,owner_editable,purpose,source,
		created_at_ms,starts_at_ms,expires_at_ms,history_quality,provisioning,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?)`, id, nodeID, serverID, serverName, "pending:"+id, owner, true, purpose, "web", millis(now), millis(startsAt), millis(expiresAt), "complete", millis(now))
	if err != nil {
		return err
	}
	for _, gpu := range gpus {
		if _, err := tx.ExecContext(ctx, "INSERT INTO session_gpus(session_id,gpu,reservation_id) VALUES(?,?,?)", id, gpu, fmt.Sprintf("pending-%d", gpu)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO session_results(session_id) VALUES(?)", id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ConfirmSession(ctx context.Context, id, groupID string, reservationIDs []string, gpus []int) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE reservation_sessions SET group_id=?,provisioning=0,updated_at_ms=? WHERE session_id=? AND provisioning=1", groupID, time.Now().UTC().UnixMilli(), id)
	if err != nil {
		return err
	}
	changed, _ := result.RowsAffected()
	if changed != 1 {
		return ErrNotFound
	}
	for index, gpu := range gpus {
		reservationID := fmt.Sprintf("reservation-%d", gpu)
		if index < len(reservationIDs) {
			reservationID = reservationIDs[index]
		}
		if _, err := tx.ExecContext(ctx, "UPDATE session_gpus SET reservation_id=? WHERE session_id=? AND gpu=?", reservationID, id, gpu); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO session_gpu_summaries(session_id,gpu) VALUES(?,?)", id, gpu); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DropProvisioningSession(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, "DELETE FROM reservation_sessions WHERE session_id=? AND provisioning=1", id)
	return err
}

// ReconcileOpenSessions closes scheduled or active history sessions that are
// absent from the node's current reservation snapshot. Missing end telemetry
// can otherwise leave a session looking active after the node has already
// removed it.
//
// The gateway calls it about once per second per node and nearly every call
// finds nothing to close, so the open sessions are read without writeMu or a
// write transaction first; the lock and transaction are taken only when a
// session must be closed, and the set is re-read inside the transaction.
func (s *Store) ReconcileOpenSessions(ctx context.Context, serverID string, liveGroupIDs []string, observedAt time.Time) error {
	if strings.TrimSpace(serverID) == "" || observedAt.IsZero() {
		return errors.New("reservation reconciliation requires server id and observation time")
	}
	live := make(map[string]bool, len(liveGroupIDs))
	for _, groupID := range liveGroupIDs {
		if groupID = strings.TrimSpace(groupID); groupID != "" {
			live[groupID] = true
		}
	}
	at := millis(observedAt.UTC())
	missing, err := missingOpenSessions(ctx, s.db, serverID, live, at)
	if err != nil || len(missing) == 0 {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	missing, err = missingOpenSessions(ctx, tx, serverID, live, at)
	if err != nil || len(missing) == 0 {
		return err
	}
	for _, sessionID := range missing {
		if _, err := tx.ExecContext(ctx, `UPDATE reservation_sessions
			SET revoked_at_ms=?,finalized_at_ms=?,history_quality='partial',updated_at_ms=?
			WHERE session_id=? AND revoked_at_ms IS NULL AND finalized_at_ms IS NULL`, at, at, at, sessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// openReservationSessionsSQL lists the server's open reservations. Its literal
// kind/provisioning/revoked/finalized terms must keep implying the WHERE clause
// of the partial index sessions_open_reservation_idx (migration v10).
const openReservationSessionsSQL = `SELECT session_id,group_id FROM reservation_sessions
	WHERE server_id=? AND kind='reservation' AND provisioning=0 AND revoked_at_ms IS NULL AND finalized_at_ms IS NULL AND expires_at_ms>?`

func missingOpenSessions(ctx context.Context, queryer rowsQueryer, serverID string, live map[string]bool, at int64) ([]string, error) {
	rows, err := queryer.QueryContext(ctx, openReservationSessionsSQL, serverID, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var sessionID, groupID string
		if err := rows.Scan(&sessionID, &groupID); err != nil {
			return nil, err
		}
		if !live[groupID] {
			missing = append(missing, sessionID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return missing, rows.Close()
}

func scanSession(scanner interface{ Scan(...any) error }) (Session, error) {
	var item Session
	var ownerEditable bool
	var created, starts, expires int64
	var revoked, finalized, firstJob, lastJob sql.NullInt64
	if err := scanner.Scan(&item.ID, &item.Kind, &item.ServerID, &item.ServerName, &item.NodeID, &item.Owner, &ownerEditable, &item.Purpose, &item.Source,
		&created, &starts, &expires, &revoked, &finalized, &item.HistoryQuality, &item.JobCount, &firstJob, &lastJob); err != nil {
		return Session{}, err
	}
	item.CreatedAt = timeFromMillis(created)
	item.ResultEditable = ownerEditable
	item.StartsAt = timeFromMillis(starts)
	item.ExpiresAt = timeFromMillis(expires)
	item.RevokedAt = timePtrFromNull(revoked)
	item.FinalizedAt = timePtrFromNull(finalized)
	item.FirstJobAt = timePtrFromNull(firstJob)
	item.LastJobAt = timePtrFromNull(lastJob)
	item.Status = sessionStatus(item, time.Now().UTC())
	return item, nil
}

func (s *Store) enrichSessions(ctx context.Context, sessions []Session) error {
	for index := range sessions {
		item := &sessions[index]
		var err error
		item.GPUs, err = s.sessionGPUs(ctx, item.ID)
		if err != nil {
			return err
		}
		item.GPUSummaries, err = s.gpuSummaries(ctx, *item)
		if err != nil {
			return err
		}
		item.Result, err = s.result(ctx, item.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

// enrichSearchSessions loads the compact fields used by the history table in
// batches. Search results intentionally omit result notes and artifacts; the
// detail endpoint loads them when a user opens a session.
func (s *Store) enrichSearchSessions(ctx context.Context, sessions []Session, loadJobStats bool) error {
	if len(sessions) == 0 {
		return nil
	}
	indexes := make(map[string]int, len(sessions))
	args := make([]any, len(sessions))
	for index := range sessions {
		indexes[sessions[index].ID] = index
		args[index] = sessions[index].ID
		sessions[index].GPUs = nil
		sessions[index].GPUSummaries = nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := s.db.QueryContext(ctx, `SELECT g.session_id,g.gpu,s.observed_ms,s.busy_ms,s.utilization_integral,
		s.memory_integral,s.memory_observed_ms,s.peak_memory_bytes,s.valid_samples,s.missing_samples
		FROM session_gpus g LEFT JOIN session_gpu_summaries s ON s.session_id=g.session_id AND s.gpu=g.gpu
		WHERE g.session_id IN (`+placeholders+`) ORDER BY g.session_id,g.gpu`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sessionID string
		var gpu int
		var observed, busy, memoryObserved, validSamples, missingSamples sql.NullInt64
		var utilizationIntegral, memoryIntegral sql.NullFloat64
		var peak sql.NullInt64
		if err := rows.Scan(&sessionID, &gpu, &observed, &busy, &utilizationIntegral, &memoryIntegral,
			&memoryObserved, &peak, &validSamples, &missingSamples); err != nil {
			rows.Close()
			return err
		}
		index, ok := indexes[sessionID]
		if !ok {
			continue
		}
		sessions[index].GPUs = append(sessions[index].GPUs, gpu)
		if !observed.Valid {
			continue
		}
		item := GPUSummary{
			GPU:            gpu,
			ObservedMS:     observed.Int64,
			BusyMS:         busy.Int64,
			ValidSamples:   validSamples.Int64,
			MissingSamples: missingSamples.Int64,
		}
		if item.ObservedMS > 0 && utilizationIntegral.Valid {
			value := utilizationIntegral.Float64 / float64(item.ObservedMS)
			item.AverageUtilization = &value
		}
		if reserved := sessionReservedMS(sessions[index]); reserved > 0 {
			item.Coverage = float64(item.ObservedMS) / float64(reserved)
		}
		if memoryObserved.Int64 > 0 && memoryIntegral.Valid {
			value := memoryIntegral.Float64 / float64(memoryObserved.Int64)
			item.AverageMemoryBytes = &value
		}
		if peak.Valid {
			value := uint64(peak.Int64)
			item.PeakMemoryBytes = &value
		}
		sessions[index].GPUSummaries = append(sessions[index].GPUSummaries, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !loadJobStats {
		return nil
	}
	return loadSessionJobStats(ctx, s.db, sessions)
}

// sessionJobStatsSQL aggregates job facts for count sessions. A job belongs to
// a session through jobs.session_id or job_sessions; the UNION of the two
// indexed lookups counts a job linked both ways once.
func sessionJobStatsSQL(count int) string {
	values := strings.TrimSuffix(strings.Repeat("(?),", count), ",")
	return `WITH selected(session_id) AS (VALUES ` + values + `), session_jobs AS (
		SELECT selected.session_id,j.node_id,j.job_id,j.started_at_ms,j.finished_at_ms
		FROM selected JOIN jobs j ON j.session_id=selected.session_id
		UNION
		SELECT selected.session_id,j.node_id,j.job_id,j.started_at_ms,j.finished_at_ms
		FROM selected JOIN job_sessions js ON js.session_id=selected.session_id
		JOIN jobs j ON j.node_id=js.node_id AND j.job_id=js.job_id
	) SELECT session_id,COUNT(*),MIN(started_at_ms),MAX(COALESCE(finished_at_ms,started_at_ms))
		FROM session_jobs GROUP BY session_id`
}

// loadSessionJobStats sets JobCount, FirstJobAt and LastJobAt of a page of
// sessions with one batched query. Sessions without jobs keep zero values.
func loadSessionJobStats(ctx context.Context, queryer rowsQueryer, sessions []Session) error {
	if len(sessions) == 0 {
		return nil
	}
	indexes := make(map[string]int, len(sessions))
	args := make([]any, len(sessions))
	for index := range sessions {
		indexes[sessions[index].ID] = index
		args[index] = sessions[index].ID
	}
	jobRows, err := queryer.QueryContext(ctx, sessionJobStatsSQL(len(args)), args...)
	if err != nil {
		return err
	}
	for jobRows.Next() {
		var sessionID string
		var count int64
		var first, last sql.NullInt64
		if err := jobRows.Scan(&sessionID, &count, &first, &last); err != nil {
			jobRows.Close()
			return err
		}
		index, ok := indexes[sessionID]
		if !ok {
			continue
		}
		sessions[index].JobCount = count
		sessions[index].FirstJobAt = timePtrFromNull(first)
		sessions[index].LastJobAt = timePtrFromNull(last)
	}
	if err := jobRows.Err(); err != nil {
		jobRows.Close()
		return err
	}
	return jobRows.Close()
}

func sessionReservedMS(session Session) int64 {
	effectiveEnd := session.ExpiresAt
	if session.Kind == "claimed_run" && session.FinalizedAt != nil {
		effectiveEnd = *session.FinalizedAt
	}
	if session.RevokedAt != nil && session.RevokedAt.Before(effectiveEnd) {
		effectiveEnd = *session.RevokedAt
	}
	if session.Kind == "reservation" {
		now := time.Now().UTC()
		if now.Before(effectiveEnd) {
			effectiveEnd = now
		}
	}
	return max(int64(0), effectiveEnd.Sub(session.StartsAt).Milliseconds())
}

func sessionStatus(item Session, now time.Time) string {
	if item.Kind == "claimed_run" {
		if item.FinalizedAt == nil {
			return "active"
		}
		return "completed"
	}
	if item.RevokedAt != nil {
		return "revoked"
	}
	if now.Before(item.StartsAt) {
		return "scheduled"
	}
	if now.Before(item.ExpiresAt) {
		return "active"
	}
	return "completed"
}

func (s *Store) sessionGPUs(ctx context.Context, id string) ([]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT gpu FROM session_gpus WHERE session_id=? ORDER BY gpu", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []int
	for rows.Next() {
		var gpu int
		if err := rows.Scan(&gpu); err != nil {
			return nil, err
		}
		values = append(values, gpu)
	}
	return values, rows.Err()
}

func (s *Store) gpuSummaries(ctx context.Context, session Session) ([]GPUSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT gpu,observed_ms,busy_ms,utilization_integral,memory_integral,memory_observed_ms,
		peak_memory_bytes,valid_samples,missing_samples FROM session_gpu_summaries WHERE session_id=? ORDER BY gpu`, session.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	effectiveEnd := session.ExpiresAt
	if session.Kind == "claimed_run" && session.FinalizedAt != nil {
		effectiveEnd = *session.FinalizedAt
	}
	if session.RevokedAt != nil && session.RevokedAt.Before(effectiveEnd) {
		effectiveEnd = *session.RevokedAt
	}
	if session.Kind == "reservation" {
		now := time.Now().UTC()
		if now.Before(effectiveEnd) {
			effectiveEnd = now
		}
	}
	reserved := max(int64(0), effectiveEnd.Sub(session.StartsAt).Milliseconds())
	var values []GPUSummary
	for rows.Next() {
		var item GPUSummary
		var utilizationIntegral, memoryIntegral float64
		var memoryObserved int64
		var peak sql.NullInt64
		if err := rows.Scan(&item.GPU, &item.ObservedMS, &item.BusyMS, &utilizationIntegral, &memoryIntegral, &memoryObserved,
			&peak, &item.ValidSamples, &item.MissingSamples); err != nil {
			return nil, err
		}
		if item.ObservedMS > 0 {
			value := utilizationIntegral / float64(item.ObservedMS)
			item.AverageUtilization = &value
		}
		if reserved > 0 {
			item.Coverage = float64(item.ObservedMS) / float64(reserved)
		}
		if memoryObserved > 0 {
			value := memoryIntegral / float64(memoryObserved)
			item.AverageMemoryBytes = &value
		}
		if peak.Valid {
			value := uint64(peak.Int64)
			item.PeakMemoryBytes = &value
		}
		values = append(values, item)
	}
	return values, rows.Err()
}

const (
	// timelineGPUsSQL lists a session's rollup GPUs with one primary-key seek
	// per GPU (a loose index scan) instead of reading every rollup row.
	timelineGPUsSQL = `WITH RECURSIVE gpus(gpu) AS (
		SELECT (SELECT MIN(gpu) FROM gpu_minute_rollups WHERE session_id=?)
		UNION ALL
		SELECT (SELECT MIN(gpu) FROM gpu_minute_rollups WHERE session_id=? AND gpu>gpus.gpu) FROM gpus WHERE gpus.gpu IS NOT NULL
	) SELECT gpu FROM gpus WHERE gpu IS NOT NULL`
	timelineMinutesSQL = `SELECT minute_ms FROM gpu_minute_rollups WHERE session_id=? AND gpu=? ORDER BY minute_ms DESC LIMIT ?`
	timelineRowsSQL    = `SELECT gpu,minute_ms,observed_ms,busy_ms,utilization_integral
		FROM gpu_minute_rollups WHERE session_id=? AND gpu=? AND minute_ms>=? ORDER BY minute_ms`
)

// timeline returns the newest limit minute rollups of a session in ascending
// (minute, gpu) order. Each GPU is read along the primary key
// (session_id,gpu,minute_ms): first at most limit minute keys per GPU from the
// covering index to find the cut, then only the selected rows. The cost is
// bounded by limit and the GPU count rather than by the session's length.
func (s *Store) timeline(ctx context.Context, id string, limit int) ([]MinuteRollup, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	gpus, err := queryInt64s(ctx, tx, timelineGPUsSQL, id, id)
	if err != nil {
		return nil, err
	}
	type rollupKey struct {
		minute int64
		gpu    int64
	}
	var keys []rollupKey
	for _, gpu := range gpus {
		minutes, err := queryInt64s(ctx, tx, timelineMinutesSQL, id, gpu, limit)
		if err != nil {
			return nil, err
		}
		for _, minute := range minutes {
			keys = append(keys, rollupKey{minute: minute, gpu: gpu})
		}
	}
	sort.Slice(keys, func(left, right int) bool {
		if keys[left].minute != keys[right].minute {
			return keys[left].minute > keys[right].minute
		}
		return keys[left].gpu > keys[right].gpu
	})
	if len(keys) > limit {
		keys = keys[:limit]
	}
	// The kept keys of one GPU are its newest minutes, so each GPU contributes
	// exactly its rows at or after its oldest kept minute.
	floors := make(map[int64]int64, len(gpus))
	for _, key := range keys {
		if floor, ok := floors[key.gpu]; !ok || key.minute < floor {
			floors[key.gpu] = key.minute
		}
	}
	var values []MinuteRollup
	for _, gpu := range gpus {
		floor, ok := floors[gpu]
		if !ok {
			continue
		}
		rows, err := tx.QueryContext(ctx, timelineRowsSQL, id, gpu, floor)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var item MinuteRollup
			var minute int64
			var integral float64
			if err := rows.Scan(&item.GPU, &minute, &item.ObservedMS, &item.BusyMS, &integral); err != nil {
				rows.Close()
				return nil, err
			}
			item.Minute = timeFromMillis(minute)
			if item.ObservedMS > 0 {
				value := integral / float64(item.ObservedMS)
				item.AverageUtilization = &value
			}
			values = append(values, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	sort.Slice(values, func(left, right int) bool {
		if !values[left].Minute.Equal(values[right].Minute) {
			return values[left].Minute.Before(values[right].Minute)
		}
		return values[left].GPU < values[right].GPU
	})
	return values, tx.Commit()
}

func queryInt64s(ctx context.Context, queryer rowsQueryer, query string, args ...any) ([]int64, error) {
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []int64
	for rows.Next() {
		var value int64
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return values, rows.Close()
}

// authorizationScopesSQL lists scopes linked to a session through
// authorization_scopes.session_id or authorization_sessions, using an indexed
// lookup for each link instead of an OR that scans every scope.
const authorizationScopesSQL = `WITH linked(node_id,authorization_id) AS (
		SELECT node_id,authorization_id FROM authorization_scopes WHERE session_id=?
		UNION
		SELECT node_id,authorization_id FROM authorization_sessions WHERE session_id=?
	) SELECT a.node_id,a.authorization_id,a.mode,a.holder,a.selector,a.command_json,a.created_at_ms,a.expires_at_ms,a.ended_at_ms,a.end_reason
	FROM linked l CROSS JOIN authorization_scopes a
	WHERE a.node_id=l.node_id AND a.authorization_id=l.authorization_id
	ORDER BY a.created_at_ms,a.node_id,a.authorization_id`

func (s *Store) authorizationScopes(ctx context.Context, id string) ([]AuthorizationScope, error) {
	rows, err := s.db.QueryContext(ctx, authorizationScopesSQL, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []AuthorizationScope
	for rows.Next() {
		var item AuthorizationScope
		var nodeID, authorizationID, commandJSON string
		var created int64
		var expires, ended sql.NullInt64
		if err := rows.Scan(&nodeID, &authorizationID, &item.Mode, &item.Holder, &item.Selector, &commandJSON, &created, &expires, &ended, &item.EndReason); err != nil {
			return nil, err
		}
		item.ID = publicAuthorizationScopeID(nodeID, authorizationID)
		_ = json.Unmarshal([]byte(commandJSON), &item.Command)
		item.CreatedAt = timeFromMillis(created)
		item.ExpiresAt = timePtrFromNull(expires)
		item.EndedAt = timePtrFromNull(ended)
		values = append(values, item)
	}
	return values, rows.Err()
}

func (s *Store) result(ctx context.Context, id string) (Result, error) {
	var out Result
	var outcome sql.NullString
	var updated sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT outcome,note,version,updated_at_ms FROM session_results WHERE session_id=?", id).Scan(&outcome, &out.Note, &out.Version, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if outcome.Valid {
		out.Outcome = outcome.String
	}
	out.UpdatedAt = timePtrFromNull(updated)
	rows, err := s.db.QueryContext(ctx, "SELECT label,url FROM session_artifacts WHERE session_id=? ORDER BY position", id)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var artifact Artifact
		if err := rows.Scan(&artifact.Label, &artifact.URL); err != nil {
			return out, err
		}
		out.Artifacts = append(out.Artifacts, artifact)
	}
	return out, rows.Err()
}

func validateOutcome(value string) bool {
	switch value {
	case "", OutcomeSuccess, OutcomePartial, OutcomeFailed, OutcomeAborted:
		return true
	default:
		return false
	}
}

func ValidateResult(outcome, note string, artifacts []Artifact) error {
	if !validateOutcome(outcome) {
		return errors.New("outcome must be success, partial, failed, aborted, or empty")
	}
	if len(note) > 16<<10 {
		return errors.New("note must be at most 16384 bytes")
	}
	if len(artifacts) > 20 {
		return errors.New("at most 20 artifacts are allowed")
	}
	for _, artifact := range artifacts {
		if len(artifact.Label) > 128 || len(artifact.URL) > 2048 {
			return errors.New("artifact label or URL is too long")
		}
		if !strings.HasPrefix(artifact.URL, "https://") && !strings.HasPrefix(artifact.URL, "http://") {
			return errors.New("artifact URL must use http or https")
		}
	}
	if strings.ContainsRune(note, 0) {
		return fmt.Errorf("note contains NUL")
	}
	return nil
}
