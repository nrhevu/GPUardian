package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

func TestCreateLeaseReturnsActiveLeaseObject(t *testing.T) {
	f := newLeaseFixture(t)
	body := fmt.Sprintf(`{"node":%q,"gpu_count":2,"gpu_model":"MI350X","ttl_seconds":600,"purpose":"run 1","ref_url":"https://inx.example/runs/1","idempotency_key":"att_1:2","workloads":[{"runtime":"docker","container":"inx-1"}]}`, f.nodeA)
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", body), http.StatusCreated, "")
	if !strings.HasPrefix(got["lease_id"].(string), "lse_") || got["node"] != f.nodeA || got["node_name"] != "node-a" || got["state"] != "active" ||
		got["idempotency_key"] != "att_1:2" || got["gpu_count"] != float64(2) || got["gpu_model"] != "MI350X" || got["purpose"] != "run 1" ||
		got["ref_url"] != "https://inx.example/runs/1" || got["created_at"] != "2026-12-10T08:00:00Z" || got["expires_at"] != "2026-12-10T08:10:00Z" {
		t.Fatalf("lease = %v", got)
	}
	gpus := got["gpus"].([]any)
	first := gpus[0].(map[string]any)
	if len(gpus) != 2 || first["index"] != float64(0) || first["uuid"] != nil || first["pci_bus_id"] != nil || first["vendor"] != "AMD" {
		t.Fatalf("gpus = %v", gpus)
	}
	workloads := got["workloads"].([]any)
	if len(workloads) != 1 || workloads[0].(map[string]any)["container"] != "inx-1" || workloads[0].(map[string]any)["container_id"] != nil {
		t.Fatalf("workloads = %v", workloads)
	}
	for _, field := range []string{"next_reservation_at", "ended_at", "end_reason"} {
		if value, present := got[field]; !present || value != nil {
			t.Errorf("%s = %v (present=%v), want an explicit null", field, value, present)
		}
	}
}

func TestCreateLeaseOmittedOptionalsAreNull(t *testing.T) {
	f := newLeaseFixture(t)
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusCreated, "")
	for _, field := range []string{"gpu_model", "ref_url"} {
		if value, present := got[field]; !present || value != nil {
			t.Errorf("%s = %v (present=%v), want an explicit null", field, value, present)
		}
	}
}

func TestCreateLeaseRejectsInvalidRequests(t *testing.T) {
	f := newLeaseFixture(t)
	node := f.nodeA
	valid := func(patch string) string {
		base := map[string]string{
			"node": `"` + node + `"`, "gpu_count": "1", "ttl_seconds": "600", "purpose": `"p"`, "idempotency_key": `"k"`,
		}
		for _, kv := range strings.Split(patch, ";") {
			if kv == "" {
				continue
			}
			key, value, _ := strings.Cut(kv, "=")
			if value == "<drop>" {
				delete(base, key)
			} else {
				base[key] = value
			}
		}
		var parts []string
		for key, value := range base {
			parts = append(parts, `"`+key+`":`+value)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	tests := []struct {
		name  string
		body  string
		field string
	}{
		{"empty body", ``, ""},
		{"not json", `{`, ""},
		{"two documents", valid("") + valid(""), ""},
		{"unknown field", valid(`bogus=1`), "bogus"},
		{"missing node", valid("node=<drop>"), "node"},
		{"gpu_count zero", valid("gpu_count=0"), "gpu_count"},
		{"gpu_count wrong type", valid(`gpu_count="2"`), "gpu_count"},
		{"gpu_count missing", valid("gpu_count=<drop>"), "gpu_count"},
		{"ttl too small", valid("ttl_seconds=59"), "ttl_seconds"},
		{"ttl too large", valid("ttl_seconds=3601"), "ttl_seconds"},
		{"ttl missing", valid("ttl_seconds=<drop>"), "ttl_seconds"},
		{"purpose empty", valid(`purpose=""`), "purpose"},
		{"purpose too long", valid(`purpose="` + strings.Repeat("x", 4097) + `"`), "purpose"},
		{"ref_url http", valid(`ref_url="http://x.example/r"`), "ref_url"},
		{"ref_url relative", valid(`ref_url="/runs/1"`), "ref_url"},
		{"ref_url javascript", valid(`ref_url="javascript:alert(1)"`), "ref_url"},
		{"ref_url too long", valid(`ref_url="https://x.example/` + strings.Repeat("a", 2048) + `"`), "ref_url"},
		{"key missing", valid("idempotency_key=<drop>"), "idempotency_key"},
		{"key bad character", valid(`idempotency_key="a b"`), "idempotency_key"},
		{"key too long", valid(`idempotency_key="` + strings.Repeat("k", 129) + `"`), "idempotency_key"},
		{"five workloads", valid(`workloads=[` + strings.Repeat(`{"runtime":"docker","container":"c"},`, 4) + `{"runtime":"docker","container":"c"}]`), "workloads"},
		{"workload runtime", valid(`workloads=[{"runtime":"lxc","container":"c"}]`), "workloads[0].runtime"},
		{"workload container glob", valid(`workloads=[{"runtime":"docker","container":"inx-*"}]`), "workloads[0].container"},
		{"workload owner is not allowed on create", valid(`workloads=[{"runtime":"podman","container":"c","owner":"bob"}]`), "owner"},
		{"gpu_count beyond the node", valid("gpu_count=9"), "gpu_count"},
	}
	f.server.rememberNodeSnapshot(f.nodeA, snapshotWithGPUs(8))
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := wantStatus(t, f.do(http.MethodPost, "/api/leases", test.body), http.StatusBadRequest, "invalid_request")
			if got["field"] != nil && got["field"] != test.field || (test.field != "" && got["field"] != test.field) {
				t.Fatalf("field = %v, want %q; body=%v", got["field"], test.field, got)
			}
			if got["error"] == "" {
				t.Fatal("error message is empty")
			}
		})
	}
	if f.node.createCalls != 0 {
		t.Fatalf("an invalid request reached the node %d times", f.node.createCalls)
	}
}

