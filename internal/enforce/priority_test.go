package enforce

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
)

const (
	aliceUID    = 1001
	bobUID      = 1002
	strangerUID = 1003
)

// newPriorityHarness has two users, alice and bob, whose keys may claim GPUs,
// and no reservation.
func newPriorityHarness() *stagedHarness {
	h := newStagedHarness()
	h.state = model.State{}
	for uid, holder := range map[int]string{aliceUID: "alice", bobUID: "bob"} {
		key := token("hash_"+holder, model.TokenModeClaimed)
		key.Name = holder
		h.state.Tokens = append(h.state.Tokens, key)
		h.state.Authorizations = append(h.state.Authorizations, authorization("auth_"+holder, key.Hash, model.TokenModeClaimed, model.ModeUser, func(a *model.Authorization) {
			a.UID, a.Holder = uid, holder
		}))
	}
	return h
}

// process adds a running process and returns its GPU rows.
func (h *stagedHarness) process(pid, uid int, startTime uint64, gpus ...int) []model.GPUProcess {
	h.proc.set(pid, &model.ProcInfo{PID: pid, UID: uid, StartTime: startTime})
	var rows []model.GPUProcess
	for _, gpu := range gpus {
		rows = append(rows, gpuProcess(gpu, pid))
	}
	return rows
}

// run is one monitor pass, with claims applied to the state as the daemon does.
// A process exits on SIGKILL but ignores SIGTERM.
func (h *stagedHarness) run(t *testing.T, rows ...[]model.GPUProcess) error {
	t.Helper()
	decisions, err := h.authorizer.Enforce(context.Background(), h.state, slices.Concat(rows...))
	if escalateErr := h.authorizer.EscalateTerminations(context.Background(), h.state, decisions); escalateErr != nil {
		t.Fatal(escalateErr)
	}
	for signal := range strings.SplitSeq(h.killer.sent(), ",") {
		if pid, killed := strings.CutPrefix(signal, "KILL:"); killed {
			number, _ := strconv.Atoi(pid)
			h.proc.set(number, nil)
		}
	}
	for _, decision := range decisions {
		switch decision.Action {
		case "claim":
			decision.Claim.ID = "claim_" + decision.Holder
			h.state.SoftClaims = append(h.state.SoftClaims, decision.Claim)
		case "release_claim":
			h.state.SoftClaims = slices.DeleteFunc(h.state.SoftClaims, func(claim model.SoftClaim) bool { return claim.ID == decision.ClaimID })
		}
	}
	return err
}

func (h *stagedHarness) holders() string {
	var holders []string
	for _, claim := range h.state.SoftClaims {
		holders = append(holders, claim.Holder)
	}
	return strings.Join(holders, ",")
}

// A container's main process ignores SIGTERM unless it installs a handler, so
// being allowed on one GPU must not cancel SIGKILL for another holder's GPU.
func TestProcessAllowedOnOneGPUIsForceKilledOnAnotherHoldersGPU(t *testing.T) {
	tests := []struct {
		name string
		hold func(*stagedHarness) []model.GPUProcess
	}{
		{name: "reserved", hold: func(h *stagedHarness) []model.GPUProcess {
			h.state.Reservations = []model.Reservation{reservation("hash_alice", 1)}
			return nil
		}},
		{name: "claimed", hold: func(h *stagedHarness) []model.GPUProcess { return h.process(10, aliceUID, 10, 1) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPriorityHarness()
			bob := h.process(20, bobUID, 20, 0)
			if err := h.run(t, bob); err != nil {
				t.Fatal(err)
			}
			holder := test.hold(h)
			if err := h.run(t, bob, holder); err != nil {
				t.Fatal(err)
			}
			bob = h.process(20, bobUID, 20, 0, 1)
			for range 3 {
				if err := h.run(t, bob, holder); err != nil {
					t.Fatal(err)
				}
				h.now = h.now.Add(time.Second)
			}
			if got := h.killer.sent(); got != "TERM:20,KILL:20" {
				t.Fatalf("signals = %q, want TERM:20,KILL:20", got)
			}
		})
	}
}

