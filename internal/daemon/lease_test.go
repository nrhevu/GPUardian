package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/gpusmi"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	runtimepkg "gpuardian/internal/runtime"
	"gpuardian/internal/store"
	"gpuardian/internal/telemetry"
)

const (
	leaseTestModelA = "AMD Instinct MI350X VF"
	leaseTestModelB = "AMD Instinct MI300X"
)

// leaseTestRuntime resolves Docker container IDs to names and holds the
// Podman containers of each owner, keyed "<owner uid>/<name or id>".
type leaseTestRuntime struct {
	daemonFakeRuntime
	dockerNames map[string]string
	podman      map[string]runtimepkg.PodmanContainer
	noSession   bool
}

func (r leaseTestRuntime) DockerContainerName(_ context.Context, id string) (string, error) {
	name, ok := r.dockerNames[id]
	if !ok {
		return "", runtimepkg.ErrNotFound
	}
	return name, nil
}

func (r leaseTestRuntime) InspectPodmanContainer(_ context.Context, ownerUID int, nameOrID string) (runtimepkg.PodmanContainer, error) {
	if r.noSession {
		return runtimepkg.PodmanContainer{}, &runtimepkg.NoUserSessionError{Username: "nobody", RuntimeDir: "/run/user/" + strconv.Itoa(ownerUID)}
	}
	container, ok := r.podman[strconv.Itoa(ownerUID)+"/"+nameOrID]
	if !ok {
		return runtimepkg.PodmanContainer{}, runtimepkg.ErrNotFound
	}
	return container, nil
}

// leaseNode is a test daemon for a node with 8 healthy GPUs: GPUs 0 to 3 on
// NUMA node 0 and GPUs 4 to 7 on NUMA node 1. GPUs 4 to 7 are another model
// when twoModels is set. Docker container IDs are "c-<name>" repeated to 64
// characters; dockerProc builds a process in one.
type leaseNode struct {
	*Server
	gpu    *leaseFakeGPU
	killer *daemonFakeKiller
	procs  map[int]model.ProcInfo
	names  map[string]string
}

func newLeaseNode(t *testing.T, twoModels bool) *leaseNode {
	t.Helper()
	node := &leaseNode{
		Server: testServer(t),
		gpu:    &leaseFakeGPU{devices: map[int]gpusmi.DeviceInfo{}},
		killer: &daemonFakeKiller{},
		procs:  map[int]model.ProcInfo{},
		names:  map[string]string{},
	}
	node.Cfg.GPUCount = 8
	node.sysfsRoot = t.TempDir()
	for gpu := 0; gpu < 8; gpu++ {
		used := uint64(0)
		node.gpu.metrics = append(node.gpu.metrics, model.GPUMetric{GPU: gpu, MemoryUsedBytes: &used})
		device := gpusmi.DeviceInfo{Vendor: "amd", Model: leaseTestModelA, PCIBusID: fmt.Sprintf("0000:%02x:00.0", 0x10+gpu)}
		if twoModels && gpu >= 4 {
			device.Model = leaseTestModelB
		}
		node.gpu.devices[gpu] = device
		writeSysfsGPU(t, node.sysfsRoot, device.PCIBusID, fmt.Sprintf("renderD%d", 128+gpu), strconv.Itoa(gpu/4))
	}
	node.GPU = node.gpu
	node.Killer = node.killer
	node.Proc = daemonFakeProc{infos: node.procs}
	node.Runtime = leaseTestRuntime{dockerNames: node.names}
	return node
}

func leaseDockerID(name string) string {
	return strings.Repeat("c-"+name, 64)[:64]
}

// run places a process on GPUs. A container name of "" makes it a host
// process. Each GPU row holds 1 byte of memory unless noMemory is set.
func (n *leaseNode) run(pid int, container string, noMemory bool, gpus ...int) {
	info := model.ProcInfo{PID: pid, StartTime: uint64(pid)}
	if container != "" {
		info.ContainerID = leaseDockerID(container)
		n.names[info.ContainerID] = container
	}
	n.procs[pid] = info
	for _, gpu := range gpus {
		row := model.GPUProcess{GPU: gpu, PID: pid, MemBytes: 1}
		if noMemory {
			row.MemBytes = 0
		}
		n.gpu.processes = append(n.gpu.processes, row)
	}
}

func (n *leaseNode) create(t *testing.T, id string, count int, workloads ...string) model.NodeLease {
	t.Helper()
	args := protocol.LeaseCreateArgs{LeaseID: id, Holder: "inferencenx", GPUCount: count, TTLSeconds: 600, Purpose: "run " + id}
	for _, name := range workloads {
		args.Workloads = append(args.Workloads, protocol.LeaseWorkloadSpec{Runtime: model.ModeDocker, Container: name})
	}
	lease, _, err := n.createLease(context.Background(), args)
	if err != nil {
		t.Fatalf("create lease %s: %v", id, err)
	}
	return lease
}

// seed records a lease straight in the store, so a test can pick its expiry.
func (n *leaseNode) seed(t *testing.T, id string, expiresAt time.Time, container string, gpus ...int) {
	t.Helper()
	now := time.Now().UTC()
	record := store.LeaseRecord{ID: id, GroupID: store.NewGroupID(), Holder: "inferencenx", CreatedAt: now}
	var reservations []model.Reservation
	for _, gpu := range gpus {
		reservations = append(reservations, model.Reservation{
			ID: store.NewReservationID(), GroupID: record.GroupID, LeaseID: id, GPU: gpu, TokenHash: store.LeaseTokenHash(id),
			Holder: record.Holder, CreatedAt: now, StartsAt: now, ExpiresAt: expiresAt.UTC(), Active: true,
		})
	}
	workload := leaseWorkloadScope{spec: protocol.LeaseWorkloadSpec{Runtime: model.ModeDocker, Container: container}}
	if err := n.Store.CreateLease(record, reservations, []model.Authorization{workload.authorization(record, now)}); err != nil {
		t.Fatal(err)
	}
}

func (n *leaseNode) lease(t *testing.T, id string) model.NodeLease {
	t.Helper()
	list, err := n.listLeases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, lease := range list.Leases {
		if lease.LeaseID == id {
			return lease
		}
	}
	t.Fatalf("lease %s is not listed", id)
	return model.NodeLease{}
}

func leaseGPUs(lease model.NodeLease) []int {
	gpus := make([]int, 0, len(lease.GPUs))
	for _, gpu := range lease.GPUs {
		gpus = append(gpus, gpu.Index)
	}
	return gpus
}

func leaseFailureOf(t *testing.T, err error) protocol.LeaseError {
	t.Helper()
	var failure *leaseFailure
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want a lease failure", err)
	}
	return failure.body
}

func (n *leaseNode) reserve(t *testing.T, gpu int, startsIn, endsIn time.Duration) model.Reservation {
	t.Helper()
	now := time.Now().UTC()
	reservation := model.Reservation{
		ID: store.NewReservationID(), GroupID: store.NewGroupID(), GPU: gpu, TokenHash: "someone", Holder: "someone",
		CreatedAt: now, StartsAt: now.Add(startsIn), ExpiresAt: now.Add(endsIn), Active: true,
	}
	if err := n.Store.AddReservation(reservation); err != nil {
		t.Fatal(err)
	}
	return reservation
}