func TestCreateLeaseNodeChecks(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(f *leaseFixture)
		node   func(f *leaseFixture) string
		status int
		code   string
	}{
		{"node outside allowed_nodes", nil, func(f *leaseFixture) string { return f.nodeB }, http.StatusForbidden, "node_not_allowed"},
		{"unknown node outside allowed_nodes", nil, func(*leaseFixture) string { return "srv_nope" }, http.StatusForbidden, "node_not_allowed"},
		{
			"archived node",
			func(f *leaseFixture) {
				if _, err := f.server.Registry.SetArchived(f.nodeA, true); err != nil {
					f.t.Fatal(err)
				}
			},
			func(f *leaseFixture) string { return f.nodeA }, http.StatusServiceUnavailable, "node_unavailable",
		},
		{
			"allowed node that was deleted",
			func(f *leaseFixture) {
				if err := f.server.Registry.Delete(f.nodeA); err != nil {
					f.t.Fatal(err)
				}
			},
			func(f *leaseFixture) string { return f.nodeA }, http.StatusServiceUnavailable, "node_unavailable",
		},
		{
			"daemon without lease_v1",
			func(f *leaseFixture) { f.node.capabilities = []string{"telemetry_wait_v1"} },
			func(f *leaseFixture) string { return f.nodeA }, http.StatusUnprocessableEntity, "node_unsupported",
		},
		{
			"daemon info unreachable",
			func(f *leaseFixture) { f.node.infoFault = errTestDial },
			func(f *leaseFixture) string { return f.nodeA }, http.StatusServiceUnavailable, "node_unavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			if _, err := f.server.Users.UpdateService("svc", ServiceAccountPatch{AllowedNodes: &[]string{f.nodeA}}); err != nil {
				t.Fatal(err)
			}
			if test.setup != nil {
				test.setup(f)
			}
			body := fmt.Sprintf(`{"node":%q,"gpu_count":1,"ttl_seconds":600,"purpose":"p","idempotency_key":"k"}`, test.node(f))
			wantStatus(t, f.do(http.MethodPost, "/api/leases", body), test.status, test.code)
			if f.node.createCalls != 0 {
				t.Fatalf("node saw %d create calls", f.node.createCalls)
			}
		})
	}
}

