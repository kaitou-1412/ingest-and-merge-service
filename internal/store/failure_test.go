package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/source"
)

// Each table is taken away in turn. Whatever step then fails, the page must
// leave nothing behind.
func TestFailedIngestLeavesNothingBehind(t *testing.T) {
	s := open(t)
	ingestFile(t, s, "lakeshore", files[0])
	before, counts := snapshot(t, s, "lakeshore")
	// A nickname match and a twin exercise every write; the last row is rejected.
	page := []byte(`{"snapshot_date":"2026-12-17","data":[
		{"member_id":"A1","first_name":"Bill","last_name":"T","birth_year":1950,"phone":"8045550100","open_gaps":[]},
		{"member_id":"A2","first_name":"William","last_name":"T","birth_year":1950,"phone":"8045550100","open_gaps":[]},
		{"member_id":"A3","first_name":"Ann","last_name":"T","birth_year":1950,"phone":"8045550100","open_gaps":[]}, {}]}`)
	for _, table := range []string{"member_versions", "claims", "member_refs", "golden_members",
		"merge_reviews", "ingest_runs", "dead_letters", "merge_audit", "feed_flips"} {
		t.Run(table, func(t *testing.T) {
			rename := func(from, to string) {
				if _, err := s.pool.Exec(context.Background(), "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
					t.Fatal(err)
				}
			}
			rename(table, table+"_gone")
			_, err := s.IngestMembers(t.Context(), "lakeshore", page)
			rename(table+"_gone", table)
			if SafeError(err) != "postgres 42P01" {
				t.Errorf("error = %v", err)
			}
			after, counts2 := snapshot(t, s, "lakeshore")
			if counts2 != counts || !reflect.DeepEqual(before, after) {
				t.Error("a failed page left changes behind")
			}
		})
	}
	run, err := s.IngestMembers(t.Context(), "lakeshore", page)
	if err != nil || run.Inserted != 3 || run.Rejected != 1 {
		t.Errorf("retry after the fault: %+v, %v", run, err)
	}
	if _, c := snapshot(t, s, "lakeshore"); c.Reviews != 1 {
		t.Errorf("reviews = %d, want the twin flagged", c.Reviews)
	}
}

func TestUnusablePageIsRecordedAsFailed(t *testing.T) {
	s := open(t)
	for _, f := range []func(context.Context, string, []byte) (Run, error){s.IngestMembers, s.IngestClaims} {
		if _, err := f(t.Context(), "lakeshore", []byte(`{}`)); !errors.Is(err, source.ErrPage) {
			t.Errorf("err = %v", err)
		}
	}
	st, err := s.Status(t.Context(), "lakeshore")
	if err != nil || len(st.Runs) != 2 || st.Runs[0].Status != "failed" {
		t.Errorf("runs = %+v, %v", st.Runs, err)
	}
	s.Close()
	if _, err := s.IngestClaims(t.Context(), "lakeshore", []byte(`{}`)); err == nil || errors.Is(err, source.ErrPage) {
		t.Errorf("an unrecorded failure must surface the database error, got %v", err)
	}
	if s.Ping(t.Context()) == nil {
		t.Error("ping succeeded on a closed store")
	}
}

func TestMergeAuditRecordsMergesAndSplits(t *testing.T) {
	s := open(t)
	page := func(snapshot, contact, first string) []byte {
		return fmt.Appendf(nil, `{"snapshot_date":%q,"data":[
			{"member_id":"A1","first_name":"William","last_name":"T","birth_year":1950,"phone":"8045550100"},
			{"member_id":"A2","first_name":%q,"last_name":"T","birth_year":1950,"phone":"8045550100","last_contact_at":%q}]}`, snapshot, first, contact)
	}
	// The source later corrects Bill to Ann, so the merge must undo itself.
	for _, p := range [][]byte{page("2026-12-16", "2026-12-01T00:00:00Z", "Bill"), page("2026-12-17", "2026-12-02T00:00:00Z", "Ann")} {
		if _, err := s.IngestMembers(t.Context(), "lakeshore", p); err != nil {
			t.Fatal(err)
		}
	}
	var actions []string
	if err := s.tenantTx(t.Context(), "lakeshore", func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT array_agg(action ORDER BY id) FROM merge_audit`).Scan(&actions)
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(actions, " ") != "merged split" {
		t.Errorf("audit = %v", actions)
	}
	if m, err := s.Get(t.Context(), "lakeshore", "A2"); err != nil || m.PrimaryID != "A2" {
		t.Errorf("after the split A2 resolves to %q, %v", m.PrimaryID, err)
	}
}

func TestOpenErrorsHideThePassword(t *testing.T) {
	for url, want := range map[string]string{
		"postgres://u:hunter2@h:bad/x":                         "invalid DATABASE_URL",
		"postgres://u:hunter2@127.0.0.1:1/x?connect_timeout=2": "cannot connect to the database",
	} {
		_, err := Open(t.Context(), url, merge.DefaultRules)
		if got := SafeError(err); got != want {
			t.Errorf("SafeError = %q, want %q", got, want)
		}
	}
}

func TestSafeErrorNeverRepeatsTheMessage(t *testing.T) {
	for want, err := range map[string]error{
		"":               nil,
		"postgres 23505": &pgconn.PgError{Code: "23505", Detail: "Key (name)=(Margaret)"},
		"timeout":        fmt.Errorf("Margaret: %w", context.DeadlineExceeded),
		"cancelled":      fmt.Errorf("Margaret: %w", context.Canceled),
		"internal error": errors.New("Margaret"),
	} {
		if got := SafeError(err); got != want {
			t.Errorf("SafeError = %q, want %q", got, want)
		}
	}
}
