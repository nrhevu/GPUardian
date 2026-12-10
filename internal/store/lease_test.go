package store

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
)

var leaseTestNow = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

// addTestLease creates an active lease on gpus that expires ttl after
// leaseTestNow, with one Docker workload.
func addTestLease(t *testing.T, st *Store, id string, gpus []int, ttl time.Duration) model.Authorization {
	t.Helper()
	record := LeaseRecord{ID: id, GroupID: "grp_" + id, Holder: "inferencenx", CreatedAt: leaseTestNow}
	var reservations []model.Reservation
	for _, gpu := range gpus {
		reservations = append(reservations, model.Reservation{
			ID: NewReservationID(), GroupID: record.GroupID, LeaseID: id, GPU: gpu, TokenHash: LeaseTokenHash(id),
			Holder: record.Holder, CreatedAt: leaseTestNow, StartsAt: leaseTestNow, ExpiresAt: leaseTestNow.Add(ttl), Active: true,
		})
	}
	workload := model.Authorization{
		ID: NewAuthorizationID(), Mode: model.ModeDocker, TokenHash: LeaseTokenHash(id), TokenMode: model.TokenModeReserved,
		Holder: record.Holder, RunName: "inx-" + id, ContainerPattern: "inx-" + id, LeaseID: id, CreatedAt: leaseTestNow, Active: true,
	}
	if err := st.CreateLease(record, reservations, []model.Authorization{workload}); err != nil {
		t.Fatal(err)
	}
	return workload
}

func mustLeaseState(t *testing.T, st *Store, id string) LeaseState {
	t.Helper()
	state, found, err := st.LeaseState(id)
	if err != nil || !found {
		t.Fatalf("lease %s: found=%v err=%v", id, found, err)
	}
	return state
}

func TestLeaseLifecycleSurvivesReload(t *testing.T) {
	st := testStore(t)
	workload := addTestLease(t, st, "lse_a", []int{2, 0}, 10*time.Minute)
	addTestLease(t, st, "lse_b", []int{1}, 10*time.Minute)
	if _, changed, err := st.EndLease("lse_b", model.LeaseEndReleased, leaseTestNow.Add(time.Minute)); err != nil || !changed {
		t.Fatalf("end lease: changed=%v err=%v", changed, err)
	}

	reloaded := New(st.cfg)
	active := mustLeaseState(t, reloaded, "lse_a")
	if !active.Active() || !reflect.DeepEqual(active.GPUs(), []int{0, 2}) || !active.ExpiresAt().Equal(leaseTestNow.Add(10*time.Minute)) {
		t.Fatalf("active lease after reload = %+v", active)
	}
	if len(active.Workloads) != 1 || active.Workloads[0].ID != workload.ID {
		t.Fatalf("active lease workloads after reload = %+v", active.Workloads)
	}
	ended := mustLeaseState(t, reloaded, "lse_b")
	if ended.Active() || ended.Record.End.Reason != model.LeaseEndReleased || !reflect.DeepEqual(ended.GPUs(), []int{1}) ||
		len(ended.Record.End.Workloads) != 1 || ended.Record.End.Workloads[0].Container != "inx-lse_b" {
		t.Fatalf("ended lease after reload = %+v", ended.Record)
	}
	snapshot, err := reloaded.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var tombstones int
	for _, authorization := range snapshot.Authorizations {
		if authorization.LeaseID == "lse_b" && LeaseWorkloadEnded(authorization) {
			tombstones++
		}
	}
	if tombstones != 1 {
		t.Fatalf("ended lease kept %d workload rows after reload, want 1 to stop its processes", tombstones)
	}
}

