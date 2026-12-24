package merge_test

import (
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/source"
)

var snap = date("2026-12-16")

func date(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	t = t.UTC()
	return &t
}

func rec(id, first string, edit ...func(*merge.Record)) merge.Record {
	r := merge.Record{MemberID: id, FirstName: first, LastName: "Ibarra", Sex: "F", BirthYear: 1942,
		Phone: "8045550159", CareManager: "Ito M.", OpenGaps: []string{"CBP"}, Enrollment: "active",
		SnapshotDate: snap, Hash: id}
	for _, e := range edit {
		e(&r)
	}
	return r
}

func build(rs []merge.Record, cs ...merge.Claim) merge.Result {
	return merge.Build(rs, cs, merge.DefaultRules, true)
}

func TestMatching(t *testing.T) {
	set := func(f func(*merge.Record)) func(*merge.Record) { return f }
	tests := []struct {
		name            string
		in              []merge.Record
		people, reviews int
	}{
		{"nickname merges", []merge.Record{rec("1", "Pat"), rec("2", "Patricia")}, 1, 0},
		{"case and space are ignored", []merge.Record{rec("1", " pat"), rec("2", "PATRICIA")}, 1, 0},
		{"spouses stay apart", []merge.Record{rec("1", "Patricia"),
			rec("2", "Robert", set(func(r *merge.Record) { r.Sex, r.BirthYear = "M", 1940 }))}, 2, 0},
		{"phone alone never merges", []merge.Record{rec("1", "Patricia"),
			rec("2", "Patricia", set(func(r *merge.Record) { r.LastName = "Zamora" }))}, 2, 0},
		{"twins are flagged, not merged", []merge.Record{rec("1", "Anna"), rec("2", "Clara")}, 2, 1},
		{"sex mismatch is flagged, not merged", []merge.Record{rec("1", "Pat"),
			rec("2", "Pat", set(func(r *merge.Record) { r.Sex = "M" }))}, 2, 1},
		{"nickname cannot chain two people together", []merge.Record{rec("1", "Pat"), rec("2", "Patricia"), rec("3", "Patrick")}, 3, 1},
		{"blank phones never match", []merge.Record{
			rec("1", "Pat", set(func(r *merge.Record) { r.Phone = "" })),
			rec("2", "Pat", set(func(r *merge.Record) { r.Phone = "" }))}, 2, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := build(tt.in)
			if len(got.Golden) != tt.people || len(got.Reviews) != tt.reviews {
				t.Errorf("got %d people, %d reviews; want %d, %d", len(got.Golden), len(got.Reviews), tt.people, tt.reviews)
			}
		})
	}
}

func TestNewestInstantWinsAcrossOffsets(t *testing.T) {
	// 10:30-06:00 is 16:30Z, later than 12:00Z although its clock time is earlier.
	older := rec("1", "Pat", func(r *merge.Record) { r.LastContact, r.CareManager = at("2026-08-24T12:00:00Z"), "Old" })
	newer := rec("2", "Patricia", func(r *merge.Record) { r.LastContact, r.CareManager = at("2026-08-24T10:30:00-06:00"), "New" })
	for _, in := range [][]merge.Record{{older, newer}, {newer, older}} {
		if g := build(in).Golden[0]; g.CareManager != "New" {
			t.Errorf("care manager = %q, want the newest instant's", g.CareManager)
		}
	}
}

func TestLateOldVersionDoesNotOverwriteAndBlankDoesNotErase(t *testing.T) {
	newer := rec("1", "Pat", func(r *merge.Record) { r.LastContact, r.LastOutcome = at("2026-12-01T00:00:00Z"), "reached" })
	late := rec("1", "Pat", func(r *merge.Record) {
		r.LastContact, r.LastOutcome, r.Hash = at("2026-10-01T00:00:00Z"), "voicemail", "0"
	})
	if g := build([]merge.Record{newer, late}).Golden[0]; g.LastOutcome != "reached" {
		t.Errorf("outcome = %q", g.LastOutcome)
	}
	blank := rec("2", "Patricia", func(r *merge.Record) { r.LastContact, r.CareManager = at("2026-12-05T00:00:00Z"), "" })
	if g := build([]merge.Record{newer, blank}).Golden[0]; g.CareManager != "Ito M." {
		t.Errorf("a blank erased the care manager: %q", g.CareManager)
	}
}

