package merge_test

import (
	"testing"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
)

const v2Time = "2026-12-22T03:00:00Z"

// v2 refreshes only one of two merged IDs, with a new phone. Still one person,
// or they would be on the list, and called, twice.
func TestPeopleMergedInV1StayMerged(t *testing.T) {
	moved := recV2("2", "Patricia", v2Time, func(r *merge.Record) { r.Phone, r.LastName = "5175550100", "Married" })
	in := []merge.Record{rec("1", "Pat"), rec("2", "Patricia"), moved}
	got := build(in).Golden
	if len(got) != 1 || got[0].Phone != "5175550100" {
		t.Fatalf("one person became %d: %+v", len(got), got)
	}
	// A v2-only record that matches their new details joins them.
	in = append(in, recV2("3", "Pat", v2Time, func(r *merge.Record) { r.Phone, r.LastName = "5175550100", "Married" }))
	if got := build(in).Golden; len(got) != 1 || len(got[0].SourceIDs) != 3 {
		t.Errorf("%d people, want the new ID to join", len(got))
	}
}

// v2 spells out that the two were never one person, so the v1 merge is undone.
func TestV2CanUndoAWrongMerge(t *testing.T) {
	noSex := func(r *merge.Record) { r.Sex = "" }
	res := build([]merge.Record{
		rec("1", "Pat", noSex, func(r *merge.Record) { r.OptOut = true }), rec("2", "Patricia", noSex),
		recV2("1", "Patrick", v2Time, noSex),
	})
	if len(res.Golden) != 2 {
		t.Fatalf("Patrick and Patricia are %d person", len(res.Golden))
	}
	for _, g := range res.Golden {
		if !g.OptOut {
			t.Errorf("%s became contactable when the merge was undone", g.PrimaryID)
		}
	}
}

// Opt-out belongs to the person. v2 states it under a reused ID, while the same
// person is known to v1 under another.
func TestHeldBlockFollowsThePerson(t *testing.T) {
	dwayne := func(r *merge.Record) { r.LastName, r.Sex, r.BirthYear, r.Phone = "Holloway", "M", 1947, "6165550147" }
	for name, block := range map[string]func(*merge.Record){
		"opt-out":  func(r *merge.Record) { r.OptOut = true },
		"deceased": func(r *merge.Record) { r.Enrollment = merge.Deceased },
	} {
		res := build([]merge.Record{rec("1", "Patricia"), recV2("1", "Dwayne", v2Time, dwayne, block), rec("7", "Dwayne", dwayne)})
		for _, g := range res.Golden {
			if contactable(g) {
				t.Errorf("%s: %s is still contactable", name, g.PrimaryID)
			}
		}
	}
}

// One feed reuses an ID. The newest person has a blank phone, which must not be
// filled with the previous person's.
func TestBlanksAreNotFilledFromSomeoneElse(t *testing.T) {
	for name, in := range map[string][]merge.Record{
		"v2": {recV2("1", "Dwayne", "2026-12-21T03:00:00Z", func(r *merge.Record) { r.Sex, r.BirthYear = "M", 1947 }),
			recV2("1", "Ruth", v2Time, func(r *merge.Record) { r.Phone = "" })},
		"v1": {rec("1", "Dwayne", func(r *merge.Record) { r.Sex, r.BirthYear = "M", 1947 }),
			rec("1", "Ruth", func(r *merge.Record) { r.Phone, r.SnapshotDate, r.Hash = "", date("2026-12-20"), "z" })},
	} {
		res := build(in)
		if g := res.Golden[0]; g.FirstName != "Ruth" || g.Phone != "" || reasons(res) != merge.ReviewIdentityMismatch {
			t.Errorf("%s: %s has phone %q, reviews %q", name, g.FirstName, g.Phone, reasons(res))
		}
	}
}
