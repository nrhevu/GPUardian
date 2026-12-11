package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuardian/internal/config"
	"gpuardian/internal/history"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	"gpuardian/internal/telemetry"
)

var errTestDial = &nodeNotReachedError{errors.New("dial tcp 10.0.0.1:8192: connect: connection refused")}

// fakeLeaseNode is a node daemon that keeps leases in memory and deduplicates
// creates on the lease ID, as the real daemon does.
type fakeLeaseNode struct {
	*authzNodeClient

	mu           sync.Mutex
	now          time.Time
	capabilities []string
	free         int
	nextIndex    int
	leases       map[string]*model.NodeLease
	// tookGPUs counts creates that took GPUs, as opposed to deduplicated ones.
	tookGPUs      int
	createCalls   int
	listCalls     int
	endCalls      []protocol.LeaseEndArgs
	createFault   func(args protocol.LeaseCreateArgs, fake *fakeLeaseNode) error
	renewFault    error
	endFault      error
	workloadFault error
	listFault     error
	infoFault     error
	nextFreeAt    *time.Time
}

func newFakeLeaseNode(now time.Time, free int) *fakeLeaseNode {
	return &fakeLeaseNode{
		authzNodeClient: &authzNodeClient{snapshot: model.NodeSnapshot{Now: now}},
		now:             now,
		free:            free,
		capabilities:    []string{telemetry.CapabilityLease, telemetry.CapabilityTelemetryWait},
		leases:          make(map[string]*model.NodeLease),
	}
}

func (f *fakeLeaseNode) Info(context.Context, ServerRecord) (telemetry.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.infoFault != nil {
		return telemetry.Info{}, f.infoFault
	}
	return telemetry.Info{NodeID: "node-1", Capabilities: append([]string(nil), f.capabilities...)}, nil
}

func (f *fakeLeaseNode) Telemetry(context.Context, ServerRecord, string, int, time.Duration) (telemetry.Page, error) {
	return telemetry.Page{}, nil
}

func leaseRejection(status int, rejection protocol.LeaseError) error {
	return &NodeStatusError{Server: "node-a", Status: status, Message: rejection.Error, Lease: &rejection}
}

// leaseEndedRejection is the body internal/daemon/lease.go leaseEnded sends:
// the node's own state, "ended", with the reason in end_reason.
func leaseEndedRejection(lease *model.NodeLease) error {
	return leaseRejection(http.StatusGone, protocol.LeaseError{
		Error: "lease " + lease.LeaseID + " has ended: " + lease.EndReason, Code: protocol.LeaseCodeLeaseEnded,
		State: model.NodeLeaseEnded, EndReason: lease.EndReason,
	})
}

func (f *fakeLeaseNode) CreateLease(_ context.Context, _ ServerRecord, args protocol.LeaseCreateArgs) (model.NodeLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if existing, ok := f.leases[args.LeaseID]; ok {
		return *existing, nil
	}
	if f.createFault != nil {
		if err := f.createFault(args, f); err != nil {
			return model.NodeLease{}, err
		}
	}
	if args.GPUCount > f.free {
		return model.NodeLease{}, leaseRejection(http.StatusConflict, protocol.LeaseError{
			Error: fmt.Sprintf("only %d of %d requested GPUs are free", f.free, args.GPUCount), Code: protocol.LeaseCodeInsufficientGPUs,
			Requested: args.GPUCount, Free: f.free, NextFreeAt: f.nextFreeAt,
		})
	}
	f.tookGPUs++
	lease := &model.NodeLease{
		LeaseID: args.LeaseID, GroupID: "grp_" + args.LeaseID, Holder: args.Holder, State: model.NodeLeaseActive,
		CreatedAt: f.now, ExpiresAt: f.now.Add(time.Duration(args.TTLSeconds) * time.Second),
	}
	for range args.GPUCount {
		index := f.nextIndex
		f.nextIndex++
		lease.GPUs = append(lease.GPUs, model.LeaseGPU{Index: index, Vendor: "AMD", Model: "MI350X"})
		f.free--
	}
	for i, spec := range args.Workloads {
		lease.Workloads = append(lease.Workloads, model.LeaseWorkload{
			WorkloadID: fmt.Sprintf("auth_%s_%d", args.LeaseID, i), Runtime: spec.Runtime, Container: spec.Container, CreatedAt: f.now,
		})
	}
	f.leases[args.LeaseID] = lease
	return *lease, nil
}

