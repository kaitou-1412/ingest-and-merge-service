package source

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParseV2(t *testing.T) {
	ms, bad, err := ParseMembers([]byte(`{"apiVersion":"2","members":[
		{"memberId":"A","name":{"given":"Marisol","family":"Quintero"},"sex":"F","birthYear":1951,"language":"es",
		 "contact":{"phone":"+15175550182"},"assignedCareManager":null,"riskTier":4,
		 "gaps":[{"measure":"BCS-E","status":"closed"},{"measure":"CBP","status":"open"}],
		 "lastContact":{"at":"2026-11-02T15:10:00Z","outcome":"wrong number"},"consent":{"outreach":"granted"},
		 "enrollment":{"status":"active"},"sourceUpdatedAt":"2026-12-22T03:11:00Z"},
		{"memberId":"B","gaps":[{"measure":"CBP","status":"maybe"},{"status":"open"}],"contact":"none"},
		{"name":{}}]}`))
	if err != nil || len(ms) != 2 || len(bad) != 1 || bad[0].Reason != missingMemberID {
		t.Fatalf("%d members, rejected %+v, %v", len(ms), bad, err)
	}
	a := ms[0]
	if a.FirstName != "Marisol" || a.LastName != "Quintero" || a.BirthYear != 1951 || a.Language != "es" || a.Phone != "5175550182" ||
		a.CareManager != "" || a.RiskLevel != "Very High" || a.LastOutcome != "wrong_number" || a.OptOut || a.Enrollment != "active" ||
		!reflect.DeepEqual(a.OpenGaps, []string{"CBP"}) || a.LastContact == nil || a.UpdatedAt == nil || !a.V2 || len(a.Issues) != 0 {
		t.Errorf("a = %+v", a)
	}
	b := ms[1]
	want := "invalid_open_gaps unrecognised_opt_out invalid_risk_tier invalid_source_updated_at"
	if !b.OptOut || !reflect.DeepEqual(b.OpenGaps, []string{"CBP"}) || strings.Join(b.Issues, " ") != want {
		t.Errorf("missing consent must block, and an unclear gap stay open: %+v", b)
	}
}

func TestUnknownVersionsAreRefused(t *testing.T) {
	for _, body := range []string{`{"apiVersion":"3","members":[]}`, `{"apiVersion":2,"members":[]}`, `{"apiVersion":"2","data":[]}`, `{"members":[]}`} {
		if _, _, err := ParseMembers([]byte(body)); !errors.Is(err, ErrPage) {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}

func TestMissingV1OptOutBlocks(t *testing.T) {
	ms, _, _ := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[{"member_id":"A"},{"member_id":"B","outreach_opt_out":""}]}`))
	if !ms[0].OptOut || ms[1].OptOut {
		t.Errorf("absent = %v, blank = %v; want blocked, not blocked", ms[0].OptOut, ms[1].OptOut)
	}
}

// An unreadable list read as "no gaps" would take the member off their list.
func TestUnreadableGapsAreUnknownNotNone(t *testing.T) {
	for _, page := range []string{
		`{"snapshot_date":"2026-12-16","data":[{"member_id":"A","outreach_opt_out":"N","open_gaps":[{"measure":"CBP"}]}]}`,
		`{"apiVersion":"2","members":[{"memberId":"A","gaps":["CBP"]}]}`,
		`{"apiVersion":"2","members":[{"memberId":"A"}]}`,
	} {
		ms, _, err := ParseMembers([]byte(page))
		if err != nil || ms[0].OpenGaps != nil || !strings.Contains(strings.Join(ms[0].Issues, " "), "invalid_open_gaps") {
			t.Errorf("%s: gaps %#v, issues %v, %v", page, ms[0].OpenGaps, ms[0].Issues, err)
		}
	}
}
