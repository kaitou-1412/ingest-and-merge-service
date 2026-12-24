package api

import (
	"strings"
	"testing"
)

func TestSwitchEndpoint(t *testing.T) {
	c := setup(t)
	admin, care := c.login("secret-ingest"), c.login("demo-lakeshore-care-manager")
	put := func(token, body string) (int, map[string]any) { return c.do("PUT", "/v1/feeds/v2", token, body) }
	t.Cleanup(func() { put(admin, `{"enabled":true}`) })

	if code, _ := put(care, `{"enabled":false}`); code != 403 {
		t.Errorf("care manager flipped the switch: %d", code)
	}
	for _, body := range []string{`{}`, `off`, `{"enabled":"no"}`} {
		if code, _ := put(admin, body); code != 400 {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if code, out := put(admin, `{"enabled":false}`); code != 200 || out["changed"] != true {
		t.Fatalf("switch off: %d %v", code, out)
	}
	if !strings.Contains(c.log.String(), `"msg":"v2 feed switched"`) {
		t.Error("the flip was not logged")
	}
	if code, out := c.do("GET", "/v1/care-managers/unassigned/worklist", care, ""); code != 200 || out["count"] != 0.0 {
		t.Errorf("an empty unassigned list must be a list, not an error: %d %v", code, out)
	}
	if _, out := c.do("GET", "/v1/status", care, ""); out["v2_on"] != false || len(out["v2_flips"].([]any)) == 0 {
		t.Errorf("status = %v", out)
	}
	if _, out := c.do("GET", "/v1/care-managers/farouk-s/worklist", care, ""); out["count"] != 17.0 {
		t.Errorf("v2 blocks were lifted: %v people", out["count"])
	}
}

// Everyone still on a list keeps their place in the call order at cutover.
func TestCutoverKeepsCallOrder(t *testing.T) {
	c := setup(t)
	admin, care := c.login("secret-ingest"), c.login("demo-lakeshore-care-manager")
	order := func() (out []string) {
		for _, cm := range []string{"farouk-s", "gomez-l", "jackson-d", "ito-m", "dube-n", "chandra-p"} {
			_, res := c.do("GET", "/v1/care-managers/"+cm+"/worklist", care, "")
			for _, it := range res["worklist"].([]any) {
				out = append(out, cm+it.(map[string]any)["member"].(map[string]any)["id"].(string))
			}
		}
		return out
	}
	withV2 := order()
	c.do("PUT", "/v1/feeds/v2", admin, `{"enabled":false}`)
	withoutV2 := order()
	c.do("PUT", "/v1/feeds/v2", admin, `{"enabled":true}`)
	if len(withV2) != 91 || strings.Join(withV2, " ") != strings.Join(withoutV2, " ") {
		t.Errorf("order changed: %d people with v2, %d without", len(withV2), len(withoutV2))
	}
}

func TestReviewsListTheCases(t *testing.T) {
	c := setup(t)
	code, out := c.do("GET", "/v1/reviews", c.login("demo-lakeshore-care-manager"), "")
	if code != 200 || out["count"] != 4.0 {
		t.Fatalf("%d %v", code, out)
	}
	var ids []string
	for _, r := range out["reviews"].([]any) {
		m := r.(map[string]any)
		if m["reason"] != "identity_mismatch" || len(m) != 2 {
			t.Errorf("review = %v", m)
		}
		ids = append(ids, m["source_ids"].([]any)[0].(string))
	}
	if got := strings.Join(ids, " "); got != "SYN-M-124127 SYN-M-472782 SYN-M-694573 SYN-M-697754" {
		t.Errorf("ids = %s", got)
	}
	if code, _ := c.do("GET", "/v1/reviews", c.login("demo-lakeshore-agent"), ""); code != 403 {
		t.Errorf("agent: %d, want 403", code)
	}
}