func TestCreateLeaseReplayAndKeyReuse(t *testing.T) {
	f := newLeaseFixture(t)
	first := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("key-1", 2)), http.StatusCreated, "")
	replay := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("key-1", 2)), http.StatusOK, "")
	if replay["lease_id"] != first["lease_id"] || f.node.tookGPUs != 1 {
		t.Fatalf("replay = %v, first = %v, node took GPUs %d times", replay["lease_id"], first["lease_id"], f.node.tookGPUs)
	}
	differing := []string{
		f.createBody("key-1", 3),
		strings.Replace(f.createBody("key-1", 2), `"purpose":"run"`, `"purpose":"other"`, 1),
		strings.Replace(f.createBody("key-1", 2), `"ttl_seconds":600`, `"ttl_seconds":601`, 1),
		strings.Replace(f.createBody("key-1", 2), `"purpose"`, `"workloads":[{"runtime":"docker","container":"c"}],"purpose"`, 1),
		strings.Replace(f.createBody("key-1", 2), `"purpose"`, `"gpu_model":"X","purpose"`, 1),
		strings.Replace(f.createBody("key-1", 2), `"purpose"`, `"ref_url":"https://x.example/r","purpose"`, 1),
	}
	for i, body := range differing {
		got := wantStatus(t, f.do(http.MethodPost, "/api/leases", body), http.StatusUnprocessableEntity, "idempotency_key_reused")
		if got["lease_id"] != first["lease_id"] {
			t.Errorf("body %d: lease_id = %v, want %v", i, got["lease_id"], first["lease_id"])
		}
	}
	if f.node.tookGPUs != 1 || f.node.active() != 1 {
		t.Fatalf("node holds %d leases after replays and conflicts", f.node.active())
	}
}

func TestReplayOfEndedLeaseReturnsItInItsCurrentState(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusOK, "")
	if got["lease_id"] != id || got["state"] != "released" || got["end_reason"] != "released" {
		t.Fatalf("replay = %v", got)
	}
}

func TestConcurrentIdenticalCreatesYieldOneLease(t *testing.T) {
	f := newLeaseFixture(t)
	const callers = 12
	var wg sync.WaitGroup
	results := make(chan [2]string, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := f.do(http.MethodPost, "/api/leases", f.createBody("same", 2))
			body := decodeBody(t, recorder)
			id, _ := body["lease_id"].(string)
			results <- [2]string{fmt.Sprint(recorder.Code), id}
		}()
	}
	wg.Wait()
	close(results)
	created, ids := 0, map[string]bool{}
	for result := range results {
		switch result[0] {
		case "201":
			created++
		case "200":
		default:
			t.Errorf("unexpected status %s", result[0])
		}
		ids[result[1]] = true
	}
	if created != 1 || len(ids) != 1 {
		t.Fatalf("%d callers saw a 201 and %d distinct lease IDs, want 1 and 1", created, len(ids))
	}
	if f.node.tookGPUs != 1 || f.node.active() != 1 {
		t.Fatalf("node took GPUs %d times for %d leases", f.node.tookGPUs, f.node.active())
	}
	list := wantStatus(t, f.do(http.MethodGet, "/api/leases", ""), http.StatusOK, "")
	if len(list["leases"].([]any)) != 1 {
		t.Fatalf("list = %v", list)
	}
}

func TestQuotaHoldsUnderConcurrentCreates(t *testing.T) {
	f := newLeaseFixture(t)
	const callers = 10
	var wg sync.WaitGroup
	codes := make(chan string, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder := f.do(http.MethodPost, "/api/leases", f.createBody(fmt.Sprintf("k%d", i), 1))
			code := fmt.Sprint(recorder.Code)
			if recorder.Code == http.StatusConflict {
				code += decodeBody(t, recorder)["code"].(string)
			}
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	counts := map[string]int{}
	for code := range codes {
		counts[code]++
	}
	if counts["201"] != 4 || counts["409quota_exceeded"] != 6 || f.node.tookGPUs != 4 {
		t.Fatalf("outcomes = %v, node took GPUs %d times; want 4 created, 6 over quota", counts, f.node.tookGPUs)
	}
}

func TestQuotaExceededNamesQuotaAndUse(t *testing.T) {
	f := newLeaseFixture(t)
	f.createActive("a", 3)
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("b", 2)), http.StatusConflict, "quota_exceeded")
	if got["quota"] != float64(4) || got["in_use"] != float64(3) {
		t.Fatalf("body = %v", got)
	}
	if f.node.createCalls != 1 {
		t.Fatalf("a request over quota reached the node: %d create calls", f.node.createCalls)
	}
}