func TestLeaseCreatePicksFreeGPUs(t *testing.T) {
	tests := []struct {
		name      string
		twoModels bool
		setup     func(*testing.T, *leaseNode)
		count     int
		gpuModel  string
		want      []int
	}{
		{name: "idle node gives the lowest indexes of one numa node", count: 2, want: []int{0, 1}},
		{name: "best fit prefers the numa node with fewer free gpus", count: 2, want: []int{1, 2},
			setup: func(_ *testing.T, n *leaseNode) { n.run(100, "", false, 0) }},
		{name: "reserved gpus are not taken", count: 2, want: []int{6, 7},
			setup: func(t *testing.T, n *leaseNode) { n.reserve(t, 4, 0, time.Hour); n.reserve(t, 5, 0, time.Hour) }},
		{name: "a reservation that starts inside the lease window blocks the gpu", count: 4, want: []int{4, 5, 6, 7},
			setup: func(t *testing.T, n *leaseNode) { n.reserve(t, 0, 5*time.Minute, time.Hour) }},
		{name: "a reservation that starts after the lease window does not", count: 4, want: []int{0, 1, 2, 3},
			setup: func(t *testing.T, n *leaseNode) { n.reserve(t, 0, 2*time.Hour, 3*time.Hour) }},
		{name: "claimed gpus are not taken", count: 4, want: []int{4, 5, 6, 7},
			setup: func(t *testing.T, n *leaseNode) {
				if err := n.Store.UpsertSoftClaim(model.SoftClaim{GPU: 1, TokenHash: "someone", AuthorizationID: "auth_x", Holder: "someone"}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "gpus without a live reading are not taken", count: 2, want: []int{4, 5},
			setup: func(_ *testing.T, n *leaseNode) {
				for gpu := 0; gpu < 4; gpu++ {
					n.gpu.metrics[gpu] = model.GPUMetric{GPU: gpu}
				}
			}},
		{name: "a utilization reading alone counts as live", count: 4, want: []int{0, 1, 2, 3},
			setup: func(_ *testing.T, n *leaseNode) {
				idle := 0.0
				n.gpu.metrics[0] = model.GPUMetric{GPU: 0, UtilizationPct: &idle}
			}},
		{name: "a process with a zero-byte context does not make a gpu busy", count: 4, want: []int{0, 1, 2, 3},
			setup: func(_ *testing.T, n *leaseNode) { n.run(100, "", true, 0) }},
		{name: "a bypassed process does not make a gpu busy", count: 4, want: []int{0, 1, 2, 3},
			setup: func(_ *testing.T, n *leaseNode) {
				n.run(100, "", false, 0)
				if _, err := n.addBypass(protocol.BypassAddArgs{Type: model.BypassPID, PID: 100, Reason: "driver", TTL: "1h"}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "a lease larger than one numa node spans two", count: 6, want: []int{0, 1, 2, 3, 4, 5}},
		{name: "spanning takes the numa node with more free gpus first", count: 5, want: []int{1, 4, 5, 6, 7},
			setup: func(_ *testing.T, n *leaseNode) { n.run(100, "", false, 0) }},
		{name: "gpu_model picks only that model", twoModels: true, count: 1, gpuModel: leaseTestModelB, want: []int{4}},
		{name: "without gpu_model any model is taken", twoModels: true, count: 6, want: []int{0, 1, 2, 3, 4, 5}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := newLeaseNode(t, test.twoModels)
			if test.setup != nil {
				test.setup(t, node)
			}
			lease, created, err := node.createLease(context.Background(), protocol.LeaseCreateArgs{
				LeaseID: "lse_a", Holder: "inferencenx", GPUCount: test.count, GPUModel: test.gpuModel, TTLSeconds: 600, Purpose: "run 1",
			})
			if err != nil || !created {
				t.Fatalf("create: created=%v err=%v", created, err)
			}
			if got := leaseGPUs(lease); !slices.Equal(got, test.want) {
				t.Fatalf("leased gpus %v, want %v", got, test.want)
			}
			status, err := node.Store.Status(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var reserved []int
			for _, reservation := range status.Reservations {
				if reservation.LeaseID != "lse_a" {
					continue
				}
				if reservation.GroupID != lease.GroupID || reservation.Holder != "inferencenx" || reservation.Purpose != "run 1" {
					t.Fatalf("lease reservation = %+v, want group %s of inferencenx", reservation, lease.GroupID)
				}
				reserved = append(reserved, reservation.GPU)
			}
			slices.Sort(reserved)
			if !slices.Equal(reserved, test.want) {
				t.Fatalf("reserved gpus %v, want %v", reserved, test.want)
			}
		})
	}
}

func TestLeaseDescribesItsGPUs(t *testing.T) {
	node := newLeaseNode(t, false)
	node.gpu.devices[0] = gpusmi.DeviceInfo{Vendor: "amd", Model: leaseTestModelA, UUID: "uuid-0", PCIBusID: "0000:10:00.0"}
	node.gpu.devices[1] = gpusmi.DeviceInfo{Vendor: "amd", Model: leaseTestModelA}
	lease := node.create(t, "lse_a", 8, "inx-1")
	if lease.State != model.NodeLeaseActive || lease.Holder != "inferencenx" || lease.EndedAt != nil || lease.NextReservationAt != nil {
		t.Fatalf("lease = %+v", lease)
	}
	if ttl := time.Until(lease.ExpiresAt); ttl < 9*time.Minute || ttl > 10*time.Minute {
		t.Fatalf("lease expires in %s, want about 10m", ttl)
	}
	first, second := lease.GPUs[0], lease.GPUs[1]
	if first.Index != 0 || first.Vendor != "AMD" || first.Model != leaseTestModelA ||
		first.UUID == nil || *first.UUID != "uuid-0" || first.PCIBusID == nil || *first.PCIBusID != "0000:10:00.0" ||
		first.RenderNode == nil || *first.RenderNode != "/dev/dri/renderD128" || first.NUMANode == nil || *first.NUMANode != 0 {
		t.Fatalf("gpu 0 = %+v", first)
	}
	if second.Index != 1 || second.UUID != nil || second.PCIBusID != nil || second.RenderNode != nil || second.NUMANode != nil {
		t.Fatalf("gpu 1 without identity = %+v, want null facts", second)
	}
	if len(lease.Workloads) != 1 || lease.Workloads[0].Runtime != model.ModeDocker || lease.Workloads[0].Container != "inx-1" ||
		lease.Workloads[0].ContainerID != nil || lease.Workloads[0].Owner != nil || !strings.HasPrefix(lease.Workloads[0].WorkloadID, "auth_") {
		t.Fatalf("workloads = %+v", lease.Workloads)
	}
}

func TestLeaseCreateInsufficientGPUs(t *testing.T) {
	tests := []struct {
		name         string
		twoModels    bool
		setup        func(*testing.T, *leaseNode) *time.Time
		count        int
		gpuModel     string
		wantFree     int
		wantNextFree bool
	}{
		{name: "next_free_at is the earliest end among the reservations holding the other gpus", count: 8, wantFree: 6, wantNextFree: true,
			setup: func(t *testing.T, n *leaseNode) *time.Time {
				n.reserve(t, 1, 0, 2*time.Hour)
				earliest := n.reserve(t, 0, 0, time.Hour).ExpiresAt
				return &earliest
			}},
		{name: "a gpu busy with a process has no end time", count: 8, wantFree: 7,
			setup: func(_ *testing.T, n *leaseNode) *time.Time { n.run(100, "", false, 3); return nil }},
		{name: "only gpus of the requested model count", twoModels: true, count: 4, gpuModel: leaseTestModelB, wantFree: 3, wantNextFree: true,
			setup: func(t *testing.T, n *leaseNode) *time.Time {
				n.reserve(t, 0, 0, time.Minute)
				end := n.reserve(t, 4, 0, time.Hour).ExpiresAt
				return &end
			}},
		{name: "an unknown model has no gpus", count: 1, gpuModel: "NVIDIA H100", wantFree: 0,
			setup: func(*testing.T, *leaseNode) *time.Time { return nil }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := newLeaseNode(t, test.twoModels)
			wantNextFree := test.setup(t, node)
			_, _, err := node.createLease(context.Background(), protocol.LeaseCreateArgs{
				LeaseID: "lse_a", Holder: "inferencenx", GPUCount: test.count, GPUModel: test.gpuModel, TTLSeconds: 600,
			})
			failure := leaseFailureOf(t, err)
			if failure.Code != protocol.LeaseCodeInsufficientGPUs || failure.Requested != test.count || failure.Free != test.wantFree {
				t.Fatalf("failure = %+v, want insufficient_gpus requested %d free %d", failure, test.count, test.wantFree)
			}
			if (failure.NextFreeAt != nil) != test.wantNextFree || (wantNextFree != nil && !failure.NextFreeAt.Equal(*wantNextFree)) {
				t.Fatalf("next_free_at = %v, want %v", failure.NextFreeAt, wantNextFree)
			}
			if list, _ := node.listLeases(context.Background()); len(list.Leases) != 0 {
				t.Fatalf("a refused lease was recorded: %+v", list.Leases)
			}
		})
	}
}

func TestLeaseCreateIsIdempotentOnLeaseID(t *testing.T) {
	node := newLeaseNode(t, false)
	first := node.create(t, "lse_a", 2, "inx-1")
	args := protocol.LeaseCreateArgs{LeaseID: "lse_a", Holder: "inferencenx", GPUCount: 2, TTLSeconds: 600, Purpose: "run lse_a"}
	again, created, err := node.createLease(context.Background(), args)
	if err != nil || created {
		t.Fatalf("repeated create: created=%v err=%v", created, err)
	}
	if !slices.Equal(leaseGPUs(again), leaseGPUs(first)) || again.GroupID != first.GroupID || !again.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatalf("repeated create returned %+v, want the first lease %+v", again, first)
	}
	if status, _ := node.Store.Status(time.Now()); len(status.Reservations) != 2 {
		t.Fatalf("repeated create left %d reservations, want 2", len(status.Reservations))
	}

	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	ended, created, err := node.createLease(context.Background(), args)
	if err != nil || created || ended.State != model.NodeLeaseEnded || ended.EndReason != model.LeaseEndReleased {
		t.Fatalf("create of an ended lease id: lease=%+v created=%v err=%v, want the ended lease", ended, created, err)
	}
	if status, _ := node.Store.Status(time.Now()); len(status.Reservations) != 0 {
		t.Fatalf("create of an ended lease id took gpus: %+v", status.Reservations)
	}
}

func TestLeaseRenew(t *testing.T) {
	node := newLeaseNode(t, false)
	lease := node.create(t, "lse_a", 2)
	renew := func(ttl int) (model.NodeLease, error) {
		return node.renewLease(context.Background(), protocol.LeaseRenewArgs{LeaseID: "lse_a", TTLSeconds: ttl})
	}

	longer, err := renew(1800)
	if err != nil {
		t.Fatal(err)
	}
	if extended := longer.ExpiresAt.Sub(lease.ExpiresAt); extended < 19*time.Minute || extended > 21*time.Minute {
		t.Fatalf("renewal moved the expiry by %s, want about 20m", extended)
	}
	shorter, err := renew(60)
	if err != nil || !shorter.ExpiresAt.Equal(longer.ExpiresAt) {
		t.Fatalf("a shorter renewal changed the expiry from %v to %v (err %v)", longer.ExpiresAt, shorter.ExpiresAt, err)
	}

	later := node.reserve(t, 1, 45*time.Minute, 2*time.Hour)
	capped, err := renew(3600)
	if err != nil {
		t.Fatal(err)
	}
	if !capped.ExpiresAt.Equal(later.StartsAt) || capped.NextReservationAt == nil || !capped.NextReservationAt.Equal(later.StartsAt) {
		t.Fatalf("renewal past a later reservation: expires %v next %v, want both %v", capped.ExpiresAt, capped.NextReservationAt, later.StartsAt)
	}
	for _, reservation := range mustStatus(t, node.Server).Reservations {
		if reservation.LeaseID == "lse_a" && !reservation.ExpiresAt.Equal(later.StartsAt) {
			t.Fatalf("gpu %d of the lease expires %v, want %v on every gpu", reservation.GPU, reservation.ExpiresAt, later.StartsAt)
		}
	}

	if _, err := node.renewLease(context.Background(), protocol.LeaseRenewArgs{LeaseID: "lse_missing", TTLSeconds: 600}); leaseFailureOf(t, err).Code != protocol.LeaseCodeLeaseNotFound {
		t.Fatalf("renew of an unknown lease: %v", err)
	}
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	_, err = renew(600)
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLeaseEnded || failure.State != model.NodeLeaseEnded || failure.EndReason != model.LeaseEndReleased {
		t.Fatalf("renew of an ended lease: %+v", failure)
	}
}

func mustStatus(t *testing.T, server *Server) model.Status {
	t.Helper()
	status, err := server.Store.Status(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestLeaseEndReasons(t *testing.T) {
	rootKey := func(t *testing.T, n *leaseNode) string {
		key, err := n.Store.ReadOrCreateRootKey()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	end := func(reason string) func(*testing.T, *leaseNode, model.NodeLease) {
		return func(t *testing.T, n *leaseNode, _ model.NodeLease) {
			if _, err := n.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: reason}); err != nil {
				t.Fatal(err)
			}
		}
	}
	revoke := func(id func(*testing.T, *leaseNode, model.NodeLease) string) func(*testing.T, *leaseNode, model.NodeLease) {
		return func(t *testing.T, n *leaseNode, lease model.NodeLease) {
			args, _ := json.Marshal(protocol.RevokeArgs{RootKey: rootKey(t, n), ID: id(t, n, lease)})
			if _, err := n.dispatch(context.Background(), peer{}, protocol.Request{ID: "1", Method: "revoke", Args: args}); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name string
		end  func(*testing.T, *leaseNode, model.NodeLease)
		want string
	}{
		{name: "the caller releases it", end: end(model.LeaseEndReleased), want: model.LeaseEndReleased},
		{name: "the gateway revokes it", end: end(model.LeaseEndRevoked), want: model.LeaseEndRevoked},
		{name: "an admin revokes its reservation group", want: model.LeaseEndRevoked,
			end: revoke(func(_ *testing.T, _ *leaseNode, lease model.NodeLease) string { return lease.GroupID })},
		{name: "an admin revokes one of its reservations", want: model.LeaseEndRevoked,
			end: revoke(func(t *testing.T, n *leaseNode, _ model.NodeLease) string {
				return mustStatus(t, n.Server).Reservations[0].ID
			})},
		{name: "an admin revokes it by lease id", want: model.LeaseEndRevoked,
			end: revoke(func(*testing.T, *leaseNode, model.NodeLease) string { return "lse_a" })},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := newLeaseNode(t, false)
			lease := node.create(t, "lse_a", 8, "inx-1")
			test.end(t, node, lease)
			ended := node.lease(t, "lse_a")
			if ended.State != model.NodeLeaseEnded || ended.EndReason != test.want || ended.EndedAt == nil {
				t.Fatalf("lease = %+v, want ended with reason %s", ended, test.want)
			}
			if !slices.Equal(leaseGPUs(ended), leaseGPUs(lease)) || len(ended.Workloads) != 1 || ended.Workloads[0].Container != "inx-1" {
				t.Fatalf("ended lease lost its gpus or workloads: %+v", ended)
			}
			status := mustStatus(t, node.Server)
			if len(status.Reservations) != 0 || len(status.Authorizations) != 0 {
				t.Fatalf("ended lease still shows reservations %+v or authorizations %+v", status.Reservations, status.Authorizations)
			}
			// Ending it again, for any reason, changes nothing.
			again, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased})
			if err != nil || again.EndReason != test.want || !again.EndedAt.Equal(*ended.EndedAt) {
				t.Fatalf("second end = %+v err %v, want the lease unchanged", again, err)
			}
			if next := node.create(t, "lse_b", 8); len(next.GPUs) != 8 {
				t.Fatalf("the ended lease's gpus were not free for the next lease: %+v", next.GPUs)
			}
		})
	}
}