func TestOptOutIsSticky(t *testing.T) {
	out := rec("1", "Pat", func(r *merge.Record) { r.OptOut, r.LastContact = true, at("2026-01-01T00:00:00Z") })
	sameID := rec("1", "Pat", func(r *merge.Record) { r.Hash, r.LastContact = "z", at("2026-12-01T00:00:00Z") })
	otherID := rec("2", "Patricia", func(r *merge.Record) { r.LastContact = at("2026-12-01T00:00:00Z") })
	for name, in := range map[string][]merge.Record{"newer version": {out, sameID}, "duplicate": {out, otherID}} {
		if g := build(in).Golden; len(g) != 1 || !g[0].OptOut {
			t.Errorf("%s cleared the opt-out", name)
		}
	}
}

func TestClaimsCloseGaps(t *testing.T) {
	in := []merge.Record{rec("1", "Pat"), rec("2", "Patricia")}
	claim := merge.Claim{MemberID: "2", Code: "CBP", ServiceDate: date("2026-12-18"), Note: "closes_gap"}
	with := func(f func(*merge.Claim)) merge.Claim { c := claim; f(&c); return c }
	tests := []struct {
		name   string
		claim  merge.Claim
		closed bool
	}{
		{"claim under a duplicate ID", claim, true},
		{"informational claim", with(func(c *merge.Claim) { c.Note = "informational" }), false},
		{"other measure", with(func(c *merge.Claim) { c.Code = "BCS-E" }), false},
		{"last measure year", with(func(c *merge.Claim) { c.ServiceDate = date("2025-12-18") }), false},
		{"unknown member", with(func(c *merge.Claim) { c.MemberID = "9" }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if g := build(in, tt.claim).Golden[0]; (len(g.OpenGaps) == 0) != tt.closed {
				t.Errorf("open gaps = %v", g.OpenGaps)
			}
		})
	}
}

func TestGapsFollowTheSnapshotNotTheContact(t *testing.T) {
	old := rec("1", "Pat", func(r *merge.Record) { r.LastContact = at("2026-12-10T00:00:00Z") })
	next := rec("1", "Pat", func(r *merge.Record) {
		r.SnapshotDate, r.OpenGaps, r.Hash = date("2026-12-20"), []string{}, "n"
	})
	if g := build([]merge.Record{old, next}).Golden[0]; len(g.OpenGaps) != 0 {
		t.Errorf("open gaps = %v, want the newest snapshot's", g.OpenGaps)
	}
}

func lakeshore(t *testing.T) ([]merge.Record, []merge.Claim) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile("../../data/lakeshore/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var rs []merge.Record
	for _, p := range []string{"members_page_1.json", "members_page_2.json", "members_page_3.json"} {
		ms, bad, err := source.ParseMembers(read(p))
		if err != nil || len(bad) > 0 {
			t.Fatal(err, bad)
		}
		for _, m := range ms {
			rs = append(rs, m.Record)
		}
	}
	parsed, _, err := source.ParseClaims(read("recent_claims.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cs []merge.Claim
	for _, c := range parsed {
		cs = append(cs, c.Claim)
	}
	return rs, cs
}

func TestLakeshoreExport(t *testing.T) {
	rs, cs := lakeshore(t)
	res := build(rs, cs...)
	var merged, optedOut, closed int
	owners := map[string]int{}
	for _, g := range res.Golden {
		if len(g.SourceIDs) > 1 {
			merged++
		}
		if g.OptOut {
			optedOut++
		}
		closed += len(g.ClosedGaps)
		for _, id := range g.SourceIDs {
			owners[id]++
		}
	}
	if got := []int{len(rs), len(res.Golden), merged, optedOut, closed, len(res.Reviews)}; !slices.Equal(got, []int{115, 112, 3, 16, 4, 0}) {
		t.Errorf("rows, people, merged, opted out, closed gaps, reviews = %v", got)
	}
	if len(owners) != 115 {
		t.Errorf("%d source IDs owned, want 115", len(owners))
	}
	for id, n := range owners {
		if n != 1 {
			t.Errorf("%s belongs to %d people", id, n)
		}
	}
}

func TestOrderAndRepetitionNeverChangeTheResult(t *testing.T) {
	rs, cs := lakeshore(t)
	want := build(rs, cs...)
	rng := rand.New(rand.NewPCG(1, 2))
	for range 50 {
		r2, c2 := append(slices.Clone(rs), rs[:60]...), append(slices.Clone(cs), cs...)
		rng.Shuffle(len(r2), func(i, j int) { r2[i], r2[j] = r2[j], r2[i] })
		rng.Shuffle(len(c2), func(i, j int) { c2[i], c2[j] = c2[j], c2[i] })
		if !reflect.DeepEqual(want, build(r2, c2...)) {
			t.Fatal("result depends on input order or repetition")
		}
	}
}
