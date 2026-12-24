package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kaitou-1412/ingest-and-merge-service/data"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
)

// open gives each test empty tables. TEST_DATABASE_URL must be a throwaway database.
func open(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	s, err := Open(t.Context(), url, merge.DefaultRules)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.pool.Exec(t.Context(), `TRUNCATE member_versions, claims, member_refs, golden_members,
		merge_reviews, ingest_runs, dead_letters, merge_audit, feed_flips`); err != nil {
		t.Fatal(err)
	}
	return s
}

func ingestFile(t *testing.T, s *Store, tenant, name string) Run {
	t.Helper()
	b, err := data.Files.ReadFile(tenant + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	f := s.IngestMembers
	if name == "recent_claims.json" {
		f = s.IngestClaims
	}
	run, err := f(context.Background(), tenant, b)
	if err != nil {
		t.Error(err)
	}
	return run
}

var files = []string{"members_page_1.json", "members_page_2.json", "members_page_3.json", "recent_claims.json", "members_v2_overlap.json"}

func snapshot(t *testing.T, s *Store, tenant string) ([]Member, Counts) {
	t.Helper()
	ms, err := s.Search(t.Context(), tenant, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.Status(t.Context(), tenant)
	if err != nil {
		t.Fatal(err)
	}
	return ms, st.Counts
}

func TestReplayChangesNothing(t *testing.T) {
	s := open(t)
	for _, f := range files {
		ingestFile(t, s, "lakeshore", f)
	}
	before, counts := snapshot(t, s, "lakeshore")
	want := Counts{SourceIDs: 116, GoldenMembers: 113, MergedPeople: 3, OptedOut: 17, GapsClosed: 4, Claims: 8,
		Unassigned: 1, Stale: 112, Reviews: 4, ReviewID: 4}
	if counts != want {
		t.Fatalf("counts = %+v, want %+v", counts, want)
	}
	var wg sync.WaitGroup // concurrent replays must be just as harmless
	for _, f := range append(files, files...) {
		wg.Go(func() {
			if r := ingestFile(t, s, "lakeshore", f); r.Inserted != 0 || r.GoldenChanged != 0 || r.Duplicates != r.Received {
				t.Errorf("replay of %s changed data: %+v", f, r)
			}
		})
	}
	wg.Wait()
	after, counts2 := snapshot(t, s, "lakeshore")
	if counts2 != counts || !reflect.DeepEqual(before, after) {
		t.Error("replay changed counts or values")
	}
}

func TestFileOrderDoesNotMatter(t *testing.T) {
	values := func(order ...int) []merge.Golden {
		s := open(t)
		for _, i := range order {
			ingestFile(t, s, "lakeshore", files[i])
		}
		ms, _ := snapshot(t, s, "lakeshore")
		var out []merge.Golden
		for _, m := range ms { // opaque IDs are random per database
			out = append(out, m.Golden)
		}
		return out
	}
	if !reflect.DeepEqual(values(0, 1, 2, 3, 4), values(4, 3, 2, 0, 1)) {
		t.Error("golden records depend on file order")
	}
}

func TestMergedIDsKeepResolving(t *testing.T) {
	s := open(t)
	page := func(id, first string) []byte {
		b, _ := json.Marshal(map[string]any{"snapshot_date": "2026-12-16", "data": []any{map[string]any{
			"member_id": id, "first_name": first, "last_name": "Test", "birth_year": 1950, "phone": "8045550100"}}})
		return b
	}
	if _, err := s.IngestMembers(t.Context(), "lakeshore", page("SYN-M-2", "Bill")); err != nil {
		t.Fatal(err)
	}
	first, err := s.Get(t.Context(), "lakeshore", "SYN-M-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestMembers(t.Context(), "lakeshore", page("SYN-M-1", "William")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first.ID, "SYN-M-1", "SYN-M-2"} {
		m, err := s.Get(t.Context(), "lakeshore", id)
		if err != nil || m.PrimaryID != "SYN-M-1" || len(m.SourceIDs) != 2 {
			t.Errorf("%s resolved to %+v, %v", id, m, err)
		}
	}
}

func TestTenantsAreIsolated(t *testing.T) {
	s := open(t)
	ingestFile(t, s, "lakeshore", files[0])
	ingestFile(t, s, "northfield", files[0])

	shared := "SYN-M-024166" // exists in both tenants as different people
	a, errA := s.Get(t.Context(), "lakeshore", shared)
	b, errB := s.Get(t.Context(), "northfield", shared)
	if errA != nil || errB != nil || a.LastName == b.LastName || a.ID == b.ID {
		t.Fatalf("shared source ID crossed tenants: %v %v", errA, errB)
	}
	if _, err := s.Get(t.Context(), "northfield", a.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a golden ID resolved in another tenant: %v", err)
	}

	// Even SQL with no tenant filter sees one tenant, and cannot write to another.
	err := s.tenantTx(t.Context(), "northfield", func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(t.Context(), `SELECT count(DISTINCT tenant_id) FROM golden_members`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("unfiltered query saw %d tenants", n)
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO claims (tenant_id, content_hash, record) VALUES ('lakeshore','x','{}')`)
		if err == nil {
			t.Error("wrote to another tenant")
		}
		return err
	})
	if err == nil {
		t.Error("expected the cross-tenant write to fail")
	}
}

func TestBadRecordsAreDeadLetteredOnce(t *testing.T) {
	s := open(t)
	body := []byte(`{"snapshot_date":"2026-12-16","data":[{"first_name":"NoID"},{"member_id":"SYN-M-1"}]}`)
	for range 2 {
		if _, err := s.IngestMembers(t.Context(), "lakeshore", body); err != nil {
			t.Fatal(err)
		}
	}
	if _, c := snapshot(t, s, "lakeshore"); c.DeadLetters != 1 || c.GoldenMembers != 1 {
		t.Errorf("counts = %+v", c)
	}
}
