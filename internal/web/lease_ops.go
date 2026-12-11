package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"gpuardian/internal/history"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	"gpuardian/internal/telemetry"
)

const (
	leaseInfoTimeout = 3 * time.Second
	leaseDBTimeout   = 5 * time.Second
)

// leaseNodeRecord finds the node a lease lives on. An unknown or archived node
// is unavailable, never a client error.
func (s *Server) leaseNodeRecord(id string) (ServerRecord, *leaseAPIError) {
	record, found, err := s.Registry.Get(id)
	if err != nil {
		return ServerRecord{}, errInternal(err)
	}
	if !found {
		return ServerRecord{}, errNodeUnavailable("node " + id + " is not registered")
	}
	if record.Archived {
		return ServerRecord{}, errNodeUnavailable("node " + record.Name + " is archived")
	}
	return record, nil
}

// requireLeaseSupport refuses a node whose daemon does not advertise lease_v1.
func (s *Server) requireLeaseSupport(ctx context.Context, record ServerRecord) *leaseAPIError {
	supported, err := s.nodeSupportsLeases(ctx, record)
	if err != nil {
		return errNodeUnavailable("cannot reach node " + record.Name + ": " + boundedFleetError(err))
	}
	if !supported {
		return errNodeUnsupported(record.Name)
	}
	return nil
}

func (s *Server) nodeSupportsLeases(ctx context.Context, record ServerRecord) (bool, error) {
	client, ok := s.Client.(TelemetryNodeAPI)
	if !ok {
		return false, nil
	}
	infoCtx, cancel := context.WithTimeout(ctx, leaseInfoTimeout)
	defer cancel()
	info, _, err := s.cachedNodeInfo(infoCtx, client, record)
	if err != nil {
		return false, err
	}
	return telemetryCapability(info, telemetry.CapabilityLease), nil
}

// operationContext outlives the caller's connection, so an operation the node
// has begun is also recorded when the caller hangs up.
func operationContext(r *http.Request) context.Context { return context.WithoutCancel(r.Context()) }

func (s *Server) createLease(w http.ResponseWriter, r *http.Request, account leaseAccount) {
	var req createLeaseRequest
	if apiErr := decodeLeaseBody(r, &req); apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := validateCreateLease(req); apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx := operationContext(r)
	hash := leaseRequestHash(req)
	existing, err := s.History.ListLeases(ctx, history.LeaseFilter{Account: account.Name, IdempotencyKey: req.IdempotencyKey, Limit: 1})
	if err != nil {
		errInternal(err).write(w)
		return
	}
	if len(existing) > 0 {
		s.replayLease(ctx, w, existing[0], hash, req)
		return
	}
	if !slices.Contains(account.AllowedNodes, req.Node) {
		errNodeNotAllowed(req.Node).write(w)
		return
	}
	record, apiErr := s.leaseNodeRecord(req.Node)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := s.requireLeaseSupport(ctx, record); apiErr != nil {
		apiErr.write(w)
		return
	}
	if last, ok := s.recentNodeSnapshot(record.ID); ok && len(last.snapshot.GPUs) > 0 && req.GPUCount > len(last.snapshot.GPUs) {
		errInvalidRequest("gpu_count", "gpu_count is %d but %s has %d GPUs", req.GPUCount, record.Name, len(last.snapshot.GPUs)).write(w)
		return
	}
	row := history.LeaseRow{
		ID: "lse_" + randomHex(12), Account: account.Name, Node: record.ID, IdempotencyKey: req.IdempotencyKey,
		RequestHash: hash, State: history.LeasePending, GPUCount: req.GPUCount, GPUModel: req.GPUModel,
		Purpose: req.Purpose, RefURL: req.RefURL, CreatedAt: s.nowTime().UTC().Truncate(time.Millisecond),
	}
	result, err := s.History.CreateLease(ctx, row, account.Quota)
	if err != nil {
		errInternal(err).write(w)
		return
	}
	switch result.Outcome {
	case history.LeaseOverQuota:
		errQuotaExceeded(account.Quota, result.InUse, req.GPUCount).write(w)
	case history.LeaseInserted:
		s.writeLeaseConfirmation(w, s.confirmLease(ctx, record, row.ID, req), record.Name, http.StatusCreated)
	default:
		// A request with the same key was stored after the lookup above.
		s.replayLease(ctx, w, result.Lease, hash, req)
	}
}

