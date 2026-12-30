package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSearchExpressionFiltersSessionFactsAndJobs(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	createSearchSession(t, store, "alpha", "node-a", "server-a", "alice", "training alpha", now.Add(-time.Hour), now.Add(time.Hour), []int{0, 1})
	createSearchSession(t, store, "beta", "node-b", "server-b", "bob", "evaluation", now.Add(-3*time.Hour), now.Add(-2*time.Hour), []int{2})
	createSearchSession(t, store, "revoked", "node-a", "server-a", "alice", "cancelled", now.Add(-time.Hour), now.Add(time.Hour), []int{3})
	if _, err := store.DB().Exec("UPDATE reservation_sessions SET revoked_at_ms=? WHERE session_id='revoked'", now.Add(-30*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE session_gpu_summaries SET observed_ms=1000,busy_ms=500,utilization_integral=8000,
		memory_integral=4096000,memory_observed_ms=1000,peak_memory_bytes=8192 WHERE session_id='alpha'`); err != nil {
		t.Fatal(err)
	}
	insertSearchJob(t, store, "node-a", "job-alpha", "alpha", "gpuardian_run", "run", []string{"python", "train.py"}, 0, []int{0, 1}, now.Add(-20*time.Minute))
	insertSearchJob(t, store, "node-b", "job-beta", "beta", "authorized_process", "user", []string{"bash", "evaluate.sh"}, 2, []int{2}, now.Add(-150*time.Minute))

	t.Run("and groups with or rules", func(t *testing.T) {
		expression := SearchExpression{Groups: []SearchGroup{
			{Rules: []SearchRule{searchRule("purpose", "contains", "alpha"), searchRule("status", "equals", "revoked")}},
			{Rules: []SearchRule{searchRule("job.command", "contains", "train.py"), searchRule("job.exit_code", "equals", 99)}},
		}}
		summary, sessions, _, err := store.Search(ctx, expression, SearchSort{}, 50, SearchCursor{})
		if err != nil {
			t.Fatal(err)
		}
		if summary.Sessions != 1 || summary.Jobs != 1 || len(sessions) != 1 || sessions[0].ID != "alpha" {
			t.Fatalf("unexpected search result: summary=%+v sessions=%+v", summary, sessions)
		}
	})

	t.Run("server scope", func(t *testing.T) {
		summary, sessions, _, err := store.Search(ctx, SearchExpression{ServerID: "server-b"}, SearchSort{}, 50, SearchCursor{})
		if err != nil {
			t.Fatal(err)
		}
		if summary.Sessions != 1 || len(sessions) != 1 || sessions[0].ID != "beta" {
			t.Fatalf("unexpected server-scoped result: summary=%+v sessions=%+v", summary, sessions)
		}
	})

	t.Run("free text searches session purpose only", func(t *testing.T) {
		for _, query := range []string{"training alpha", "alpha", "NING AL", "tr"} {
			_, sessions, _, err := store.Search(ctx, SearchExpression{Query: query}, SearchSort{}, 50, SearchCursor{})
			if err != nil || len(sessions) != 1 || sessions[0].ID != "alpha" {
				t.Fatalf("purpose query %q result=%+v err=%v", query, sessions, err)
			}
		}
		var sessions []Session
		var err error
		for _, query := range []string{"evaluate.sh", "revoked", "2"} {
			_, sessions, _, err = store.Search(ctx, SearchExpression{Query: query}, SearchSort{}, 50, SearchCursor{})
			if err != nil || len(sessions) != 0 {
				t.Fatalf("non-purpose query %q result=%+v err=%v", query, sessions, err)
			}
		}
		_, sessions, _, err = store.Search(ctx, SearchExpression{Query: `alpha%' OR 1=1 --`}, SearchSort{}, 50, SearchCursor{})
		if err != nil || len(sessions) != 0 {
			t.Fatalf("literal free text result=%+v err=%v", sessions, err)
		}
	})

	t.Run("metrics gpu and job details", func(t *testing.T) {
		expression := SearchExpression{Groups: []SearchGroup{
			{Rules: []SearchRule{searchRule("average_utilization_percent", "gt", 7)}},
			{Rules: []SearchRule{searchRule("gpu", "equals", 1)}},
			{Rules: []SearchRule{searchRule("job.gpu", "equals", 0)}},
			{Rules: []SearchRule{searchRule("job.source", "equals", "gpuardian_run")}},
		}}
		_, sessions, _, err := store.Search(ctx, expression, SearchSort{}, 50, SearchCursor{})
		if err != nil || len(sessions) != 1 || sessions[0].ID != "alpha" {
			t.Fatalf("metric/job result=%+v err=%v", sessions, err)
		}
	})

	t.Run("time overlap", func(t *testing.T) {
		expression := SearchExpression{Groups: []SearchGroup{{Rules: []SearchRule{
			searchRule("session_window", "overlaps", []string{now.Add(-40 * time.Minute).Format(time.RFC3339), now.Add(10 * time.Minute).Format(time.RFC3339)}),
		}}}}
		_, sessions, _, err := store.Search(ctx, expression, SearchSort{}, 50, SearchCursor{})
		if err != nil || len(sessions) != 2 || sessions[0].ID != "revoked" || sessions[1].ID != "alpha" {
			t.Fatalf("time overlap result=%+v err=%v", sessions, err)
		}
	})

	t.Run("null metric and negative job rule", func(t *testing.T) {
		expression := SearchExpression{Groups: []SearchGroup{
			{Rules: []SearchRule{searchRuleWithoutValue("average_utilization_percent", "is_empty")}},
			{Rules: []SearchRule{searchRule("job.command", "not_contains", "train.py")}},
		}}
		_, sessions, _, err := store.Search(ctx, expression, SearchSort{}, 50, SearchCursor{})
		if err != nil {
			t.Fatal(err)
		}
		if len(sessions) != 2 || sessions[0].ID != "revoked" || sessions[1].ID != "beta" {
			t.Fatalf("unexpected null/negative result: %+v", sessions)
		}
	})

	t.Run("literal injection-like text", func(t *testing.T) {
		_, sessions, _, err := store.Search(ctx, SearchExpression{Groups: []SearchGroup{{Rules: []SearchRule{
			searchRule("purpose", "contains", `alpha%' OR 1=1 --`),
		}}}}, SearchSort{}, 50, SearchCursor{})
		if err != nil || len(sessions) != 0 {
			t.Fatalf("literal text result=%+v err=%v", sessions, err)
		}
	})
}

