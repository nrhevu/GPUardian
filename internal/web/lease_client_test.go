package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

// noLeaseNode gives a fake NodeAPI the lease methods it does not exercise.
type noLeaseNode struct{}

var errNoLeaseFake = errors.New("this fake node has no lease support")

func (noLeaseNode) CreateLease(context.Context, ServerRecord, protocol.LeaseCreateArgs) (model.NodeLease, error) {
	return model.NodeLease{}, errNoLeaseFake
}

func (noLeaseNode) RenewLease(context.Context, ServerRecord, protocol.LeaseRenewArgs) (model.NodeLease, error) {
	return model.NodeLease{}, errNoLeaseFake
}

func (noLeaseNode) EndLease(context.Context, ServerRecord, protocol.LeaseEndArgs) (model.NodeLease, error) {
	return model.NodeLease{}, errNoLeaseFake
}

func (noLeaseNode) AddLeaseWorkload(context.Context, ServerRecord, protocol.LeaseAddWorkloadArgs) (model.LeaseWorkload, error) {
	return model.LeaseWorkload{}, errNoLeaseFake
}

func (noLeaseNode) ListLeases(context.Context, ServerRecord) (model.NodeLeaseList, error) {
	return model.NodeLeaseList{}, errNoLeaseFake
}

func TestNodeClientLeaseEndpointsSendAndDecode(t *testing.T) {
	type seen struct {
		method, path string
		body         map[string]any
	}
	var got []seen
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := seen{method: r.Method, path: r.URL.Path}
		if r.Body != nil && r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&entry.body)
		}
		got = append(got, entry)
		if r.Header.Get("Authorization") != "Bearer rk_test" {
			http.Error(w, `{"error":"no"}`, http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/leases/workloads":
			_, _ = w.Write([]byte(`{"workload_id":"auth_1","runtime":"docker","container":"c","container_id":null,"owner":null,"created_at":"2026-12-10T08:00:00Z"}`))
		case "/api/v1/leases":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"leases":[{"lease_id":"lse_1","state":"active","gpus":[],"workloads":[]}]}`))
				return
			}
			fallthrough
		default:
			_, _ = w.Write([]byte(`{"lease_id":"lse_1","state":"active","gpus":[{"index":2,"uuid":null,"pci_bus_id":"0000:75:00.0","render_node":null,"numa_node":1,"vendor":"AMD","model":"M"}],"workloads":[]}`))
		}
	}))
	defer server.Close()
	clients := newNodeHTTPClients()
	defer clients.closeIdleConnections()
	client := NodeClient{Timeout: time.Second, clients: clients}
	record := testNodeRecord(server.URL)
	ctx := context.Background()

	created, err := client.CreateLease(ctx, record, protocol.LeaseCreateArgs{LeaseID: "lse_1", Holder: "svc", GPUCount: 1, TTLSeconds: 60, Purpose: "p"})
	if err != nil || created.LeaseID != "lse_1" || len(created.GPUs) != 1 || *created.GPUs[0].PCIBusID != "0000:75:00.0" || created.GPUs[0].UUID != nil {
		t.Fatalf("create = %+v, %v", created, err)
	}
	if _, err := client.RenewLease(ctx, record, protocol.LeaseRenewArgs{LeaseID: "lse_1", TTLSeconds: 120}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.EndLease(ctx, record, protocol.LeaseEndArgs{LeaseID: "lse_1", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	workload, err := client.AddLeaseWorkload(ctx, record, protocol.LeaseAddWorkloadArgs{LeaseID: "lse_1", LeaseWorkloadSpec: protocol.LeaseWorkloadSpec{Runtime: "docker", Container: "c"}})
	if err != nil || workload.WorkloadID != "auth_1" {
		t.Fatalf("add workload = %+v, %v", workload, err)
	}
	list, err := client.ListLeases(ctx, record)
	if err != nil || len(list.Leases) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	want := []seen{
		{method: "POST", path: "/api/v1/leases", body: map[string]any{"lease_id": "lse_1", "holder": "svc", "gpu_count": float64(1), "ttl_seconds": float64(60), "purpose": "p"}},
		{method: "POST", path: "/api/v1/leases/renew", body: map[string]any{"lease_id": "lse_1", "ttl_seconds": float64(120)}},
		{method: "POST", path: "/api/v1/leases/end", body: map[string]any{"lease_id": "lse_1", "reason": "released"}},
		{method: "POST", path: "/api/v1/leases/workloads", body: map[string]any{"lease_id": "lse_1", "runtime": "docker", "container": "c"}},
		{method: "GET", path: "/api/v1/leases"},
	}
	if len(got) != len(want) {
		t.Fatalf("node saw %d requests, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		wantBody, _ := json.Marshal(want[i].body)
		gotBody, _ := json.Marshal(got[i].body)
		if got[i].method != want[i].method || got[i].path != want[i].path || string(gotBody) != string(wantBody) {
			t.Errorf("request %d = %s %s %s, want %s %s %s", i, got[i].method, got[i].path, gotBody, want[i].method, want[i].path, wantBody)
		}
	}
}

func TestNodeClientLeaseErrorsCarryStatusBodyAndRetryAfter(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		header     string
		body       string
		wantCode   string
		wantRetry  time.Duration
		wantFields func(*protocol.LeaseError) bool
	}{
		{name: "insufficient gpus", status: 409, body: `{"error":"only 2 free","code":"insufficient_gpus","requested":4,"free":2,"next_free_at":"2026-12-10T09:00:00Z"}`,
			wantCode: "insufficient_gpus", wantFields: func(e *protocol.LeaseError) bool { return e.Requested == 4 && e.Free == 2 && e.NextFreeAt != nil }},
		{name: "lookup busy", status: 503, header: "7", body: `{"error":"busy","code":"lookup_busy"}`, wantCode: "lookup_busy", wantRetry: 7 * time.Second},
		{name: "lease ended", status: 410, body: `{"error":"gone","code":"lease_ended","state":"expired","end_reason":"expired"}`, wantCode: "lease_ended",
			wantFields: func(e *protocol.LeaseError) bool { return e.State == "expired" && e.EndReason == "expired" }},
		{name: "plain error has no lease body", status: 500, body: `{"error":"boom"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if test.header != "" {
					w.Header().Set("Retry-After", test.header)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			clients := newNodeHTTPClients()
			defer clients.closeIdleConnections()
			_, err := NodeClient{Timeout: time.Second, clients: clients}.RenewLease(context.Background(), testNodeRecord(server.URL), protocol.LeaseRenewArgs{LeaseID: "lse_1", TTLSeconds: 60})
			var statusErr *NodeStatusError
			if !errors.As(err, &statusErr) || statusErr.Status != test.status || statusErr.RetryAfter != test.wantRetry {
				t.Fatalf("err = %#v", err)
			}
			if test.wantCode == "" {
				if statusErr.Lease != nil {
					t.Fatalf("lease error = %+v, want none", statusErr.Lease)
				}
				return
			}
			if statusErr.Lease == nil || statusErr.Lease.Code != test.wantCode || (test.wantFields != nil && !test.wantFields(statusErr.Lease)) {
				t.Fatalf("lease error = %+v", statusErr.Lease)
			}
			if NodeNotReached(err) {
				t.Fatal("an answer from the node counted as not reached")
			}
		})
	}
}

