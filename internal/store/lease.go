package store

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"gpuardian/internal/model"
)

const (
	// LeaseRetention is how long the daemon remembers a lease after it ended,
	// both to list it and to answer a repeated create with the same lease ID.
	LeaseRetention = 24 * time.Hour

	maxTotalLeaseRecords = 4096
)

var (
	ErrLeaseExists   = errors.New("lease already exists")
	ErrLeaseNotFound = errors.New("lease not found")
	ErrLeaseEnded    = errors.New("lease has ended")
)

// LeaseRecord is a GPU lease as the daemon persists it. A lease is active
// until End is set, and never becomes active again.
//
// While the lease is active, its GPUs are the reservations tagged with its ID
// and its workloads are the active authorizations tagged with its ID. Ending
// the lease deletes those reservations and deactivates those authorizations,
// and End keeps what they said.
type LeaseRecord struct {
	ID        string    `json:"id"`
	GroupID   string    `json:"group_id"`
	Holder    string    `json:"holder"`
	CreatedAt time.Time `json:"created_at"`
	End       *LeaseEnd `json:"end,omitempty"`
}

// LeaseEnd is the final state of an ended lease. Reason is one of the
// model.LeaseEnd values.
type LeaseEnd struct {
	At        time.Time             `json:"at"`
	Reason    string                `json:"reason"`
	GPUs      []int                 `json:"gpus"`
	ExpiresAt time.Time             `json:"expires_at"`
	Workloads []model.LeaseWorkload `json:"workloads,omitempty"`
}

// LeaseState is a lease record together with the rows that carry it.
// Reservations, Workloads, and NextReservationAt are set only for an active
// lease.
type LeaseState struct {
	Record       LeaseRecord
	Reservations []model.Reservation
	Workloads    []model.Authorization
	// NextReservationAt is the start of the earliest later reservation on any
	// of the lease's GPUs.
	NextReservationAt *time.Time
}

func (l LeaseState) Active() bool {
	return l.Record.End == nil
}

func (l LeaseState) GPUs() []int {
	if l.Record.End != nil {
		return append([]int(nil), l.Record.End.GPUs...)
	}
	gpus := make([]int, 0, len(l.Reservations))
	for _, reservation := range l.Reservations {
		gpus = append(gpus, reservation.GPU)
	}
	return gpus
}

func (l LeaseState) ExpiresAt() time.Time {
	if l.Record.End != nil {
		return l.Record.End.ExpiresAt
	}
	var expiresAt time.Time
	for _, reservation := range l.Reservations {
		if expiresAt.IsZero() || reservation.ExpiresAt.Before(expiresAt) {
			expiresAt = reservation.ExpiresAt
		}
	}
	return expiresAt
}

// LeaseTokenHash is the token identity of a lease's reservations and
// authorizations. No key hashes to it, because HashToken returns bare hex, so
// no key can ever authorize a process on a lease GPU.
func LeaseTokenHash(leaseID string) string {
	return "lease:" + leaseID
}

// LeaseWorkloadEnded reports whether a lease-scoped authorization no longer
// authorizes anything. The daemon keeps such a row for as long as it remembers
// the lease, so it can stop the workload's GPU processes.
func LeaseWorkloadEnded(authorization model.Authorization) bool {
	return authorization.LeaseID != "" && (!authorization.Active || authorization.Revoked)
}

// LeaseWorkloadView describes a lease-scoped authorization as a workload.
func LeaseWorkloadView(authorization model.Authorization) model.LeaseWorkload {
	workload := model.LeaseWorkload{
		WorkloadID: authorization.ID,
		Runtime:    authorization.Mode,
		Container:  authorization.RunName,
		CreatedAt:  authorization.CreatedAt,
	}
	if authorization.Mode == model.ModePodman && authorization.UID != 0 {
		containerID, owner := authorization.ContainerID, authorization.Username
		workload.ContainerID = &containerID
		workload.Owner = &owner
	}
	return workload
}

func (s *Store) LeaseStates() ([]LeaseState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]LeaseState, 0, len(s.leases))
	for _, record := range s.leases {
		out = append(out, s.leaseStateLocked(record))
	}
	return out, nil
}

func (s *Store) LeaseState(id string) (LeaseState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return LeaseState{}, false, err
	}
	for _, record := range s.leases {
		if record.ID == id {
			return s.leaseStateLocked(record), true, nil
		}
	}
	return LeaseState{}, false, nil
}

