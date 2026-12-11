package history

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuardian/internal/model"
)

func openLeaseStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func newLeaseRow(id, account, key, hash string, gpus int, created time.Time) LeaseRow {
	return LeaseRow{ID: id, Account: account, Node: "srv_a", IdempotencyKey: key, RequestHash: hash, State: LeasePending,
		GPUCount: gpus, Purpose: "run", CreatedAt: created}
}

func TestLeaseTransitionTable(t *testing.T) {
	states := []LeaseState{LeasePending, LeaseActive, LeaseReleased, LeaseExpired, LeaseRevoked}
	allowed := map[[2]LeaseState]bool{
		{LeasePending, LeaseActive}:   true,
		{LeasePending, LeaseReleased}: true,
		{LeasePending, LeaseExpired}:  true,
		{LeasePending, LeaseRevoked}:  true,
		{LeaseActive, LeaseReleased}:  true,
		{LeaseActive, LeaseExpired}:   true,
		{LeaseActive, LeaseRevoked}:   true,
	}
	at := time.Unix(100, 0)
	for _, from := range states {
		for _, to := range states {
			row := LeaseRow{State: from}
			err := row.MoveTo(to, at)
			want := allowed[[2]LeaseState{from, to}]
			if want != (err == nil) {
				t.Errorf("%s to %s: err=%v, want allowed=%v", from, to, err, want)
			}
			if err != nil && !errors.Is(err, ErrLeaseTransition) {
				t.Errorf("%s to %s: error %v is not ErrLeaseTransition", from, to, err)
			}
			if err == nil && to.Final() && (row.EndedAt == nil || row.EndReason != string(to)) {
				t.Errorf("%s to %s: ended_at=%v end_reason=%q", from, to, row.EndedAt, row.EndReason)
			}
		}
	}
	pending := LeaseRow{State: LeasePending}
	if err := pending.FailCreate(at); err != nil || pending.State != LeaseExpired || pending.EndReason != LeaseEndCreateFailed {
		t.Fatalf("FailCreate = %v, %+v", err, pending)
	}
	active := LeaseRow{State: LeaseActive}
	if err := active.FailCreate(at); !errors.Is(err, ErrLeaseTransition) {
		t.Fatalf("FailCreate on active = %v", err)
	}
}

func TestCreateLeaseDecisions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	tests := []struct {
		name        string
		seed        []LeaseRow
		row         LeaseRow
		quota       int
		wantOutcome LeaseCreateOutcome
		wantID      string
		wantInUse   int
	}{
		{name: "new key inserts", row: newLeaseRow("lse_new", "svc", "k1", "h1", 2, now), quota: 4, wantOutcome: LeaseInserted, wantID: "lse_new"},
		{
			name: "same key and hash replays", seed: []LeaseRow{newLeaseRow("lse_old", "svc", "k1", "h1", 2, now)},
			row: newLeaseRow("lse_new", "svc", "k1", "h1", 2, now), quota: 4, wantOutcome: LeaseReplayed, wantID: "lse_old",
		},
		{
			name: "same key other hash conflicts", seed: []LeaseRow{newLeaseRow("lse_old", "svc", "k1", "h1", 2, now)},
			row: newLeaseRow("lse_new", "svc", "k1", "h2", 2, now), quota: 4, wantOutcome: LeaseKeyConflict, wantID: "lse_old",
		},
		{
			name: "other account may reuse the key", seed: []LeaseRow{newLeaseRow("lse_old", "other", "k1", "h1", 2, now)},
			row: newLeaseRow("lse_new", "svc", "k1", "h2", 2, now), quota: 4, wantOutcome: LeaseInserted, wantID: "lse_new",
		},
		{
			name: "quota counts pending and active", seed: []LeaseRow{newLeaseRow("lse_a", "svc", "ka", "h", 3, now)},
			row: newLeaseRow("lse_new", "svc", "k2", "h", 2, now), quota: 4, wantOutcome: LeaseOverQuota, wantInUse: 3,
		},
		{
			name: "ended leases free quota", seed: []LeaseRow{func() LeaseRow {
				row := newLeaseRow("lse_a", "svc", "ka", "h", 3, now)
				row.State = LeaseReleased
				return row
			}()},
			row: newLeaseRow("lse_new", "svc", "k2", "h", 4, now), quota: 4, wantOutcome: LeaseInserted, wantID: "lse_new",
		},
		{
			name: "replay wins over quota", seed: []LeaseRow{newLeaseRow("lse_old", "svc", "k1", "h1", 4, now)},
			row: newLeaseRow("lse_new", "svc", "k1", "h1", 4, now), quota: 4, wantOutcome: LeaseReplayed, wantID: "lse_old",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := openLeaseStore(t)
			for _, seed := range test.seed {
				if result, err := store.CreateLease(ctx, seed, 100); err != nil || result.Outcome != LeaseInserted {
					t.Fatalf("seed = %+v, %v", result, err)
				}
			}
			result, err := store.CreateLease(ctx, test.row, test.quota)
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != test.wantOutcome || result.Lease.ID != test.wantID || result.InUse != test.wantInUse {
				t.Fatalf("result = outcome %d id %q in_use %d, want outcome %d id %q in_use %d",
					result.Outcome, result.Lease.ID, result.InUse, test.wantOutcome, test.wantID, test.wantInUse)
			}
		})
	}
}

