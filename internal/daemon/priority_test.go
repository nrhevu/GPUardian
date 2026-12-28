package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	"gpuardian/internal/store"
)

// slowKiller takes until the given time to deliver SIGTERM.
type slowKiller struct {
	stagedDaemonKiller
	until time.Time
}

func (k *slowKiller) Terminate(info model.ProcInfo, reason string) error {
	time.Sleep(time.Until(k.until))
	return k.stagedDaemonKiller.Terminate(info, reason)
}

// newTwoUserServer has one GPU and two users, alice (UID 1001) and bob (UID
// 1002), whose managed keys authorize their own processes.
func newTwoUserServer(t *testing.T) (*Server, string) {
	t.Helper()
	server := testServer(t)
	server.Cfg.GPUCount = 1
	rootKey, err := server.Store.ReadOrCreateRootKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Store.SyncManagedUserKeys(rootKey, protocol.ManagedUserKeySnapshot{SnapshotID: "sha256:test", Keys: []protocol.ManagedUserKey{
		{ID: "uk_alice", Owner: "alice", Version: 1, Hash: store.HashToken("gk_" + strings.Repeat("a", 48))},
		{ID: "uk_bob", Owner: "bob", Version: 1, Hash: store.HashToken("gk_" + strings.Repeat("b", 48))},
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for uid, owner := range map[int]string{1001: "alice", 1002: "bob"} {
		token, err := server.Store.ManagedTokenByID("uk_"+owner, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := server.Store.AddAuthorization(model.Authorization{ID: "auth_" + owner, Mode: model.ModeUser, UID: uid, TokenHash: token.Hash, TokenMode: token.Mode, TokenVersion: token.Version, Holder: owner, CreatedAt: time.Now().UTC(), Active: true}); err != nil {
			t.Fatal(err)
		}
	}
	return server, rootKey
}

// Alice's reservation ends while a pass is running. The next pass must still
// know she held the GPU, although bob's process there is older than hers.
func TestHolderKeepsGPUWhenReservationEndsDuringAPass(t *testing.T) {
	server, rootKey := newTwoUserServer(t)
	endsAt := time.Now().Add(300 * time.Millisecond)
	args, err := json.Marshal(protocol.RegisterArgs{RootKey: rootKey, Mode: model.TokenModeReserved, UserKeyID: "uk_alice", GPUs: []int{0}, ExpiresAt: &endsAt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.dispatch(context.Background(), peer{}, protocol.Request{ID: "1", Method: "register", Args: args}); err != nil {
		t.Fatal(err)
	}
	killer := &slowKiller{stagedDaemonKiller: stagedDaemonKiller{grace: time.Hour}, until: endsAt.Add(20 * time.Millisecond)}
	server.Killer = killer
	server.Proc = &exitingProc{infos: map[int]model.ProcInfo{
		10: {PID: 10, UID: 1003, StartTime: 10},
		20: {PID: 20, UID: 1002, StartTime: 20},
		30: {PID: 30, UID: 1001, StartTime: 30},
	}}

	server.GPU = fakeAMD{processes: []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 1}, {GPU: 0, PID: 30, MemBytes: 1}}}
	server.monitorOnce(context.Background())
	if !time.Now().After(endsAt) || killer.sent() != "TERM:10" {
		t.Fatalf("signals = %q; the reservation must end while the first pass stops pid 10", killer.sent())
	}
	server.GPU = fakeAMD{processes: []model.GPUProcess{{GPU: 0, PID: 20, MemBytes: 1}, {GPU: 0, PID: 30, MemBytes: 1}}}
	server.monitorOnce(context.Background())

	state, err := server.Store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got := killer.sent(); got != "TERM:10,TERM:20" || len(state.SoftClaims) != 1 || state.SoftClaims[0].Holder != "alice" {
		t.Fatalf("signals = %q, claims = %+v, want bob stopped and alice's claim", got, state.SoftClaims)
	}
	if len(state.Reservations) != 0 {
		t.Fatalf("reservations = %+v, want the ended one removed", state.Reservations)
	}
}

// A reservation that starts now takes a claimed GPU only from the holders the
// caller named. The holder's own claim never stands in its way.
func TestReserveNowOnABusyGPU(t *testing.T) {
	tests := []struct {
		name         string
		uid          int
		evictHolders []string
		wantErr      string
		wantSignals  string
	}{
		{name: "claim of another user", uid: 1002, wantErr: "gpu 0 is busy: claimed by bob"},
		{name: "claim of a user who was not named", uid: 1002, evictHolders: []string{"carol"}, wantErr: "gpu 0 is busy: claimed by bob"},
		{name: "claim of a named user", uid: 1002, evictHolders: []string{"bob"}, wantSignals: "TERM:10"},
		{name: "own claim", uid: 1001},
		{name: "no claim", uid: 1003, evictHolders: []string{"bob"}, wantErr: "gpu 0 is busy"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, rootKey := newTwoUserServer(t)
			killer := &stagedDaemonKiller{grace: time.Hour}
			server.Killer = killer
			server.Proc = &exitingProc{infos: map[int]model.ProcInfo{10: {PID: 10, UID: test.uid, StartTime: 10}}}
			server.GPU = fakeAMD{processes: []model.GPUProcess{{GPU: 0, PID: 10, MemBytes: 1}}}
			server.monitorOnce(context.Background())

			args, err := json.Marshal(protocol.RegisterArgs{RootKey: rootKey, Mode: model.TokenModeReserved, UserKeyID: "uk_alice", GPUs: []int{0}, TTL: "1h", EvictHolders: test.evictHolders})
			if err != nil {
				t.Fatal(err)
			}
			_, err = server.dispatch(context.Background(), peer{}, protocol.Request{ID: "1", Method: "register", Args: args})
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != test.wantErr {
				t.Fatalf("error = %q, want %q", got, test.wantErr)
			}
			server.monitorOnce(context.Background())
			if got := killer.sent(); got != test.wantSignals {
				t.Fatalf("signals = %q, want %q", got, test.wantSignals)
			}
		})
	}
}
