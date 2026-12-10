package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gpuardian/internal/model"
)

// LeaseState is where a lease stands in its life. leaseTransitions is the one
// place that says which moves are legal; a state with no entry is final.
type LeaseState string

const (
	LeasePending  LeaseState = "pending"
	LeaseActive   LeaseState = "active"
	LeaseReleased LeaseState = "released"
	LeaseExpired  LeaseState = "expired"
	LeaseRevoked  LeaseState = "revoked"
)

const (
	LeaseEndReleased     = "released"
	LeaseEndExpired      = "expired"
	LeaseEndRevoked      = "revoked"
	LeaseEndCreateFailed = "create_failed"
)

var leaseTransitions = map[LeaseState][]LeaseState{
	LeasePending: {LeaseActive, LeaseReleased, LeaseExpired, LeaseRevoked},
	LeaseActive:  {LeaseReleased, LeaseExpired, LeaseRevoked},
}

var (
	// ErrLeaseTransition means a state change the table does not allow.
	ErrLeaseTransition = errors.New("illegal lease state transition")
	// ErrLeaseUnchanged, returned by an UpdateLease callback, skips the write.
	ErrLeaseUnchanged = errors.New("lease unchanged")
	// ErrLeaseNotFound means no lease has that ID.
	ErrLeaseNotFound = errors.New("lease not found")
)

func ParseLeaseState(value string) (LeaseState, bool) {
	state := LeaseState(value)
	switch state {
	case LeasePending, LeaseActive, LeaseReleased, LeaseExpired, LeaseRevoked:
		return state, true
	}
	return "", false
}

func (s LeaseState) Final() bool {
	_, open := leaseTransitions[s]
	return !open
}

// Open reports whether the lease can still hold GPUs or is waiting to.
func (s LeaseState) Open() bool { return !s.Final() }

// LeaseRow is one lease as the gateway stores it. GPUModel and RefURL are
// empty when the request had none. ExpiresAt is nil while the lease is pending.
type LeaseRow struct {
	ID                string
	Account           string
	Node              string
	IdempotencyKey    string
	RequestHash       string
	State             LeaseState
	GPUCount          int
	GPUModel          string
	GPUs              []model.LeaseGPU
	Workloads         []model.LeaseWorkload
	Purpose           string
	RefURL            string
	CreatedAt         time.Time
	ExpiresAt         *time.Time
	NextReservationAt *time.Time
	EndedAt           *time.Time
	EndReason         string
	// CreateSent is set before the gateway first sends the create to the
	// node. From then on the node may hold the lease, so only a refusal the
	// node sends proves the row can be dropped.
	CreateSent bool
}

// MoveTo changes the state along the transition table. A move into a final
// state stamps EndedAt and EndReason.
func (r *LeaseRow) MoveTo(to LeaseState, at time.Time) error {
	if !slices.Contains(leaseTransitions[r.State], to) {
		return fmt.Errorf("%w: %s to %s", ErrLeaseTransition, r.State, to)
	}
	r.State = to
	if to.Final() {
		ended := at.UTC()
		r.EndedAt = &ended
		switch to {
		case LeaseReleased:
			r.EndReason = LeaseEndReleased
		case LeaseExpired:
			r.EndReason = LeaseEndExpired
		case LeaseRevoked:
			r.EndReason = LeaseEndRevoked
		}
	}
	return nil
}

// FailCreate ends a pending lease the node never confirmed.
func (r *LeaseRow) FailCreate(at time.Time) error {
	if r.State != LeasePending {
		return fmt.Errorf("%w: %s to create_failed", ErrLeaseTransition, r.State)
	}
	if err := r.MoveTo(LeaseExpired, at); err != nil {
		return err
	}
	r.EndReason = LeaseEndCreateFailed
	return nil
}

type LeaseCreateOutcome int

const (
	LeaseInserted LeaseCreateOutcome = iota
	LeaseReplayed
	LeaseKeyConflict
	LeaseOverQuota
)

type LeaseCreateResult struct {
	Outcome LeaseCreateOutcome
	// Lease is the new row, the row an identical request created, or the row
	// that owns a conflicting key. It is zero for LeaseOverQuota.
	Lease LeaseRow
	// InUse is the GPUs the account holds, set with LeaseOverQuota.
	InUse int
}