// replayLease answers a request whose idempotency key already has a row. A row
// past pending answers from the table alone, whatever the node or the
// account's settings are now. A pending row asks its node again.
func (s *Server) replayLease(ctx context.Context, w http.ResponseWriter, row history.LeaseRow, hash string, req createLeaseRequest) {
	switch {
	case row.RequestHash != hash:
		errKeyReused(row.ID).write(w)
	case row.State != history.LeasePending:
		writeJSON(w, http.StatusOK, s.leaseView(row, s.nodeNameFor(row.Node)))
	default:
		record, apiErr := s.leaseNodeRecord(row.Node)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		s.writeLeaseConfirmation(w, s.confirmLease(ctx, record, row.ID, req), record.Name, http.StatusOK)
	}
}

func (s *Server) writeLeaseConfirmation(w http.ResponseWriter, outcome leaseConfirmation, nodeName string, confirmed int) {
	switch {
	case outcome.err != nil:
		outcome.err.write(w)
	case outcome.pending:
		writeJSON(w, http.StatusAccepted, s.leaseView(outcome.row, nodeName))
	default:
		writeJSON(w, confirmed, s.leaseView(outcome.row, nodeName))
	}
}

// leaseConfirmation is what one node create made of a pending row: the row,
// still pending when the outcome is unknown, or the error to answer.
type leaseConfirmation struct {
	row     history.LeaseRow
	pending bool
	err     *leaseAPIError
}

// leaseCreateFlights runs at most one node create per lease ID. A request that
// arrives while one runs waits for it and shares its outcome, so two attempts
// for one row never reach the node at once.
type leaseCreateFlights struct {
	mu      sync.Mutex
	running map[string]*leaseCreateFlight
}

type leaseCreateFlight struct {
	done    chan struct{}
	outcome leaseConfirmation
}

func (f *leaseCreateFlights) do(id string, confirm func() leaseConfirmation) leaseConfirmation {
	f.mu.Lock()
	if flight, ok := f.running[id]; ok {
		f.mu.Unlock()
		<-flight.done
		return flight.outcome
	}
	if f.running == nil {
		f.running = make(map[string]*leaseCreateFlight)
	}
	flight := &leaseCreateFlight{done: make(chan struct{}), outcome: leaseConfirmation{err: newLeaseError(http.StatusInternalServerError, "internal_error", "internal error", nil)}}
	f.running[id] = flight
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.running, id)
		f.mu.Unlock()
		close(flight.done)
	}()
	flight.outcome = confirm()
	return flight.outcome
}

// confirmLease asks the node for a pending lease under the gateway's lease ID.
// The node deduplicates on that ID, so asking again for a pending row is safe.
// The row records that a create was sent before the first one goes out, and
// only a row no create ever reached may be dropped for want of an answer.
//
//	node answered                            the row follows the node's lease
//	node refused, a 4xx with a lease code    the row is deleted so the key can be tried again
//	never sent before, and never arrived     the row is deleted, nothing could have happened
//	never sent before, and a 4xx without     the row is deleted: the node refused the request
//	a lease code (a bad root key, say)       before any lease logic ran
//	anything else                            the row stays pending; the caller repeats the call
func (s *Server) confirmLease(ctx context.Context, record ServerRecord, id string, req createLeaseRequest) leaseConfirmation {
	return s.leaseCreates.do(id, func() leaseConfirmation {
		row, sentBefore, err := s.markLeaseCreateSent(ctx, id)
		if err != nil {
			return leaseConfirmation{err: errInternal(err)}
		}
		if row.State != history.LeasePending {
			return leaseConfirmation{row: row}
		}
		args := protocol.LeaseCreateArgs{
			LeaseID: row.ID, Holder: row.Account, GPUCount: row.GPUCount, GPUModel: row.GPUModel, TTLSeconds: req.TTLSeconds, Purpose: row.Purpose,
		}
		for _, workload := range req.Workloads {
			args.Workloads = append(args.Workloads, protocol.LeaseWorkloadSpec{Runtime: workload.Runtime, Container: workload.Container})
		}
		nodeLease, err := s.Client.CreateLease(ctx, record, args)
		if err == nil {
			updated, updateErr := s.applyNodeLeaseToRow(ctx, id, nodeLease)
			switch {
			case errors.Is(updateErr, history.ErrLeaseNotFound):
				// Nothing tracks the node's lease any more, so it must not hold GPUs.
				_, _ = s.Client.EndLease(ctx, record, protocol.LeaseEndArgs{LeaseID: id, Reason: model.LeaseEndReleased})
				return leaseConfirmation{err: errInternal(errors.New("lease " + id + " vanished while its node created it"))}
			case updateErr != nil:
				return leaseConfirmation{row: row, pending: true}
			}
			return leaseConfirmation{row: updated, pending: updated.State == history.LeasePending}
		}
		var statusErr *NodeStatusError
		switch {
		case errors.As(err, &statusErr) && statusErr.Lease != nil && statusErr.Status >= 400 && statusErr.Status < 500:
			s.forgetPendingLease(ctx, id)
			return leaseConfirmation{err: createRejection(statusErr, row.GPUCount, record.Name)}
		case !sentBefore && NodeNotReached(err):
			s.forgetPendingLease(ctx, id)
			return leaseConfirmation{err: errNodeUnavailable("cannot reach node " + record.Name + ": " + boundedFleetError(err))}
		case !sentBefore && errors.As(err, &statusErr) && statusErr.Status >= 400 && statusErr.Status < 500:
			s.forgetPendingLease(ctx, id)
			return leaseConfirmation{err: errNodeUnavailable("node " + record.Name + " refused the request: " + boundedFleetError(err))}
		default:
			return leaseConfirmation{row: row, pending: true}
		}
	})
}

