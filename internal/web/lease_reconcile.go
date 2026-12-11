package web

import (
	"context"
	"errors"
	"sync"
	"time"

	"gpuardian/internal/history"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

const (
	leaseReconcileInterval = 30 * time.Second
	leaseReconcileTimeout  = 20 * time.Second
	// leasePendingGrace is how long a pending lease may stay unknown to its
	// node before the gateway gives up on the create.
	leasePendingGrace = 2 * time.Minute
	// leaseOrphanWindow is how long after a lease ended the gateway keeps
	// checking that its node let go of the GPUs.
	leaseOrphanWindow = 10 * time.Minute
)

func (s *Server) runLeaseReconciler(ctx context.Context) {
	ticker := time.NewTicker(leaseReconcileInterval)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, leaseReconcileTimeout)
		s.reconcileLeases(passCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.leaseNudge:
		}
	}
}

// nudgeLeaseReconciler asks for a pass soon, for example after an admin
// revoked a reservation group that may belong to a lease.
func (s *Server) nudgeLeaseReconciler() {
	select {
	case s.leaseNudge <- struct{}{}:
	default:
	}
}

// reconcileLeases compares every node's open leases with the lease table.
//
//	pending, node lists it        follow the node
//	pending, node never heard     expired (create_failed) after leasePendingGrace
//	active, node lists it         follow the node, which also refreshes the times
//	active, node does not list    expired
//	active, node unreachable      expired once its expires_at passed; the node
//	                              expires it on its own clock
//	ended, node still holds it    end it on the node
func (s *Server) reconcileLeases(ctx context.Context) {
	if s.History == nil {
		return
	}
	open, err := s.History.OpenLeases(ctx)
	if err != nil {
		return
	}
	recent, err := s.History.LeasesEndedSince(ctx, s.nowTime().Add(-leaseOrphanWindow))
	if err != nil {
		return
	}
	type nodeLeases struct{ open, ended []history.LeaseRow }
	byNode := make(map[string]*nodeLeases)
	group := func(node string) *nodeLeases {
		if byNode[node] == nil {
			byNode[node] = &nodeLeases{}
		}
		return byNode[node]
	}
	for _, row := range open {
		group(row.Node).open = append(group(row.Node).open, row)
	}
	for _, row := range recent {
		group(row.Node).ended = append(group(row.Node).ended, row)
	}
	var wg sync.WaitGroup
	for nodeID, leases := range byNode {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.reconcileNodeLeases(ctx, nodeID, leases.open, leases.ended)
		}()
	}
	wg.Wait()
}

func (s *Server) reconcileNodeLeases(ctx context.Context, nodeID string, open, ended []history.LeaseRow) {
	var list model.NodeLeaseList
	record, found, err := s.Registry.Get(nodeID)
	if err == nil && found && !record.Archived {
		listCtx, cancel := context.WithTimeout(ctx, fleetNodeTimeout)
		list, err = s.Client.ListLeases(listCtx, record)
		cancel()
	} else {
		err = errNodeUnreachableForLeases
	}
	now := s.nowTime()
	if err != nil {
		for _, row := range open {
			s.expireUnreachableLease(ctx, row, now)
		}
		return
	}
	onNode := make(map[string]model.NodeLease, len(list.Leases))
	for _, lease := range list.Leases {
		onNode[lease.LeaseID] = lease
	}
	for _, row := range open {
		nodeLease, listed := onNode[row.ID]
		switch {
		case listed:
			_, _ = s.applyNodeLeaseToRow(ctx, row.ID, nodeLease)
		case row.State == history.LeasePending && now.Sub(row.CreatedAt) >= leasePendingGrace:
			s.updateLeaseRow(ctx, row.ID, func(stored *history.LeaseRow) error { return stored.FailCreate(now) })
		case row.State == history.LeaseActive:
			s.updateLeaseRow(ctx, row.ID, func(stored *history.LeaseRow) error { return stored.MoveTo(history.LeaseExpired, now) })
		}
	}
	for _, row := range ended {
		if nodeLease, listed := onNode[row.ID]; listed && nodeLease.State == model.NodeLeaseActive {
			reason := model.LeaseEndReleased
			if row.State == history.LeaseRevoked {
				reason = model.LeaseEndRevoked
			}
			_, _ = s.Client.EndLease(ctx, record, protocol.LeaseEndArgs{LeaseID: row.ID, Reason: reason})
		}
	}
}

var errNodeUnreachableForLeases = errors.New("node is not available for lease reconciliation")

// expireUnreachableLease ends what the gateway can know without the node: an
// active lease past its expires_at, and a pending one too old to be alive.
func (s *Server) expireUnreachableLease(ctx context.Context, row history.LeaseRow, now time.Time) {
	switch {
	case row.State == history.LeaseActive && row.ExpiresAt != nil && now.After(*row.ExpiresAt):
		s.updateLeaseRow(ctx, row.ID, func(stored *history.LeaseRow) error { return stored.MoveTo(history.LeaseExpired, now) })
	case row.State == history.LeasePending && now.Sub(row.CreatedAt) >= time.Duration(leaseMaxTTLSeconds)*time.Second+leasePendingGrace:
		s.updateLeaseRow(ctx, row.ID, func(stored *history.LeaseRow) error { return stored.FailCreate(now) })
	}
}

// updateLeaseRow applies a transition to a row that may have changed since the
// reconciler read it: a row that is already final is left as it is.
func (s *Server) updateLeaseRow(ctx context.Context, id string, transition func(*history.LeaseRow) error) {
	_, _ = s.History.UpdateLease(ctx, id, func(stored *history.LeaseRow) error {
		if stored.State.Final() {
			return history.ErrLeaseUnchanged
		}
		return transition(stored)
	})
}