func TestNodeClientTellsUnreachableFromSentButSilent(t *testing.T) {
	release := make(chan struct{})
	silent := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer silent.Close()
	defer close(release)
	closed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedRecord := testNodeRecord(closed.URL)
	closed.Close()
	clients := newNodeHTTPClients()
	defer clients.closeIdleConnections()
	client := NodeClient{Timeout: 100 * time.Millisecond, clients: clients}
	args := protocol.LeaseRenewArgs{LeaseID: "lse_1", TTLSeconds: 60}

	_, err := client.RenewLease(context.Background(), closedRecord, args)
	if err == nil || !NodeNotReached(err) {
		t.Fatalf("connection refused = %v, want not reached", err)
	}
	_, err = client.RenewLease(context.Background(), testNodeRecord(silent.URL), args)
	if !errors.Is(err, context.DeadlineExceeded) || NodeNotReached(err) {
		t.Fatalf("silent node = %v, want a timeout that is not 'not reached'", err)
	}
	_, err = client.RenewLease(context.Background(), ServerRecord{Name: "bad", Endpoint: "ftp://x"}, args)
	if !NodeNotReached(err) {
		t.Fatalf("unusable endpoint = %v, want not reached", err)
	}
}

func TestNodeClientCreateLeaseWaitsLongerThanOtherCalls(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"lease_id":"lse_1","state":"active"}`))
	}))
	defer server.Close()
	clients := newNodeHTTPClients()
	defer clients.closeIdleConnections()
	client := NodeClient{Timeout: 100 * time.Millisecond, clients: clients}
	record := testNodeRecord(server.URL)
	if _, err := client.RenewLease(context.Background(), record, protocol.LeaseRenewArgs{LeaseID: "lse_1", TTLSeconds: 60}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("renew with the short client timeout = %v, want a timeout", err)
	}
	if lease, err := client.CreateLease(context.Background(), record, protocol.LeaseCreateArgs{LeaseID: "lse_1", GPUCount: 1, TTLSeconds: 60, Purpose: "p"}); err != nil || lease.LeaseID != "lse_1" {
		t.Fatalf("create = %+v, %v; it should have its own 8 s limit", lease, err)
	}
}
