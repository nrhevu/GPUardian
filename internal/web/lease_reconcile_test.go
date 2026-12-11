package web

import (
	"context"
	"net/http"
	"testing"
	"time"

	"gpuardian/internal/history"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

// pendingLease makes a lease whose create timed out after the node took the GPUs.
func (f *leaseFixture) pendingLease(key string, count int) string {
	f.t.Helper()
	f.node.createFault = func(args protocol.LeaseCreateArgs, fake *fakeLeaseNode) error {
		fake.mu.Unlock()
		defer fake.mu.Lock()
		fake.createFault = nil
		_, _ = fake.CreateLease(context.Background(), ServerRecord{}, args)
		return context.DeadlineExceeded
	}
	body := wantStatus(f.t, f.do(http.MethodPost, "/api/leases", f.createBody(key, count)), http.StatusAccepted, "")
	return body["lease_id"].(string)
}

// lostPendingLease makes a pending lease the node never heard of.
func (f *leaseFixture) lostPendingLease(key string) string {
	f.t.Helper()
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error {
		f.node.createFault = nil
		return context.DeadlineExceeded
	}
	body := wantStatus(f.t, f.do(http.MethodPost, "/api/leases", f.createBody(key, 1)), http.StatusAccepted, "")
	return body["lease_id"].(string)
}

func (f *leaseFixture) row(id string) history.LeaseRow {
	f.t.Helper()
	row, found, err := f.server.History.Lease(context.Background(), "", id)
	if err != nil || !found {
		f.t.Fatalf("lease %s: found=%v err=%v", id, found, err)
	}
	return row
}

func TestReconcilerTransitions(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(f *leaseFixture) string
		advance    time.Duration
		wantState  history.LeaseState
		wantReason string
	}{
		{
			name:  "pending lease the node holds becomes active",
			setup: func(f *leaseFixture) string { return f.pendingLease("k", 2) }, wantState: history.LeaseActive,
		},
		{
			name:  "pending lease the node does not know is kept within the grace period",
			setup: func(f *leaseFixture) string { return f.lostPendingLease("k") }, advance: time.Minute, wantState: history.LeasePending,
		},
		{
			name:  "pending lease the node still does not know after two minutes fails",
			setup: func(f *leaseFixture) string { return f.lostPendingLease("k") }, advance: 2 * time.Minute,
			wantState: history.LeaseExpired, wantReason: "create_failed",
		},
		{
			name: "pending lease the node ended as revoked passes through active",
			setup: func(f *leaseFixture) string {
				id := f.pendingLease("k", 1)
				f.node.endOnNode(id, "revoked")
				return id
			},
			wantState: history.LeaseRevoked, wantReason: "revoked",
		},
		{
			name: "active lease the node ended as revoked",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.endOnNode(id, "revoked")
				return id
			},
			wantState: history.LeaseRevoked, wantReason: "revoked",
		},
		{
			name: "active lease the node expired",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.endOnNode(id, "expired")
				return id
			},
			wantState: history.LeaseExpired, wantReason: "expired",
		},
		{
			name: "active lease the node released",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.endOnNode(id, "released")
				return id
			},
			wantState: history.LeaseReleased, wantReason: "released",
		},
		{
			name: "active lease the node no longer lists expires",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.forget(id)
				return id
			},
			wantState: history.LeaseExpired, wantReason: "expired",
		},
		{
			name: "active lease on an unreachable node stays active before expires_at",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.listFault = errTestDial
				return id
			},
			advance: 5 * time.Minute, wantState: history.LeaseActive,
		},
		{
			name: "active lease on an unreachable node expires once expires_at passes",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				f.node.listFault = errTestDial
				return id
			},
			advance: 11 * time.Minute, wantState: history.LeaseExpired, wantReason: "expired",
		},
		{
			name: "pending lease on an unreachable node waits",
			setup: func(f *leaseFixture) string {
				id := f.pendingLease("k", 1)
				f.node.listFault = errTestDial
				return id
			},
			advance: 30 * time.Minute, wantState: history.LeasePending,
		},
		{
			name: "pending lease on an unreachable node cannot outlive the longest ttl",
			setup: func(f *leaseFixture) string {
				id := f.pendingLease("k", 1)
				f.node.listFault = errTestDial
				return id
			},
			advance: 63 * time.Minute, wantState: history.LeaseExpired, wantReason: "create_failed",
		},
		{
			name: "active lease on an archived node expires once expires_at passes",
			setup: func(f *leaseFixture) string {
				id := f.createActive("k", 1)
				if _, err := f.server.Registry.SetArchived(f.nodeA, true); err != nil {
					f.t.Fatal(err)
				}
				return id
			},
			advance: 11 * time.Minute, wantState: history.LeaseExpired, wantReason: "expired",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			id := test.setup(f)
			f.advance(test.advance)
			f.server.reconcileLeases(context.Background())
			row := f.row(id)
			if row.State != test.wantState || row.EndReason != test.wantReason {
				t.Fatalf("state = %s (%s), want %s (%s)", row.State, row.EndReason, test.wantState, test.wantReason)
			}
			if test.wantState.Final() != (row.EndedAt != nil) {
				t.Fatalf("ended_at = %v for state %s", row.EndedAt, row.State)
			}
			if test.wantState == history.LeaseActive && len(row.GPUs) == 0 {
				t.Fatal("an active lease has no GPUs")
			}
			f.server.reconcileLeases(context.Background())
			if again := f.row(id); again.State != test.wantState || again.EndReason != test.wantReason {
				t.Fatalf("a second pass changed the lease to %s (%s)", again.State, again.EndReason)
			}
		})
	}
}

