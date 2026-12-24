package source

import (
	"slices"
	"testing"
)

func TestOptOutCodings(t *testing.T) {
	for in, want := range map[string][2]bool{
		"Y": {true, true}, "yes": {true, true}, "TRUE": {true, true}, "1": {true, true}, " y ": {true, true},
		"N": {false, true}, "no": {false, true}, "0": {false, true}, "": {false, true},
		"STOP": {true, false}, // unknown values fail safe
	} {
		out, known := OptOut(in)
		if out != want[0] || known != want[1] {
			t.Errorf("OptOut(%q) = %v,%v want %v", in, out, known, want)
		}
	}
}

func TestParseMembersKeepsUsableRecordsAndRejectsTheRest(t *testing.T) {
	ms, bad, err := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[
		{"member_id":"A","birth_year":"1950","phone":"+1 (804) 555-0101","last_contact_at":"2026-01-01T10:00:00","outreach_opt_out":true},
		{"first_name":"NoID"}, 7, null]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || len(bad) != 3 {
		t.Fatalf("got %d members, %d rejected", len(ms), len(bad))
	}
	m := ms[0]
	if m.BirthYear != 1950 || m.Phone != "8045550101" || !m.OptOut {
		t.Errorf("bad normalisation: %+v", m)
	}
	if m.LastContact != nil || !slices.Contains(m.Issues, "invalid_last_contact_at") {
		t.Error("a time without an offset must be flagged, not guessed")
	}
}

func TestHashIgnoresKeyOrderAndWhitespace(t *testing.T) {
	a, _, _ := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[{"member_id":"A","sex":"F"}]}`))
	b, _, _ := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[{ "sex":"F", "member_id":"A" }]}`))
	if a[0].Hash != b[0].Hash {
		t.Error("same content must hash the same")
	}
}
