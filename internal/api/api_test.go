package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

type client struct {
	t   *testing.T
	h   http.Handler
	now *time.Time
	log *bytes.Buffer
}

func setup(t *testing.T, edit ...func(*Config)) client {
	t.Helper()
	return setupStore(t, func(*store.Store) {}, edit...)
}

// setupStore also hands over the store, for tests that break it.
func setupStore(t *testing.T, use func(*store.Store), edit ...func(*Config)) client {
	t.Helper()
	url := os.Getenv("TEST_API_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_API_DATABASE_URL is not set")
	}
	st, err := store.Open(t.Context(), url, merge.DefaultRules)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	use(st)
	now, log := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC), &bytes.Buffer{}
	cfg := Config{Keys: append(DemoKeys, Key{"secret-ingest", "lakeshore", RoleIngest}), TokenSecret: []byte("test-secret-test-secret"),
		Now: func() time.Time { return now }, Log: slog.New(slog.NewJSONHandler(log, nil))}
	for _, e := range edit {
		e(&cfg)
	}
	s := New(cfg)
	for _, tenant := range []string{"lakeshore", "northfield"} {
		if _, err := s.LoadBundled(t.Context(), st, tenant); err != nil {
			t.Fatal(err)
		}
	}
	s.SetStore(st)
	return client{t, s.Handler(), &now, log}
}

func (c client) do(method, path, token, body string) (int, map[string]any) {
	c.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-API-Key", token)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (c client) login(key string) string {
	c.t.Helper()
	code, out := c.do("POST", "/v1/sessions", key, "")
	if code != http.StatusCreated {
		c.t.Fatalf("login: %d %v", code, out)
	}
	return out["token"].(string)
}

func TestWorklistsCoverEachContactablePersonOnce(t *testing.T) {
	c := setup(t)
	tok := c.login("demo-lakeshore-care-manager")
	want := map[string]int{"unassigned": 1, "farouk-s": 17, "gomez-l": 19, "jackson-d": 18, "ito-m": 14, "dube-n": 12, "chandra-p": 11}
	seen, excluded := map[string]bool{}, map[string]int{}
	for id, n := range want {
		code, out := c.do("GET", "/v1/care-managers/"+id+"/worklist", tok, "")
		items, _ := out["worklist"].([]any)
		if code != 200 || len(items) != n {
			t.Errorf("%s: status %d, %d items, want %d", id, code, len(items), n)
		}
		for _, it := range items {
			m := it.(map[string]any)["member"].(map[string]any)
			if m["do_not_contact"] != false || seen[m["id"].(string)] {
				t.Errorf("blocked or repeated member on %s", id)
			}
			seen[m["id"].(string)] = true
		}
		for k, v := range out["excluded"].(map[string]any) {
			excluded[k] += int(v.(float64))
		}
	}
	if len(seen) != 92 || fmt.Sprint(excluded) != "map[deceased:1 enrollment_not_active:2 no_open_gaps:1 opted_out:17]" {
		t.Errorf("%d people listed, excluded %v", len(seen), excluded)
	}
}

func TestRankOrder(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	mk := func(id, risk, outcome string, daysAgo int, gaps ...string) store.Member {
		m := store.Member{ID: id, Golden: merge.Golden{PrimaryID: id, RiskLevel: risk, OpenGaps: gaps, Phone: "8045550100", LastOutcome: outcome, Enrollment: "active"}}
		if daysAgo > 0 {
			at := now.AddDate(0, 0, -daysAgo)
			m.LastContact = &at
		}
		return m
	}
	list, _ := rank([]store.Member{
		mk("reached", "Very High", "reached", 2, "CBP", "BCS-E"),
		mk("wrong", "Very High", "wrong_number", 60, "CBP", "BCS-E"),
		mk("low", "Low", "", 0, "CBP", "BCS-E"),
		mk("recent", "High", "voicemail", 10, "CBP"),
		mk("older", "High", "voicemail", 50, "CBP"),
		mk("never", "High", "", 0, "CBP"),
		mk("two-gaps", "High", "voicemail", 5, "CBP", "BCS-E"),
	}, now)
	var got []string
	for _, e := range list {
		got = append(got, e.member.ID)
	}
	if want := "two-gaps never older recent low wrong reached"; strings.Join(got, " ") != want {
		t.Errorf("order = %v, want %s", got, want)
	}
}

func TestAgentsGetMinimumFieldsAndNoOptOuts(t *testing.T) {
	c := setup(t)
	tok := c.login("demo-lakeshore-agent")
	allowed := "id first_name phone preferred_language open_gaps do_not_contact snapshot_date stale"
	code, out := c.do("GET", "/v1/members?limit=200", tok, "")
	if code != 200 || out["count"].(float64) != 92 { // 113 less 17 opted out, 1 deceased, 2 pending and 1 with no open gap
		t.Fatalf("status %d, count %v", code, out["count"])
	}
	for _, m := range out["members"].([]any) {
		for k := range m.(map[string]any) {
			if !strings.Contains(" "+allowed+" ", " "+k+" ") {
				t.Fatalf("agent received %s", k)
			}
		}
	}
	// SYN-M-586293 has no gap left, so an agent has no reason to call.
	if _, m := c.do("GET", "/v1/members/SYN-M-586293", tok, ""); m["id"] == nil || m["phone"] != nil || m["first_name"] != nil {
		t.Errorf("no-gap view = %v", m)
	}
	// SYN-M-000475 is opted out: the agent learns only that.
	_, m := c.do("GET", "/v1/members/SYN-M-000475", tok, "")
	if m["do_not_contact"] != true || m["phone"] != nil || m["first_name"] != nil || m["open_gaps"] != nil {
		t.Errorf("opted-out view = %v", m)
	}
}

