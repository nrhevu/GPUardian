package web

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

// scriptedCreateNode answers each create call from a script before the fake
// node sees it, so a test can model an answer lost after the node acted.
type scriptedCreateNode struct {
	*fakeLeaseNode
	calls  int
	script []func(context.Context, ServerRecord, protocol.LeaseCreateArgs) (model.NodeLease, error)
}

func (n *scriptedCreateNode) CreateLease(ctx context.Context, server ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error) {
	n.calls++
	if n.calls <= len(n.script) {
		return n.script[n.calls-1](ctx, server, args)
	}
	return n.fakeLeaseNode.CreateLease(ctx, server, args)
}

// createdButAnswerLost is a create the node carries out whose answer never
// comes back within the gateway's time limit.
func (n *scriptedCreateNode) createdButAnswerLost(ctx context.Context, server ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error) {
	_, _ = n.fakeLeaseNode.CreateLease(ctx, server, args)
	return model.NodeLease{}, context.DeadlineExceeded
}

func failWith(err error) func(context.Context, ServerRecord, protocol.LeaseCreateArgs) (model.NodeLease, error) {
	return func(context.Context, ServerRecord, protocol.LeaseCreateArgs) (model.NodeLease, error) {
		return model.NodeLease{}, err
	}
}

func (f *leaseFixture) openRows() int {
	f.t.Helper()
	rows, err := f.server.History.OpenLeases(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return len(rows)
}

// After a create whose answer was lost, no later failure may drop the row:
// the node holds the lease, and a dropped row frees the key for a second one.
func TestReplayAfterLostAnswerNeverDropsTheRow(t *testing.T) {
	failures := []struct {
		name string
		err  error
	}{
		{"connection refused", errTestDial},
		{"no answer again", context.DeadlineExceeded},
		{"client error without a lease body", &NodeStatusError{Server: "node-a", Status: http.StatusUnauthorized, Message: "bad root key"}},
		{"server error without a lease body", &NodeStatusError{Server: "node-a", Status: http.StatusBadGateway, Message: "bad gateway"}},
		{"server error with a lease body", leaseRejection(http.StatusInternalServerError, protocol.LeaseError{Error: "state read failed", Code: "internal_error"})},
	}
	for _, failure := range failures {
		t.Run(failure.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			node := &scriptedCreateNode{fakeLeaseNode: f.node}
			node.script = append(node.script, node.createdButAnswerLost, failWith(failure.err))
			f.server.Client = node
			first := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusAccepted, "")
			second := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusAccepted, "")
			third := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusOK, "")
			if second["lease_id"] != first["lease_id"] || third["lease_id"] != first["lease_id"] || third["state"] != "active" {
				t.Fatalf("attempts answered %v, %v, then %v", first["lease_id"], second["lease_id"], third)
			}
			if f.node.tookGPUs != 1 || f.node.active() != 1 || f.openRows() != 1 {
				t.Fatalf("node took GPUs %d times and holds %d leases; the gateway tracks %d", f.node.tookGPUs, f.node.active(), f.openRows())
			}
		})
	}
}

// The daemon answers 500 internal_error when it stored the lease and failed to
// read it back. Such a lease may exist, so the row stays pending.
func TestCreateKeepsLeasePendingWhenNodeSendsInternalError(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(args protocol.LeaseCreateArgs, fake *fakeLeaseNode) error {
		fake.createFault = nil
		fake.mu.Unlock()
		defer fake.mu.Lock()
		_, _ = fake.CreateLease(context.Background(), ServerRecord{}, args)
		return leaseRejection(http.StatusInternalServerError, protocol.LeaseError{Error: "state read failed", Code: "internal_error"})
	}
	pending := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusAccepted, "")
	if pending["state"] != "pending" {
		t.Fatalf("lease = %v", pending)
	}
	active := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusOK, "")
	if active["lease_id"] != pending["lease_id"] || active["state"] != "active" || f.node.tookGPUs != 1 || f.node.active() != 1 {
		t.Fatalf("replay = %v; node took GPUs %d times", active, f.node.tookGPUs)
	}
}

// The daemon looks a lease ID up before it refuses, so a refusal on a replay
// proves the node holds no lease under that ID and the key is free again.
func TestReplayRefusedByTheNodeFreesTheKey(t *testing.T) {
	f := newLeaseFixture(t)
	f.lostPendingLease("k")
	f.node.free = 0
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusConflict, "insufficient_gpus")
	if f.openRows() != 0 {
		t.Fatalf("a refused replay left %d open rows", f.openRows())
	}
	f.node.free = 8
	f.createActive("k", 1)
}

// countingCreateNode holds each create a moment and records how many ran at once.
type countingCreateNode struct {
	*fakeLeaseNode
	mu         sync.Mutex
	running    int
	maxRunning int
	calls      int
}

func (n *countingCreateNode) CreateLease(ctx context.Context, server ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error) {
	n.mu.Lock()
	n.calls++
	n.running++
	n.maxRunning = max(n.maxRunning, n.running)
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.running--
		n.mu.Unlock()
	}()
	time.Sleep(50 * time.Millisecond)
	return n.fakeLeaseNode.CreateLease(ctx, server, args)
}