func TestCreateLeaseConcurrentIdenticalRequestsInsertOnce(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	const callers = 16
	outcomes := make(chan LeaseCreateOutcome, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := store.CreateLease(ctx, newLeaseRow(fmt.Sprintf("lse_%d", i), "svc", "k", "h", 1, time.Now()), 100)
			if err != nil {
				t.Error(err)
				return
			}
			outcomes <- result.Outcome
		}()
	}
	wg.Wait()
	close(outcomes)
	inserted := 0
	for outcome := range outcomes {
		if outcome == LeaseInserted {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("%d callers inserted a lease, want 1", inserted)
	}
}

func TestCreateLeaseQuotaHoldsUnderConcurrency(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	inserted := make(chan struct{}, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := store.CreateLease(ctx, newLeaseRow(fmt.Sprintf("lse_%d", i), "svc", fmt.Sprintf("k%d", i), "h", 2, time.Now()), 8)
			if err != nil {
				t.Error(err)
				return
			}
			if result.Outcome == LeaseInserted {
				inserted <- struct{}{}
			}
		}()
	}
	wg.Wait()
	if len(inserted) != 4 {
		t.Fatalf("%d leases of 2 GPUs fit a quota of 8, want 4", len(inserted))
	}
}

func TestUpdateLeaseRefusesToReviveFinalLease(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_a", "svc", "k", "h", 1, time.Now()), 4); err != nil {
		t.Fatal(err)
	}
	ended, err := store.UpdateLease(ctx, "lse_a", func(row *LeaseRow) error { return row.MoveTo(LeaseReleased, time.Now()) })
	if err != nil || ended.State != LeaseReleased || ended.EndedAt == nil {
		t.Fatalf("release = %+v, %v", ended, err)
	}
	_, err = store.UpdateLease(ctx, "lse_a", func(row *LeaseRow) error { row.State = LeaseActive; return nil })
	if !errors.Is(err, ErrLeaseTransition) {
		t.Fatalf("reviving a released lease = %v, want ErrLeaseTransition", err)
	}
	stored, _, _ := store.Lease(ctx, "svc", "lse_a")
	if stored.State != LeaseReleased {
		t.Fatalf("stored state = %s", stored.State)
	}
	if _, err := store.UpdateLease(ctx, "missing", func(*LeaseRow) error { return nil }); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("update of unknown lease = %v", err)
	}
}

