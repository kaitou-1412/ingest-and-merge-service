package merge_test

import (
	"slices"
	"testing"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
)

func TestBlankInNewerVersionOfSameIDDoesNotEraseOrSplit(t *testing.T) {
	full := rec("1", "Pat", func(r *merge.Record) { r.LastContact = at("2026-12-01T00:00:00Z") })
	blank := rec("1", "", func(r *merge.Record) {
		r.LastContact, r.Phone, r.BirthYear, r.Hash = at("2026-12-10T00:00:00Z"), "", 0, "z"
	})
	got := build([]merge.Record{full, blank, rec("2", "Patricia")}).Golden
	if len(got) != 1 {
		t.Fatalf("a blank split one person into %d", len(got))
	}
	if g := got[0]; g.Phone != full.Phone || g.BirthYear != full.BirthYear {
		t.Errorf("a blank erased the phone or birth year: %q %d", g.Phone, g.BirthYear)
	}
}

func TestUnknownGapListDoesNotCloseGaps(t *testing.T) {
	unknown := rec("1", "Pat", func(r *merge.Record) { r.SnapshotDate, r.OpenGaps, r.Hash = date("2026-12-20"), nil, "z" })
	if g := build([]merge.Record{rec("1", "Pat"), unknown}).Golden[0]; !slices.Equal(g.OpenGaps, []string{"CBP"}) {
		t.Errorf("open gaps = %v; a missing list is not an empty one", g.OpenGaps)
	}
}

func TestFirstNames(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		same bool
	}{
		{"Bill", "William", true}, {"William", "Bill", true}, {"Bill", "Will", true}, // both short for William
		{"Bill", "Bob", false}, {"Patricia", "Patrick", false}, {"Lupe", "Guadalupe", true},
	} {
		got := len(build([]merge.Record{rec("1", tt.a), rec("2", tt.b)}).Golden) == 1
		if got != tt.same {
			t.Errorf("%s and %s merged = %v", tt.a, tt.b, got)
		}
	}
}