func TestLeaseExpiresWithoutRenewal(t *testing.T) {
	node := newLeaseNode(t, false)
	node.seed(t, "lse_a", time.Now().Add(40*time.Millisecond), "inx-1", 0, 1)
	if lease := node.lease(t, "lse_a"); lease.State != model.NodeLeaseActive {
		t.Fatalf("lease before its expiry = %+v", lease)
	}
	time.Sleep(60 * time.Millisecond)
	node.monitorOnce(context.Background())
	lease := node.lease(t, "lse_a")
	if lease.State != model.NodeLeaseEnded || lease.EndReason != model.LeaseEndExpired {
		t.Fatalf("lease after its expiry = %+v, want ended as expired", lease)
	}
	_, err := node.renewLease(context.Background(), protocol.LeaseRenewArgs{LeaseID: "lse_a", TTLSeconds: 600})
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLeaseEnded || failure.EndReason != model.LeaseEndExpired {
		t.Fatalf("renew after expiry: %+v", failure)
	}
}

func TestExpiredLeaseCannotBeRenewedBeforeTheMonitorRuns(t *testing.T) {
	node := newLeaseNode(t, false)
	node.seed(t, "lse_a", time.Now().Add(20*time.Millisecond), "inx-1", 0)
	time.Sleep(40 * time.Millisecond)
	_, err := node.renewLease(context.Background(), protocol.LeaseRenewArgs{LeaseID: "lse_a", TTLSeconds: 600})
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLeaseEnded || failure.EndReason != model.LeaseEndExpired {
		t.Fatalf("renew after expiry: %+v", failure)
	}
}

