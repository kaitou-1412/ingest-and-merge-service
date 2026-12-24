package merge_test

import (
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/source"
)

func recV2(id, first, updated string, edit ...func(*merge.Record)) merge.Record {
	return rec(id, first, append([]func(*merge.Record){func(r *merge.Record) {
		r.V2, r.UpdatedAt, r.SnapshotDate, r.Hash = true, at(updated), date(updated[:10]), id+updated
	}}, edit...)...)
}

func reasons(res merge.Result) string {
	var out []string
	for _, r := range res.Reviews {
		out = append(out, r.Reason)
	}
	return strings.Join(out, " ")
}

func TestV2DetailsWinAndLateV1CannotOverwrite(t *testing.T) {
	v1 := rec("1", "Pat", func(r *merge.Record) {
		r.LastContact, r.LastOutcome, r.RiskLevel = at("2026-12-19T00:00:00Z"), "reached", "Moderate"
	})
	v2 := recV2("1", "Patricia", "2026-12-22T03:00:00Z", func(r *merge.Record) {
		r.Phone, r.CareManager, r.RiskLevel, r.OpenGaps = "5175550100", "New", "High", []string{}
		r.LastContact, r.LastOutcome = at("2026-12-10T00:00:00Z"), "voicemail"
	})
	lateV1 := rec("1", "Pat", func(r *merge.Record) { r.SnapshotDate, r.CareManager, r.Hash = date("2026-12-23"), "Late", "late" })
	res := build([]merge.Record{v1, v2, lateV1})
	g := res.Golden[0]
	if g.Phone != "5175550100" || g.CareManager != "New" || len(g.OpenGaps) != 0 || g.Stale {
		t.Errorf("v2 details lost: %+v", g)
	}
	if g.LastOutcome != "reached" {
		t.Errorf("outcome = %q; the newest contact wins from either feed", g.LastOutcome)
	}
	if g.RiskLevel != "Moderate" {
		t.Errorf("risk = %q; an existing member's risk must not move at cutover", g.RiskLevel)
	}
}

func TestNewestV2UpdateWins(t *testing.T) {
	open := recV2("1", "Pat", "2026-12-22T03:11:00Z")
	closed := recV2("1", "Pat", "2026-12-22T04:02:00Z", func(r *merge.Record) { r.OpenGaps = []string{} })
	for _, in := range [][]merge.Record{{open, closed}, {closed, open}} {
		if g := build(in).Golden[0]; len(g.OpenGaps) != 0 {
			t.Errorf("open gaps = %v, want the later update's", g.OpenGaps)
		}
	}
}

func TestReusedIDKeepsV1PersonButHonoursBlocks(t *testing.T) {
	v1 := rec("1", "Patricia")
	other := func(edit func(*merge.Record)) merge.Record {
		return recV2("1", "Dwayne", "2026-12-22T03:00:00Z", func(r *merge.Record) {
			r.LastName, r.Sex, r.BirthYear, r.Phone = "Holloway", "M", 1947, "6165550147"
			edit(r)
		})
	}
	tests := []struct {
		name       string
		v2         merge.Record
		optOut     bool
		enrollment string
	}{
		{"details only", other(func(*merge.Record) {}), false, merge.Active},
		{"opt-out", other(func(r *merge.Record) { r.OptOut = true }), true, merge.Active},
		{"deceased", other(func(r *merge.Record) { r.Enrollment = merge.Deceased }), false, merge.Deceased},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := build([]merge.Record{v1, tt.v2})
			if len(res.Golden) != 1 || reasons(res) != merge.ReviewIdentityMismatch {
				t.Fatalf("%d people, reviews %q", len(res.Golden), reasons(res))
			}
			g := res.Golden[0]
			if g.LastName != v1.LastName || g.Phone != v1.Phone || !g.Stale {
				t.Errorf("two people were mixed: %+v", g)
			}
			if g.OptOut != tt.optOut || g.Enrollment != tt.enrollment {
				t.Errorf("opt-out %v, enrollment %q", g.OptOut, g.Enrollment)
			}
		})
	}
}

func TestWhatCountsAsADifferentPerson(t *testing.T) {
	for name, tt := range map[string]struct {
		edit func(*merge.Record)
		held bool
	}{
		"new phone and last name": {func(r *merge.Record) { r.LastName, r.Phone = "Married", "5175550100" }, false},
		"nickname":                {func(r *merge.Record) { r.FirstName = "Pat" }, false},
		"blank identity":          {func(r *merge.Record) { r.FirstName, r.Sex, r.BirthYear = "", "", 0 }, false},
		"birth year":              {func(r *merge.Record) { r.BirthYear = 1950 }, true},
		"sex":                     {func(r *merge.Record) { r.Sex = "M" }, true},
		"first name":              {func(r *merge.Record) { r.FirstName = "Ruth" }, true},
	} {
		res := build([]merge.Record{rec("1", "Patricia"), recV2("1", "Patricia", "2026-12-22T03:00:00Z", tt.edit)})
		if held := reasons(res) != ""; held != tt.held {
			t.Errorf("%s: held = %v", name, held)
		}
	}
}

func TestV2CannotUnblock(t *testing.T) {
	granted := recV2("1", "Pat", "2026-12-22T03:00:00Z")
	set := func(f func(*merge.Record)) merge.Record { return rec("1", "Pat", f) }
	if g := build([]merge.Record{set(func(r *merge.Record) { r.OptOut = true }), granted}).Golden[0]; !g.OptOut {
		t.Error("granted cleared an opt-out")
	}
	if g := build([]merge.Record{set(func(r *merge.Record) { r.Enrollment = merge.Deceased }), granted}).Golden[0]; g.Enrollment != merge.Deceased {
		t.Error("v2 revived a deceased member")
	}
	for _, status := range []string{"pending", ""} {
		res := build([]merge.Record{set(func(r *merge.Record) { r.Enrollment = status }), granted})
		if res.Golden[0].Enrollment == merge.Active || reasons(res) != merge.ReviewEnrollment {
			t.Errorf("enrollment %q became %q, reviews %q", status, res.Golden[0].Enrollment, reasons(res))
		}
	}
}