// markLeaseCreateSent records, before a create goes to the node, that one
// went, and reports whether one went before.
func (s *Server) markLeaseCreateSent(ctx context.Context, id string) (row history.LeaseRow, sentBefore bool, err error) {
	dbCtx, cancel := context.WithTimeout(ctx, leaseDBTimeout)
	defer cancel()
	row, err = s.History.UpdateLease(dbCtx, id, func(stored *history.LeaseRow) error {
		sentBefore = stored.CreateSent
		if stored.State != history.LeasePending || stored.CreateSent {
			return history.ErrLeaseUnchanged
		}
		stored.CreateSent = true
		return nil
	})
	return row, sentBefore, err
}

func createRejection(statusErr *NodeStatusError, requested int, nodeName string) *leaseAPIError {
	rejection := statusErr.Lease
	switch rejection.Code {
	case protocol.LeaseCodeInsufficientGPUs:
		return errInsufficientGPUs(rejection.Error, requested, rejection.Free, rejection.NextFreeAt)
	case protocol.LeaseCodeInvalidRequest:
		return errInvalidRequest("", "%s", rejection.Error)
	default:
		return errNodeUnavailable("node " + nodeName + " refused the lease: " + rejection.Error)
	}
}

func (s *Server) forgetPendingLease(ctx context.Context, id string) {
	dbCtx, cancel := context.WithTimeout(ctx, leaseDBTimeout)
	defer cancel()
	_, _ = s.History.DeletePendingLease(dbCtx, id)
}

func (s *Server) applyNodeLeaseToRow(ctx context.Context, id string, nodeLease model.NodeLease) (history.LeaseRow, error) {
	dbCtx, cancel := context.WithTimeout(ctx, leaseDBTimeout)
	defer cancel()
	now := s.nowTime()
	return s.History.UpdateLease(dbCtx, id, func(row *history.LeaseRow) error { return applyNodeLease(row, nodeLease, now) })
}

// applyNodeLease makes the row follow the node's view of the lease. A lease
// that ended on the node moves the row to the matching final state. Final
// rows are left alone.
func applyNodeLease(row *history.LeaseRow, nodeLease model.NodeLease, now time.Time) error {
	if row.State.Final() {
		return history.ErrLeaseUnchanged
	}
	gpus := append([]model.LeaseGPU(nil), nodeLease.GPUs...)
	sort.Slice(gpus, func(i, j int) bool { return gpus[i].Index < gpus[j].Index })
	switch nodeLease.State {
	case model.NodeLeaseActive:
		if row.State == history.LeasePending {
			if err := row.MoveTo(history.LeaseActive, now); err != nil {
				return err
			}
		}
	case model.NodeLeaseEnded:
		target := endedState(nodeLease.EndReason)
		endedAt := now
		if nodeLease.EndedAt != nil {
			endedAt = *nodeLease.EndedAt
		}
		if err := row.MoveTo(target, endedAt); err != nil {
			return err
		}
	default:
		return errors.New("node returned a lease in an unknown state: " + nodeLease.State)
	}
	row.GPUs = gpus
	row.Workloads = append([]model.LeaseWorkload(nil), nodeLease.Workloads...)
	// A renewal never shortens a lease, so an earlier expires_at is a node
	// answer older than one the row already has.
	if expires := nodeLease.ExpiresAt.UTC(); !expires.IsZero() && (row.ExpiresAt == nil || expires.After(*row.ExpiresAt)) {
		row.ExpiresAt = &expires
	}
	row.NextReservationAt = nodeLease.NextReservationAt
	return nil
}