func TestStateFileWithoutLeasesLoadsUnchanged(t *testing.T) {
	st := testStore(t)
	key, err := st.ReadOrCreateRootKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.RegisterHardReservations(key, "alice", []int{0}, "1h", time.Now()); err != nil {
		t.Fatal(err)
	}
	reloaded := New(st.cfg)
	leases, err := reloaded.LeaseStates()
	if err != nil || len(leases) != 0 {
		t.Fatalf("leases = %+v err = %v, want none", leases, err)
	}
	if err := reloaded.AddBypass(model.BypassRule{ID: "bp_1", Type: model.BypassPID, PID: 1, Reason: "t", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(st.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "node_leases") {
		t.Fatalf("a state without leases was saved with a lease field:\n%s", saved)
	}
	status, err := New(st.cfg).Status(time.Now())
	if err != nil || len(status.Reservations) != 1 || status.Reservations[0].GPU != 0 || status.Reservations[0].LeaseID != "" {
		t.Fatalf("reservations after reload and save = %+v err = %v", status.Reservations, err)
	}
}

func TestManagedKeySyncLeavesLeaseIdentityAlone(t *testing.T) {
	st := testStore(t)
	key, err := st.ReadOrCreateRootKey()
	if err != nil {
		t.Fatal(err)
	}
	addTestLease(t, st, "lse_a", []int{0}, 10*time.Minute)
	// The key owner has the same name as the lease holder.
	snapshot := protocol.ManagedUserKeySnapshot{
		SnapshotID: "snap_1", AuthorityID: "gw_1",
		Keys: []protocol.ManagedUserKey{{ID: "uk_1", Owner: "inferencenx", Hash: strings.Repeat("a", 64), Version: 1}},
	}
	if _, err := st.SyncManagedUserKeys(key, snapshot, leaseTestNow); err != nil {
		t.Fatal(err)
	}
	for _, reservation := range mustLeaseState(t, st, "lse_a").Reservations {
		if reservation.TokenHash != LeaseTokenHash("lse_a") {
			t.Fatalf("key sync changed the lease reservation identity to %q", reservation.TokenHash)
		}
	}
}

func TestCreateLeaseRejectsKnownIDAndOverlap(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_a", []int{0}, 10*time.Minute)
	record := LeaseRecord{ID: "lse_a", GroupID: "grp_x", Holder: "inferencenx", CreatedAt: leaseTestNow}
	reservation := model.Reservation{ID: "res_x", GroupID: "grp_x", LeaseID: "lse_a", GPU: 1, CreatedAt: leaseTestNow, StartsAt: leaseTestNow, ExpiresAt: leaseTestNow.Add(time.Minute), Active: true}
	if err := st.CreateLease(record, []model.Reservation{reservation}, nil); !errors.Is(err, ErrLeaseExists) {
		t.Fatalf("known lease id: err = %v, want ErrLeaseExists", err)
	}
	record.ID, reservation.LeaseID, reservation.GPU = "lse_c", "lse_c", 0
	if err := st.CreateLease(record, []model.Reservation{reservation}, nil); err == nil {
		t.Fatal("a lease on an already leased GPU was accepted")
	}
	if _, found, _ := st.LeaseState("lse_c"); found {
		t.Fatal("a rejected lease left a record")
	}
}

func TestRenewLeaseExtendsButNeverShortensOrOverlaps(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_a", []int{0, 1}, 10*time.Minute)
	later := model.Reservation{ID: "res_later", GPU: 1, TokenHash: "other", Holder: "bob", CreatedAt: leaseTestNow,
		StartsAt: leaseTestNow.Add(30 * time.Minute), ExpiresAt: leaseTestNow.Add(time.Hour), Active: true}
	if err := st.AddReservation(later); err != nil {
		t.Fatal(err)
	}
	if next := mustLeaseState(t, st, "lse_a").NextReservationAt; next == nil || !next.Equal(later.StartsAt) {
		t.Fatalf("next reservation = %v, want %v", next, later.StartsAt)
	}
	tests := []struct {
		name    string
		target  time.Duration
		want    time.Duration
		wantErr bool
	}{
		{name: "shorter expiry is ignored", target: 5 * time.Minute, want: 10 * time.Minute},
		{name: "longer expiry extends every gpu", target: 20 * time.Minute, want: 20 * time.Minute},
		{name: "expiry up to the next reservation is allowed", target: 30 * time.Minute, want: 30 * time.Minute},
		{name: "expiry into the next reservation is refused", target: 31 * time.Minute, want: 30 * time.Minute, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := st.RenewLease("lse_a", leaseTestNow.Add(test.target))
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, test.wantErr)
			}
			state := mustLeaseState(t, st, "lse_a")
			for _, reservation := range state.Reservations {
				if !reservation.ExpiresAt.Equal(leaseTestNow.Add(test.want)) {
					t.Fatalf("gpu %d expires %v, want %v", reservation.GPU, reservation.ExpiresAt, leaseTestNow.Add(test.want))
				}
			}
		})
	}
	if err := st.RenewLease("lse_missing", leaseTestNow.Add(time.Hour)); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("unknown lease: err = %v", err)
	}
}

