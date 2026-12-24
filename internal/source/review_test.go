package source

import (
	"errors"
	"strings"
	"testing"
)

func TestBirthYearMustBeAWholePlausibleYear(t *testing.T) {
	for _, y := range []string{`"19ab"`, `"0019"`, `9999`, `"x"`} {
		ms, _, _ := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[{"member_id":"A","birth_year":` + y + `}]}`))
		if ms[0].BirthYear != 0 || len(ms[0].Issues) == 0 {
			t.Errorf("birth_year %s gave %d, issues %v", y, ms[0].BirthYear, ms[0].Issues)
		}
	}
}

func TestUnusablePages(t *testing.T) {
	for _, body := range []string{``, `[]`, `{}`, `{"data":[]}`, `{"snapshot_date":"16/12/2026","data":[]}`} {
		if _, _, err := ParseMembers([]byte(body)); !errors.Is(err, ErrPage) {
			t.Errorf("members %q: err = %v", body, err)
		}
	}
	if _, _, err := ParseClaims([]byte(`{}`)); !errors.Is(err, ErrPage) {
		t.Errorf("claims: err = %v", err)
	}
}

func TestClaimsAreCheckedOneByOne(t *testing.T) {
	cs, bad, err := ParseClaims([]byte(`{"data":[
		{"member_id":"A","code":"cbp","service_date":"2026-12-18","note":"Closes_Gap"},
		{"code":"CBP","service_date":"2026-12-18"}, {"member_id":"A","service_date":"2026-12-18"},
		{"member_id":"A","code":"CBP","service_date":"soon"}, "x"]}`))
	if err != nil || len(cs) != 1 || cs[0].Code != "CBP" || cs[0].Note != "closes_gap" {
		t.Fatalf("claims = %+v, %v", cs, err)
	}
	var reasons []string
	for _, b := range bad {
		reasons = append(reasons, b.Reason)
	}
	if got := strings.Join(reasons, " "); got != "missing_member_id missing_code invalid_service_date not_an_object" {
		t.Errorf("reasons = %s", got)
	}
}

func TestProblemsAreFlaggedNotGuessed(t *testing.T) {
	ms, _, _ := ParseMembers([]byte(`{"snapshot_date":"2026-12-16","data":[
		{"member_id":"A","open_gaps":"CBP","outreach_opt_out":"STOP"}, {"member_id":"B","open_gaps":["cbp",""],"phone":["x"]}]}`))
	if a := ms[0]; a.OpenGaps != nil || !a.OptOut || strings.Join(a.Issues, " ") != "invalid_open_gaps unrecognised_opt_out" {
		t.Errorf("a = %+v", a)
	}
	if b := ms[1]; len(b.OpenGaps) != 1 || b.OpenGaps[0] != "CBP" || b.Phone != "" {
		t.Errorf("b = %+v", b)
	}
}