// CreateLease decides one create request in a single transaction. It returns
// the existing row when the account already used the idempotency key with the
// same request hash, reports a conflict when the hash differs, refuses a
// request that would take the account past quota, and otherwise inserts row.
func (s *Store) CreateLease(ctx context.Context, row LeaseRow, quota int) (LeaseCreateResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LeaseCreateResult{}, err
	}
	defer tx.Rollback()
	existing, err := scanLease(tx.QueryRowContext(ctx, leaseSelect+" WHERE account=? AND idempotency_key=?", row.Account, row.IdempotencyKey))
	switch {
	case err == nil:
		outcome := LeaseReplayed
		if existing.RequestHash != row.RequestHash {
			outcome = LeaseKeyConflict
		}
		return LeaseCreateResult{Outcome: outcome, Lease: existing}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return LeaseCreateResult{}, err
	}
	var inUse int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(gpu_count),0) FROM leases WHERE account=? AND state IN ('pending','active')", row.Account).Scan(&inUse); err != nil {
		return LeaseCreateResult{}, err
	}
	if inUse+row.GPUCount > quota {
		return LeaseCreateResult{Outcome: LeaseOverQuota, InUse: inUse}, nil
	}
	gpus, workloads, err := encodeLeaseJSON(row)
	if err != nil {
		return LeaseCreateResult{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO leases(lease_id,account,node,idempotency_key,request_hash,state,gpu_count,gpu_model,gpus,workloads,
		purpose,ref_url,created_at_ms,expires_at_ms,next_reservation_at_ms,ended_at_ms,end_reason,create_sent) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.ID, row.Account, row.Node, row.IdempotencyKey, row.RequestHash, string(row.State), row.GPUCount, row.GPUModel, gpus, workloads,
		row.Purpose, row.RefURL, millis(row.CreatedAt), nullableMillis(row.ExpiresAt), nullableMillis(row.NextReservationAt),
		nullableMillis(row.EndedAt), row.EndReason, row.CreateSent)
	if err != nil {
		return LeaseCreateResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return LeaseCreateResult{}, err
	}
	return LeaseCreateResult{Outcome: LeaseInserted, Lease: row}, nil
}