func TestEndLeaseFreesGPUsOnceAndKeepsWorkloadRows(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_a", []int{0}, 10*time.Minute)
	endedAt := leaseTestNow.Add(time.Minute)
	if _, changed, err := st.EndLease("lse_a", model.LeaseEndRevoked, endedAt); err != nil || !changed {
		t.Fatalf("first end: changed=%v err=%v", changed, err)
	}
	if _, changed, err := st.EndLease("lse_a", model.LeaseEndReleased, endedAt.Add(time.Minute)); err != nil || changed {
		t.Fatalf("second end: changed=%v err=%v, want no change", changed, err)
	}
	state := mustLeaseState(t, st, "lse_a")
	if state.Record.End.Reason != model.LeaseEndRevoked || !state.Record.End.At.Equal(endedAt) {
		t.Fatalf("end = %+v, want the first end kept", state.Record.End)
	}
	if err := st.RenewLease("lse_a", leaseTestNow.Add(time.Hour)); !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("renew ended lease: err = %v", err)
	}
	if err := st.AddLeaseWorkload(model.Authorization{ID: "auth_x", LeaseID: "lse_a", Active: true}); !errors.Is(err, ErrLeaseEnded) {
		t.Fatalf("add workload to ended lease: err = %v", err)
	}
	// The GPU is free for the next lease straight away.
	addTestLease(t, st, "lse_b", []int{0}, 10*time.Minute)
	if err := st.Prune(endedAt); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := st.Snapshot()
	var kept int
	for _, authorization := range snapshot.Authorizations {
		if authorization.LeaseID == "lse_a" {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("general pruning left %d workload rows of the ended lease, want 1", kept)
	}
}