func TestLeaseEnforcement(t *testing.T) {
	const (
		workloadPID  = 10
		unrelatedPID = 20
		contextPID   = 30
	)
	tests := []struct {
		name     string
		setup    func(*leaseNode)
		end      string
		expire   bool
		dryRun   bool
		wantKill []int
	}{
		{name: "the workload on its lease gpus is allowed",
			setup: func(n *leaseNode) { n.run(workloadPID, "inx-1", false, 0, 1) }},
		{name: "the workload on another gpu is stopped",
			setup: func(n *leaseNode) { n.run(workloadPID, "inx-1", false, 0, 5) }, wantKill: []int{workloadPID}},
		{name: "an unrelated process on a lease gpu is stopped",
			setup: func(n *leaseNode) {
				n.run(workloadPID, "inx-1", false, 0)
				n.run(unrelatedPID, "trainer", false, 1)
			}, wantKill: []int{unrelatedPID}},
		{name: "after release the workload holding memory is stopped and a zero-byte context is not", end: model.LeaseEndReleased,
			setup: func(n *leaseNode) {
				n.run(workloadPID, "inx-1", false, 0)
				n.run(contextPID, "inx-1", true, 1, 5)
			}, wantKill: []int{workloadPID}},
		{name: "after revocation the workload is stopped", end: model.LeaseEndRevoked,
			setup: func(n *leaseNode) { n.run(workloadPID, "inx-1", false, 1) }, wantKill: []int{workloadPID}},
		{name: "after expiry the workload is stopped", expire: true,
			setup: func(n *leaseNode) { n.run(workloadPID, "inx-1", false, 1) }, wantKill: []int{workloadPID}},
		{name: "dry-run stops nothing during the lease", dryRun: true,
			setup: func(n *leaseNode) {
				n.run(workloadPID, "inx-1", false, 5)
				n.run(unrelatedPID, "trainer", false, 1)
			}},
		{name: "dry-run stops nothing after the lease", dryRun: true, end: model.LeaseEndReleased,
			setup: func(n *leaseNode) { n.run(workloadPID, "inx-1", false, 0) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := newLeaseNode(t, false)
			node.Cfg.DryRun = test.dryRun
			if test.expire {
				node.seed(t, "lse_a", time.Now().Add(30*time.Millisecond), "inx-1", 0, 1)
				time.Sleep(50 * time.Millisecond)
			} else {
				if lease := node.create(t, "lse_a", 2, "inx-1"); !slices.Equal(leaseGPUs(lease), []int{0, 1}) {
					t.Fatalf("lease gpus = %v, want 0 and 1", leaseGPUs(lease))
				}
			}
			test.setup(node)
			if test.end != "" {
				if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: test.end}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				node.monitorOnce(context.Background())
			}
			killed := slices.Compact(slices.Sorted(slices.Values(node.killer.killed)))
			if !slices.Equal(killed, test.wantKill) {
				t.Fatalf("stopped pids %v, want %v", killed, test.wantKill)
			}
			if claims := mustStatus(t, node.Server).SoftClaims; len(claims) != 0 {
				t.Fatalf("a lease workload made a claim: %+v", claims)
			}
		})
	}
}

func TestTwoLeasesOfOneHolderStayApart(t *testing.T) {
	node := newLeaseNode(t, false)
	node.create(t, "lse_a", 4, "inx-a")
	node.create(t, "lse_b", 4, "inx-b")
	node.run(10, "inx-a", false, 0)
	node.run(11, "inx-b", false, 4)
	node.run(12, "inx-a", false, 5)
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{12}) {
		t.Fatalf("stopped pids %v, want only the workload of lse_a on a gpu of lse_b", node.killer.killed)
	}
}

func leaseWorkloadRows(t *testing.T, server *Server, leaseID string) int {
	t.Helper()
	state, err := server.Store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for _, authorization := range state.Authorizations {
		if authorization.LeaseID == leaseID {
			rows++
		}
	}
	return rows
}

func TestEndedLeaseWorkloadIsStoppedUntilTheLeaseIsForgotten(t *testing.T) {
	node := newLeaseNode(t, false)
	node.create(t, "lse_a", 2, "inx-1")
	node.run(10, "inx-1", false, 0, 1)
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{10}) {
		t.Fatalf("stopped pids %v after the lease ended, want the workload", node.killer.killed)
	}

	// The container exits, stays away for many passes, and a restart policy
	// brings it back onto the former lease GPUs.
	node.gpu.processes = nil
	for range 2 * evictionCleanSamples {
		node.monitorOnce(context.Background())
	}
	node.killer.killed = nil
	node.run(11, "inx-1", false, 0, 1)
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{11}) {
		t.Fatalf("stopped pids %v, want the restarted workload stopped while the ended lease is remembered", node.killer.killed)
	}

	if err := node.Store.PruneLeases(time.Now().Add(store.LeaseRetention + time.Minute)); err != nil {
		t.Fatal(err)
	}
	node.killer.killed = nil
	node.monitorOnce(context.Background())
	if len(node.killer.killed) != 0 {
		t.Fatalf("stopped pids %v after the lease was forgotten, want none", node.killer.killed)
	}
}

