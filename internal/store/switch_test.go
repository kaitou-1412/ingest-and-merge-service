package store

import (
	"errors"
	"reflect"
	"testing"
)

func loadAll(t *testing.T) *Store {
	t.Helper()
	s := open(t)
	for _, f := range files {
		ingestFile(t, s, "lakeshore", f)
	}
	return s
}

func flip(t *testing.T, s *Store, to, wantChange bool) {
	t.Helper()
	if changed, _, err := s.SetV2(t.Context(), "lakeshore", to, "ingest"); err != nil || changed != wantChange {
		t.Fatalf("SetV2(%v) changed = %v, %v", to, changed, err)
	}
}

func TestSwitchOffServesV1WithV2Blocks(t *testing.T) {
	s := loadAll(t)
	flip(t, s, false, true)
	if _, c := snapshot(t, s, "lakeshore"); c.GoldenMembers != 112 || c.Unassigned != 0 || c.OptedOut != 17 || c.Stale != 112 {
		t.Errorf("counts = %+v", c)
	}
	if m, err := s.Get(t.Context(), "lakeshore", "SYN-M-694573"); err != nil || !m.OptOut {
		t.Errorf("a v2 opt-out was lifted: %v", err)
	}
	if m, err := s.Get(t.Context(), "lakeshore", "SYN-M-124127"); err != nil || m.Enrollment != "deceased" {
		t.Errorf("a v2 deceased flag was lifted: %v", err)
	}
	if _, err := s.Get(t.Context(), "lakeshore", "SYN-M-999104"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a v2-only member is still served: %v", err)
	}
	// Pages that arrive while v2 is off are stored but not used.
	if r := ingestFile(t, s, "lakeshore", "members_v2_overlap.json"); r.GoldenChanged != 0 {
		t.Errorf("a v2 page changed %d records while off", r.GoldenChanged)
	}
}

func TestSwitchBackRestoresEverythingAndLogsEachFlip(t *testing.T) {
	s := loadAll(t)
	before, _ := snapshot(t, s, "lakeshore")
	flip(t, s, true, false) // already on: nothing to log
	flip(t, s, false, true)
	flip(t, s, false, false)
	flip(t, s, true, true)
	if after, _ := snapshot(t, s, "lakeshore"); !reflect.DeepEqual(before, after) {
		t.Error("switching off and on changed the records")
	}
	st, err := s.Status(t.Context(), "lakeshore")
	if err != nil || !st.V2On || len(st.Flips) != 2 || !st.Flips[0].V2On || st.Flips[1].V2On || st.Flips[0].Role != "ingest" {
		t.Errorf("flips = %+v, %v", st.Flips, err)
	}
	if other, _ := s.Status(t.Context(), "northfield"); len(other.Flips) != 0 {
		t.Error("another tenant can see the switch history")
	}
}