func TestReconcilerRefreshesTimesFromTheNode(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	next := f.clock.Add(30 * time.Minute)
	f.node.mu.Lock()
	f.node.leases[id].ExpiresAt = f.clock.Add(20 * time.Minute)
	f.node.leases[id].NextReservationAt = &next
	f.node.mu.Unlock()
	f.server.reconcileLeases(context.Background())
	row := f.row(id)
	if row.ExpiresAt == nil || !row.ExpiresAt.Equal(f.clock.Add(20*time.Minute)) || row.NextReservationAt == nil || !row.NextReservationAt.Equal(next) {
		t.Fatalf("expires_at = %v, next_reservation_at = %v", row.ExpiresAt, row.NextReservationAt)
	}
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["next_reservation_at"] != "2026-12-10T08:30:00Z" {
		t.Fatalf("lease = %v", got)
	}
}

// A list the node sent before a renewal landed must not undo the renewal.
func TestReconcilerNeverMovesExpiryBack(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":3600}`), http.StatusOK, "")
	f.node.mu.Lock()
	f.node.leases[id].ExpiresAt = f.clock.Add(10 * time.Minute)
	f.node.mu.Unlock()
	f.server.reconcileLeases(context.Background())
	if row := f.row(id); row.ExpiresAt == nil || !row.ExpiresAt.Equal(f.clock.Add(time.Hour)) {
		t.Fatalf("expires_at = %v, want the renewed %v", row.ExpiresAt, f.clock.Add(time.Hour))
	}
}

func TestReconcilerLeavesQuietNodesAlone(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	f.advance(leaseOrphanWindow + time.Minute)
	f.node.listCalls = 0
	f.server.reconcileLeases(context.Background())
	if f.node.listCalls != 0 {
		t.Fatalf("the reconciler listed leases on a node with none open: %d calls", f.node.listCalls)
	}
}

func TestReconcilerEndsAGroupTheGatewayAlreadyReleased(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	// A DELETE answered while the create was still in flight leaves the row
	// released and the node holding the GPUs.
	if _, err := f.server.History.UpdateLease(context.Background(), id, func(row *history.LeaseRow) error {
		return row.MoveTo(history.LeaseReleased, f.clock)
	}); err != nil {
		t.Fatal(err)
	}
	f.server.reconcileLeases(context.Background())
	if f.node.active() != 0 || len(f.node.endCalls) != 1 || f.node.endCalls[0].Reason != model.LeaseEndReleased {
		t.Fatalf("node active = %d, end calls = %+v", f.node.active(), f.node.endCalls)
	}
}

func TestAdminRevokeOfALeaseGroupIsNotBlockedAndReachesTheRow(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 2)
	f.node.mu.Lock()
	group := f.node.leases[id].GroupID
	f.node.mu.Unlock()

	recorder := f.admin(http.MethodPost, "/api/servers/"+f.nodeA+"/revoke", `{"id":"`+group+`"}`)
	wantStatus(t, recorder, http.StatusOK, "")
	if got := f.node.authzNodeClient.revoked; len(got) != 1 || got[0] != group {
		t.Fatalf("node revoked %v, want the lease's group %s", got, group)
	}
	if len(f.server.leaseNudge) != 1 {
		t.Fatal("a revoke did not ask the reconciler for a pass")
	}
	f.node.endOnNode(id, "revoked")
	f.server.reconcileLeases(context.Background())
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["state"] != "revoked" || got["end_reason"] != "revoked" {
		t.Fatalf("lease = %v", got)
	}
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":60}`), http.StatusGone, "lease_ended")
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
}

func TestReconcilerRunsUntilCancelled(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.node.endOnNode(id, "revoked")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.server.runLeaseReconciler(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for f.row(id).State != history.LeaseRevoked {
		if time.Now().After(deadline) {
			t.Fatal("the reconciler did not run its first pass")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reconciler ignored cancellation")
	}
}
