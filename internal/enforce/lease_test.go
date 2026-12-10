package enforce

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/runtime"
)

const (
	leaseOneContainer   = "1111111111111111111111111111111111111111111111111111111111111111"
	leaseOldContainer   = "2222222222222222222222222222222222222222222222222222222222222222"
	otherContainer      = "3333333333333333333333333333333333333333333333333333333333333333"
	unknownContainer    = "4444444444444444444444444444444444444444444444444444444444444444"
	leaseTwoPodmanID    = "5555555555555555555555555555555555555555555555555555555555555555"
	leaseRootfulID      = "6666666666666666666666666666666666666666666666666666666666666666"
	leaseRootfulCgroup  = "/machine.slice/libpod-" + leaseRootfulID + ".scope"
	leaseEndedWorkload  = "auth_old"
	leaseRevokedOnLive  = "auth_one_revoked"
	leaseRevokedOnLiveC = "7777777777777777777777777777777777777777777777777777777777777777"
	aliceContainer      = "8888888888888888888888888888888888888888888888888888888888888888"
)

// leaseTestState has lease lse_1 on GPUs 0 and 1 with a Docker workload and a
// rootful Podman workload, lease lse_2 on GPU 2 with a rootless Podman
// workload, and the workload of the ended lease lse_0. GPU 3 is free, and GPU
// 4 is reserved by alice's key, which allows her container "alice-train".
func leaseTestState(now time.Time) model.State {
	leaseReservation := func(leaseID string, gpu int) model.Reservation {
		return model.Reservation{
			ID: "res_" + leaseID + "_" + string(rune('0'+gpu)), GroupID: "grp_" + leaseID, LeaseID: leaseID, GPU: gpu,
			TokenHash: "lease:" + leaseID, Holder: "inferencenx", CreatedAt: now.Add(-time.Minute), StartsAt: now.Add(-time.Minute),
			ExpiresAt: now.Add(time.Minute), Active: true,
		}
	}
	leaseScope := func(id, leaseID string, active bool) model.Authorization {
		return model.Authorization{ID: id, TokenHash: "lease:" + leaseID, TokenMode: model.TokenModeReserved, Holder: "inferencenx", LeaseID: leaseID, Active: active}
	}
	docker := leaseScope("auth_one", "lse_1", true)
	docker.Mode, docker.ContainerPattern = model.ModeDocker, "inx-1"
	rootful := leaseScope("auth_one_rootful", "lse_1", true)
	rootful.Mode, rootful.ContainerPattern = model.ModePodman, "inx-rootful"
	revoked := leaseScope(leaseRevokedOnLive, "lse_1", true)
	revoked.Mode, revoked.ContainerPattern, revoked.Revoked = model.ModeDocker, "inx-revoked", true
	rootless := leaseScope("auth_two", "lse_2", true)
	rootless.Mode, rootless.UID, rootless.ContainerID = model.ModePodman, 1000, leaseTwoPodmanID
	ended := leaseScope(leaseEndedWorkload, "lse_0", false)
	ended.Mode, ended.ContainerPattern = model.ModeDocker, "inx-old"
	alice := model.Authorization{ID: "auth_alice", Mode: model.ModeDocker, TokenHash: "alice", TokenMode: model.TokenModeReserved, Holder: "alice", ContainerPattern: "alice-train", Active: true}
	return model.State{
		Tokens: []model.Token{{ID: "tok_alice", Hash: "alice", Name: "alice", Mode: model.TokenModeReserved, ExpiresAt: now.Add(time.Hour)}},
		Reservations: []model.Reservation{
			leaseReservation("lse_1", 0), leaseReservation("lse_1", 1), leaseReservation("lse_2", 2),
			{ID: "res_alice", GPU: 4, TokenHash: "alice", Holder: "alice", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Active: true},
		},
		Authorizations: []model.Authorization{docker, rootful, revoked, rootless, ended, alice},
	}
}

// leaseNamesAlice makes the lease scope at index name alice's container: index
// 0 is a workload of the live lease lse_1, index 4 that of the ended lse_0.
func leaseNamesAlice(index int) func(*model.State) {
	return func(state *model.State) { state.Authorizations[index].ContainerPattern = "alice-train" }
}