func TestSearchExpressionValidationAndCursor(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	createSearchSession(t, store, "first", "node", "server", "alice", "first", now.Add(-time.Hour), now.Add(time.Hour), []int{0})
	createSearchSession(t, store, "second", "node", "server", "alice", "second", now.Add(-2*time.Hour), now.Add(-time.Hour), []int{0})
	_, firstPage, cursor, err := store.Search(context.Background(), SearchExpression{}, SearchSort{}, 1, SearchCursor{})
	if err != nil || len(firstPage) != 1 || firstPage[0].ID != "first" {
		t.Fatalf("first page=%+v err=%v", firstPage, err)
	}
	_, secondPage, _, err := store.Search(context.Background(), SearchExpression{}, SearchSort{}, 1, cursor)
	if err != nil || len(secondPage) != 1 || secondPage[0].ID != "second" {
		t.Fatalf("second page=%+v err=%v", secondPage, err)
	}
	_, sorted, sortCursor, err := store.Search(context.Background(), SearchExpression{}, SearchSort{Field: "purpose", Direction: "asc"}, 1, SearchCursor{})
	if err != nil || len(sorted) != 1 || sorted[0].ID != "first" {
		t.Fatalf("sorted first page=%+v err=%v", sorted, err)
	}
	_, sortedNext, _, err := store.Search(context.Background(), SearchExpression{}, SearchSort{Field: "purpose", Direction: "asc"}, 1, sortCursor)
	if err != nil || len(sortedNext) != 1 || sortedNext[0].ID != "second" {
		t.Fatalf("sorted second page=%+v err=%v", sortedNext, err)
	}
	_, _, _, err = store.Search(context.Background(), SearchExpression{Groups: []SearchGroup{{Rules: []SearchRule{searchRule("unknown", "equals", "x")}}}}, SearchSort{}, 10, SearchCursor{})
	if !errors.Is(err, ErrInvalidSearchFilter) {
		t.Fatalf("unknown field error=%v", err)
	}
	tooMany := SearchExpression{Groups: make([]SearchGroup, maxSearchGroups+1)}
	if _, _, _, err := store.Search(context.Background(), tooMany, SearchSort{}, 10, SearchCursor{}); !errors.Is(err, ErrInvalidSearchFilter) {
		t.Fatalf("group limit error=%v", err)
	}
	if _, _, _, err := store.Search(context.Background(), SearchExpression{}, SearchSort{Field: "private_sql", Direction: "asc"}, 10, SearchCursor{}); !errors.Is(err, ErrInvalidSearchFilter) {
		t.Fatalf("sort validation error=%v", err)
	}
	if _, _, _, err := store.Search(context.Background(), SearchExpression{Query: strings.Repeat("x", maxSearchStringBytes+1)}, SearchSort{}, 10, SearchCursor{}); !errors.Is(err, ErrInvalidSearchFilter) {
		t.Fatalf("query length error=%v", err)
	}
	revokedSummary, err := store.Summary(context.Background(), SessionFilter{Status: "revoked"})
	if err != nil || revokedSummary.Sessions != 0 {
		t.Fatalf("legacy status summary=%+v err=%v", revokedSummary, err)
	}
}