func (f *fakeLeaseNode) RenewLease(_ context.Context, _ ServerRecord, args protocol.LeaseRenewArgs) (model.NodeLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renewFault != nil {
		return model.NodeLease{}, f.renewFault
	}
	lease, ok := f.leases[args.LeaseID]
	if !ok {
		return model.NodeLease{}, leaseRejection(http.StatusNotFound, protocol.LeaseError{Error: "unknown lease", Code: protocol.LeaseCodeLeaseNotFound})
	}
	if lease.State == model.NodeLeaseEnded {
		return model.NodeLease{}, leaseEndedRejection(lease)
	}
	if renewed := f.now.Add(time.Duration(args.TTLSeconds) * time.Second); renewed.After(lease.ExpiresAt) {
		lease.ExpiresAt = renewed
	}
	return *lease, nil
}

func (f *fakeLeaseNode) EndLease(_ context.Context, _ ServerRecord, args protocol.LeaseEndArgs) (model.NodeLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endCalls = append(f.endCalls, args)
	if f.endFault != nil {
		return model.NodeLease{}, f.endFault
	}
	lease, ok := f.leases[args.LeaseID]
	if !ok {
		return model.NodeLease{}, leaseRejection(http.StatusNotFound, protocol.LeaseError{Error: "unknown lease", Code: protocol.LeaseCodeLeaseNotFound})
	}
	f.endLocked(lease, args.Reason)
	return *lease, nil
}

func (f *fakeLeaseNode) endLocked(lease *model.NodeLease, reason string) {
	if lease.State == model.NodeLeaseEnded {
		return
	}
	lease.State, lease.EndReason = model.NodeLeaseEnded, reason
	ended := f.now
	lease.EndedAt = &ended
	f.free += len(lease.GPUs)
}

// endOnNode ends a lease the way the node itself would: an expiry or an admin revoke.
func (f *fakeLeaseNode) endOnNode(id, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endLocked(f.leases[id], reason)
}

func (f *fakeLeaseNode) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.leases, id)
}

func (f *fakeLeaseNode) AddLeaseWorkload(_ context.Context, _ ServerRecord, args protocol.LeaseAddWorkloadArgs) (model.LeaseWorkload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.workloadFault != nil {
		return model.LeaseWorkload{}, f.workloadFault
	}
	lease, ok := f.leases[args.LeaseID]
	if !ok {
		return model.LeaseWorkload{}, leaseRejection(http.StatusNotFound, protocol.LeaseError{Error: "unknown lease", Code: protocol.LeaseCodeLeaseNotFound})
	}
	if lease.State == model.NodeLeaseEnded {
		return model.LeaseWorkload{}, leaseEndedRejection(lease)
	}
	for _, existing := range lease.Workloads {
		if existing.Runtime == args.Runtime && existing.Container == args.Container {
			return existing, nil
		}
	}
	if len(lease.Workloads) >= 4 {
		return model.LeaseWorkload{}, leaseRejection(http.StatusConflict, protocol.LeaseError{Error: "four workloads already", Code: protocol.LeaseCodeWorkloadLimit})
	}
	switch args.Owner {
	case "ghost":
		return model.LeaseWorkload{}, leaseRejection(http.StatusUnprocessableEntity, protocol.LeaseError{Error: "no such container", Code: protocol.LeaseCodeContainerNotFound})
	case "busy":
		err := leaseRejection(http.StatusServiceUnavailable, protocol.LeaseError{Error: "lookup running", Code: protocol.LeaseCodeLookupBusy})
		err.(*NodeStatusError).RetryAfter = 3 * time.Second
		return model.LeaseWorkload{}, err
	}
	workload := model.LeaseWorkload{
		WorkloadID: fmt.Sprintf("auth_%s_%d", args.LeaseID, len(lease.Workloads)), Runtime: args.Runtime, Container: args.Container, CreatedAt: f.now,
	}
	if args.Owner != "" {
		owner, containerID := args.Owner, "cid_"+args.Container
		workload.Owner, workload.ContainerID = &owner, &containerID
	}
	lease.Workloads = append(lease.Workloads, workload)
	return workload, nil
}