func TestQuotaFreesWhenLeaseEnds(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("a", 4)
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("b", 1)), http.StatusConflict, "quota_exceeded")
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	f.createActive("b", 4)
}

func TestInsufficientGPUsFreesTheKeyAndPassesFieldsThrough(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.free = 1
	next := time.Date(2026, 12, 10, 9, 30, 0, 500_000_000, time.UTC)
	f.node.nextFreeAt = &next
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("retry", 3)), http.StatusConflict, "insufficient_gpus")
	if got["requested"] != float64(3) || got["free"] != float64(1) || got["next_free_at"] != "2026-12-10T09:30:00Z" {
		t.Fatalf("body = %v", got)
	}
	f.node.nextFreeAt = nil
	got = wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("retry", 3)), http.StatusConflict, "insufficient_gpus")
	if value, present := got["next_free_at"]; !present || value != nil {
		t.Fatalf("next_free_at = %v (present=%v), want an explicit null", value, present)
	}
	list := wantStatus(t, f.do(http.MethodGet, "/api/leases?state=pending,active,released,expired,revoked", ""), http.StatusOK, "")
	if len(list["leases"].([]any)) != 0 {
		t.Fatalf("a refused create left a row: %v", list)
	}
	f.node.free = 8
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("retry", 3)), http.StatusCreated, "")
}

func TestCreateWhenNodeIsUnreachableForgetsTheLease(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error { return errTestDial }
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusServiceUnavailable, "node_unavailable")
	f.node.createFault = nil
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusCreated, "")
}

func TestCreateTimeoutKeepsLeasePendingAndReplayFindsItActive(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(args protocol.LeaseCreateArgs, fake *fakeLeaseNode) error {
		// The node takes the GPUs and the answer is lost.
		fake.mu.Unlock()
		defer fake.mu.Lock()
		fake.createFault = nil
		_, _ = fake.CreateLease(context.Background(), ServerRecord{}, args)
		return context.DeadlineExceeded
	}
	pending := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusAccepted, "")
	if pending["state"] != "pending" || len(pending["gpus"].([]any)) != 0 || pending["expires_at"] != nil {
		t.Fatalf("pending lease = %v", pending)
	}
	renew := f.do(http.MethodPost, "/api/leases/"+pending["lease_id"].(string)+"/renew", `{"ttl_seconds":600}`)
	wantStatus(t, renew, http.StatusConflict, "lease_pending")
	active := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), http.StatusOK, "")
	if active["lease_id"] != pending["lease_id"] || active["state"] != "active" || len(active["gpus"].([]any)) != 2 {
		t.Fatalf("replay = %v", active)
	}
	if f.node.tookGPUs != 1 {
		t.Fatalf("node took GPUs %d times", f.node.tookGPUs)
	}
}

func TestCreateKeepsLeasePendingWhenNodeSendsServerError(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error {
		return &NodeStatusError{Server: "node-a", Status: http.StatusInternalServerError, Message: "boom"}
	}
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusAccepted, "")
	if got["state"] != "pending" {
		t.Fatalf("lease = %v", got)
	}
}

// Only a 4xx that carries a lease code is the daemon refusing the lease. Any
// other answer leaves open whether the node created it.
// A node that refuses a first create before any lease logic runs, such as on a
// bad root key, cannot hold the lease, so the key is freed at once instead of
// holding quota until the reconciler gives up on the node.
func TestFirstCreateRefusedWithoutLeaseCodeFreesTheKey(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error {
		return &NodeStatusError{Server: "node-a", Status: http.StatusUnauthorized, Message: "bad root key"}
	}
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusServiceUnavailable, "node_unavailable")
	if f.openRows() != 0 {
		t.Fatalf("%d open rows after the node refused the first create", f.openRows())
	}
	f.node.createFault = nil
	wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusCreated, "")
}

func TestRenewLease(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.advance(5 * time.Minute)
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":600}`), http.StatusOK, "")
	if got["expires_at"] != "2026-12-10T08:15:00Z" || got["state"] != "active" {
		t.Fatalf("renewed lease = %v", got)
	}
	f.advance(time.Minute)
	got = wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":60}`), http.StatusOK, "")
	if got["expires_at"] != "2026-12-10T08:15:00Z" {
		t.Fatalf("a renewal shortened the lease: %v", got)
	}
}