func TestSearchListsActiveSessionsFirst(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for _, session := range []struct {
		id           string
		starts, ends time.Duration
	}{
		{id: "scheduled", starts: time.Hour, ends: 2 * time.Hour},
		{id: "new-completed", starts: -2 * time.Hour, ends: -time.Hour},
		{id: "new-active", starts: -3 * time.Hour, ends: time.Hour},
		{id: "old-completed", starts: -40 * time.Hour, ends: -30 * time.Hour},
		{id: "running-claim", starts: -50 * time.Hour, ends: -49 * time.Hour},
		{id: "old-active", starts: -60 * time.Hour, ends: time.Hour},
		{id: "revoked", starts: -70 * time.Hour, ends: time.Hour},
	} {
		createSearchSession(t, store, session.id, "node", "server", "alice", "run", now.Add(session.starts), now.Add(session.ends), []int{0})
	}
	if _, err := store.DB().Exec("UPDATE reservation_sessions SET kind='claimed_run',finalized_at_ms=NULL WHERE session_id='running-claim'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("UPDATE reservation_sessions SET revoked_at_ms=? WHERE session_id='revoked'", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	want := []string{"new-active", "running-claim", "old-active", "scheduled", "new-completed", "old-completed", "revoked"}
	for _, test := range []struct {
		name       string
		expression SearchExpression
	}{
		{name: "unfiltered", expression: SearchExpression{ServerID: "server"}},
		{name: "filtered", expression: SearchExpression{ServerID: "server", Query: "run"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			cursor := SearchCursor{}
			for range want {
				page, next, err := store.SearchPage(ctx, test.expression, SearchSort{Field: "active_first", Direction: "desc"}, 2, cursor)
				if err != nil {
					t.Fatal(err)
				}
				if len(page) == 0 {
					break
				}
				for _, session := range page {
					got = append(got, session.ID)
				}
				cursor = next
			}
			if !slices.Equal(got, want) {
				t.Fatalf("order = %v, want %v", got, want)
			}
		})
	}
}

func TestSearchSortsByKind(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	createSearchSession(t, store, "reservation", "node", "server", "alice", "a", now.Add(-time.Hour), now, []int{0})
	createSearchSession(t, store, "claim", "node", "server", "alice", "b", now.Add(-2*time.Hour), now, []int{0})
	if _, err := store.DB().Exec("UPDATE reservation_sessions SET kind='claimed_run' WHERE session_id='claim'"); err != nil {
		t.Fatal(err)
	}
	page, _, err := store.SearchPage(context.Background(), SearchExpression{}, SearchSort{Field: "kind", Direction: "asc"}, 10, SearchCursor{})
	if err != nil || len(page) != 2 || page[0].ID != "claim" {
		t.Fatalf("page = %+v, err = %v", page, err)
	}
}

func TestDailySummaryCachesThirtyDayWindow(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	at := utcDayStart(time.Now()).Add(12 * time.Hour)
	createSearchSession(t, store, "recent", "node", "server", "alice", "recent", at.Add(-48*time.Hour), at.Add(-47*time.Hour), []int{0})
	createSearchSession(t, store, "old", "node", "server", "alice", "old", at.Add(-40*24*time.Hour), at.Add(-40*24*time.Hour+time.Hour), []int{0})
	createSearchSession(t, store, "crossing", "node", "server", "alice", "crossing", at.Add(-40*24*time.Hour), at.Add(time.Hour), []int{1})

	first, err := store.RefreshDailySummary(ctx, "server", at)
	if err != nil {
		t.Fatal(err)
	}
	if first.Sessions != 2 || first.ReservedGPUHours != 30*24+1 || first.WindowStart == nil || first.WindowEnd == nil || first.UpdatedAt == nil ||
		!first.WindowStart.Equal(at.Add(-dailySummaryWindow)) || !first.WindowEnd.Equal(at) {
		t.Fatalf("first daily summary = %+v", first)
	}

	createSearchSession(t, store, "same-day", "node", "server", "alice", "same day", at.Add(-time.Hour), at.Add(time.Hour), []int{1})
	cached, err := store.DailySummary(ctx, "server", at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if cached.Sessions != 2 || cached.UpdatedAt == nil || !cached.UpdatedAt.Equal(at) {
		t.Fatalf("same-day cache was recomputed: %+v", cached)
	}

	nextDay := at.Add(24 * time.Hour)
	refreshed, err := store.DailySummary(ctx, "server", nextDay)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Sessions != 3 || refreshed.UpdatedAt == nil || !refreshed.UpdatedAt.Equal(nextDay) {
		t.Fatalf("next-day summary = %+v", refreshed)
	}
	var rows int
	if err := store.DB().QueryRow("SELECT COUNT(*) FROM history_daily_summaries WHERE server_id='server'").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("daily summary cache rows = %d, error = %v", rows, err)
	}
}

func TestPurposeSearchMigrationBackfillsAndMaintainsIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	createSearchSession(t, store, "legacy", "node", "server", "alice", "Legacy Training Session", now.Add(-time.Hour), now.Add(time.Hour), []int{0})
	if _, err := store.DB().Exec(`
DROP TRIGGER session_purpose_fts_insert;
DROP TRIGGER session_purpose_fts_update;
DROP TRIGGER session_purpose_fts_delete;
DROP TABLE session_purpose_fts;
DROP INDEX sessions_purpose_idx;
DELETE FROM schema_migrations WHERE version=6;
`); err != nil {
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
	_, sessions, _, err := store.Search(context.Background(), SearchExpression{Query: "training"}, SearchSort{}, 50, SearchCursor{})
	if err != nil || len(sessions) != 1 || sessions[0].ID != "legacy" {
		t.Fatalf("backfilled search result=%+v err=%v", sessions, err)
	}
	if _, err := store.DB().Exec("UPDATE reservation_sessions SET purpose='Renamed Evaluation Session' WHERE session_id='legacy'"); err != nil {
		t.Fatal(err)
	}
	_, sessions, _, err = store.Search(context.Background(), SearchExpression{Query: "evaluation"}, SearchSort{}, 50, SearchCursor{})
	if err != nil || len(sessions) != 1 || sessions[0].ID != "legacy" {
		t.Fatalf("updated search result=%+v err=%v", sessions, err)
	}
	_, sessions, _, err = store.Search(context.Background(), SearchExpression{Query: "training"}, SearchSort{}, 50, SearchCursor{})
	if err != nil || len(sessions) != 0 {
		t.Fatalf("stale search result=%+v err=%v", sessions, err)
	}
	if _, err := store.DB().Exec("DELETE FROM reservation_sessions WHERE session_id='legacy'"); err != nil {
		t.Fatal(err)
	}
	_, sessions, _, err = store.Search(context.Background(), SearchExpression{Query: "evaluation"}, SearchSort{}, 50, SearchCursor{})
	if err != nil || len(sessions) != 0 {
		t.Fatalf("deleted search result=%+v err=%v", sessions, err)
	}
}

func createSearchSession(t *testing.T, store *Store, id, node, server, owner, purpose string, starts, expires time.Time, gpus []int) {
	t.Helper()
	if err := store.PrepareSession(context.Background(), id, node, server, server, owner, purpose, starts, expires, gpus); err != nil {
		t.Fatal(err)
	}
	reservations := make([]string, len(gpus))
	for index := range reservations {
		reservations[index] = fmt.Sprintf("%s-reservation-%d", id, index)
	}
	if err := store.ConfirmSession(context.Background(), id, id+"-group", reservations, gpus); err != nil {
		t.Fatal(err)
	}
}

func insertSearchJob(t *testing.T, store *Store, node, id, session, source, mode string, command []string, exitCode int, gpus []int, started time.Time) {
	t.Helper()
	commandJSON, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO jobs(node_id,job_id,session_id,authorization_id,source,mode,holder,command_json,
		started_at_ms,finished_at_ms,start_precision,finish_precision,exit_code,end_reason,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, node, id, session, "auth-"+id, source, mode, "holder", string(commandJSON),
		started.UnixMilli(), started.Add(time.Minute).UnixMilli(), "exact", "exact", exitCode, "cgroup_empty", started.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, gpu := range gpus {
		if _, err := store.DB().Exec("INSERT INTO job_gpus(node_id,job_id,gpu) VALUES(?,?,?)", node, id, gpu); err != nil {
			t.Fatal(err)
		}
	}
}

func searchRule(field, operator string, value any) SearchRule {
	data, _ := json.Marshal(value)
	return SearchRule{Field: field, Operator: operator, Value: data}
}

func searchRuleWithoutValue(field, operator string) SearchRule {
	return SearchRule{Field: field, Operator: operator}
}