func TestSearchFiltersAndLookup(t *testing.T) {
	c := setup(t)
	tok := c.login("demo-lakeshore-care-manager")
	_, out := c.do("GET", "/v1/members?care_manager=farouk-s&language=en&gap=bcs-e&limit=200", tok, "")
	ms := out["members"].([]any)
	if len(ms) == 0 {
		t.Fatal("no results")
	}
	for _, x := range ms {
		m := x.(map[string]any)
		if m["care_manager_id"] != "farouk-s" || m["preferred_language"] != "en" || !strings.Contains(fmt.Sprint(m["open_gaps"]), "BCS-E") {
			t.Errorf("filter let through %v", m["id"])
		}
	}
	_, a := c.do("GET", "/v1/members/SYN-M-041269", tok, "")
	_, b := c.do("GET", "/v1/members/SYN-M-710373", tok, "")
	if a["id"] != b["id"] || a["id"] == nil {
		t.Error("duplicate source IDs must resolve to one person")
	}
	if code, out := c.do("GET", "/v1/members?care_manager=&language=&gap=", tok, ""); code != 200 || out["count"] != 50.0 {
		t.Errorf("empty filters must match everyone: %d, %v", code, out["count"])
	}
	for _, q := range []string{"phone=8045550159", "limit=0", "limit=x", "offset=-1", "care_manager=!!!", "language=%00"} {
		if code, _ := c.do("GET", "/v1/members?"+q, tok, ""); code != 400 {
			t.Errorf("search %s: status %d, want 400", q, code)
		}
	}
}

func TestAccessControl(t *testing.T) {
	c := setup(t)
	care, north, replay := c.login("demo-lakeshore-care-manager"), c.login("demo-northfield-care-manager"), c.login("demo-lakeshore-replay")
	_, mine := c.do("GET", "/v1/members/SYN-M-024166", care, "")
	for _, tt := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"no session", "GET", "/v1/members", "", 401},
		{"API key is not a session", "GET", "/v1/members", "demo-lakeshore-agent", 401},
		{"tampered token", "GET", "/v1/members", care + "x", 401},
		{"other tenant's member", "GET", "/v1/members/" + mine["id"].(string), north, 404},
		{"reader cannot ingest", "POST", "/v1/ingest/members", care, 403},
		{"replay key cannot post data", "POST", "/v1/ingest/members", replay, 403},
		{"replay key cannot read members", "GET", "/v1/members", replay, 403},
	} {
		if code, _ := c.do(tt.method, tt.path, tt.token, ""); code != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, code, tt.want)
		}
	}
	*c.now = c.now.Add(16 * time.Minute)
	if code, _ := c.do("GET", "/v1/members", care, ""); code != 401 {
		t.Errorf("expired session: %d", code)
	}
}

func TestReplayEndpointReportsNoChanges(t *testing.T) {
	c := setup(t)
	code, out := c.do("POST", "/v1/ingest/replay", c.login("demo-lakeshore-replay"), "")
	runs, _ := out["runs"].([]any)
	if code != 200 || len(runs) != 5 {
		t.Fatalf("%d %v", code, out)
	}
	for _, r := range runs {
		if m := r.(map[string]any); m["inserted"] != 0.0 || m["golden_changed"] != 0.0 || m["golden_total"] != 113.0 {
			t.Errorf("replay changed data: %v", m)
		}
	}
}

func TestAgentPauseWhenDataIsTooOld(t *testing.T) {
	c := setup(t, func(cfg *Config) { cfg.AgentPause = 7 * 24 * time.Hour })
	_, out := c.do("GET", "/v1/care-managers/ito-m/worklist", c.login("demo-lakeshore-agent"), "")
	if out["count"] != 0.0 || out["excluded"].(map[string]any)["data_too_old"] != 14.0 {
		t.Errorf("agent worklist = %v", out)
	}
}

func TestLogsHoldNoPHI(t *testing.T) {
	c := setup(t)
	tok := c.login("demo-lakeshore-care-manager")
	c.do("GET", "/v1/members/SYN-M-024166", tok, "")
	c.do("GET", "/v1/members/Bautista", tok, "")
	c.do("GET", "/v1/members?phone=8045550177", tok, "")
	c.do("GET", "/Margaret", tok, "")
	c.do("POST", "/v1/ingest/members", c.login("secret-ingest"), `{"data":"Margaret Bautista 8045550177"}`)
	for _, leak := range []string{"SYN-M", "Margaret", "Bautista", "8045550177", "555-0177", tok, "secret-ingest"} {
		if strings.Contains(c.log.String(), leak) {
			t.Errorf("logs contain %q", leak)
		}
	}
	if !strings.Contains(c.log.String(), `"route":"GET /v1/members/{id}"`) {
		t.Error("expected route patterns in the logs")
	}
}

func TestNotReadyUntilLoaded(t *testing.T) {
	h := New(Config{Now: time.Now, Log: slog.New(slog.DiscardHandler)}).Handler()
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/": 200} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
}