func TestDeletePendingLeaseFreesKeyAndSparesActive(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	for _, id := range []string{"lse_p", "lse_a"} {
		if _, err := store.CreateLease(ctx, newLeaseRow(id, "svc", "key-"+id, "h", 1, time.Now()), 4); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateLease(ctx, "lse_a", func(row *LeaseRow) error { return row.MoveTo(LeaseActive, time.Now()) }); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.DeletePendingLease(ctx, "lse_p"); err != nil || !deleted {
		t.Fatalf("delete pending = %v, %v", deleted, err)
	}
	if deleted, err := store.DeletePendingLease(ctx, "lse_a"); err != nil || deleted {
		t.Fatalf("delete active = %v, %v", deleted, err)
	}
	result, err := store.CreateLease(ctx, newLeaseRow("lse_again", "svc", "key-lse_p", "other", 1, time.Now()), 4)
	if err != nil || result.Outcome != LeaseInserted {
		t.Fatalf("reusing a freed key = %+v, %v", result, err)
	}
}

func TestListLeasesFiltersOrdersAndPages(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second)
	for i := range 5 {
		row := newLeaseRow(fmt.Sprintf("lse_%d", i), "svc", fmt.Sprintf("k%d", i), "h", 1, base.Add(time.Duration(i)*time.Second))
		if i == 4 {
			row.Node = "srv_b"
		}
		if _, err := store.CreateLease(ctx, row, 100); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpdateLease(ctx, "lse_1", func(row *LeaseRow) error { return row.MoveTo(LeaseReleased, base) }); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_other", "other", "k", "h", 1, base), 100); err != nil {
		t.Fatal(err)
	}
	ids := func(rows []LeaseRow) []string {
		var out []string
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return out
	}
	tests := []struct {
		name   string
		filter LeaseFilter
		want   []string
	}{
		{"newest first and own account only", LeaseFilter{Account: "svc", Limit: 10}, []string{"lse_4", "lse_3", "lse_2", "lse_1", "lse_0"}},
		{"state filter", LeaseFilter{Account: "svc", Limit: 10, States: []LeaseState{LeasePending}}, []string{"lse_4", "lse_3", "lse_2", "lse_0"}},
		{"node filter", LeaseFilter{Account: "svc", Limit: 10, Node: "srv_b"}, []string{"lse_4"}},
		{"key filter", LeaseFilter{Account: "svc", Limit: 10, IdempotencyKey: "k2"}, []string{"lse_2"}},
		{"limit reads one extra row", LeaseFilter{Account: "svc", Limit: 2}, []string{"lse_4", "lse_3", "lse_2"}},
		{"cursor continues after a row", LeaseFilter{Account: "svc", Limit: 10, After: &LeaseCursor{CreatedAt: base.Add(3 * time.Second), ID: "lse_3"}}, []string{"lse_2", "lse_1", "lse_0"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, err := store.ListLeases(ctx, test.filter)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(rows); fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("ids = %v, want %v", got, test.want)
			}
		})
	}
}