func leaseTestProcs() map[int]model.ProcInfo {
	return map[int]model.ProcInfo{
		10: {PID: 10, StartTime: 10, ContainerID: leaseOneContainer},
		11: {PID: 11, StartTime: 11, ContainerID: leaseOldContainer},
		12: {PID: 12, StartTime: 12, ContainerID: otherContainer},
		13: {PID: 13, StartTime: 13},
		14: {PID: 14, StartTime: 14, ContainerID: unknownContainer},
		15: podmanProcess(15, rootlessPodmanCgroup(leaseTwoPodmanID)),
		16: podmanProcess(16, leaseRootfulCgroup),
		17: {PID: 17, StartTime: 17, ContainerID: leaseRevokedOnLiveC},
		18: {PID: 18, StartTime: 18, ContainerID: aliceContainer},
	}
}

func leaseTestRuntime() fakeRuntime {
	return fakeRuntime{
		names: map[string]string{
			leaseOneContainer: "inx-1", leaseOldContainer: "inx-old", otherContainer: "trainer", leaseRevokedOnLiveC: "inx-revoked",
			aliceContainer: "alice-train",
		},
		podman: map[string]runtime.PodmanContainer{
			"0/" + leaseRootfulID: {ID: leaseRootfulID, Name: "inx-rootful", CgroupPath: leaseRootfulCgroup},
		},
	}
}

func TestLeaseWorkloadEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	noMemory := func(gpu, pid int) model.GPUProcess { return model.GPUProcess{GPU: gpu, PID: pid} }
	tests := []struct {
		name      string
		processes []model.GPUProcess
		mutate    func(*model.State)
		dryRun    bool
		wantKill  []int
		wantAllow []int
		// wantStopDecision lists PIDs that must get a kill decision even when
		// nothing is killed.
		wantStopDecision []int
	}{
		{name: "docker workload on its lease gpus is allowed", processes: []model.GPUProcess{gpuProcess(0, 10), gpuProcess(1, 10)},
			wantAllow: []int{10, 10}},
		{name: "rootless podman workload on its lease gpu is allowed", processes: []model.GPUProcess{gpuProcess(2, 15)},
			wantAllow: []int{15}},
		{name: "rootful podman workload on its lease gpu is allowed", processes: []model.GPUProcess{gpuProcess(1, 16)},
			wantAllow: []int{16}},
		{name: "workload on a free gpu is stopped and claims nothing", processes: []model.GPUProcess{gpuProcess(3, 10)},
			wantKill: []int{10}},
		{name: "workload on another lease's gpu is stopped", processes: []model.GPUProcess{gpuProcess(2, 10)},
			wantKill: []int{10}},
		{name: "workload on a gpu that a key reserved is stopped", processes: []model.GPUProcess{gpuProcess(4, 10)},
			wantKill: []int{10}},
		{name: "workload on a lease gpu and a free gpu is stopped once and not allowed", processes: []model.GPUProcess{gpuProcess(0, 10), gpuProcess(3, 10)},
			wantKill: []int{10}},
		{name: "workload with only a context on a free gpu stays allowed", processes: []model.GPUProcess{gpuProcess(0, 10), noMemory(3, 10)},
			wantAllow: []int{10}},
		{name: "unrelated process on a lease gpu is stopped", processes: []model.GPUProcess{gpuProcess(0, 13), gpuProcess(1, 12)},
			wantKill: []int{12, 13}},
		{name: "ended lease workload holding memory is stopped on any gpu", processes: []model.GPUProcess{gpuProcess(3, 11)},
			wantKill: []int{11}},
		{name: "ended lease workload on its former gpu, now leased again, is stopped", processes: []model.GPUProcess{gpuProcess(0, 11)},
			wantKill: []int{11}},
		{name: "ended lease workload with a zero-byte context is left alone", processes: []model.GPUProcess{noMemory(3, 11)}},
		{name: "revoked workload of a live lease is stopped on the lease gpu", processes: []model.GPUProcess{gpuProcess(0, 17)},
			wantKill: []int{17}},
		{name: "dry-run reports the processes and stops nothing", processes: []model.GPUProcess{gpuProcess(3, 11), gpuProcess(3, 10), gpuProcess(0, 13)},
			dryRun: true, wantStopDecision: []int{10, 11, 13}},
		{name: "bypassed ended workload is not stopped", processes: []model.GPUProcess{gpuProcess(3, 11)},
			mutate: func(state *model.State) {
				state.Bypasses = []model.BypassRule{{ID: "bp_1", Type: model.BypassPID, PID: 11, StartTime: 11, BootID: "boot", ExpiresAt: now.Add(time.Hour)}}
			},
			wantAllow: []int{11}},
		{name: "container that cannot be resolved is not stopped on a lease gpu", processes: []model.GPUProcess{gpuProcess(0, 14)}},
		{name: "live lease workload stays allowed on its gpus when an ended lease used the same name", processes: []model.GPUProcess{gpuProcess(0, 10), gpuProcess(1, 10)},
			mutate:    func(state *model.State) { state.Authorizations[4].ContainerPattern = "inx-1" },
			wantAllow: []int{10, 10}},
		{name: "key-authorized container that a live lease names stays on its owner's reserved gpu", processes: []model.GPUProcess{gpuProcess(4, 18)},
			mutate: leaseNamesAlice(0), wantAllow: []int{18}},
		{name: "key-authorized container that a live lease names is not stopped on a free gpu", processes: []model.GPUProcess{gpuProcess(3, 18)},
			mutate: leaseNamesAlice(0)},
		{name: "key-authorized container that a live lease names is allowed on that lease's gpu and on its owner's", processes: []model.GPUProcess{gpuProcess(0, 18), gpuProcess(4, 18)},
			mutate: leaseNamesAlice(0), wantAllow: []int{18, 18}},
		{name: "key-authorized container that a live lease names is stopped on another lease's gpu", processes: []model.GPUProcess{gpuProcess(2, 18)},
			mutate: leaseNamesAlice(0), wantKill: []int{18}},
		{name: "key-authorized container that an ended lease names stays on its owner's reserved gpu", processes: []model.GPUProcess{gpuProcess(4, 18)},
			mutate: leaseNamesAlice(4), wantAllow: []int{18}},
		{name: "key-authorized container that an ended lease names is not stopped on a free gpu", processes: []model.GPUProcess{gpuProcess(3, 18)},
			mutate: leaseNamesAlice(4)},
		{name: "key-authorized container that an ended lease names is stopped on a lease gpu", processes: []model.GPUProcess{gpuProcess(0, 18)},
			mutate: leaseNamesAlice(4), wantKill: []int{18}},
		{name: "container that a lease names is stopped once its owner's key is revoked", processes: []model.GPUProcess{gpuProcess(3, 18)},
			mutate: func(state *model.State) {
				leaseNamesAlice(4)(state)
				state.Tokens[0].Revoked = true
			},
			wantKill: []int{18}},
		{name: "container that cannot be resolved is still stopped on a gpu that a key reserved", processes: []model.GPUProcess{gpuProcess(4, 14)},
			mutate: func(state *model.State) {
				state.Authorizations[5].ContainerPattern, state.Authorizations[5].ContainerID = "", aliceContainer
			},
			wantKill: []int{14}},
		{name: "expired lease no longer covers its gpu", processes: []model.GPUProcess{gpuProcess(0, 10)},
			mutate: func(state *model.State) {
				for i := range state.Reservations {
					if state.Reservations[i].LeaseID == "lse_1" {
						state.Reservations[i].ExpiresAt = now
					}
				}
			},
			wantKill: []int{10}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := leaseTestState(now)
			if test.mutate != nil {
				test.mutate(&state)
			}
			killer := &fakeKiller{}
			authorizer := Authorizer{
				Proc: fakeProc{infos: leaseTestProcs()}, Runtime: leaseTestRuntime(), Killer: killer, BootID: "boot",
				Now: func() time.Time { return now }, DryRun: test.dryRun,
			}
			decisions, _ := authorizer.Enforce(context.Background(), state, test.processes)
			slices.Sort(killer.killed)
			if !slices.Equal(killer.killed, test.wantKill) {
				t.Fatalf("killed = %v, want %v; decisions = %+v", killer.killed, test.wantKill, decisions)
			}
			var allowed, stopDecisions []int
			for _, decision := range decisions {
				switch decision.Action {
				case "allow":
					allowed = append(allowed, decision.Process.PID)
				case "kill":
					stopDecisions = append(stopDecisions, decision.Process.PID)
				case "claim":
					t.Fatalf("a claim was made: %+v", decision)
				}
			}
			slices.Sort(allowed)
			slices.Sort(stopDecisions)
			if !slices.Equal(allowed, test.wantAllow) {
				t.Fatalf("allowed = %v, want %v; decisions = %+v", allowed, test.wantAllow, decisions)
			}
			wantStop := test.wantStopDecision
			if wantStop == nil {
				wantStop = test.wantKill
			}
			if !slices.Equal(stopDecisions, wantStop) {
				t.Fatalf("kill decisions = %v, want %v", stopDecisions, wantStop)
			}
		})
	}
}