func (s *Store) leaseStateLocked(record LeaseRecord) LeaseState {
	state := LeaseState{Record: cloneLeaseRecord(record)}
	if record.End != nil {
		return state
	}
	gpus := make(map[int]bool)
	for _, reservation := range s.state.Reservations {
		if reservation.LeaseID == record.ID {
			state.Reservations = append(state.Reservations, reservation)
			gpus[reservation.GPU] = true
		}
	}
	sort.Slice(state.Reservations, func(i, j int) bool { return state.Reservations[i].GPU < state.Reservations[j].GPU })
	for _, authorization := range s.state.Authorizations {
		if authorization.LeaseID == record.ID && !LeaseWorkloadEnded(authorization) {
			authorization.Command = nil
			state.Workloads = append(state.Workloads, authorization)
		}
	}
	sort.SliceStable(state.Workloads, func(i, j int) bool { return state.Workloads[i].CreatedAt.Before(state.Workloads[j].CreatedAt) })
	expiresAt := state.ExpiresAt()
	for _, reservation := range s.state.Reservations {
		if reservation.LeaseID == record.ID || !gpus[reservation.GPU] || !reservation.Active || reservation.Revoked || !reservation.ExpiresAt.After(expiresAt) {
			continue
		}
		startsAt := model.ReservationStartsAt(reservation)
		if state.NextReservationAt == nil || startsAt.Before(*state.NextReservationAt) {
			state.NextReservationAt = &startsAt
		}
	}
	return state
}

// LeaseIDFor returns the lease that id names: a lease ID, a lease's
// reservation group ID, or the ID of one of its reservations.
func (s *Store) LeaseIDFor(id string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return "", false, err
	}
	if id == "" {
		return "", false, nil
	}
	for _, record := range s.leases {
		if record.ID == id || record.GroupID == id {
			return record.ID, true, nil
		}
	}
	for _, reservation := range s.state.Reservations {
		if reservation.LeaseID != "" && reservation.ID == id {
			return reservation.LeaseID, true, nil
		}
	}
	return "", false, nil
}