func TestClaimStaysWithHolderWhenItsFirstProcessExits(t *testing.T) {
	h := newPriorityHarness()
	first, second := h.process(10, aliceUID, 10, 0), h.process(11, aliceUID, 11, 0)
	if err := h.run(t, first, second); err != nil {
		t.Fatal(err)
	}
	// Bob's process is older than Alice's and listed first, but reached the GPU
	// only now.
	bob := h.process(5, bobUID, 5, 0)
	if err := h.run(t, bob, second); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:5" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want bob stopped and alice's claim", got, h.holders())
	}
}

func TestClaimIsNotRenewedOnAReservedGPU(t *testing.T) {
	h := newPriorityHarness()
	first, second := h.process(20, bobUID, 20, 0), h.process(21, bobUID, 21, 0)
	if err := h.run(t, first, second); err != nil {
		t.Fatal(err)
	}
	h.state.Reservations = []model.Reservation{reservation("hash_alice", 0)}
	if err := h.run(t, second); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:21" || h.holders() != "" {
		t.Fatalf("signals = %q, claims = %q, want bob stopped and no claim", got, h.holders())
	}
}

func TestFirstStartedProcessWinsAFreeGPU(t *testing.T) {
	h := newPriorityHarness()
	if err := h.run(t, h.process(20, bobUID, 20, 0), h.process(30, aliceUID, 10, 0)); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:20" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want bob stopped and alice's claim", got, h.holders())
	}
}

// The rule must hold whatever order the GPUs are visited in, so it runs often
// enough to see both.
func TestProcessStoppedOnHeldGPUDoesNotClaimFreeGPU(t *testing.T) {
	for _, holder := range []string{"reservation", "claim", "legacy lease"} {
		t.Run(holder, func(t *testing.T) {
			for range 20 {
				h := newPriorityHarness()
				var alice []model.GPUProcess
				wantClaims := ""
				switch holder {
				case "reservation":
					h.state.Reservations = []model.Reservation{reservation("hash_alice", 1)}
				case "legacy lease":
					h.state.Leases = []model.Lease{activeLease(model.ModeBare, 1)}
				case "claim":
					alice, wantClaims = h.process(10, aliceUID, 10, 1), "alice"
					if err := h.run(t, alice); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.run(t, alice, h.process(20, bobUID, 20, 0, 1), h.process(30, strangerUID, 30, 0)); err != nil {
					t.Fatal(err)
				}
				if got := h.killer.sent(); got != "TERM:20" || h.holders() != wantClaims {
					t.Fatalf("signals = %q, claims = %q, want only bob stopped and claims %q", got, h.holders(), wantClaims)
				}
			}
		})
	}
}

// Nothing is stopped in a dry run, so the claim shows who really uses the GPU.
func TestDryRunStillClaimsFreeGPUForProcessOnReservedGPU(t *testing.T) {
	h := newPriorityHarness()
	h.authorizer.DryRun = true
	h.state.Reservations = []model.Reservation{reservation("hash_alice", 1)}
	if err := h.run(t, h.process(20, bobUID, 20, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "" || h.holders() != "bob" {
		t.Fatalf("signals = %q, claims = %q, want no signal and bob's claim", got, h.holders())
	}
}

func TestLookupFailureDuringHandoverKeepsTheHolder(t *testing.T) {
	for _, test := range []struct {
		name string
		// pattern names the key whose container rule needs the failing lookup.
		pattern string
	}{
		{name: "for another key", pattern: "hash_bob"},
		{name: "for the holder's key", pattern: "hash_alice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newPriorityHarness()
			h.state.Authorizations = append(h.state.Authorizations, authorization("auth_pattern", test.pattern, model.TokenModeClaimed, model.ModeDocker, func(a *model.Authorization) {
				a.ContainerPattern = "train*"
			}))
			names := &fakeRuntime{names: map[string]string{}}
			h.authorizer.Runtime = names
			container := strings.Repeat("a", 64)
			first, second := h.process(10, aliceUID, 10, 0), h.process(11, strangerUID, 11, 0)
			if test.pattern == "hash_bob" {
				second = h.process(11, aliceUID, 11, 0)
				h.proc.set(12, &model.ProcInfo{PID: 12, UID: strangerUID, StartTime: 12, ContainerID: container})
				second = append(second, gpuProcess(0, 12))
			} else {
				h.proc.set(11, &model.ProcInfo{PID: 11, UID: strangerUID, StartTime: 11, ContainerID: container})
			}
			if err := h.run(t, first); err != nil {
				t.Fatal(err)
			}
			bob := h.process(5, bobUID, 5, 0)
			_ = h.run(t, bob, second) // the lookup fails while alice's first process is gone
			if h.holders() != "alice" {
				t.Fatalf("claims = %q after the failed lookup, want alice's", h.holders())
			}
			names.names[container] = "train-1"
			if test.pattern == "hash_bob" {
				names.names[container] = "other"
			}
			h.now = h.now.Add(time.Second)
			if err := h.run(t, bob, second); err != nil {
				t.Fatal(err)
			}
			if got := h.killer.sent(); strings.Contains(got, "TERM:11") || !strings.Contains(got, "TERM:5") || h.holders() != "alice" {
				t.Fatalf("signals = %q, claims = %q, want bob stopped and alice's claim", got, h.holders())
			}
		})
	}
}

func TestClaimStaysWithHolderWhenAnotherKeyAlsoMatches(t *testing.T) {
	h := newPriorityHarness()
	container := strings.Repeat("c", 64)
	h.state.Tokens = append(h.state.Tokens, token("hash_shared", model.TokenModeClaimed))
	h.state.Authorizations = append([]model.Authorization{authorization("auth_shared", "hash_shared", model.TokenModeClaimed, model.ModeDocker, func(a *model.Authorization) {
		a.ContainerID, a.Holder = container, "shared"
	})}, h.state.Authorizations...)
	first, second := h.process(10, aliceUID, 10, 0), h.process(11, aliceUID, 11, 0)
	h.proc.set(11, &model.ProcInfo{PID: 11, UID: aliceUID, StartTime: 11, ContainerID: container})
	if err := h.run(t, first, second); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, h.process(5, bobUID, 5, 0), second); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:5" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want bob stopped and alice's claim", got, h.holders())
	}
}

