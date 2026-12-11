package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
)

func TestCapacityModelsCountsByTheFreeRule(t *testing.T) {
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	live := func(id int, vendor, name string) model.GPUSnapshot {
		used := uint64(1 << 20)
		return model.GPUSnapshot{ID: id, Vendor: vendor, Model: name, MemoryUsedBytes: &used}
	}
	reservation := func(gpu int, start, end time.Duration) model.ReservationView {
		return model.ReservationView{ID: "r", GPU: gpu, Holder: "bob", StartsAt: now.Add(start), CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(end), Active: true}
	}
	tests := []struct {
		name         string
		mutate       func(s *model.NodeSnapshot)
		wantTotal    int
		wantHealthy  int
		wantFree     int
		wantNextRes  *time.Duration
		extraGPUs    int
		wantModelRow int
	}{
		{name: "all idle", wantTotal: 4, wantHealthy: 4, wantFree: 4},
		{
			name: "a process holding memory makes a GPU busy",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 4096}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a process with unknown memory makes a GPU busy",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytesUnknown: true}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a context with zero bytes does not make a GPU busy",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Processes = []model.GPUProcess{{GPU: 0, PID: 10}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 4,
		},
		{
			name: "a process under a PID bypass does not count",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 4096}}
				s.Bypasses = []model.BypassRule{{ID: "b", Type: model.BypassPID, PID: 10, ExpiresAt: now.Add(time.Hour)}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 4,
		},
		{
			name: "an expired or revoked bypass does not cover",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 4096}}
				s.GPUs[1].Processes = []model.GPUProcess{{GPU: 1, PID: 11, MemBytes: 4096}}
				s.Bypasses = []model.BypassRule{
					{ID: "b1", Type: model.BypassPID, PID: 10, ExpiresAt: now.Add(-time.Minute)},
					{ID: "b2", Type: model.BypassPID, PID: 11, ExpiresAt: now.Add(time.Hour), Revoked: true},
				}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 2,
		},
		{
			name: "a reservation overlapping the window reserves the GPU",
			mutate: func(s *model.NodeSnapshot) {
				s.Reservations = []model.ReservationView{reservation(1, -time.Hour, time.Hour)}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a reservation starting inside the window reserves the GPU",
			mutate: func(s *model.NodeSnapshot) {
				s.Reservations = []model.ReservationView{reservation(1, 30*time.Second, time.Hour)}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a later reservation leaves the GPU free and sets next_reservation_at",
			mutate: func(s *model.NodeSnapshot) {
				s.Reservations = []model.ReservationView{reservation(1, time.Hour, 2*time.Hour), reservation(2, 30*time.Minute, time.Hour)}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 4, wantNextRes: durationPtr(30 * time.Minute),
		},
		{
			name: "next_reservation_at ignores GPUs that are not free",
			mutate: func(s *model.NodeSnapshot) {
				s.Reservations = []model.ReservationView{reservation(1, 10*time.Minute, time.Hour), reservation(1, -time.Hour, time.Hour), reservation(2, 40*time.Minute, time.Hour)}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3, wantNextRes: durationPtr(40 * time.Minute),
		},
		{
			name: "past and revoked reservations are ignored",
			mutate: func(s *model.NodeSnapshot) {
				past := reservation(1, -2*time.Hour, -time.Hour)
				revoked := reservation(2, -time.Hour, time.Hour)
				revoked.Revoked = true
				s.Reservations = []model.ReservationView{past, revoked}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 4,
		},
		{
			name: "the per-GPU reservation field counts too",
			mutate: func(s *model.NodeSnapshot) {
				view := reservation(0, -time.Hour, time.Hour)
				s.GPUs[3].Reservation = &view
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a claim takes the GPU",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].Claim = &model.SoftClaimView{ID: "c", GPU: 0, Holder: "bob"}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a soft claim takes the GPU",
			mutate: func(s *model.NodeSnapshot) {
				s.SoftClaims = []model.SoftClaimView{{ID: "c", GPU: 2, Holder: "bob"}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
		{
			name: "a GPU without a live reading is not healthy and not free",
			mutate: func(s *model.NodeSnapshot) {
				s.GPUs[0].MemoryUsedBytes = nil
			},
			wantTotal: 4, wantHealthy: 3, wantFree: 3,
		},
		{
			name: "a utilization reading alone is live",
			mutate: func(s *model.NodeSnapshot) {
				util := 0.0
				s.GPUs[0].MemoryUsedBytes = nil
				s.GPUs[0].UtilizationPct = &util
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 4,
		},
		{
			name: "an active legacy lease takes the GPU",
			mutate: func(s *model.NodeSnapshot) {
				s.Leases = []model.Lease{{ID: "l", GPU: 1, Active: true, ExpiresAt: now.Add(time.Hour)}}
			},
			wantTotal: 4, wantHealthy: 4, wantFree: 3,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := model.NodeSnapshot{Now: now}
			for i := range 4 {
				snapshot.GPUs = append(snapshot.GPUs, live(i, "AMD", "MI350X"))
			}
			if test.mutate != nil {
				test.mutate(&snapshot)
			}
			models := capacityModels(snapshot, now)
			if len(models) != 1 {
				t.Fatalf("models = %+v", models)
			}
			got := models[0]
			if got.Vendor != "AMD" || got.Model != "MI350X" || got.Total != test.wantTotal || got.Healthy != test.wantHealthy || got.Free != test.wantFree {
				t.Fatalf("model = %+v, want total %d healthy %d free %d", got, test.wantTotal, test.wantHealthy, test.wantFree)
			}
			switch {
			case test.wantNextRes == nil && got.NextReservationAt != nil:
				t.Fatalf("next_reservation_at = %v, want none", time.Time(*got.NextReservationAt))
			case test.wantNextRes != nil && (got.NextReservationAt == nil || !time.Time(*got.NextReservationAt).Equal(now.Add(*test.wantNextRes))):
				t.Fatalf("next_reservation_at = %v, want %v", got.NextReservationAt, now.Add(*test.wantNextRes))
			}
		})
	}
}

func durationPtr(d time.Duration) *time.Duration { return &d }

func TestCapacityModelsGroupsByVendorAndModel(t *testing.T) {
	now := time.Now().UTC()
	used := uint64(1)
	snapshot := model.NodeSnapshot{Now: now, GPUs: []model.GPUSnapshot{
		{ID: 0, Vendor: "NVIDIA", Model: "H100", MemoryUsedBytes: &used},
		{ID: 1, Vendor: "AMD", Model: "MI355X", MemoryUsedBytes: &used},
		{ID: 2, Vendor: "AMD", Model: "MI350X", MemoryUsedBytes: &used},
		// The amd-smi provider reports the vendor in lower case.
		{ID: 3, Vendor: "amd", Model: "MI350X"},
	}}
	models := capacityModels(snapshot, now)
	var got []string
	for _, m := range models {
		got = append(got, m.Vendor+"/"+m.Model)
	}
	if strings.Join(got, ",") != "AMD/MI350X,AMD/MI355X,NVIDIA/H100" {
		t.Fatalf("models = %v", got)
	}
	if models[0].Total != 2 || models[0].Healthy != 1 || models[0].Free != 1 {
		t.Fatalf("MI350X = %+v", models[0])
	}
}

func TestCapacityEndpoint(t *testing.T) {
	f := newLeaseFixture(t)
	used := uint64(1)
	idle := func(id int) model.GPUSnapshot {
		return model.GPUSnapshot{ID: id, Vendor: "AMD", Model: "MI350X", MemoryUsedBytes: &used}
	}
	busy := idle(1)
	busy.Processes = []model.GPUProcess{{GPU: 1, PID: 4242, Name: "secret-training-job", MemBytes: 1 << 30}}
	f.node.authzNodeClient.snapshot = model.NodeSnapshot{
		Now: f.clock, DryRun: false, GPUs: []model.GPUSnapshot{idle(0), busy, idle(2)},
		Reservations: []model.ReservationView{{ID: "r1", GPU: 2, Holder: "bob", Purpose: "private purpose", StartsAt: f.clock.Add(time.Hour), ExpiresAt: f.clock.Add(2 * time.Hour), Active: true}},
	}
	recorder := f.do(http.MethodGet, "/api/capacity", "")
	body := wantStatus(t, recorder, http.StatusOK, "")
	for _, secret := range []string{"4242", "secret-training-job", "private purpose", "bob", "pid", "processes"} {
		if strings.Contains(recorder.Body.String(), secret) {
			t.Fatalf("capacity leaks %q: %s", secret, recorder.Body.String())
		}
	}
	nodes := body["nodes"].([]any)
	if len(nodes) != 1 {
		t.Fatalf("nodes = %v", nodes)
	}
	node := nodes[0].(map[string]any)
	if node["node"] != f.nodeA || node["node_name"] != "node-a" || node["online"] != true || node["enforcing"] != true || node["leases_supported"] != true ||
		node["snapshot_at"] != "2026-12-10T08:00:00Z" {
		t.Fatalf("node = %v", node)
	}
	models := node["models"].([]any)
	row := models[0].(map[string]any)
	if len(models) != 1 || row["vendor"] != "AMD" || row["model"] != "MI350X" || row["total"] != float64(3) || row["healthy"] != float64(3) ||
		row["free"] != float64(2) || row["next_reservation_at"] != "2026-12-10T09:00:00Z" {
		t.Fatalf("models = %v", models)
	}
}

func TestCapacityEndpointReportsNodeStates(t *testing.T) {
	tests := []struct {
		name            string
		setup           func(f *leaseFixture)
		wantOnline      bool
		wantEnforcing   bool
		wantSupported   bool
		wantModelsEmpty bool
	}{
		{"dry run is not enforcing", func(f *leaseFixture) { f.node.authzNodeClient.snapshot.DryRun = true }, true, false, true, false},
		{"no lease_v1", func(f *leaseFixture) { f.node.capabilities = []string{"telemetry_wait_v1"} }, true, true, false, false},
		{"archived node is offline", func(f *leaseFixture) {
			if _, err := f.server.Registry.SetArchived(f.nodeA, true); err != nil {
				f.t.Fatal(err)
			}
		}, false, false, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			used := uint64(1)
			f.node.authzNodeClient.snapshot = model.NodeSnapshot{Now: f.clock, GPUs: []model.GPUSnapshot{{ID: 0, Vendor: "AMD", Model: "M", MemoryUsedBytes: &used}}}
			test.setup(f)
			f.server.clearFleetCache()
			body := wantStatus(t, f.do(http.MethodGet, "/api/capacity", ""), http.StatusOK, "")
			node := body["nodes"].([]any)[0].(map[string]any)
			if node["online"] != test.wantOnline || node["enforcing"] != test.wantEnforcing || node["leases_supported"] != test.wantSupported {
				t.Fatalf("node = %v", node)
			}
			if models := node["models"].([]any); (len(models) == 0) != test.wantModelsEmpty {
				t.Fatalf("models = %v", models)
			}
		})
	}
}

func TestCapacityEndpointScopesToAllowedNodes(t *testing.T) {
	f := newLeaseFixture(t)
	body := wantStatus(t, f.do(http.MethodGet, "/api/capacity", ""), http.StatusOK, "")
	if nodes := body["nodes"].([]any); len(nodes) != 1 || nodes[0].(map[string]any)["node"] != f.nodeA {
		t.Fatalf("nodes = %v", nodes)
	}
	wantStatus(t, f.do(http.MethodGet, "/api/capacity?node="+f.nodeA, ""), http.StatusOK, "")
	wantStatus(t, f.do(http.MethodGet, "/api/capacity?node="+f.nodeB, ""), http.StatusForbidden, "node_not_allowed")
	wantStatus(t, f.do(http.MethodPost, "/api/capacity", `{}`), http.StatusMethodNotAllowed, "method_not_allowed")
}

func TestFleetSnapshotShowsLeaseRefURLs(t *testing.T) {
	f := newLeaseFixture(t)
	body := `{"node":"` + f.nodeA + `","gpu_count":1,"ttl_seconds":600,"purpose":"run","ref_url":"https://inx.example/runs/7","idempotency_key":"k"}`
	id := wantStatus(t, f.do(http.MethodPost, "/api/leases", body), http.StatusCreated, "")["lease_id"].(string)
	f.createActive("no-ref", 1)
	used := uint64(1)
	f.node.authzNodeClient.snapshot = model.NodeSnapshot{
		Now: f.clock, GPUs: []model.GPUSnapshot{{ID: 0, Vendor: "AMD", Model: "M", MemoryUsedBytes: &used}},
		Reservations: []model.ReservationView{
			{ID: "r1", GPU: 0, LeaseID: id, Holder: "svc", ExpiresAt: f.clock.Add(time.Hour), Active: true},
			{ID: "r2", GPU: 1, LeaseID: "lse_unknown", Holder: "svc", ExpiresAt: f.clock.Add(time.Hour), Active: true},
			{ID: "r3", GPU: 2, Holder: "bob", ExpiresAt: f.clock.Add(time.Hour), Active: true},
		},
	}
	f.server.clearFleetCache()
	for _, cookie := range []*http.Cookie{f.adminCookie(), testSessionCookie(t, f.server, "alice", RoleUser)} {
		recorder := requestJSON(f.handler, http.MethodGet, "/api/fleet/snapshot?compact=1", "", cookie)
		var fleet struct {
			Servers []struct {
				LeaseRefs map[string]string `json:"lease_refs"`
			} `json:"servers"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &fleet); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("fleet = %d %s %v", recorder.Code, recorder.Body.String(), err)
		}
		var refs map[string]string
		for _, server := range fleet.Servers {
			if server.LeaseRefs != nil {
				refs = server.LeaseRefs
			}
		}
		if len(refs) != 1 || refs[id] != "https://inx.example/runs/7" {
			t.Fatalf("lease_refs = %v", refs)
		}
	}
	if cached, _ := f.server.cachedFleetSnapshot(t.Context()); cached.Servers[0].LeaseRefs != nil {
		t.Fatal("the shared fleet cache was modified")
	}
}