// CreateLease records a new active lease with its reservations and workload
// authorizations in one state write. It returns ErrLeaseExists when the lease
// ID is already known, active or ended.
func (s *Store) CreateLease(record LeaseRecord, reservations []model.Reservation, workloads []model.Authorization) error {
	if record.ID == "" || record.GroupID == "" || record.End != nil {
		return errors.New("a new lease needs an id and a group id and cannot have ended")
	}
	if len(reservations) == 0 {
		return errors.New("a lease needs at least one gpu")
	}
	for _, reservation := range reservations {
		if reservation.LeaseID != record.ID || reservation.GroupID != record.GroupID || !reservation.Active {
			return errors.New("lease reservation does not belong to the lease")
		}
	}
	for _, workload := range workloads {
		if workload.LeaseID != record.ID || !workload.Active {
			return errors.New("lease workload does not belong to the lease")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	for _, existing := range s.leases {
		if existing.ID == record.ID {
			return ErrLeaseExists
		}
	}
	evict, err := s.leaseToEvictLocked()
	if err != nil {
		return err
	}
	if err := checkTotalCapacity("reservation", len(s.state.Reservations), len(reservations), maxTotalReservations); err != nil {
		return err
	}
	drop, freed := s.endedWorkloadsToDropLocked(len(workloads))
	if err := checkTotalCapacity("authorization", len(s.state.Authorizations)-freed, len(workloads), maxTotalAuthorizations); err != nil {
		return err
	}
	for _, requested := range reservations {
		for _, existing := range s.state.Reservations {
			if existing.GPU == requested.GPU && model.ReservationOverlaps(existing, model.ReservationStartsAt(requested), requested.ExpiresAt) {
				return fmt.Errorf("gpu %d reservation overlaps %s", requested.GPU, existing.ID)
			}
		}
	}
	if evict >= 0 {
		s.leases = append(s.leases[:evict], s.leases[evict+1:]...)
	}
	s.dropEndedWorkloadsLocked(drop)
	s.leases = append(s.leases, cloneLeaseRecord(record))
	s.state.Reservations = append(s.state.Reservations, reservations...)
	s.state.Authorizations = append(s.state.Authorizations, workloads...)
	return s.saveLocked()
}

// leaseToEvictLocked returns the index of the longest-ended lease when the
// record limit is reached, so a node under heavy lease churn keeps accepting
// leases, and -1 when there is room. The next PruneLeases removes the evicted
// lease's ended workload authorizations, so its workloads are no longer
// stopped.
func (s *Store) leaseToEvictLocked() (int, error) {
	if len(s.leases) < maxTotalLeaseRecords {
		return -1, nil
	}
	oldest := -1
	for i, record := range s.leases {
		if record.End != nil && (oldest < 0 || record.End.At.Before(s.leases[oldest].End.At)) {
			oldest = i
		}
	}
	if oldest < 0 {
		return -1, fmt.Errorf("lease limit exceeded: %d leases are active", len(s.leases))
	}
	return oldest, nil
}

// RenewLease moves an active lease's expiry forward to expiresAt. It never
// shortens the lease, and it refuses an expiry that would run into another
// reservation on one of the lease's GPUs.
func (s *Store) RenewLease(id string, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if _, err := s.activeLeaseLocked(id); err != nil {
		return err
	}
	expiresAt = expiresAt.UTC()
	for _, own := range s.state.Reservations {
		if own.LeaseID != id || !expiresAt.After(own.ExpiresAt) {
			continue
		}
		for _, other := range s.state.Reservations {
			if other.LeaseID != id && other.GPU == own.GPU && model.ReservationOverlaps(other, model.ReservationStartsAt(own), expiresAt) {
				return fmt.Errorf("gpu %d reservation overlaps %s", own.GPU, other.ID)
			}
		}
	}
	changed := false
	for i := range s.state.Reservations {
		reservation := &s.state.Reservations[i]
		if reservation.LeaseID == id && expiresAt.After(reservation.ExpiresAt) {
			reservation.ExpiresAt = expiresAt
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked()
}

// AddLeaseWorkload adds a workload authorization to the active lease that
// authorization.LeaseID names.
func (s *Store) AddLeaseWorkload(authorization model.Authorization) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if _, err := s.activeLeaseLocked(authorization.LeaseID); err != nil {
		return err
	}
	drop, freed := s.endedWorkloadsToDropLocked(1)
	if err := checkTotalCapacity("authorization", len(s.state.Authorizations)-freed, 1, maxTotalAuthorizations); err != nil {
		return err
	}
	s.dropEndedWorkloadsLocked(drop)
	s.state.Authorizations = append(s.state.Authorizations, authorization)
	return s.saveLocked()
}

// endedWorkloadsToDropLocked picks the leases whose ended workload
// authorizations must go so that adding more authorizations fits under the
// node's cap, longest-ended first, and reports how many rows that frees. An
// ended lease keeps its workloads only to stop a container that restarts, and
// that must never lock other users out of allow: under heavy lease churn the
// oldest ended leases stop being enforced early instead. Rows of a lease the
// node no longer remembers go first.
func (s *Store) endedWorkloadsToDropLocked(adding int) (map[string]bool, int) {
	excess := len(s.state.Authorizations) + adding - maxTotalAuthorizations
	if excess <= 0 {
		return nil, 0
	}
	rows := make(map[string]int)
	for _, authorization := range s.state.Authorizations {
		if authorization.LeaseID != "" {
			rows[authorization.LeaseID]++
		}
	}
	endedAt := make(map[string]time.Time, len(rows))
	for id := range rows {
		endedAt[id] = time.Time{}
	}
	for _, record := range s.leases {
		if _, ok := endedAt[record.ID]; !ok {
			continue
		}
		if record.End == nil {
			delete(endedAt, record.ID)
		} else {
			endedAt[record.ID] = record.End.At
		}
	}
	ids := make([]string, 0, len(endedAt))
	for id := range endedAt {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if !endedAt[ids[i]].Equal(endedAt[ids[j]]) {
			return endedAt[ids[i]].Before(endedAt[ids[j]])
		}
		return ids[i] < ids[j]
	})
	drop := make(map[string]bool)
	freed := 0
	for _, id := range ids {
		if freed >= excess {
			break
		}
		drop[id] = true
		freed += rows[id]
	}
	return drop, freed
}

func (s *Store) dropEndedWorkloadsLocked(drop map[string]bool) {
	if len(drop) == 0 {
		return
	}
	authorizations := s.state.Authorizations[:0]
	for _, authorization := range s.state.Authorizations {
		if !drop[authorization.LeaseID] {
			authorizations = append(authorizations, authorization)
		}
	}
	s.state.Authorizations = authorizations
}

func (s *Store) activeLeaseLocked(id string) (*LeaseRecord, error) {
	for i := range s.leases {
		if s.leases[i].ID != id {
			continue
		}
		if s.leases[i].End != nil {
			return nil, ErrLeaseEnded
		}
		return &s.leases[i], nil
	}
	return nil, ErrLeaseNotFound
}

// EndLease ends an active lease in one state write: it frees the lease's GPUs
// and deactivates its workload authorizations, which stay in the state so the
// daemon can stop their processes. It returns the lease as it was just before,
// and false when the lease had already ended, which changes nothing.
func (s *Store) EndLease(id, reason string, at time.Time) (LeaseState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return LeaseState{}, false, err
	}
	record, err := s.activeLeaseLocked(id)
	if errors.Is(err, ErrLeaseEnded) {
		for _, ended := range s.leases {
			if ended.ID == id {
				return s.leaseStateLocked(ended), false, nil
			}
		}
	}
	if err != nil {
		return LeaseState{}, false, err
	}
	before := s.leaseStateLocked(*record)
	end := &LeaseEnd{At: at.UTC(), Reason: reason, GPUs: before.GPUs(), ExpiresAt: before.ExpiresAt()}
	for _, workload := range before.Workloads {
		end.Workloads = append(end.Workloads, LeaseWorkloadView(workload))
	}
	record.End = end
	reservations := s.state.Reservations[:0]
	for _, reservation := range s.state.Reservations {
		if reservation.LeaseID != id {
			reservations = append(reservations, reservation)
		}
	}
	s.state.Reservations = reservations
	for i := range s.state.Authorizations {
		if s.state.Authorizations[i].LeaseID == id {
			s.state.Authorizations[i].Active = false
		}
	}
	if err := s.saveLocked(); err != nil {
		return LeaseState{}, false, err
	}
	return before, true, nil
}

// PruneLeases forgets leases that ended more than LeaseRetention ago, together
// with their ended workload authorizations. Until then those authorizations
// stay, whether or not a process matches them, so a container that restarts
// after its lease ended is stopped again. It also removes lease-tagged rows
// without a lease.
func (s *Store) PruneLeases(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	changed := false
	known := make(map[string]bool, len(s.leases))
	leases := s.leases[:0]
	for _, record := range s.leases {
		if record.End != nil && now.Sub(record.End.At) >= LeaseRetention {
			changed = true
			continue
		}
		known[record.ID] = true
		leases = append(leases, record)
	}
	s.leases = leases
	reservations := s.state.Reservations[:0]
	for _, reservation := range s.state.Reservations {
		if reservation.LeaseID != "" && !known[reservation.LeaseID] {
			changed = true
			continue
		}
		reservations = append(reservations, reservation)
	}
	s.state.Reservations = reservations
	authorizations := s.state.Authorizations[:0]
	for _, authorization := range s.state.Authorizations {
		if authorization.LeaseID != "" && !known[authorization.LeaseID] {
			changed = true
			continue
		}
		authorizations = append(authorizations, authorization)
	}
	s.state.Authorizations = authorizations
	if !changed {
		return nil
	}
	return s.saveLocked()
}

func validateLeaseBounds(leases []LeaseRecord) error {
	if len(leases) > maxTotalLeaseRecords {
		return fmt.Errorf("lease limit exceeded: %d is greater than maximum %d", len(leases), maxTotalLeaseRecords)
	}
	for _, record := range leases {
		if err := validatePersistedValues("lease", record.ID, record.GroupID, record.Holder); err != nil {
			return err
		}
		if record.End == nil {
			continue
		}
		if err := validatePersistedValues("lease", record.End.Reason); err != nil {
			return err
		}
		if len(record.End.GPUs) > maxGPUIndex+1 || len(record.End.Workloads) > maxTotalAuthorizations {
			return fmt.Errorf("lease %q: ended lease is too large", record.ID)
		}
		for _, gpu := range record.End.GPUs {
			if err := validateGPUIndex(gpu); err != nil {
				return fmt.Errorf("lease %q: %w", record.ID, err)
			}
		}
		for _, workload := range record.End.Workloads {
			if err := validatePersistedValues("lease workload", workload.WorkloadID, workload.Runtime, workload.Container); err != nil {
				return err
			}
		}
	}
	return nil
}

func cloneLeaseRecords(leases []LeaseRecord) []LeaseRecord {
	if leases == nil {
		return nil
	}
	out := make([]LeaseRecord, 0, len(leases))
	for _, record := range leases {
		out = append(out, cloneLeaseRecord(record))
	}
	return out
}

func cloneLeaseRecord(record LeaseRecord) LeaseRecord {
	if record.End != nil {
		end := *record.End
		end.GPUs = append([]int(nil), end.GPUs...)
		end.Workloads = append([]model.LeaseWorkload(nil), end.Workloads...)
		record.End = &end
	}
	return record
}