// keyReserve reserves gpus for alice with a key and returns the key's token,
// so a test can authorize her workload the way `gpuardian allow` does.
func (n *leaseNode) keyReserve(t *testing.T, gpus ...int) model.Token {
	t.Helper()
	rootKey, err := n.Store.ReadOrCreateRootKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, token, _, err := n.Store.RegisterScheduledReservationsWithSession(rootKey, "alice", "train", "", gpus, now, now.Add(time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (n *leaseNode) keyAuthorize(t *testing.T, token model.Token, authorization model.Authorization) {
	t.Helper()
	authorization.ID, authorization.TokenHash, authorization.TokenMode = store.NewAuthorizationID(), token.Hash, model.TokenModeReserved
	authorization.Holder, authorization.CreatedAt, authorization.Active = "alice", time.Now().UTC(), true
	if err := n.Store.AddAuthorization(authorization); err != nil {
		t.Fatal(err)
	}
}

// A lease names its containers itself. Naming another tenant's container must
// not stop it, during the lease or after it.
func TestLeaseNamingAKeyAuthorizedContainerDoesNotStopIt(t *testing.T) {
	const reservedGPU, freeGPU = 5, 6
	for _, ended := range []bool{false, true} {
		for _, gpu := range []int{reservedGPU, freeGPU} {
			t.Run(fmt.Sprintf("lease ended %v, gpu %d", ended, gpu), func(t *testing.T) {
				node := newLeaseNode(t, false)
				token := node.keyReserve(t, reservedGPU)
				node.keyAuthorize(t, token, model.Authorization{Mode: model.ModeDocker, ContainerPattern: "alice-train"})
				node.create(t, "lse_other", 1, "alice-train")
				if ended {
					if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_other", Reason: model.LeaseEndReleased}); err != nil {
						t.Fatal(err)
					}
				}
				node.run(10, "alice-train", false, gpu)
				for range 2 * evictionCleanSamples {
					node.monitorOnce(context.Background())
				}
				if len(node.killer.killed) != 0 {
					t.Fatalf("stopped pids %v, want alice's key-authorized container left to her key's rules", node.killer.killed)
				}
			})
		}
	}
}

type failingDockerNames struct {
	leaseTestRuntime
	failID string
}

func (r failingDockerNames) DockerContainerName(ctx context.Context, id string) (string, error) {
	if id == r.failID {
		return "", errors.New("docker daemon unavailable")
	}
	return r.leaseTestRuntime.DockerContainerName(ctx, id)
}

// A lease scope that cannot be resolved for a process must not take the
// process away from the key-based rules.
func TestLeaseScopeLookupErrorLeavesKeyRulesInForce(t *testing.T) {
	node := newLeaseNode(t, false)
	token := node.keyReserve(t, 5)
	node.keyAuthorize(t, token, model.Authorization{Mode: model.ModeUser, UID: 4242})
	node.create(t, "lse_a", 1, "inx-1")
	node.run(20, "intruder", false, 5)
	node.Runtime = failingDockerNames{leaseTestRuntime: leaseTestRuntime{dockerNames: node.names}, failID: leaseDockerID("intruder")}
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{20}) {
		t.Fatalf("stopped pids %v, want the intruder on alice's reserved gpu stopped", node.killer.killed)
	}
}

func TestLeaseWorkloadLimitAndDuplicates(t *testing.T) {
	node := newLeaseNode(t, false)
	lease := node.create(t, "lse_a", 1, "inx-1", "inx-2", "inx-1")
	if len(lease.Workloads) != 2 {
		t.Fatalf("create with a repeated workload stored %d, want 2", len(lease.Workloads))
	}
	add := func(runtime, container string) (model.LeaseWorkload, bool, error) {
		return node.addLeaseWorkload(context.Background(), protocol.LeaseAddWorkloadArgs{
			LeaseID: "lse_a", LeaseWorkloadSpec: protocol.LeaseWorkloadSpec{Runtime: runtime, Container: container},
		})
	}
	existing, created, err := add(model.ModeDocker, "inx-1")
	if err != nil || created || existing.WorkloadID != lease.Workloads[0].WorkloadID {
		t.Fatalf("re-adding a workload: %+v created=%v err=%v, want the existing one", existing, created, err)
	}
	if _, created, err := add(model.ModePodman, "inx-1"); err != nil || !created {
		t.Fatalf("the same name under rootful podman is another workload: created=%v err=%v", created, err)
	}
	if _, created, err := add(model.ModeDocker, "inx-3"); err != nil || !created {
		t.Fatalf("fourth workload: created=%v err=%v", created, err)
	}
	_, _, err = add(model.ModeDocker, "inx-4")
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeWorkloadLimit {
		t.Fatalf("fifth workload: %+v", failure)
	}
	if _, created, err := add(model.ModeDocker, "inx-3"); err != nil || created {
		t.Fatalf("re-adding a workload to a full lease: created=%v err=%v, want the existing one", created, err)
	}
	if got := len(node.lease(t, "lse_a").Workloads); got != maxLeaseWorkloads {
		t.Fatalf("lease has %d workloads, want %d", got, maxLeaseWorkloads)
	}

	_, _, err = node.addLeaseWorkload(context.Background(), protocol.LeaseAddWorkloadArgs{
		LeaseID: "lse_missing", LeaseWorkloadSpec: protocol.LeaseWorkloadSpec{Runtime: model.ModeDocker, Container: "inx-1"},
	})
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLeaseNotFound {
		t.Fatalf("add to an unknown lease: %+v", failure)
	}
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	_, _, err = add(model.ModeDocker, "inx-1")
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLeaseEnded {
		t.Fatalf("add to an ended lease: %+v", failure)
	}
}

func TestLeaseRootfulPodmanWorkloadIsAllowedOnItsLease(t *testing.T) {
	node := newLeaseNode(t, false)
	id := strings.Repeat("a", 64)
	cgroup := "/machine.slice/libpod-" + id + ".scope"
	node.Runtime = leaseTestRuntime{podman: map[string]runtimepkg.PodmanContainer{"0/" + id: {ID: id, Name: "inx-rootful", CgroupPath: cgroup}}}
	_, _, err := node.createLease(context.Background(), protocol.LeaseCreateArgs{
		LeaseID: "lse_a", Holder: "inferencenx", GPUCount: 1, TTLSeconds: 600,
		Workloads: []protocol.LeaseWorkloadSpec{{Runtime: model.ModePodman, Container: "inx-rootful"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	podmanInfo := func(pid int) model.ProcInfo {
		return model.ProcInfo{PID: pid, StartTime: uint64(pid), Cgroup: "0::" + cgroup, Podman: model.PodmanScope{ID: id, OwnerUID: 0, Cgroup: cgroup}}
	}
	node.procs[10], node.procs[11] = podmanInfo(10), podmanInfo(11)
	node.gpu.processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 1}, {GPU: 3, PID: 11, MemBytes: 1}}
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{11}) {
		t.Fatalf("stopped pids %v, want only the process outside the lease", node.killer.killed)
	}
}

func TestLeaseAddRootlessPodmanWorkload(t *testing.T) {
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no nobody user on this host")
	}
	nobodyUID, _ := strconv.Atoi(nobody.Uid)
	id := strings.Repeat("b", 64)
	node := newLeaseNode(t, false)
	node.Runtime = leaseTestRuntime{podman: map[string]runtimepkg.PodmanContainer{
		nobody.Uid + "/inx-1":      {ID: id, Name: "inx-1"},
		nobody.Uid + "/" + id[:12]: {ID: id, Name: "inx-1"},
	}}
	node.create(t, "lse_a", 1)
	add := func(container, owner string) (model.LeaseWorkload, bool, error) {
		return node.addLeaseWorkload(context.Background(), protocol.LeaseAddWorkloadArgs{
			LeaseID: "lse_a", LeaseWorkloadSpec: protocol.LeaseWorkloadSpec{Runtime: model.ModePodman, Container: container, Owner: owner},
		})
	}

	_, _, err = add("inx-missing", "nobody")
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeContainerNotFound {
		t.Fatalf("missing container: %+v", failure)
	}
	release, err := node.acquirePodmanLookup(nobodyUID)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = add("inx-1", "nobody")
	if failure := leaseFailureOf(t, err); failure.Code != protocol.LeaseCodeLookupBusy {
		t.Fatalf("lookup while another runs for the owner: %+v", failure)
	}
	release()
	if _, _, err := add("inx-1", "gpuardian-no-such-user"); leaseFailureOf(t, err).Code != protocol.LeaseCodeInvalidRequest {
		t.Fatalf("unknown owner: %v", err)
	}
	runtime := node.Runtime.(leaseTestRuntime)
	runtime.noSession = true
	node.Runtime = runtime
	if _, _, err := add("inx-1", "nobody"); leaseFailureOf(t, err).Code != protocol.LeaseCodeContainerNotFound {
		t.Fatalf("owner without a user session: %v", err)
	}
	runtime.noSession = false
	node.Runtime = runtime
	if rows := leaseWorkloadRows(t, node.Server, "lse_a"); rows != 0 {
		t.Fatalf("failed adds stored %d workloads", rows)
	}

	workload, created, err := add("inx-1", "nobody")
	if err != nil || !created {
		t.Fatalf("add: created=%v err=%v", created, err)
	}
	if workload.Runtime != model.ModePodman || workload.Container != "inx-1" || workload.ContainerID == nil || *workload.ContainerID != id ||
		workload.Owner == nil || *workload.Owner != "nobody" {
		t.Fatalf("workload = %+v, want the resolved container id and owner", workload)
	}
	byID, created, err := add(id[:12], "nobody")
	if err != nil || created || byID.WorkloadID != workload.WorkloadID {
		t.Fatalf("adding the same container by id: %+v created=%v err=%v, want the existing workload", byID, created, err)
	}

	cgroup := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/user.slice/libpod-%s.scope", nobodyUID, nobodyUID, id)
	podmanInfo := func(pid int) model.ProcInfo {
		return model.ProcInfo{PID: pid, StartTime: uint64(pid), UID: nobodyUID, Cgroup: "0::" + cgroup, Podman: model.PodmanScope{ID: id, OwnerUID: nobodyUID, Cgroup: cgroup}}
	}
	node.procs[10], node.procs[11] = podmanInfo(10), podmanInfo(11)
	node.gpu.processes = []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 1}, {GPU: 3, PID: 11, MemBytes: 1}}
	node.monitorOnce(context.Background())
	if !slices.Equal(node.killer.killed, []int{11}) {
		t.Fatalf("stopped pids %v, want only the process outside the lease", node.killer.killed)
	}
}