func TestPruneLeases(t *testing.T) {
	st := testStore(t)
	recent := addTestLease(t, st, "lse_recent", []int{0}, 10*time.Minute)
	old := addTestLease(t, st, "lse_old", []int{2}, 10*time.Minute)
	live := addTestLease(t, st, "lse_live", []int{3}, 48*time.Hour)
	for id, at := range map[string]time.Time{"lse_recent": leaseTestNow.Add(time.Hour), "lse_old": leaseTestNow} {
		if _, _, err := st.EndLease(id, model.LeaseEndExpired, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PruneLeases(leaseTestNow.Add(LeaseRetention)); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := st.Snapshot()
	rows := map[string]bool{}
	for _, authorization := range snapshot.Authorizations {
		rows[authorization.ID] = true
	}
	if !rows[recent.ID] || rows[old.ID] || !rows[live.ID] {
		t.Fatalf("workload rows kept: recent=%v old=%v live=%v, want an ended workload kept exactly as long as its lease", rows[recent.ID], rows[old.ID], rows[live.ID])
	}
	if _, found, _ := st.LeaseState("lse_old"); found {
		t.Fatal("a lease that ended 24 hours ago is still remembered")
	}
	for _, id := range []string{"lse_recent", "lse_live"} {
		if _, found, _ := st.LeaseState(id); !found {
			t.Fatalf("lease %s was forgotten early", id)
		}
	}
}

func TestCreateLeaseAtCapacityEvictsOnlyWhenItSucceeds(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_live", []int{0}, 10*time.Minute)
	st.mu.Lock()
	for i := 1; i < maxTotalLeaseRecords; i++ {
		id := fmt.Sprintf("lse_ended_%d", i)
		st.leases = append(st.leases, LeaseRecord{
			ID: id, GroupID: "grp_" + id, Holder: "inferencenx", CreatedAt: leaseTestNow,
			End: &LeaseEnd{At: leaseTestNow.Add(time.Duration(i) * time.Second), Reason: model.LeaseEndExpired, GPUs: []int{1}, ExpiresAt: leaseTestNow},
		})
	}
	st.mu.Unlock()
	const oldest = "lse_ended_1"
	create := func(id string, gpu int) error {
		record := LeaseRecord{ID: id, GroupID: "grp_" + id, Holder: "inferencenx", CreatedAt: leaseTestNow}
		return st.CreateLease(record, []model.Reservation{{
			ID: NewReservationID(), GroupID: record.GroupID, LeaseID: id, GPU: gpu, TokenHash: LeaseTokenHash(id),
			Holder: record.Holder, CreatedAt: leaseTestNow, StartsAt: leaseTestNow, ExpiresAt: leaseTestNow.Add(time.Minute), Active: true,
		}}, nil)
	}
	if err := create("lse_overlap", 0); err == nil {
		t.Fatal("a lease on an already leased GPU was accepted")
	}
	states, err := st.LeaseStates()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.LeaseState(oldest); !found || len(states) != maxTotalLeaseRecords {
		t.Fatalf("a refused lease changed the records: oldest found=%v, records=%d, want %d", found, len(states), maxTotalLeaseRecords)
	}
	if err := create("lse_new", 1); err != nil {
		t.Fatal(err)
	}
	states, err = st.LeaseStates()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.LeaseState(oldest); found || len(states) != maxTotalLeaseRecords {
		t.Fatalf("at capacity an accepted lease must replace the longest-ended one: oldest found=%v, records=%d", found, len(states))
	}
	if _, found, _ := st.LeaseState("lse_new"); !found {
		t.Fatal("the accepted lease has no record")
	}
}

func TestLeaseIDFor(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_a", []int{0}, 10*time.Minute)
	reservationID := mustLeaseState(t, st, "lse_a").Reservations[0].ID
	for _, id := range []string{"lse_a", "grp_lse_a", reservationID} {
		if got, found, err := st.LeaseIDFor(id); err != nil || !found || got != "lse_a" {
			t.Fatalf("LeaseIDFor(%q) = %q, %v, %v", id, got, found, err)
		}
	}
	for _, id := range []string{"", "grp_other", "res_other"} {
		if _, found, _ := st.LeaseIDFor(id); found {
			t.Fatalf("LeaseIDFor(%q) found a lease", id)
		}
	}
}

func TestStatusShowsLeaseIDOnReservationsAndWorkloads(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_a", []int{0}, 10*time.Minute)
	status, err := st.Status(leaseTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Reservations) != 1 || status.Reservations[0].LeaseID != "lse_a" || status.Reservations[0].GroupID != "grp_lse_a" {
		t.Fatalf("reservations = %+v", status.Reservations)
	}
	if len(status.Authorizations) != 1 || status.Authorizations[0].LeaseID != "lse_a" {
		t.Fatalf("authorizations = %+v", status.Authorizations)
	}
}

func TestEndedLeaseWorkloadsGiveWayAtTheAuthorizationCap(t *testing.T) {
	st := testStore(t)
	addTestLease(t, st, "lse_live", []int{0}, 10*time.Minute)
	st.mu.Lock()
	for i := 1; i < maxTotalAuthorizations; i++ {
		id := fmt.Sprintf("lse_ended_%04d", i)
		st.leases = append(st.leases, LeaseRecord{
			ID: id, GroupID: "grp_" + id, Holder: "inferencenx", CreatedAt: leaseTestNow,
			End: &LeaseEnd{At: leaseTestNow.Add(time.Duration(i) * time.Second), Reason: model.LeaseEndReleased, GPUs: []int{1}, ExpiresAt: leaseTestNow},
		})
		st.state.Authorizations = append(st.state.Authorizations, model.Authorization{
			ID: NewAuthorizationID(), Mode: model.ModeDocker, TokenHash: LeaseTokenHash(id), TokenMode: model.TokenModeReserved,
			Holder: "inferencenx", ContainerPattern: "inx", LeaseID: id, CreatedAt: leaseTestNow,
		})
	}
	st.mu.Unlock()
	key := model.Authorization{
		ID: NewAuthorizationID(), Mode: model.ModeDocker, TokenHash: "alice", TokenMode: model.TokenModeReserved,
		Holder: "alice", ContainerPattern: "alice-train", CreatedAt: leaseTestNow, Active: true,
	}
	if err := st.AddAuthorization(key); err != nil {
		t.Fatalf("a key authorization was refused while ended lease workloads fill the cap: %v", err)
	}
	if err := st.AddLeaseWorkload(model.Authorization{
		ID: NewAuthorizationID(), Mode: model.ModeDocker, TokenHash: LeaseTokenHash("lse_live"), TokenMode: model.TokenModeReserved,
		Holder: "inferencenx", ContainerPattern: "inx-side", LeaseID: "lse_live", CreatedAt: leaseTestNow, Active: true,
	}); err != nil {
		t.Fatalf("a workload of an active lease was refused: %v", err)
	}
	snapshot, _ := st.Snapshot()
	rows := map[string]int{}
	for _, authorization := range snapshot.Authorizations {
		rows[authorization.LeaseID]++
	}
	if len(snapshot.Authorizations) != maxTotalAuthorizations || rows["lse_ended_0001"] != 0 || rows["lse_ended_0002"] != 0 || rows["lse_ended_0003"] != 1 || rows["lse_live"] != 2 || rows[""] != 1 {
		t.Fatalf("after two adds: %d rows, ended_0001=%d ended_0002=%d ended_0003=%d live=%d key=%d; want the two longest-ended dropped",
			len(snapshot.Authorizations), rows["lse_ended_0001"], rows["lse_ended_0002"], rows["lse_ended_0003"], rows["lse_live"], rows[""])
	}
	if _, found, _ := st.LeaseState("lse_ended_0001"); !found {
		t.Fatal("dropping an ended lease's workloads also forgot the lease")
	}
}
