package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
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
		return ServerRecord{}, errInternal(err.Error())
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
	if !slices.Contains(account.AllowedNodes, req.Node) {
		errNodeNotAllowed(req.Node).write(w)
		return
	}
	ctx := operationContext(r)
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
		RequestHash: leaseRequestHash(req), State: history.LeasePending, GPUCount: req.GPUCount, GPUModel: req.GPUModel,
		Purpose: req.Purpose, RefURL: req.RefURL, CreatedAt: s.nowTime().UTC().Truncate(time.Millisecond),
	}
	result, err := s.History.CreateLease(ctx, row, account.Quota)
	if err != nil {
		errInternal(err.Error()).write(w)
		return
	}
	switch result.Outcome {
	case history.LeaseOverQuota:
		errQuotaExceeded(account.Quota, result.InUse, req.GPUCount).write(w)
		return
	case history.LeaseKeyConflict:
		errKeyReused(result.Lease.ID).write(w)
		return
	case history.LeaseReplayed:
		if result.Lease.State != history.LeasePending {
			writeJSON(w, http.StatusOK, s.leaseView(result.Lease, record.Name))
			return
		}
	}
	created := result.Outcome == history.LeaseInserted
	stored, pending, apiErr := s.confirmLease(ctx, record, result.Lease, req)
	switch {
	case apiErr != nil:
		apiErr.write(w)
	case pending:
		writeJSON(w, http.StatusAccepted, s.leaseView(stored, record.Name))
	case created:
		writeJSON(w, http.StatusCreated, s.leaseView(stored, record.Name))
	default:
		writeJSON(w, http.StatusOK, s.leaseView(stored, record.Name))
	}
}

// confirmLease asks the node for the lease under the gateway's lease ID. The
// node deduplicates on that ID, so calling again for a pending row is safe.
//
//	node answered           the row follows the node's lease
//	node refused            the row is deleted so the key can be tried again
//	request never arrived   the row is deleted, nothing could have happened
//	no answer in time       the row stays pending; the caller repeats the call
//
// pending is true when the outcome is unknown.
func (s *Server) confirmLease(ctx context.Context, record ServerRecord, row history.LeaseRow, req createLeaseRequest) (stored history.LeaseRow, pending bool, apiErr *leaseAPIError) {
	args := protocol.LeaseCreateArgs{
		LeaseID: row.ID, Holder: row.Account, GPUCount: row.GPUCount, GPUModel: row.GPUModel, TTLSeconds: req.TTLSeconds, Purpose: row.Purpose,
	}
	for _, workload := range req.Workloads {
		args.Workloads = append(args.Workloads, protocol.LeaseWorkloadSpec{Runtime: workload.Runtime, Container: workload.Container})
	}
	nodeLease, err := s.Client.CreateLease(ctx, record, args)
	if err == nil {
		updated, updateErr := s.applyNodeLeaseToRow(ctx, row.ID, nodeLease)
		if updateErr != nil {
			return row, true, nil
		}
		return updated, updated.State == history.LeasePending, nil
	}
	var statusErr *NodeStatusError
	switch {
	case NodeNotReached(err):
		s.forgetPendingLease(ctx, row.ID)
		return row, false, errNodeUnavailable("cannot reach node " + record.Name + ": " + boundedFleetError(err))
	case errors.As(err, &statusErr) && statusErr.Lease != nil:
		s.forgetPendingLease(ctx, row.ID)
		return row, false, createRejection(statusErr, req.GPUCount, record.Name)
	case errors.As(err, &statusErr) && statusErr.Status >= 400 && statusErr.Status < 500:
		s.forgetPendingLease(ctx, row.ID)
		return row, false, errNodeUnavailable("node " + record.Name + " refused the lease: " + statusErr.Message)
	default:
		return row, true, nil
	}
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
// that ended on the node moves the row to the matching final state, passing
// through active when the row never saw the lease start. Final rows are left
// alone.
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
		if row.State == history.LeasePending && target == history.LeaseRevoked {
			if err := row.MoveTo(history.LeaseActive, now); err != nil {
				return err
			}
		}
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
		if row.State == history.LeasePending && target == history.LeaseRevoked {
			if err := row.MoveTo(history.LeaseActive, now); err != nil {
				return err
			}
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
	if apiErr := openLeaseOnly(row); apiErr != nil {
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
		errInternal(err.Error()).write(w)
		return
	}
	if updated.State.Final() {
		errLeaseEnded(string(updated.State), updated.EndReason).write(w)
		return
	}
	writeJSON(w, http.StatusOK, s.leaseView(updated, record.Name))
}

// openLeaseOnly answers for a lease that cannot take a renewal or workload:
// 409 while pending, 410 once ended.
func openLeaseOnly(row history.LeaseRow) *leaseAPIError {
	switch {
	case row.State == history.LeasePending:
		return errLeasePending()
	case row.State.Final():
		return errLeaseEnded(string(row.State), row.EndReason)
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
			errInternal(updateErr.Error()).write(w)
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
		return errInternal(err.Error())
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
	if apiErr := openLeaseOnly(row); apiErr != nil {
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
		errInternal(err.Error()).write(w)
		return
	}
	status := http.StatusOK
	if added {
		status = http.StatusCreated
	}
	writeJSON(w, status, workloadView(workload.WorkloadID, workload.Runtime, workload.Container, workload.ContainerID, workload.Owner, workload.CreatedAt))
}