// endedState maps the node's end reason to a final state. A reason the gateway
// does not know counts as expiry.
func endedState(reason string) history.LeaseState {
	switch reason {
	case model.LeaseEndReleased:
		return history.LeaseReleased
	case model.LeaseEndRevoked:
		return history.LeaseRevoked
	default:
		return history.LeaseExpired
	}
}

// endRowFromNodeError records that the node says the lease is over, using the
// reason it reported, and returns the row. The node's own state for an ended
// lease is always "ended", so only end_reason says which final state it is.
func (s *Server) endRowFromNodeError(ctx context.Context, id string, rejection *protocol.LeaseError) (history.LeaseRow, error) {
	dbCtx, cancel := context.WithTimeout(ctx, leaseDBTimeout)
	defer cancel()
	now := s.nowTime()
	return s.History.UpdateLease(dbCtx, id, func(row *history.LeaseRow) error {
		if row.State.Final() {
			return history.ErrLeaseUnchanged
		}
		target := history.LeaseExpired
		if rejection != nil && rejection.Code == protocol.LeaseCodeLeaseEnded {
			target = endedState(rejection.EndReason)
		}
		return row.MoveTo(target, now)
	})
}

func (s *Server) renewLease(w http.ResponseWriter, r *http.Request, account leaseAccount, id string) {
	var req renewLeaseRequest
	if apiErr := decodeLeaseBody(r, &req); apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := validateTTL(req.TTLSeconds); apiErr != nil {
		apiErr.write(w)
		return
	}
	row, apiErr := s.accountLease(r.Context(), account, id)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := openLeaseOnly(account, row); apiErr != nil {
		apiErr.write(w)
		return
	}
	record, apiErr := s.leaseNodeRecord(row.Node)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx := operationContext(r)
	nodeLease, err := s.Client.RenewLease(ctx, record, protocol.LeaseRenewArgs{LeaseID: row.ID, TTLSeconds: req.TTLSeconds})
	if err != nil {
		s.writeLeaseOpError(ctx, w, row, record, err)
		return
	}
	updated, err := s.applyNodeLeaseToRow(ctx, row.ID, nodeLease)
	if err != nil {
		errInternal(err).write(w)
		return
	}
	if updated.State.Final() {
		errLeaseEnded(string(updated.State), updated.EndReason).write(w)
		return
	}
	writeJSON(w, http.StatusOK, s.leaseView(updated, record.Name))
}

// openLeaseOnly answers for a lease that cannot take a renewal or workload:
// 409 while pending, 410 once ended, and 403 on a node the account may no
// longer use. Reading and ending such a lease still work.
func openLeaseOnly(account leaseAccount, row history.LeaseRow) *leaseAPIError {
	switch {
	case row.State == history.LeasePending:
		return errLeasePending()
	case row.State.Final():
		return errLeaseEnded(string(row.State), row.EndReason)
	case !slices.Contains(account.AllowedNodes, row.Node):
		return errNodeNotAllowed(row.Node)
	}
	return nil
}

