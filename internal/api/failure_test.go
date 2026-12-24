package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

const newMember = `{"snapshot_date":"2026-12-16","data":[]}`

func TestPagination(t *testing.T) {
	c := setup(t)
	tok := c.login("demo-lakeshore-care-manager")
	seen, path := map[any]bool{}, "/v1/members?limit=50"
	for _, want := range []float64{50, 50, 13} {
		_, out := c.do("GET", path, tok, "")
		if out["count"] != want {
			t.Fatalf("%s: count %v, want %v", path, out["count"], want)
		}
		for _, m := range out["members"].([]any) {
			seen[m.(map[string]any)["id"]] = true
		}
		if out["next_offset"] == 50.0 {
			path = "/v1/members?limit=50&offset=50"
		} else {
			path = "/v1/members?limit=50&offset=100"
		}
	}
	if len(seen) != 113 {
		t.Errorf("pages covered %d members", len(seen))
	}
}

func TestIngestEndpoint(t *testing.T) {
	c := setup(t)
	tok := c.login("secret-ingest")
	for _, tt := range []struct {
		name, kind, body string
		want             int
	}{
		{"members", "members", newMember, 200},
		{"claims", "claims", `{"data":[]}`, 200},
		{"unknown kind", "visits", newMember, 404},
		{"unusable page", "members", `[]`, 400},
		{"too large", "members", strings.Repeat(" ", maxBody+1), 413},
	} {
		if code, out := c.do("POST", "/v1/ingest/"+tt.kind, tok, tt.body); code != tt.want {
			t.Errorf("%s: %d %v, want %d", tt.name, code, out, tt.want)
		}
	}
}

func TestStatusAndMetrics(t *testing.T) {
	c := setup(t)
	_, out := c.do("GET", "/v1/status", c.login("demo-northfield-care-manager"), "")
	if out["tenant"] != "northfield" || out["counts"].(map[string]any)["golden_members"] != 3.0 {
		t.Errorf("status = %v", out)
	}
	get := func(path string) string {
		w := httptest.NewRecorder()
		c.h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s = %d", path, w.Code)
		}
		return w.Body.String()
	}
	if page := get("/"); !strings.Contains(page, "<dd>113</dd>") || strings.Contains(strings.ToLower(page), "northfield") {
		t.Error("the public page must show Lakeshore counts and no other tenant")
	}
	if m := get("/metrics"); !strings.Contains(m, "# TYPE ims_ingest_runs_total counter\n") || strings.Contains(m, "lakeshore") {
		t.Errorf("metrics = %s", m)
	}
	get("/readyz")
}

func TestLookupErrors(t *testing.T) {
	c := setup(t, func(cfg *Config) { cfg.AgentPause = time.Hour })
	care, agent := c.login("demo-lakeshore-care-manager"), c.login("demo-lakeshore-agent")
	for _, tt := range []struct {
		path, token string
		want        int
	}{
		{"/v1/members/nobody", care, 404},
		{"/v1/members/a%00b", care, 404},
		{"/v1/care-managers/nobody/worklist", care, 404},
		{"/v1/members/SYN-M-024166", agent, 409}, // data older than the pause limit
		{"/v1/unknown", care, 404},
	} {
		if code, _ := c.do("GET", tt.path, tt.token, ""); code != tt.want {
			t.Errorf("%s: %d, want %d", tt.path, code, tt.want)
		}
	}
	if code, _ := c.do("POST", "/v1/sessions", "wrong-key", ""); code != 401 {
		t.Errorf("wrong API key: %d", code)
	}
}

// A database outage must give a plain 500 that says nothing about the cause.
func TestDatabaseOutage(t *testing.T) {
	var closeStore func()
	c := setupStore(t, func(st *store.Store) { closeStore = st.Close })
	tokens := map[string]string{"care": c.login("demo-lakeshore-care-manager"), "ingest": c.login("secret-ingest")}
	closeStore()
	for _, tt := range []struct {
		method, path, who string
		want              int
	}{
		{"GET", "/readyz", "care", 503},
		{"GET", "/", "care", 500},
		{"GET", "/v1/status", "care", 500},
		{"GET", "/v1/members", "care", 500},
		{"GET", "/v1/reviews", "care", 500},
		{"GET", "/v1/members/x", "care", 500},
		{"GET", "/v1/care-managers/ito-m/worklist", "care", 500},
		{"POST", "/v1/ingest/members", "ingest", 500},
		{"POST", "/v1/ingest/replay", "ingest", 500},
		{"PUT", "/v1/feeds/v2", "ingest", 500},
	} {
		code, out := c.do(tt.method, tt.path, tokens[tt.who], `{"enabled":false,"snapshot_date":"2026-12-16","data":[]}`)
		if code != tt.want {
			t.Errorf("%s: %d, want %d", tt.path, code, tt.want)
		}
		if e, _ := out["error"].(map[string]any); code == 500 && e["message"] != msgInternal {
			t.Errorf("%s: error = %v", tt.path, out)
		}
	}
}

func TestStartingAndPanics(t *testing.T) {
	var log strings.Builder
	s := New(Config{Now: time.Now, Keys: DemoKeys, TokenSecret: []byte("x"), Log: slog.New(slog.NewJSONHandler(&log, nil))})
	r := httptest.NewRequest("GET", "/v1/members", nil)
	r.Header.Set("Authorization", "Bearer "+s.issue(DemoKeys[0], time.Now()))
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("while starting: %d", w.Code)
	}

	w = httptest.NewRecorder()
	s.observe(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("Margaret Bautista") })).ServeHTTP(w, r)
	if w.Code != http.StatusInternalServerError || strings.Contains(log.String()+w.Body.String(), "Margaret") {
		t.Errorf("panic: %d, log %s", w.Code, log.String())
	}
}