func TestConcurrentReplaysOfAPendingLeaseReachTheNodeOneAtATime(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.lostPendingLease("k")
	node := &countingCreateNode{fakeLeaseNode: f.node}
	f.server.Client = node
	const callers = 8
	var wg sync.WaitGroup
	answers := make(chan map[string]any, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := f.do(http.MethodPost, "/api/leases", f.createBody("k", 1))
			if recorder.Code != http.StatusOK {
				t.Errorf("status = %d, body = %s", recorder.Code, recorder.Body.String())
				return
			}
			answers <- decodeBody(t, recorder)
		}()
	}
	wg.Wait()
	close(answers)
	for answer := range answers {
		if answer["lease_id"] != id || answer["state"] != "active" {
			t.Errorf("answer = %v", answer)
		}
	}
	if node.maxRunning != 1 || f.node.tookGPUs != 1 || f.node.active() != 1 {
		t.Fatalf("%d creates ran at once over %d calls; node took GPUs %d times", node.maxRunning, node.calls, f.node.tookGPUs)
	}
}

// A replay of a lease the table knows the outcome of needs nothing from the
// node or the account's current settings.
func TestReplayAnswersFromTheTableBeforeNodeChecks(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(f *leaseFixture)
		count  int
		status int
		code   string
	}{
		{"node info unreachable", func(f *leaseFixture) {
			f.server.forgetNodeInfo(f.nodeA)
			f.node.mu.Lock()
			f.node.infoFault = errTestDial
			f.node.mu.Unlock()
		}, 1, http.StatusOK, ""},
		{"daemon without lease_v1", func(f *leaseFixture) {
			f.server.forgetNodeInfo(f.nodeA)
			f.node.mu.Lock()
			f.node.capabilities = []string{"telemetry_wait_v1"}
			f.node.mu.Unlock()
		}, 1, http.StatusOK, ""},
		{"node removed from allowed_nodes", func(f *leaseFixture) { f.allowOnly(f.nodeB) }, 1, http.StatusOK, ""},
		{"node deleted", func(f *leaseFixture) {
			if err := f.server.Registry.Delete(f.nodeA); err != nil {
				f.t.Fatal(err)
			}
		}, 1, http.StatusOK, ""},
		{"different body on a node removed from allowed_nodes", func(f *leaseFixture) { f.allowOnly(f.nodeB) }, 2, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			id := f.createActive("k", 1)
			test.setup(f)
			got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", test.count)), test.status, test.code)
			if got["lease_id"] != id || f.node.createCalls != 1 {
				t.Fatalf("answer = %v after %d node create calls", got, f.node.createCalls)
			}
		})
	}
}

func (f *leaseFixture) allowOnly(nodes ...string) {
	f.t.Helper()
	if _, err := f.server.Users.UpdateService("svc", ServiceAccountPatch{AllowedNodes: &nodes}); err != nil {
		f.t.Fatal(err)
	}
}

// Confirming a pending lease asks the node to create it, which says more than
// a capability probe that may fail on its own.
func TestPendingReplaySkipsTheCapabilityProbe(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.lostPendingLease("k")
	f.server.forgetNodeInfo(f.nodeA)
	f.node.mu.Lock()
	f.node.infoFault = errTestDial
	f.node.mu.Unlock()
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusOK, "")
	if got["lease_id"] != id || got["state"] != "active" {
		t.Fatalf("replay = %v", got)
	}
}

// If the row is gone when the node's answer comes back, no lease ID may reach
// the caller that then answers 404, and the node's lease must not hold GPUs.
func TestCreateWhoseRowVanishedNeverAnswersItsID(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(args protocol.LeaseCreateArgs, fake *fakeLeaseNode) error {
		fake.createFault = nil
		if _, err := f.server.History.DeletePendingLease(context.Background(), args.LeaseID); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	recorder := f.do(http.MethodPost, "/api/leases", f.createBody("k", 1))
	if recorder.Code < 300 {
		id, _ := decodeBody(t, recorder)["lease_id"].(string)
		t.Fatalf("status = %d for lease %s, which answers %d", recorder.Code, id, f.do(http.MethodGet, "/api/leases/"+id, "").Code)
	}
	if f.node.active() != 0 {
		t.Fatalf("the node holds %d leases nothing tracks", f.node.active())
	}
	f.createActive("k", 1)
}

// A lease on a node the account may no longer use takes no renewal and no
// workload, but the account can still read it and release it.
func TestLeaseOnANodeNoLongerAllowed(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.allowOnly(f.nodeB)
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":3600}`), http.StatusForbidden, "node_not_allowed")
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/workloads", `{"runtime":"docker","container":"c"}`), http.StatusForbidden, "node_not_allowed")
	if got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, ""); got["expires_at"] != "2026-12-10T08:10:00Z" || len(got["workloads"].([]any)) != 0 {
		t.Fatalf("lease = %v", got)
	}
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	if f.node.active() != 0 || f.row(id).State != "released" {
		t.Fatalf("node holds %d leases, row is %s", f.node.active(), f.row(id).State)
	}
}

// A store or registry failure answers a generic message; the cause goes to the
// gateway's log, not to the caller.
func TestInternalErrorsHideTheirCause(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	if err := f.server.History.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/leases", "/api/leases/" + id} {
		if got := wantStatus(t, f.do(http.MethodGet, path, ""), http.StatusInternalServerError, "internal_error"); got["error"] != "internal error" {
			t.Errorf("GET %s answered %q", path, got["error"])
		}
	}
	if got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k2", 1)), http.StatusInternalServerError, "internal_error"); got["error"] != "internal error" {
		t.Errorf("create answered %q", got["error"])
	}
}