func TestLeasesSurviveDaemonRestart(t *testing.T) {
	node := newLeaseNode(t, false)
	active := node.create(t, "lse_active", 2, "inx-active")
	node.create(t, "lse_ended", 2, "inx-ended")
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_ended", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}

	restarted := newLeaseNode(t, false)
	restarted.Cfg.StatePath, restarted.Cfg.RootKeyPath, restarted.Cfg.AuditLog = node.Cfg.StatePath, node.Cfg.RootKeyPath, node.Cfg.AuditLog
	restarted.Store = store.New(restarted.Cfg)
	if err := restarted.Store.Load(); err != nil {
		t.Fatal(err)
	}
	after := restarted.lease(t, "lse_active")
	if after.State != model.NodeLeaseActive || !slices.Equal(leaseGPUs(after), leaseGPUs(active)) || !after.ExpiresAt.Equal(active.ExpiresAt) ||
		len(after.Workloads) != 1 || after.Workloads[0].WorkloadID != active.Workloads[0].WorkloadID {
		t.Fatalf("active lease after restart = %+v, want %+v", after, active)
	}
	if ended := restarted.lease(t, "lse_ended"); ended.State != model.NodeLeaseEnded || ended.EndReason != model.LeaseEndReleased || len(ended.GPUs) != 2 {
		t.Fatalf("ended lease after restart = %+v", ended)
	}
	restarted.run(10, "inx-active", false, leaseGPUs(active)...)
	restarted.run(11, "inx-ended", false, 7)
	restarted.monitorOnce(context.Background())
	if !slices.Equal(restarted.killer.killed, []int{11}) {
		t.Fatalf("stopped pids after restart %v, want only the ended lease's workload", restarted.killer.killed)
	}
}

func TestEndedLeaseIsForgottenAfterRetention(t *testing.T) {
	node := newLeaseNode(t, false)
	node.create(t, "lse_a", 1, "inx-1")
	node.run(10, "inx-1", false, 3)
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndReleased}); err != nil {
		t.Fatal(err)
	}
	if err := node.Store.PruneLeases(time.Now().Add(store.LeaseRetention - time.Minute)); err != nil {
		t.Fatal(err)
	}
	if lease := node.lease(t, "lse_a"); lease.State != model.NodeLeaseEnded {
		t.Fatalf("lease shortly before the retention ends = %+v", lease)
	}
	if err := node.Store.PruneLeases(time.Now().Add(store.LeaseRetention + time.Minute)); err != nil {
		t.Fatal(err)
	}
	if list, _ := node.listLeases(context.Background()); len(list.Leases) != 0 {
		t.Fatalf("lease is still listed 24 hours after it ended: %+v", list.Leases)
	}
	if rows := leaseWorkloadRows(t, node.Server, "lse_a"); rows != 0 {
		t.Fatalf("workload rows = %d after 24 hours, want 0 even though a process still matches", rows)
	}
}