// Bob's process is older than alice's but reaches her GPU only in the pass where
// her reservation ends.
func TestHolderKeepsTheGPUWhenItsReservationEnds(t *testing.T) {
	h := newPriorityHarness()
	for i := range h.state.Tokens {
		h.state.Tokens[i].Mode = model.TokenModeManaged
	}
	earlier, held := reservation("hash_bob", 0), reservation("hash_alice", 0)
	earlier.CreatedAt, earlier.ExpiresAt = h.now.Add(-2*time.Hour), h.now.Add(-time.Hour)
	held.ExpiresAt = h.now.Add(500 * time.Millisecond)
	h.state.Reservations = []model.Reservation{earlier, held}
	alice := h.process(30, aliceUID, 30, 0)
	if err := h.run(t, alice); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Second)
	if err := h.run(t, h.process(20, bobUID, 20, 0), alice); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:20" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want bob stopped and alice's claim", got, h.holders())
	}
}

// Alice's reservation on GPU 0 ended, but she is being stopped on bob's GPU 1.
func TestStoppedHolderDoesNotKeepTheGPU(t *testing.T) {
	h := newPriorityHarness()
	ended := reservation("hash_alice", 0)
	ended.ExpiresAt = h.now
	h.state.Reservations = []model.Reservation{ended, reservation("hash_bob", 1)}
	if err := h.run(t, h.process(20, aliceUID, 20, 0, 1), h.process(30, bobUID, 30, 0)); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:20" || h.holders() != "bob" {
		t.Fatalf("signals = %q, claims = %q, want alice stopped and bob's claim", got, h.holders())
	}
}