func TestRenewLeaseErrors(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(f *leaseFixture, id string)
		body   string
		status int
		code   string
		extra  map[string]any
	}{
		{"ttl below minimum", nil, `{"ttl_seconds":10}`, http.StatusBadRequest, "invalid_request", map[string]any{"field": "ttl_seconds"}},
		{"unknown field", nil, `{"ttl_seconds":600,"x":1}`, http.StatusBadRequest, "invalid_request", map[string]any{"field": "x"}},
		{
			"released lease", func(f *leaseFixture, id string) { f.do(http.MethodDelete, "/api/leases/"+id, "") },
			`{"ttl_seconds":600}`, http.StatusGone, "lease_ended", map[string]any{"state": "released", "end_reason": "released"},
		},
		{
			"node says the lease ended", func(f *leaseFixture, id string) { f.node.endOnNode(id, "revoked") },
			`{"ttl_seconds":600}`, http.StatusGone, "lease_ended", map[string]any{"state": "revoked", "end_reason": "revoked"},
		},
		{
			"node forgot the lease", func(f *leaseFixture, id string) { f.node.forget(id) },
			`{"ttl_seconds":600}`, http.StatusGone, "lease_ended", map[string]any{"state": "expired", "end_reason": "expired"},
		},
		{
			"node unreachable", func(f *leaseFixture, id string) { f.node.renewFault = errTestDial },
			`{"ttl_seconds":600}`, http.StatusServiceUnavailable, "node_unavailable", nil,
		},
		{
			"node silent", func(f *leaseFixture, id string) { f.node.renewFault = context.DeadlineExceeded },
			`{"ttl_seconds":600}`, http.StatusServiceUnavailable, "node_unavailable", nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			id := f.createActive("k", 1)
			if test.setup != nil {
				test.setup(f, id)
			}
			got := wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", test.body), test.status, test.code)
			for key, want := range test.extra {
				if got[key] != want {
					t.Errorf("%s = %v, want %v", key, got[key], want)
				}
			}
		})
	}
}

func TestRenewWhenNodeUnreachableKeepsRowActive(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.node.renewFault = errTestDial
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":600}`), http.StatusServiceUnavailable, "node_unavailable")
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["state"] != "active" || got["expires_at"] != "2026-12-10T08:10:00Z" {
		t.Fatalf("lease = %v", got)
	}
}

func TestRenewEndedOnNodeUpdatesRow(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.node.endOnNode(id, "revoked")
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/renew", `{"ttl_seconds":600}`), http.StatusGone, "lease_ended")
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["state"] != "revoked" || got["end_reason"] != "revoked" || got["ended_at"] == nil {
		t.Fatalf("lease = %v", got)
	}
}

func TestEndLease(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 2)
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	if len(f.node.endCalls) != 1 || f.node.endCalls[0].Reason != "released" || f.node.free != 8 {
		t.Fatalf("node end calls = %+v, free = %d", f.node.endCalls, f.node.free)
	}
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["state"] != "released" || got["end_reason"] != "released" || got["ended_at"] == nil {
		t.Fatalf("lease = %v", got)
	}
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	if len(f.node.endCalls) != 1 {
		t.Fatalf("a repeated DELETE called the node again: %+v", f.node.endCalls)
	}
}

func TestEndLeaseOutcomes(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(f *leaseFixture, id string)
		status    int
		wantState string
	}{
		{"node knows the lease", nil, http.StatusNoContent, "released"},
		{"node forgot the lease counts as released", func(f *leaseFixture, id string) { f.node.forget(id) }, http.StatusNoContent, "released"},
		{"already expired on the node", func(f *leaseFixture, id string) { f.node.endOnNode(id, "expired") }, http.StatusNoContent, "expired"},
		{"node unreachable keeps the lease", func(f *leaseFixture, id string) { f.node.endFault = errTestDial }, http.StatusServiceUnavailable, "active"},
		{"node server error keeps the lease", func(f *leaseFixture, id string) {
			f.node.endFault = &NodeStatusError{Status: 500, Message: "boom"}
		}, http.StatusServiceUnavailable, "active"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			id := f.createActive("k", 1)
			if test.setup != nil {
				test.setup(f, id)
			}
			recorder := f.do(http.MethodDelete, "/api/leases/"+id, "")
			wantStatus(t, recorder, test.status, map[bool]string{true: "node_unavailable"}[test.status == 503])
			got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
			if got["state"] != test.wantState {
				t.Fatalf("state = %v, want %s", got["state"], test.wantState)
			}
		})
	}
}