func TestLeaseEmitsReservationTelemetry(t *testing.T) {
	node := newLeaseNode(t, false)
	dir := t.TempDir()
	var err error
	node.Telemetry, err = telemetry.Open(filepath.Join(dir, "node.id"), filepath.Join(dir, "outbox"), "boot-test")
	if err != nil {
		t.Fatal(err)
	}
	defer node.Telemetry.Close()
	if !slices.Contains(node.Telemetry.Info().Capabilities, telemetry.CapabilityLease) {
		t.Fatalf("capabilities = %v, want %s", node.Telemetry.Info().Capabilities, telemetry.CapabilityLease)
	}
	lease := node.create(t, "lse_a", 2, "inx-1")
	if _, err := node.endLease(context.Background(), protocol.LeaseEndArgs{LeaseID: "lse_a", Reason: model.LeaseEndRevoked}); err != nil {
		t.Fatal(err)
	}
	page, err := node.Telemetry.Page("", telemetry.MaxPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	var upsert telemetry.ReservationUpsert
	var ended telemetry.ReservationEnded
	var kinds []string
	for _, event := range page.Events {
		kinds = append(kinds, event.Type)
		switch event.Type {
		case telemetry.EventReservationUpsert:
			_ = json.Unmarshal(event.Payload, &upsert)
		case telemetry.EventReservationEnded:
			_ = json.Unmarshal(event.Payload, &ended)
		}
	}
	want := []string{telemetry.EventReservationUpsert, telemetry.EventAuthorizationUpsert, telemetry.EventReservationEnded, telemetry.EventAuthorizationEnded}
	if !slices.Equal(kinds, want) {
		t.Fatalf("telemetry events = %v, want %v", kinds, want)
	}
	if upsert.GroupID != lease.GroupID || upsert.Holder != "inferencenx" || len(upsert.Members) != 2 || !upsert.ExpiresAt.Equal(lease.ExpiresAt) {
		t.Fatalf("reservation upsert = %+v", upsert)
	}
	if ended.GroupID != lease.GroupID || ended.Reason != model.LeaseEndRevoked {
		t.Fatalf("reservation ended = %+v", ended)
	}
}

func TestLeaseWorkloadTelemetryKeepsItsGroupAfterRestart(t *testing.T) {
	node := newLeaseNode(t, false)
	dir := t.TempDir()
	var err error
	node.Telemetry, err = telemetry.Open(filepath.Join(dir, "node.id"), filepath.Join(dir, "outbox"), "boot-test")
	if err != nil {
		t.Fatal(err)
	}
	defer node.Telemetry.Close()
	lease := node.create(t, "lse_a", 2, "inx-1")
	node.bootstrapTelemetry()
	page, err := node.Telemetry.Page("", telemetry.MaxPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	var upserts []telemetry.AuthorizationUpsert
	for _, event := range page.Events {
		if event.Type == telemetry.EventAuthorizationUpsert {
			var upsert telemetry.AuthorizationUpsert
			if err := json.Unmarshal(event.Payload, &upsert); err != nil {
				t.Fatal(err)
			}
			upserts = append(upserts, upsert)
		}
	}
	if len(upserts) != 2 {
		t.Fatalf("authorization upserts = %d, want one at creation and one at bootstrap", len(upserts))
	}
	for _, upsert := range upserts {
		if upsert.GroupID != lease.GroupID || !slices.Equal(upsert.GroupIDs, []string{lease.GroupID}) {
			t.Fatalf("authorization upsert group = %q %v, want the lease group %s", upsert.GroupID, upsert.GroupIDs, lease.GroupID)
		}
	}
}

func TestNodeHTTPLeases(t *testing.T) {
	node := newLeaseNode(t, false)
	key, err := node.Store.ReadOrCreateRootKey()
	if err != nil {
		t.Fatal(err)
	}
	handler := node.nodeHTTPHandler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var request *http.Request
		if body == "" {
			request = httptest.NewRequest(method, path, nil)
		} else {
			request = httptest.NewRequest(method, path, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
		}
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	leaseError := func(t *testing.T, response *httptest.ResponseRecorder) protocol.LeaseError {
		t.Helper()
		var body protocol.LeaseError
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Error == "" {
			t.Fatalf("body %q is not a lease error: %v", response.Body.String(), err)
		}
		return body
	}

	unauthenticated := httptest.NewRecorder()
	handler.ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/api/v1/leases", nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("list without a root key = %d, want 401", unauthenticated.Code)
	}

	create := `{"lease_id":"lse_a","holder":"inferencenx","gpu_count":2,"ttl_seconds":600,"purpose":"run 1","workloads":[{"runtime":"docker","container":"inx-1"}]}`
	created := call(http.MethodPost, "/api/v1/leases", create)
	var lease model.NodeLease
	if err := json.Unmarshal(created.Body.Bytes(), &lease); err != nil || created.Code != http.StatusCreated || lease.State != model.NodeLeaseActive || len(lease.GPUs) != 2 {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	if repeated := call(http.MethodPost, "/api/v1/leases", create); repeated.Code != http.StatusOK {
		t.Fatalf("repeated create = %d %s, want 200", repeated.Code, repeated.Body.String())
	}

	invalid := []struct {
		name string
		path string
		body string
	}{
		{"gpu_count below 1", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":0,"ttl_seconds":600}`},
		{"gpu_count above the node's gpus", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":9,"ttl_seconds":600}`},
		{"ttl below 60", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":59}`},
		{"ttl above 3600", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":3601}`},
		{"lease id without the prefix", "/api/v1/leases", `{"lease_id":"b","holder":"h","gpu_count":1,"ttl_seconds":600}`},
		{"lease id with unsafe characters", "/api/v1/leases", `{"lease_id":"lse_../x","holder":"h","gpu_count":1,"ttl_seconds":600}`},
		{"missing holder", "/api/v1/leases", `{"lease_id":"lse_b","gpu_count":1,"ttl_seconds":600}`},
		{"holder too long", "/api/v1/leases", `{"lease_id":"lse_b","holder":"` + strings.Repeat("h", maxRequestValue+1) + `","gpu_count":1,"ttl_seconds":600}`},
		{"purpose too long", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"purpose":"` + strings.Repeat("p", maxRequestValue+1) + `"}`},
		{"five workloads", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"workloads":[` +
			strings.TrimSuffix(strings.Repeat(`{"runtime":"docker","container":"c"},`, 5), ",") + `]}`},
		{"unknown runtime", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"workloads":[{"runtime":"k8s","container":"c"}]}`},
		{"owner at create", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"workloads":[{"runtime":"podman","container":"c","owner":"nobody"}]}`},
		{"wildcard container", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"workloads":[{"runtime":"docker","container":"inx-*"}]}`},
		{"unknown field", "/api/v1/leases", `{"lease_id":"lse_b","holder":"h","gpu_count":1,"ttl_seconds":600,"gpus":[0]}`},
		{"renew ttl out of range", "/api/v1/leases/renew", `{"lease_id":"lse_a","ttl_seconds":4000}`},
		{"end with an unknown reason", "/api/v1/leases/end", `{"lease_id":"lse_a","reason":"expired"}`},
		{"docker workload with an owner", "/api/v1/leases/workloads", `{"lease_id":"lse_a","runtime":"docker","container":"c","owner":"nobody"}`},
		{"workload without a container", "/api/v1/leases/workloads", `{"lease_id":"lse_a","runtime":"docker"}`},
	}
	for _, test := range invalid {
		t.Run("invalid: "+test.name, func(t *testing.T) {
			response := call(http.MethodPost, test.path, test.body)
			if body := leaseError(t, response); response.Code != http.StatusBadRequest || body.Code != protocol.LeaseCodeInvalidRequest {
				t.Fatalf("answer = %d %+v, want 400 invalid_request", response.Code, body)
			}
		})
	}
	if rows := leaseWorkloadRows(t, node.Server, "lse_b"); rows != 0 || len(mustStatus(t, node.Server).Reservations) != 2 {
		t.Fatal("an invalid request changed the node's state")
	}

	insufficient := call(http.MethodPost, "/api/v1/leases", `{"lease_id":"lse_c","holder":"h","gpu_count":8,"ttl_seconds":600}`)
	if body := leaseError(t, insufficient); insufficient.Code != http.StatusConflict || body.Code != protocol.LeaseCodeInsufficientGPUs ||
		body.Requested != 8 || body.Free != 6 || body.NextFreeAt == nil || !body.NextFreeAt.Equal(lease.ExpiresAt) {
		t.Fatalf("insufficient = %d %+v", insufficient.Code, body)
	}
	if missing := call(http.MethodPost, "/api/v1/leases/renew", `{"lease_id":"lse_missing","ttl_seconds":600}`); missing.Code != http.StatusNotFound ||
		leaseError(t, missing).Code != protocol.LeaseCodeLeaseNotFound {
		t.Fatalf("renew of an unknown lease = %d %s", missing.Code, missing.Body.String())
	}
	if renewed := call(http.MethodPost, "/api/v1/leases/renew", `{"lease_id":"lse_a","ttl_seconds":3600}`); renewed.Code != http.StatusOK {
		t.Fatalf("renew = %d %s", renewed.Code, renewed.Body.String())
	}

	workload := `{"lease_id":"lse_a","runtime":"docker","container":"inx-2"}`
	if added := call(http.MethodPost, "/api/v1/leases/workloads", workload); added.Code != http.StatusCreated || !strings.Contains(added.Body.String(), `"container":"inx-2"`) {
		t.Fatalf("add workload = %d %s", added.Code, added.Body.String())
	}
	if again := call(http.MethodPost, "/api/v1/leases/workloads", workload); again.Code != http.StatusOK {
		t.Fatalf("re-add workload = %d %s, want 200", again.Code, again.Body.String())
	}
	for _, name := range []string{"inx-3", "inx-4"} {
		call(http.MethodPost, "/api/v1/leases/workloads", `{"lease_id":"lse_a","runtime":"docker","container":"`+name+`"}`)
	}
	if full := call(http.MethodPost, "/api/v1/leases/workloads", `{"lease_id":"lse_a","runtime":"docker","container":"inx-5"}`); full.Code != http.StatusConflict ||
		leaseError(t, full).Code != protocol.LeaseCodeWorkloadLimit {
		t.Fatalf("fifth workload = %d %s", full.Code, full.Body.String())
	}

	if nobody, err := user.Lookup("nobody"); err == nil {
		uid, _ := strconv.Atoi(nobody.Uid)
		rootless := `{"lease_id":"lse_a","runtime":"podman","container":"inx-rootless","owner":"nobody"}`
		if missing := call(http.MethodPost, "/api/v1/leases/workloads", rootless); missing.Code != http.StatusUnprocessableEntity ||
			leaseError(t, missing).Code != protocol.LeaseCodeContainerNotFound {
			t.Fatalf("missing rootless container = %d %s", missing.Code, missing.Body.String())
		}
		release, err := node.acquirePodmanLookup(uid)
		if err != nil {
			t.Fatal(err)
		}
		busy := call(http.MethodPost, "/api/v1/leases/workloads", rootless)
		release()
		if busy.Code != http.StatusServiceUnavailable || leaseError(t, busy).Code != protocol.LeaseCodeLookupBusy || busy.Header().Get("Retry-After") != "1" {
			t.Fatalf("busy lookup = %d %s Retry-After %q", busy.Code, busy.Body.String(), busy.Header().Get("Retry-After"))
		}
	}

	ended := call(http.MethodPost, "/api/v1/leases/end", `{"lease_id":"lse_a","reason":"released"}`)
	if ended.Code != http.StatusOK || !strings.Contains(ended.Body.String(), `"end_reason":"released"`) {
		t.Fatalf("end = %d %s", ended.Code, ended.Body.String())
	}
	if again := call(http.MethodPost, "/api/v1/leases/end", `{"lease_id":"lse_a","reason":"revoked"}`); again.Code != http.StatusOK ||
		!strings.Contains(again.Body.String(), `"end_reason":"released"`) {
		t.Fatalf("second end = %d %s, want the lease unchanged", again.Code, again.Body.String())
	}
	gone := call(http.MethodPost, "/api/v1/leases/renew", `{"lease_id":"lse_a","ttl_seconds":600}`)
	if body := leaseError(t, gone); gone.Code != http.StatusGone || body.Code != protocol.LeaseCodeLeaseEnded || body.State != model.NodeLeaseEnded || body.EndReason != model.LeaseEndReleased {
		t.Fatalf("renew of an ended lease = %d %+v", gone.Code, body)
	}
	if addEnded := call(http.MethodPost, "/api/v1/leases/workloads", workload); addEnded.Code != http.StatusGone {
		t.Fatalf("add workload to an ended lease = %d %s", addEnded.Code, addEnded.Body.String())
	}
	if unknown := call(http.MethodPost, "/api/v1/leases/end", `{"lease_id":"lse_missing","reason":"released"}`); unknown.Code != http.StatusNotFound {
		t.Fatalf("end of an unknown lease = %d %s", unknown.Code, unknown.Body.String())
	}

	call(http.MethodPost, "/api/v1/leases", `{"lease_id":"lse_d","holder":"inferencenx","gpu_count":1,"ttl_seconds":60}`)
	listed := call(http.MethodGet, "/api/v1/leases", "")
	var list model.NodeLeaseList
	if err := json.Unmarshal(listed.Body.Bytes(), &list); err != nil || listed.Code != http.StatusOK {
		t.Fatalf("list = %d %s", listed.Code, listed.Body.String())
	}
	states := map[string]string{}
	for _, item := range list.Leases {
		states[item.LeaseID] = item.State
	}
	if len(list.Leases) != 2 || states["lse_a"] != model.NodeLeaseEnded || states["lse_d"] != model.NodeLeaseActive {
		t.Fatalf("listed leases = %v, want the ended lse_a and the active lse_d", states)
	}
	if !strings.Contains(listed.Body.String(), `"next_reservation_at":null`) || !strings.Contains(listed.Body.String(), `"workloads":[]`) {
		t.Fatalf("list omits null or empty fields the contract requires: %s", listed.Body.String())
	}
	if method := call(http.MethodDelete, "/api/v1/leases", ""); method.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d, want 405", method.Code)
	}
}

func TestExpiredLeaseReportsItsEndOnce(t *testing.T) {
	node := newLeaseNode(t, false)
	dir := t.TempDir()
	var err error
	node.Telemetry, err = telemetry.Open(filepath.Join(dir, "node.id"), filepath.Join(dir, "outbox"), "boot-test")
	if err != nil {
		t.Fatal(err)
	}
	defer node.Telemetry.Close()
	node.seed(t, "lse_a", time.Now().Add(20*time.Millisecond), "inx-1", 0, 1)
	time.Sleep(40 * time.Millisecond)
	for range 3 {
		node.monitorOnce(context.Background())
	}
	page, err := node.Telemetry.Page("", telemetry.MaxPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range page.Events {
		kinds = append(kinds, event.Type)
		if event.Type == telemetry.EventReservationEnded && !strings.Contains(string(event.Payload), `"reason":"expired"`) {
			t.Fatalf("reservation ended payload = %s, want reason expired", event.Payload)
		}
	}
	if want := []string{telemetry.EventReservationEnded, telemetry.EventAuthorizationEnded}; !slices.Equal(kinds, want) {
		t.Fatalf("telemetry events = %v, want %v", kinds, want)
	}
}

func TestLeaseWorkloadMayStartLongAfterTheLease(t *testing.T) {
	node := newLeaseNode(t, false)
	node.create(t, "lse_a", 1, "inx-1")
	for range 2 * evictionCleanSamples {
		node.monitorOnce(context.Background())
	}
	node.run(10, "inx-1", false, 0)
	node.monitorOnce(context.Background())
	if len(node.killer.killed) != 0 {
		t.Fatalf("stopped pids %v, want the workload allowed when its container starts late", node.killer.killed)
	}
	if got := len(node.lease(t, "lse_a").Workloads); got != 1 {
		t.Fatalf("lease has %d workloads after idle passes, want 1", got)
	}
}

func TestActiveLeaseDoesNotBlockStatePruning(t *testing.T) {
	node := newLeaseNode(t, false)
	node.reserve(t, 7, 0, 20*time.Millisecond)
	node.create(t, "lse_a", 1, "inx-1")
	time.Sleep(40 * time.Millisecond)
	for range 2 {
		node.monitorOnce(context.Background())
	}
	state, err := node.Store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, reservation := range state.Reservations {
		if reservation.LeaseID == "" {
			t.Fatalf("the expired reservation on gpu %d was not pruned while a lease is active", reservation.GPU)
		}
	}
}

func TestRepeatedCreateReturnsTheLeaseAfterTheNodeLostGPUs(t *testing.T) {
	node := newLeaseNode(t, false)
	lease := node.create(t, "lse_big", 6)
	node.Cfg.GPUCount = 4
	args := protocol.LeaseCreateArgs{LeaseID: "lse_big", Holder: "inferencenx", GPUCount: 6, TTLSeconds: 600, Purpose: "run lse_big"}
	again, created, err := node.createLease(context.Background(), args)
	if err != nil || created || again.LeaseID != lease.LeaseID || len(again.GPUs) != 6 {
		t.Fatalf("repeat create = %+v, created %v, err %v; want the existing lease", again, created, err)
	}
	args.LeaseID = "lse_new"
	if _, _, err := node.createLease(context.Background(), args); leaseFailureOf(t, err).Code != protocol.LeaseCodeInvalidRequest {
		t.Fatalf("new lease for more GPUs than the node has: %v", err)
	}
}