func (f *fakeLeaseNode) ListLeases(context.Context, ServerRecord) (model.NodeLeaseList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listFault != nil {
		return model.NodeLeaseList{}, f.listFault
	}
	list := model.NodeLeaseList{Leases: []model.NodeLease{}}
	for _, lease := range f.leases {
		list.Leases = append(list.Leases, *lease)
	}
	return list, nil
}

func (f *fakeLeaseNode) active() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, lease := range f.leases {
		if lease.State == model.NodeLeaseActive {
			count++
		}
	}
	return count
}

// leaseFixture is a gateway with one service account, "svc", allowed on node A
// with a quota of 4, and a node B it may not use.
type leaseFixture struct {
	t       *testing.T
	server  *Server
	node    *fakeLeaseNode
	handler http.Handler
	nodeA   string
	nodeB   string
	token   string
	clock   time.Time
	mu      sync.Mutex
}

func newLeaseFixture(t *testing.T) *leaseFixture {
	t.Helper()
	tmp := t.TempDir()
	server := New(config.Config{
		WebUser: "admin", WebPassword: "test-password-strong",
		WebRegistry: filepath.Join(tmp, "servers.json"), WebUsers: filepath.Join(tmp, "users.json"),
	})
	if err := server.Users.BootstrapAdmin("admin", "test-password-strong"); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Users.Create("alice", "test-password-strong", RoleUser); err != nil {
		t.Fatal(err)
	}
	store, err := history.Open(filepath.Join(tmp, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	server.History = store
	f := &leaseFixture{t: t, server: server, clock: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}
	server.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.clock
	}
	f.node = newFakeLeaseNode(f.clock, 8)
	server.Client = f.node
	for _, name := range []string{"node-a", "node-b"} {
		stored, err := server.Registry.Upsert(ServerRecord{Name: name, Endpoint: "https://" + name + ":8443", RootKey: "rk_" + name})
		if err != nil {
			t.Fatal(err)
		}
		if name == "node-a" {
			f.nodeA = stored.ID
		} else {
			f.nodeB = stored.ID
		}
	}
	if _, err := server.Users.CreateService("svc", []string{f.nodeA}, 4); err != nil {
		t.Fatal(err)
	}
	f.token = f.serviceToken("svc", accessTokenScopeLeasesRead, accessTokenScopeLeasesWrite, accessTokenScopeNodesRead)
	f.handler = server.routes()
	return f
}

func (f *leaseFixture) serviceToken(account string, scopes ...string) string {
	secret, _ := f.serviceTokenWithID(account, scopes...)
	return secret
}

func (f *leaseFixture) serviceTokenWithID(account string, scopes ...string) (secret, id string) {
	f.t.Helper()
	created, err := f.server.Users.CreateServiceAccessToken(account, "test", scopes, time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}
	return created.Secret, created.ID
}

func (f *leaseFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
	f.node.mu.Lock()
	f.node.now = f.clock
	f.node.mu.Unlock()
}

func (f *leaseFixture) call(method, path, body, token string) *httptest.ResponseRecorder {
	f.t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, req)
	return recorder
}

// callAuth sends a request with an exact Authorization header and cookie.
func (f *leaseFixture) callAuth(method, path, authorization string, cookie *http.Cookie) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, req)
	return recorder
}

// do calls with the service account's token.
func (f *leaseFixture) do(method, path, body string) *httptest.ResponseRecorder {
	return f.call(method, path, body, f.token)
}

func (f *leaseFixture) createBody(key string, count int) string {
	return fmt.Sprintf(`{"node":%q,"gpu_count":%d,"ttl_seconds":600,"purpose":"run","idempotency_key":%q}`, f.nodeA, count, key)
}

func decodeBody(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q is not a JSON object: %v", recorder.Body.String(), err)
	}
	return out
}

// wantStatus fails unless the response has the status and, when code is not
// empty, the error code. It returns the decoded body.
func wantStatus(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, status, recorder.Body.String())
	}
	if recorder.Code == http.StatusNoContent {
		return nil
	}
	body := decodeBody(t, recorder)
	if code != "" && body["code"] != code {
		t.Fatalf("code = %v, want %s; body=%s", body["code"], code, recorder.Body.String())
	}
	return body
}

// createActive creates a lease and returns its ID.
func (f *leaseFixture) createActive(key string, count int) string {
	f.t.Helper()
	body := wantStatus(f.t, f.do(http.MethodPost, "/api/leases", f.createBody(key, count)), http.StatusCreated, "")
	return body["lease_id"].(string)
}