// writeLeaseOpError turns a failed renew or add-workload call into the
// contract's error. A node that says the lease is over, or has never heard of
// it, ends the row first so the next call answers from the table.
func (s *Server) writeLeaseOpError(ctx context.Context, w http.ResponseWriter, row history.LeaseRow, record ServerRecord, err error) {
	var statusErr *NodeStatusError
	if !errors.As(err, &statusErr) || statusErr.Lease == nil {
		errNodeUnavailable("cannot get an answer from node " + record.Name + ": " + boundedFleetError(err)).write(w)
		return
	}
	rejection := statusErr.Lease
	switch rejection.Code {
	case protocol.LeaseCodeLeaseEnded, protocol.LeaseCodeLeaseNotFound:
		ended, updateErr := s.endRowFromNodeError(ctx, row.ID, rejection)
		if updateErr != nil {
			errInternal(updateErr).write(w)
			return
		}
		errLeaseEnded(string(ended.State), ended.EndReason).write(w)
	case protocol.LeaseCodeWorkloadLimit:
		errWorkloadLimit(rejection.Error).write(w)
	case protocol.LeaseCodeContainerNotFound:
		errContainerNotFound(rejection.Error).write(w)
	case protocol.LeaseCodeLookupBusy:
		errLookupBusy(rejection.Error, statusErr.RetryAfter).write(w)
	case protocol.LeaseCodeInvalidRequest:
		errInvalidRequest("", "%s", rejection.Error).write(w)
	default:
		errNodeUnavailable("node " + record.Name + " refused the request: " + rejection.Error).write(w)
	}
}

func (s *Server) endLease(w http.ResponseWriter, r *http.Request, account leaseAccount, id string) {
	row, apiErr := s.accountLease(r.Context(), account, id)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if row.State.Final() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	record, apiErr := s.leaseNodeRecord(row.Node)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx := operationContext(r)
	if apiErr := s.releaseOnNode(ctx, record, row, model.LeaseEndReleased); apiErr != nil {
		apiErr.write(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// releaseOnNode ends the lease on its node with the reason and records the
// outcome. A node that no longer knows the lease counts as having released it.
func (s *Server) releaseOnNode(ctx context.Context, record ServerRecord, row history.LeaseRow, reason string) *leaseAPIError {
	nodeLease, err := s.Client.EndLease(ctx, record, protocol.LeaseEndArgs{LeaseID: row.ID, Reason: reason})
	if err != nil {
		var statusErr *NodeStatusError
		if errors.As(err, &statusErr) && statusErr.Lease != nil && statusErr.Lease.Code == protocol.LeaseCodeLeaseNotFound {
			nodeLease = model.NodeLease{LeaseID: row.ID, State: model.NodeLeaseEnded, EndReason: reason}
		} else {
			return errNodeUnavailable("cannot end the lease on node " + record.Name + ": " + boundedFleetError(err))
		}
	}
	if nodeLease.State != model.NodeLeaseEnded {
		return errNodeUnavailable("node " + record.Name + " did not end the lease")
	}
	if _, err := s.applyNodeLeaseToRow(ctx, row.ID, nodeLease); err != nil {
		return errInternal(err)
	}
	return nil
}

func (s *Server) addLeaseWorkload(w http.ResponseWriter, r *http.Request, account leaseAccount, id string) {
	var req addWorkloadRequest
	if apiErr := decodeLeaseBody(r, &req); apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := validateAddWorkload(req); apiErr != nil {
		apiErr.write(w)
		return
	}
	row, apiErr := s.accountLease(r.Context(), account, id)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if apiErr := openLeaseOnly(account, row); apiErr != nil {
		apiErr.write(w)
		return
	}
	record, apiErr := s.leaseNodeRecord(row.Node)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx := operationContext(r)
	workload, err := s.Client.AddLeaseWorkload(ctx, record, protocol.LeaseAddWorkloadArgs{
		LeaseID: row.ID, LeaseWorkloadSpec: protocol.LeaseWorkloadSpec{Runtime: req.Runtime, Container: req.Container, Owner: req.Owner},
	})
	if err != nil {
		s.writeLeaseOpError(ctx, w, row, record, err)
		return
	}
	added := false
	dbCtx, cancel := context.WithTimeout(ctx, leaseDBTimeout)
	defer cancel()
	_, err = s.History.UpdateLease(dbCtx, row.ID, func(stored *history.LeaseRow) error {
		if stored.State.Final() || slices.ContainsFunc(stored.Workloads, func(w model.LeaseWorkload) bool { return w.WorkloadID == workload.WorkloadID }) {
			return history.ErrLeaseUnchanged
		}
		stored.Workloads = append(stored.Workloads, workload)
		added = true
		return nil
	})
	if err != nil {
		errInternal(err).write(w)
		return
	}
	status := http.StatusOK
	if added {
		status = http.StatusCreated
	}
	writeJSON(w, status, workloadView(workload.WorkloadID, workload.Runtime, workload.Container, workload.ContainerID, workload.Owner, workload.CreatedAt))
}