// v1 merges two IDs, one opted out. v2 gives the other a new phone, so they no
// longer match. The block must outlive the merge.
func TestBlockSurvivesASplit(t *testing.T) {
	in := []merge.Record{
		rec("1", "Pat", func(r *merge.Record) { r.OptOut = true }), rec("2", "Patricia"),
		recV2("2", "Patricia", "2026-12-22T03:00:00Z", func(r *merge.Record) { r.Phone = "5175550100" }),
	}
	res := build(in)
	if len(res.Golden) != 2 {
		t.Fatalf("%d people, want the pair split", len(res.Golden))
	}
	for _, g := range res.Golden {
		if !g.OptOut {
			t.Errorf("%s became contactable", g.PrimaryID)
		}
	}
}

func TestSwitchingV2OffKeepsItsBlocks(t *testing.T) {
	in := []merge.Record{
		rec("1", "Pat"), recV2("1", "Pat", "2026-12-22T03:00:00Z", func(r *merge.Record) { r.OptOut, r.CareManager = true, "New" }),
		// A v2-only duplicate of a v1 person blocks that person too.
		rec("3", "Bill", func(r *merge.Record) { r.Sex, r.Phone = "M", "8045550111" }),
		recV2("4", "William", "2026-12-22T03:00:00Z", func(r *merge.Record) { r.Sex, r.Phone, r.Enrollment = "M", "8045550111", merge.Deceased }),
	}
	off := merge.Build(in, nil, merge.DefaultRules, false).Golden
	if len(off) != 2 || off[0].CareManager != "Ito M." || !off[0].Stale {
		t.Fatalf("v2 details still in use: %+v", off)
	}
	if !off[0].OptOut || off[1].Enrollment != merge.Deceased {
		t.Error("turning v2 off lifted a block")
	}
}

func overlap(t *testing.T) []merge.Record {
	t.Helper()
	b, err := os.ReadFile("../../data/lakeshore/members_v2_overlap.json")
	if err != nil {
		t.Fatal(err)
	}
	ms, bad, err := source.ParseMembers(b)
	if err != nil || len(bad) > 0 || len(ms) != 6 {
		t.Fatal(len(ms), bad, err)
	}
	var rs []merge.Record
	for _, m := range ms {
		if len(m.Issues) > 0 {
			t.Errorf("%s: %v", m.MemberID, m.Issues)
		}
		rs = append(rs, m.Record)
	}
	return rs
}

func contactable(g merge.Golden) bool { return !g.OptOut && g.Enrollment == merge.Active }

func count(gs []merge.Golden, is func(merge.Golden) bool) (n int) {
	for _, g := range gs {
		if is(g) {
			n++
		}
	}
	return n
}

func TestCutoverCounts(t *testing.T) {
	v1, claims := lakeshore(t)
	res := build(append(v1, overlap(t)...), claims...)
	got := []int{len(res.Golden), len(res.Reviews),
		count(res.Golden, func(g merge.Golden) bool { return g.OptOut }),
		count(res.Golden, func(g merge.Golden) bool { return g.Stale })}
	if !slices.Equal(got, []int{113, 4, 17, 112}) {
		t.Errorf("people, reviews, opted out, stale = %v", got)
	}
}

// The sample may add blocks to people we know. It may change nothing else.
func TestCutoverOnlyAddsBlocks(t *testing.T) {
	v1, claims := lakeshore(t)
	after := map[string]merge.Golden{}
	for _, g := range build(append(slices.Clone(v1), overlap(t)...), claims...).Golden {
		after[g.PrimaryID] = g
	}
	var newlyBlocked []string
	for _, old := range build(v1, claims...).Golden {
		g := after[old.PrimaryID]
		if contactable(g) != contactable(old) {
			newlyBlocked = append(newlyBlocked, g.PrimaryID)
			g.OptOut, g.Enrollment = old.OptOut, old.Enrollment
		}
		if !reflect.DeepEqual(g, old) {
			t.Errorf("%s changed beyond its blocks", old.PrimaryID)
		}
	}
	if !slices.Equal(newlyBlocked, []string{"SYN-M-124127", "SYN-M-694573"}) { // both were contactable before
		t.Errorf("contactable changed for %v", newlyBlocked)
	}
}

func TestBothFeedsTwiceInAnyOrderGiveTheSameRecords(t *testing.T) {
	v1, claims := lakeshore(t)
	// Add v2 updates that do match, so v2 details are really in play.
	v2 := overlap(t)
	for i, r := range v1[:30] {
		r.V2, r.UpdatedAt, r.Phone, r.Hash = true, at("2026-12-22T0"+string(rune('0'+i%9))+":00:00Z"), "5175550100", "v2"+r.Hash
		v2 = append(v2, r)
	}
	all := append(slices.Clone(v1), v2...)
	want := build(all, claims...)
	rng := rand.New(rand.NewPCG(3, 4))
	for range 50 {
		twice := append(slices.Clone(all), all...)
		rng.Shuffle(len(twice), func(i, j int) { twice[i], twice[j] = twice[j], twice[i] })
		if !reflect.DeepEqual(want, build(twice, claims...)) {
			t.Fatal("result depends on order or repetition")
		}
	}
}