func TestEndPendingLeaseReleasesIt(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error { return context.DeadlineExceeded }
	pending := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusAccepted, "")
	id := pending["lease_id"].(string)
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+id, ""), http.StatusNoContent, "")
	got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if got["state"] != "released" {
		t.Fatalf("lease = %v", got)
	}
}

func TestAddWorkload(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	path := "/api/leases/" + id + "/workloads"
	first := wantStatus(t, f.do(http.MethodPost, path, `{"runtime":"docker","container":"inx-a"}`), http.StatusCreated, "")
	if first["runtime"] != "docker" || first["container"] != "inx-a" || first["container_id"] != nil || first["owner"] != nil || first["workload_id"] == "" {
		t.Fatalf("workload = %v", first)
	}
	same := wantStatus(t, f.do(http.MethodPost, path, `{"runtime":"docker","container":"inx-a"}`), http.StatusOK, "")
	if same["workload_id"] != first["workload_id"] {
		t.Fatalf("same workload = %v, want id %v", same, first["workload_id"])
	}
	rootless := wantStatus(t, f.do(http.MethodPost, path, `{"runtime":"podman","container":"web","owner":"bob"}`), http.StatusCreated, "")
	if rootless["owner"] != "bob" || rootless["container_id"] != "cid_web" {
		t.Fatalf("rootless workload = %v", rootless)
	}
	stored := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+id, ""), http.StatusOK, "")
	if len(stored["workloads"].([]any)) != 2 {
		t.Fatalf("stored workloads = %v", stored["workloads"])
	}
}

func TestAddWorkloadErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(f *leaseFixture, id string)
		body    string
		status  int
		code    string
		headers map[string]string
	}{
		{"unknown runtime", nil, `{"runtime":"lxc","container":"c"}`, 400, "invalid_request", nil},
		{"owner with docker", nil, `{"runtime":"docker","container":"c","owner":"bob"}`, 400, "invalid_request", nil},
		{"unknown field", nil, `{"runtime":"docker","container":"c","x":1}`, 400, "invalid_request", nil},
		{"fifth workload", func(f *leaseFixture, id string) {
			for i := range 4 {
				f.do(http.MethodPost, "/api/leases/"+id+"/workloads", fmt.Sprintf(`{"runtime":"docker","container":"c%d"}`, i))
			}
		}, `{"runtime":"docker","container":"c9"}`, 409, "workload_limit", nil},
		{"container not found", nil, `{"runtime":"podman","container":"c","owner":"ghost"}`, 422, "container_not_found", nil},
		{"lookup busy", nil, `{"runtime":"podman","container":"c","owner":"busy"}`, 503, "lookup_busy", map[string]string{"Retry-After": "3"}},
		{"ended lease", func(f *leaseFixture, id string) { f.do(http.MethodDelete, "/api/leases/"+id, "") }, `{"runtime":"docker","container":"c"}`, 410, "lease_ended", nil},
		{"node unreachable", func(f *leaseFixture, id string) { f.node.workloadFault = errTestDial }, `{"runtime":"docker","container":"c"}`, 503, "node_unavailable", nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			id := f.createActive("k", 1)
			if test.setup != nil {
				test.setup(f, id)
			}
			recorder := f.do(http.MethodPost, "/api/leases/"+id+"/workloads", test.body)
			wantStatus(t, recorder, test.status, test.code)
			for header, want := range test.headers {
				if got := recorder.Header().Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
		})
	}
}

func TestAddWorkloadToLeaseTheNodeEndedRecordsItsReason(t *testing.T) {
	f := newLeaseFixture(t)
	id := f.createActive("k", 1)
	f.node.endOnNode(id, model.LeaseEndReleased)
	got := wantStatus(t, f.do(http.MethodPost, "/api/leases/"+id+"/workloads", `{"runtime":"docker","container":"c"}`), http.StatusGone, "lease_ended")
	if got["state"] != "released" || got["end_reason"] != "released" {
		t.Fatalf("body = %v", got)
	}
	if row := f.row(id); row.State != "released" || row.EndReason != "released" {
		t.Fatalf("stored lease = %s (%s)", row.State, row.EndReason)
	}
}