// UpdateLease reads the lease, lets update change it, and writes it back in
// one transaction. update may return ErrLeaseUnchanged to skip the write; the
// stored row is returned either way. A final lease cannot change state.
func (s *Store) UpdateLease(ctx context.Context, id string, update func(*LeaseRow) error) (LeaseRow, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LeaseRow{}, err
	}
	defer tx.Rollback()
	stored, err := scanLease(tx.QueryRowContext(ctx, leaseSelect+" WHERE lease_id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return LeaseRow{}, ErrLeaseNotFound
	}
	if err != nil {
		return LeaseRow{}, err
	}
	row := stored
	row.GPUs = slices.Clone(stored.GPUs)
	row.Workloads = slices.Clone(stored.Workloads)
	if err := update(&row); err != nil {
		if errors.Is(err, ErrLeaseUnchanged) {
			return stored, nil
		}
		return stored, err
	}
	if _, ok := ParseLeaseState(string(row.State)); !ok || (stored.State.Final() && row.State != stored.State) {
		return stored, fmt.Errorf("%w: %s to %s", ErrLeaseTransition, stored.State, row.State)
	}
	gpus, workloads, err := encodeLeaseJSON(row)
	if err != nil {
		return stored, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE leases SET state=?,gpus=?,workloads=?,expires_at_ms=?,next_reservation_at_ms=?,ended_at_ms=?,end_reason=?,create_sent=? WHERE lease_id=?`,
		string(row.State), gpus, workloads, nullableMillis(row.ExpiresAt), nullableMillis(row.NextReservationAt),
		nullableMillis(row.EndedAt), row.EndReason, row.CreateSent, id); err != nil {
		return stored, err
	}
	if err := tx.Commit(); err != nil {
		return stored, err
	}
	return row, nil
}

// DeletePendingLease drops a lease the node refused, so its idempotency key
// can be used again. It reports whether a pending row was removed.
func (s *Store) DeletePendingLease(ctx context.Context, id string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	result, err := s.db.ExecContext(ctx, "DELETE FROM leases WHERE lease_id=? AND state='pending'", id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// Lease returns one lease. An empty account matches any account.
func (s *Store) Lease(ctx context.Context, account, id string) (LeaseRow, bool, error) {
	query := leaseSelect + " WHERE lease_id=?"
	args := []any{id}
	if account != "" {
		query += " AND account=?"
		args = append(args, account)
	}
	row, err := scanLease(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return LeaseRow{}, false, nil
	}
	return row, err == nil, err
}

type LeaseCursor struct {
	CreatedAt time.Time
	ID        string
}

type LeaseFilter struct {
	Account        string
	States         []LeaseState
	Node           string
	IdempotencyKey string
	Limit          int
	After          *LeaseCursor
}

// ListLeases returns an account's leases newest first, with up to Limit+1
// rows so the caller can tell whether another page follows.
func (s *Store) ListLeases(ctx context.Context, filter LeaseFilter) ([]LeaseRow, error) {
	query := leaseSelect + " WHERE account=?"
	args := []any{filter.Account}
	if len(filter.States) > 0 {
		query += " AND state IN (" + placeholders(len(filter.States)) + ")"
		for _, state := range filter.States {
			args = append(args, string(state))
		}
	}
	if filter.Node != "" {
		query += " AND node=?"
		args = append(args, filter.Node)
	}
	if filter.IdempotencyKey != "" {
		query += " AND idempotency_key=?"
		args = append(args, filter.IdempotencyKey)
	}
	if filter.After != nil {
		query += " AND (created_at_ms, lease_id) < (?, ?)"
		args = append(args, millis(filter.After.CreatedAt), filter.After.ID)
	}
	query += " ORDER BY created_at_ms DESC, lease_id DESC LIMIT ?"
	args = append(args, filter.Limit+1)
	return s.queryLeases(ctx, query, args...)
}

// OpenLeases returns every pending and active lease, for reconciliation.
func (s *Store) OpenLeases(ctx context.Context) ([]LeaseRow, error) {
	return s.queryLeases(ctx, leaseSelect+" WHERE state IN ('pending','active') ORDER BY created_at_ms, lease_id")
}

// LeasesEndedSince returns leases that ended at or after since.
func (s *Store) LeasesEndedSince(ctx context.Context, since time.Time) ([]LeaseRow, error) {
	return s.queryLeases(ctx, leaseSelect+" WHERE ended_at_ms>=? ORDER BY ended_at_ms, lease_id", millis(since))
}

// LeaseRefURLs maps the given lease IDs to their ref_url, leaving out leases
// that have none or are unknown.
func (s *Store) LeaseRefURLs(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string)
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), 200)]
		ids = ids[len(chunk):]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, "SELECT lease_id,ref_url FROM leases WHERE ref_url<>'' AND lease_id IN ("+placeholders(len(chunk))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, ref string
			if err := rows.Scan(&id, &ref); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = ref
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

const leaseSelect = `SELECT lease_id,account,node,idempotency_key,request_hash,state,gpu_count,gpu_model,gpus,workloads,purpose,ref_url,
	created_at_ms,expires_at_ms,next_reservation_at_ms,ended_at_ms,end_reason,create_sent FROM leases`

func (s *Store) queryLeases(ctx context.Context, query string, args ...any) ([]LeaseRow, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeaseRow
	for rows.Next() {
		row, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanLease(scanner rowScanner) (LeaseRow, error) {
	var row LeaseRow
	var state, gpus, workloads string
	var created int64
	var expires, next, ended sql.NullInt64
	if err := scanner.Scan(&row.ID, &row.Account, &row.Node, &row.IdempotencyKey, &row.RequestHash, &state, &row.GPUCount, &row.GPUModel,
		&gpus, &workloads, &row.Purpose, &row.RefURL, &created, &expires, &next, &ended, &row.EndReason, &row.CreateSent); err != nil {
		return LeaseRow{}, err
	}
	row.State = LeaseState(state)
	row.CreatedAt = timeFromMillis(created)
	row.ExpiresAt = timePtrFromNull(expires)
	row.NextReservationAt = timePtrFromNull(next)
	row.EndedAt = timePtrFromNull(ended)
	if err := json.Unmarshal([]byte(gpus), &row.GPUs); err != nil {
		return LeaseRow{}, fmt.Errorf("lease %s gpus: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(workloads), &row.Workloads); err != nil {
		return LeaseRow{}, fmt.Errorf("lease %s workloads: %w", row.ID, err)
	}
	return row, nil
}

func encodeLeaseJSON(row LeaseRow) (gpus, workloads string, err error) {
	gpuBytes, err := json.Marshal(append([]model.LeaseGPU{}, row.GPUs...))
	if err != nil {
		return "", "", err
	}
	workloadBytes, err := json.Marshal(append([]model.LeaseWorkload{}, row.Workloads...))
	if err != nil {
		return "", "", err
	}
	return string(gpuBytes), string(workloadBytes), nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