func TestStaleKeyScopeDoesNotEvictLiveLeaseWorkload(t *testing.T) {
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	state := leaseTestState(now)
	// Alice's claim key expired. Her wildcard rule also matches the lease's
	// container, and a stale claim rule is evicted on every GPU.
	state.Tokens[0].Mode = model.TokenModeClaimed
	state.Tokens[0].ExpiresAt = now.Add(-time.Minute)
	state.Reservations = state.Reservations[:3]
	state.Authorizations[5].ContainerPattern = "inx-*"
	tests := []struct {
		name     string
		gpu      int
		wantKill []int
	}{
		{name: "on its lease gpu the workload stays", gpu: 0},
		{name: "on a free gpu the stale rule still evicts it", gpu: 3, wantKill: []int{10}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			killer := &fakeKiller{}
			authorizer := Authorizer{Proc: fakeProc{infos: leaseTestProcs()}, Runtime: leaseTestRuntime(), Killer: killer, Now: func() time.Time { return now }}
			decisions, _, err := authorizer.EvictExpiredReservedProcesses(context.Background(), state, []model.GPUProcess{gpuProcess(test.gpu, 10)})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(killer.killed, test.wantKill) {
				t.Fatalf("evicted = %v, want %v; decisions = %+v", killer.killed, test.wantKill, decisions)
			}
			for _, decision := range decisions {
				if decision.Action == "kill" && !strings.Contains(decision.Reason, "expired or was revoked") {
					t.Fatalf("unexpected eviction reason %q", decision.Reason)
				}
			}
		})
	}
}

// A key authorization of an unrelated holder whose lookup fails must not
// spare a lease-named process. The key-based rules still stop it on a leased
// or key-reserved GPU. On a free GPU it waits for a pass that resolves, since
// the failed authorization might be the one that allows it.
func TestUnrelatedKeyLookupErrorLeavesLeaseWorkloadToKeyRules(t *testing.T) {
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		proc model.GPUProcess
		want []int
	}{
		{"live lease workload on another lease's gpu", gpuProcess(2, 10), []int{10}},
		{"live lease workload on alice's reserved gpu", gpuProcess(4, 10), []int{10}},
		{"ended lease workload on a free gpu", gpuProcess(3, 11), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := leaseTestState(now)
			state.Tokens = append(state.Tokens, model.Token{ID: "tok_bob", Hash: "bob", Name: "bob", Mode: model.TokenModeClaimed, ExpiresAt: now.Add(time.Hour)})
			state.Authorizations = append(state.Authorizations, model.Authorization{ID: "auth_bob_k8s", Mode: model.ModeK8s, TokenHash: "bob", TokenMode: model.TokenModeClaimed, Holder: "bob", Namespace: "ml", Active: true})
			killer := &fakeKiller{}
			authorizer := Authorizer{Proc: fakeProc{infos: leaseTestProcs()}, Runtime: leaseTestRuntime(), Killer: killer, BootID: "boot", Now: func() time.Time { return now }}
			decisions, err := authorizer.Enforce(context.Background(), state, []model.GPUProcess{tc.proc})
			slices.Sort(killer.killed)
			if !slices.Equal(killer.killed, tc.want) {
				t.Errorf("killed = %v, want %v; err=%v decisions=%+v", killer.killed, tc.want, err, decisions)
			}
		})
	}
}