func TestAddWorkloadToPendingLease(t *testing.T) {
	f := newLeaseFixture(t)
	f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error { return context.DeadlineExceeded }
	pending := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 1)), http.StatusAccepted, "")
	wantStatus(t, f.do(http.MethodPost, "/api/leases/"+pending["lease_id"].(string)+"/workloads", `{"runtime":"docker","container":"c"}`), http.StatusConflict, "lease_pending")
}

func TestLeaseNotFoundForUnknownAndForeignLeases(t *testing.T) {
	f := newLeaseFixture(t)
	if _, err := f.server.Users.CreateService("other", []string{f.nodeA}, 4); err != nil {
		t.Fatal(err)
	}
	otherToken := f.serviceToken("other", accessTokenScopeLeasesRead, accessTokenScopeLeasesWrite)
	foreign := f.createActive("k", 1)
	calls := []struct{ method, path, body string }{
		{http.MethodGet, "/api/leases/lse_nope", ""},
		{http.MethodDelete, "/api/leases/lse_nope", ""},
		{http.MethodPost, "/api/leases/lse_nope/renew", `{"ttl_seconds":600}`},
		{http.MethodPost, "/api/leases/lse_nope/workloads", `{"runtime":"docker","container":"c"}`},
		{http.MethodGet, "/api/leases/" + foreign, ""},
		{http.MethodDelete, "/api/leases/" + foreign, ""},
		{http.MethodPost, "/api/leases/" + foreign + "/renew", `{"ttl_seconds":600}`},
		{http.MethodPost, "/api/leases/" + foreign + "/workloads", `{"runtime":"docker","container":"c"}`},
	}
	for _, call := range calls {
		t.Run(call.method+" "+call.path, func(t *testing.T) {
			wantStatus(t, f.call(call.method, call.path, call.body, otherToken), http.StatusNotFound, "lease_not_found")
		})
	}
	if got := wantStatus(t, f.do(http.MethodGet, "/api/leases/"+foreign, ""), http.StatusOK, ""); got["state"] != "active" {
		t.Fatalf("another account changed the lease: %v", got)
	}
	list := wantStatus(t, f.call(http.MethodGet, "/api/leases", "", otherToken), http.StatusOK, "")
	if len(list["leases"].([]any)) != 0 {
		t.Fatalf("an account listed another's leases: %v", list)
	}
}