func TestLeaseRoundTripKeepsGPUsAndWorkloads(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_a", "svc", "k", "h", 1, time.Now()), 4); err != nil {
		t.Fatal(err)
	}
	uuid := "GPU-1"
	numa := 1
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	_, err := store.UpdateLease(ctx, "lse_a", func(row *LeaseRow) error {
		if err := row.MoveTo(LeaseActive, time.Now()); err != nil {
			return err
		}
		row.GPUs = append(row.GPUs, leaseGPU(3, &uuid, &numa))
		row.ExpiresAt = &expires
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := store.Lease(ctx, "svc", "lse_a")
	if err != nil || !found {
		t.Fatalf("lease = %v, %v", found, err)
	}
	if len(got.GPUs) != 1 || got.GPUs[0].Index != 3 || *got.GPUs[0].UUID != "GPU-1" || *got.GPUs[0].NUMANode != 1 || got.GPUs[0].PCIBusID != nil {
		t.Fatalf("gpus = %+v", got.GPUs)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) || got.State != LeaseActive {
		t.Fatalf("lease = %+v", got)
	}
	if _, found, _ := store.Lease(ctx, "someone-else", "lse_a"); found {
		t.Fatal("another account read the lease")
	}
}

func TestPruneRetentionDeletesEndedLeasesAfterThirtyDays(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	rows := map[string]*time.Time{
		"old":    ptr(now.Add(-31 * 24 * time.Hour)),
		"recent": ptr(now.Add(-29 * 24 * time.Hour)),
		"open":   nil,
	}
	for name, endedAt := range rows {
		if _, err := store.CreateLease(ctx, newLeaseRow("lse_"+name, "svc", name, "h", 1, now.Add(-40*24*time.Hour)), 100); err != nil {
			t.Fatal(err)
		}
		if endedAt != nil {
			if _, err := store.UpdateLease(ctx, "lse_"+name, func(row *LeaseRow) error { return row.MoveTo(LeaseReleased, *endedAt) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.PruneRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	for name, wantKept := range map[string]bool{"old": false, "recent": true, "open": true} {
		if _, found, _ := store.Lease(ctx, "svc", "lse_"+name); found != wantKept {
			t.Errorf("lease %s kept = %v, want %v", name, found, wantKept)
		}
	}
}

func TestLeaseMigrationUpgradesExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("DROP TABLE leases"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("DELETE FROM schema_migrations WHERE version>=11"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if result, err := store.CreateLease(context.Background(), newLeaseRow("lse_a", "svc", "k", "h", 1, time.Now()), 4); err != nil || result.Outcome != LeaseInserted {
		t.Fatalf("create after migration = %+v, %v", result, err)
	}
	var applied int
	if err := store.DB().QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version=11").Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("migration v11 recorded %d times, err=%v", applied, err)
	}
}

// A database from before create_sent holds leases the old gateway sent to their
// node right after storing them. None of them may look unsent.
func TestCreateSentMigrationMarksExistingLeasesSent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_old", "svc", "k", "h", 1, time.Now()), 4); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"ALTER TABLE leases DROP COLUMN create_sent", "DELETE FROM schema_migrations WHERE version=12"} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if row, _, err := store.Lease(ctx, "", "lse_old"); err != nil || !row.CreateSent {
		t.Fatalf("lease from before the migration: create_sent = %v, err = %v", row.CreateSent, err)
	}
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_new", "svc", "k2", "h", 1, time.Now()), 4); err != nil {
		t.Fatal(err)
	}
	if row, _, err := store.Lease(ctx, "", "lse_new"); err != nil || row.CreateSent {
		t.Fatalf("lease stored after the migration: create_sent = %v, err = %v", row.CreateSent, err)
	}
	sent, err := store.UpdateLease(ctx, "lse_new", func(row *LeaseRow) error { row.CreateSent = true; return nil })
	if err != nil || !sent.CreateSent {
		t.Fatalf("UpdateLease = %+v, %v", sent, err)
	}
	if row, _, _ := store.Lease(ctx, "", "lse_new"); !row.CreateSent {
		t.Fatal("create_sent did not persist")
	}
}

func TestLeaseRefURLsSkipsLeasesWithoutOne(t *testing.T) {
	store := openLeaseStore(t)
	ctx := context.Background()
	with := newLeaseRow("lse_with", "svc", "a", "h", 1, time.Now())
	with.RefURL = "https://example.test/run/1"
	if _, err := store.CreateLease(ctx, with, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateLease(ctx, newLeaseRow("lse_without", "svc", "b", "h", 1, time.Now()), 10); err != nil {
		t.Fatal(err)
	}
	refs, err := store.LeaseRefURLs(ctx, []string{"lse_with", "lse_without", "lse_unknown"})
	if err != nil || len(refs) != 1 || refs["lse_with"] != with.RefURL {
		t.Fatalf("refs = %v, %v", refs, err)
	}
}

func ptr[T any](v T) *T { return &v }

func leaseGPU(index int, uuid *string, numa *int) model.LeaseGPU {
	return model.LeaseGPU{Index: index, UUID: uuid, NUMANode: numa, Vendor: "AMD", Model: "MI350X"}
}