func TestEndedGPULeaseDoesNotKeepTheGPU(t *testing.T) {
	h := newPriorityHarness()
	ended := reservation("hash_alice", 0)
	ended.LeaseID, ended.Revoked, ended.Active = "lse_1", true, false
	h.state.Reservations = []model.Reservation{ended}
	if err := h.run(t, h.process(30, aliceUID, 30, 0), h.process(20, bobUID, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:30" || h.holders() != "bob" {
		t.Fatalf("signals = %q, claims = %q, want the earlier process to win", got, h.holders())
	}
}

// Alice's key needs a lookup that keeps failing. Bob's container needs none, so
// he gets the GPU once alice is gone.
func TestFailingLookupDoesNotKeepADeadClaim(t *testing.T) {
	h := newPriorityHarness()
	container := strings.Repeat("b", 64)
	h.authorizer.Runtime = failingNameRuntime{}
	h.state.Authorizations = append(h.state.Authorizations,
		authorization("auth_pattern", "hash_alice", model.TokenModeClaimed, model.ModeDocker, func(a *model.Authorization) { a.ContainerPattern, a.Holder = "train*", "alice" }),
		authorization("auth_exact", "hash_bob", model.TokenModeClaimed, model.ModeDocker, func(a *model.Authorization) { a.ContainerID, a.Holder = container, "bob" }))
	if err := h.run(t, h.process(10, aliceUID, 10, 0)); err != nil {
		t.Fatal(err)
	}
	bob := h.process(20, strangerUID, 20, 0)
	h.proc.set(20, &model.ProcInfo{PID: 20, UID: strangerUID, StartTime: 20, ContainerID: container})
	for range 2 {
		if err := h.run(t, bob); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.killer.sent(); got != "" || h.holders() != "bob" {
		t.Fatalf("signals = %q, claims = %q, want no signal and bob's claim", got, h.holders())
	}
}

// Alice restarts her job while bob, whose process is older, has SIGTERM but has
// not exited yet.
func TestStoppedProcessDoesNotOutrankOthersForAFreeGPU(t *testing.T) {
	h := newPriorityHarness()
	first, bob := h.process(30, aliceUID, 30, 0), h.process(20, bobUID, 20, 0)
	if err := h.run(t, first); err != nil {
		t.Fatal(err)
	}
	if err := h.run(t, bob, first); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(500 * time.Millisecond)
	if err := h.run(t, bob); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(500 * time.Millisecond)
	if err := h.run(t, bob, h.process(40, aliceUID, 40, 0)); err != nil {
		t.Fatal(err)
	}
	if got := h.killer.sent(); got != "TERM:20" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want alice's restarted job to win", got, h.holders())
	}
}

func TestProcessThatLeavesTheForbiddenGPUIsSpared(t *testing.T) {
	h := newPriorityHarness()
	h.state.Reservations = []model.Reservation{reservation("hash_alice", 1)}
	both := h.process(20, bobUID, 20, 0, 1)
	if err := h.run(t, both); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.now = h.now.Add(time.Second)
		if err := h.run(t, both[:1]); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.killer.sent(); got != "TERM:20" || h.holders() != "bob" {
		t.Fatalf("signals = %q, claims = %q, want no SIGKILL and bob's claim", got, h.holders())
	}
}

func TestUnresolvedContainerDoesNotShieldOthersOnClaimedGPU(t *testing.T) {
	h := newPriorityHarness()
	h.state.Authorizations = append(h.state.Authorizations, authorization("auth_pattern", "hash_alice", model.TokenModeClaimed, model.ModeDocker, func(a *model.Authorization) {
		a.ContainerPattern = "train*"
	}))
	h.authorizer.Runtime = failingNameRuntime{}
	alice := h.process(10, aliceUID, 10, 0)
	if err := h.run(t, alice); err != nil {
		t.Fatal(err)
	}
	unresolved := h.process(20, strangerUID, 20, 0)
	h.proc.set(20, &model.ProcInfo{PID: 20, UID: strangerUID, StartTime: 20, ContainerID: strings.Repeat("a", 64)})
	if err := h.run(t, alice, unresolved, h.process(30, strangerUID, 30, 0)); err == nil {
		t.Fatal("the lookup failure was not reported")
	}
	if got := h.killer.sent(); got != "TERM:30" || h.holders() != "alice" {
		t.Fatalf("signals = %q, claims = %q, want only the plain intruder stopped", got, h.holders())
	}
}

type failingNameRuntime struct{ notFoundRuntime }

func (failingNameRuntime) DockerContainerName(context.Context, string) (string, error) {
	return "", errors.New("docker is unavailable")
}