func TestListLeasesFiltersAndPages(t *testing.T) {
	f := newLeaseFixture(t)
	if _, err := f.server.Users.UpdateService("svc", ServiceAccountPatch{GPUQuota: ptrTo(100), AllowedNodes: &[]string{f.nodeA, f.nodeB}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range 5 {
		f.advance(time.Second)
		ids = append(ids, f.createActive(fmt.Sprintf("k%d", i), 1))
	}
	wantStatus(t, f.do(http.MethodDelete, "/api/leases/"+ids[1], ""), http.StatusNoContent, "")
	listIDs := func(query string) []string {
		got := wantStatus(t, f.do(http.MethodGet, "/api/leases"+query, ""), http.StatusOK, "")
		var out []string
		for _, item := range got["leases"].([]any) {
			out = append(out, item.(map[string]any)["lease_id"].(string))
		}
		return out
	}
	if got := listIDs(""); fmt.Sprint(got) != fmt.Sprint([]string{ids[4], ids[3], ids[2], ids[0]}) {
		t.Fatalf("default list = %v", got)
	}
	if got := listIDs("?state=released"); fmt.Sprint(got) != fmt.Sprint([]string{ids[1]}) {
		t.Fatalf("released = %v", got)
	}
	if got := listIDs("?idempotency_key=k2"); fmt.Sprint(got) != fmt.Sprint([]string{ids[2]}) {
		t.Fatalf("by key = %v", got)
	}
	if got := listIDs("?node=" + f.nodeB); len(got) != 0 {
		t.Fatalf("other node = %v", got)
	}
	page := wantStatus(t, f.do(http.MethodGet, "/api/leases?limit=3&state=pending,active,released", ""), http.StatusOK, "")
	cursor, _ := page["next_cursor"].(string)
	if len(page["leases"].([]any)) != 3 || cursor == "" {
		t.Fatalf("first page = %v", page)
	}
	next := wantStatus(t, f.do(http.MethodGet, "/api/leases?limit=3&state=pending,active,released&cursor="+cursor, ""), http.StatusOK, "")
	if len(next["leases"].([]any)) != 2 || next["next_cursor"] != nil {
		t.Fatalf("second page = %v", next)
	}
	for _, query := range []string{"?state=bogus", "?limit=0", "?limit=501", "?limit=x", "?cursor=!!"} {
		wantStatus(t, f.do(http.MethodGet, "/api/leases"+query, ""), http.StatusBadRequest, "invalid_request")
	}
	empty := wantStatus(t, f.do(http.MethodGet, "/api/leases?state=revoked", ""), http.StatusOK, "")
	if leases, ok := empty["leases"].([]any); !ok || len(leases) != 0 || empty["next_cursor"] != nil {
		t.Fatalf("empty list = %v", empty)
	}
}

func TestLeaseRateLimit(t *testing.T) {
	f := newLeaseFixture(t)
	f.server.leaseLimiter = newLeaseRateLimiter(3, time.Minute)
	for range 3 {
		wantStatus(t, f.do(http.MethodGet, "/api/leases", ""), http.StatusOK, "")
	}
	recorder := f.do(http.MethodGet, "/api/leases", "")
	wantStatus(t, recorder, http.StatusTooManyRequests, "rate_limited")
	if recorder.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	f.advance(time.Minute)
	wantStatus(t, f.do(http.MethodGet, "/api/leases", ""), http.StatusOK, "")
}

func TestLeaseRoutesRejectWrongMethodsAndPaths(t *testing.T) {
	f := newLeaseFixture(t)
	wantStatus(t, f.do(http.MethodPut, "/api/leases", `{}`), http.StatusMethodNotAllowed, "method_not_allowed")
	wantStatus(t, f.do(http.MethodGet, "/api/leases/lse_1/renew", ""), http.StatusMethodNotAllowed, "method_not_allowed")
	wantStatus(t, f.do(http.MethodGet, "/api/leases/lse_1/other", ""), http.StatusNotFound, "not_found")
}

func snapshotWithGPUs(n int) model.NodeSnapshot {
	snapshot := model.NodeSnapshot{}
	for i := range n {
		snapshot.GPUs = append(snapshot.GPUs, model.GPUSnapshot{ID: i})
	}
	return snapshot
}

func ptrTo[T any](v T) *T { return &v }

func TestNodeCreateRejectionsAsTheDaemonSendsThem(t *testing.T) {
	tests := []struct {
		name       string
		rejection  *NodeStatusError
		wantStatus int
		wantCode   string
		check      func(t *testing.T, body map[string]any)
	}{
		{
			name:       "insufficient_gpus with free omitted still reports free 0 and a null next_free_at",
			rejection:  &NodeStatusError{Status: http.StatusConflict, Message: "none free", Lease: &protocol.LeaseError{Code: protocol.LeaseCodeInsufficientGPUs, Error: "none free"}},
			wantStatus: http.StatusConflict, wantCode: "insufficient_gpus",
			check: func(t *testing.T, body map[string]any) {
				if body["requested"] != float64(2) || body["free"] != float64(0) {
					t.Fatalf("body = %v", body)
				}
				if value, present := body["next_free_at"]; !present || value != nil {
					t.Fatalf("next_free_at = %v (present=%v)", value, present)
				}
			},
		},
		{
			name:       "node invalid_request is a rejection",
			rejection:  &NodeStatusError{Status: http.StatusBadRequest, Message: "bad purpose", Lease: &protocol.LeaseError{Code: protocol.LeaseCodeInvalidRequest, Error: "bad purpose"}},
			wantStatus: http.StatusBadRequest, wantCode: "invalid_request",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			f.node.createFault = func(protocol.LeaseCreateArgs, *fakeLeaseNode) error {
				f.node.createFault = nil
				return test.rejection
			}
			body := wantStatus(t, f.do(http.MethodPost, "/api/leases", f.createBody("k", 2)), test.wantStatus, test.wantCode)
			if test.check != nil {
				test.check(t, body)
			}
			list := wantStatus(t, f.do(http.MethodGet, "/api/leases?state=pending,active", ""), http.StatusOK, "")
			if len(list["leases"].([]any)) != 0 {
				t.Fatalf("a refused create left a row: %v", list)
			}
			f.createActive("k", 2)
		})
	}
}
