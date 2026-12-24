// Package api serves golden records over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/data"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/source"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

// PublicTenant is the only tenant whose counts appear on the public status page.
const PublicTenant = "lakeshore"

const maxBody = 5 << 20

// Config holds everything the server needs beyond the store.
type Config struct {
	Keys        []Key
	TokenSecret []byte
	AgentPause  time.Duration // agents get no members once data is older; 0 disables
	Now         func() time.Time
	Log         *slog.Logger
}

// Server answers health checks at once and everything else after SetStore.
type Server struct {
	cfg     Config
	store   atomic.Pointer[store.Store]
	metrics metrics
}

func New(cfg Config) *Server { return &Server{cfg: cfg} }

// SetStore marks the service ready.
func (s *Server) SetStore(st *store.Store) { s.store.Store(st) }

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	readers := []Role{RoleCareManager, RoleAgent}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /metrics", s.metrics.serve)
	mux.HandleFunc("GET /{$}", s.statusPage)
	mux.HandleFunc("POST /v1/sessions", s.createSession)
	mux.HandleFunc("GET /v1/members/{id}", s.auth(s.getMember, readers...))
	mux.HandleFunc("GET /v1/members", s.auth(s.search, readers...))
	mux.HandleFunc("GET /v1/care-managers/{id}/worklist", s.auth(s.worklist, readers...))
	mux.HandleFunc("GET /v1/status", s.auth(s.status, RoleCareManager, RoleReplay, RoleIngest))
	mux.HandleFunc("POST /v1/ingest/replay", s.auth(s.replay, RoleReplay, RoleIngest))
	mux.HandleFunc("POST /v1/ingest/{kind}", s.auth(s.ingest, RoleIngest))
	return s.observe(mux)
}

type recorder struct {
	http.ResponseWriter
	status int
	tenant string
	role   Role
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// observe logs the route pattern, never the path, query or body, so nothing a
// caller types into a URL can reach the logs.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, rec := time.Now(), &recorder{ResponseWriter: w}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		defer func() {
			if v := recover(); v != nil {
				s.cfg.Log.Error("panic", "route", r.Pattern, "type", fmt.Sprintf("%T", v))
				if rec.status == 0 {
					writeError(rec, http.StatusInternalServerError, "internal", "Something went wrong.")
				}
			}
			route := r.Pattern
			if route == "" {
				route = "unmatched"
			}
			s.metrics.request(route, rec.status)
			s.cfg.Log.Info("request", "route", route, "status", rec.status,
				"ms", time.Since(start).Milliseconds(), "tenant", rec.tenant, "role", rec.role)
		}()
		next.ServeHTTP(rec, r)
	})
}

// db returns the store, or answers 503 while the service is starting.
func (s *Server) db(w http.ResponseWriter) *store.Store {
	st := s.store.Load()
	if st == nil {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "starting", "The service is starting. Try again shortly.")
	}
	return st
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.cfg.Log.Error("request failed", "error", store.SafeError(err))
	writeError(w, http.StatusInternalServerError, "internal", "Something went wrong.")
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	st := s.db(w)
	if st == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := st.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database_unavailable", "The database is not reachable.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

type memberView struct {
	ID              string     `json:"id"`
	FirstName       string     `json:"first_name,omitempty"`
	LastName        string     `json:"last_name,omitempty"`
	BirthYear       int        `json:"birth_year,omitempty"`
	Phone           string     `json:"phone,omitempty"`
	Language        string     `json:"preferred_language,omitempty"`
	CareManager     string     `json:"care_manager,omitempty"`
	CareManagerID   string     `json:"care_manager_id,omitempty"`
	RiskLevel       string     `json:"risk_level,omitempty"`
	OpenGaps        []string   `json:"open_gaps,omitempty"`
	ClosedGaps      []string   `json:"gaps_closed_by_claims,omitempty"`
	LastContact     *time.Time `json:"last_contact_at,omitempty"`
	LastOutcome     string     `json:"last_contact_outcome,omitempty"`
	Enrollment      string     `json:"enrollment_status,omitempty"`
	DoNotContact    bool       `json:"do_not_contact"`
	DoNotContactWhy string     `json:"do_not_contact_reason,omitempty"`
	SourceIDs       []string   `json:"source_ids,omitempty"`
	Conflicts       []string   `json:"merge_conflicts,omitempty"`
	SnapshotDate    string     `json:"snapshot_date"`
	Stale           bool       `json:"stale"`
}

// view applies the minimum-necessary rule. An agent gets what a call needs, and
// for someone who must not be contacted, only that fact.
func (s *Server) view(m store.Member, role Role) memberView {
	why := blockedReason(m)
	v := memberView{ID: m.ID, DoNotContact: why != "", DoNotContactWhy: why,
		SnapshotDate: m.SnapshotDate.Format("2006-01-02"), Stale: s.cfg.Now().Sub(m.SnapshotDate) > staleAfter}
	if role == RoleAgent {
		if why == "" {
			v.FirstName, v.Phone, v.OpenGaps, v.Language = m.FirstName, formatPhone(m.Phone), m.OpenGaps, m.Language
		} else {
			v.DoNotContactWhy = ""
		}
		return v
	}
	v.FirstName, v.LastName, v.BirthYear, v.Phone = m.FirstName, m.LastName, m.BirthYear, formatPhone(m.Phone)
	v.Language, v.CareManager, v.CareManagerID, v.RiskLevel = m.Language, m.CareManager, store.Slug(m.CareManager), m.RiskLevel
	v.OpenGaps, v.ClosedGaps, v.LastContact, v.LastOutcome = m.OpenGaps, m.ClosedGaps, m.LastContact, m.LastOutcome
	v.Enrollment, v.SourceIDs, v.Conflicts = m.Enrollment, m.SourceIDs, m.Conflicts
	return v
}

func (s *Server) paused(m store.Member, role Role) bool {
	return role == RoleAgent && s.cfg.AgentPause > 0 && s.cfg.Now().Sub(m.SnapshotDate) > s.cfg.AgentPause
}

func (s *Server) getMember(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	m, err := st.Get(r.Context(), ses.Tenant, r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "No such member.")
	case err != nil:
		s.fail(w, err)
	case s.paused(m, ses.Role):
		writeError(w, http.StatusConflict, "data_too_old", "Agent outreach is paused until the data is refreshed.")
	default:
		writeJSON(w, http.StatusOK, s.view(m, ses.Role))
	}
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "care_manager", "language", "gap", "limit", "offset":
		default: // also stops names and phones being used in URLs
			writeError(w, http.StatusBadRequest, "unknown_parameter", "Use care_manager, language, gap, limit or offset.")
			return
		}
	}
	limit, ok1 := intParam(q.Get("limit"), 50, 1, 200)
	offset, ok2 := intParam(q.Get("offset"), 0, 0, 1<<30)
	if !ok1 || !ok2 {
		writeError(w, http.StatusBadRequest, "invalid_page", "limit must be 1 to 200 and offset 0 or more.")
		return
	}
	ms, err := st.Search(r.Context(), ses.Tenant, store.Filter{
		CareManager: store.Slug(q.Get("care_manager")), Language: strings.ToLower(q.Get("language")),
		Gap: strings.ToUpper(q.Get("gap")), ContactableOnly: ses.Role == RoleAgent, Limit: limit + 1, Offset: offset})
	if err != nil {
		s.fail(w, err)
		return
	}
	resp := map[string]any{"next_offset": nil}
	if len(ms) > limit {
		ms, resp["next_offset"] = ms[:limit], offset+limit
	}
	out := []memberView{}
	for _, m := range ms {
		if !s.paused(m, ses.Role) {
			out = append(out, s.view(m, ses.Role))
		}
	}
	resp["members"], resp["count"] = out, len(out)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) worklist(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	id := store.Slug(r.PathValue("id"))
	ms, err := st.Search(r.Context(), ses.Tenant, store.Filter{CareManager: id})
	if err != nil {
		s.fail(w, err)
		return
	}
	if id == "" || len(ms) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "No such care manager.")
		return
	}
	type item struct {
		Rank    int        `json:"rank"`
		Reasons []string   `json:"priority_reasons,omitempty"`
		Member  memberView `json:"member"`
	}
	list, excluded := rank(ms, s.cfg.Now())
	items := []item{}
	for _, e := range list {
		if s.paused(e.member, ses.Role) {
			excluded["data_too_old"]++
			continue
		}
		it := item{Rank: len(items) + 1, Member: s.view(e.member, ses.Role)}
		if ses.Role != RoleAgent {
			it.Reasons = e.reasons
		}
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"care_manager_id": id, "count": len(items), "excluded": excluded, "worklist": items})
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	var do func(context.Context, string, []byte) (store.Run, error)
	switch r.PathValue("kind") {
	case "members":
		do = st.IngestMembers
	case "claims":
		do = st.IngestClaims
	default:
		writeError(w, http.StatusNotFound, "not_found", "Ingest members or claims.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "Send at most 5 MB per page.")
		return
	}
	run, err := do(r.Context(), ses.Tenant, body)
	switch {
	case errors.Is(err, source.ErrPage):
		s.ingested(ses.Tenant, run)
		writeError(w, http.StatusBadRequest, "invalid_page", err.Error())
	case err != nil:
		s.fail(w, err)
	default:
		s.ingested(ses.Tenant, run)
		writeJSON(w, http.StatusOK, run)
	}
}

func (s *Server) replay(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	runs, err := s.LoadBundled(r.Context(), st, ses.Tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// LoadBundled ingests the embedded exports through the normal path.
func (s *Server) LoadBundled(ctx context.Context, st *store.Store, tenant string) ([]store.Run, error) {
	pages, err := fs.Glob(data.Files, tenant+"/members_page_*.json")
	if err != nil {
		return nil, err
	}
	var runs []store.Run
	for _, name := range append(pages, tenant+"/recent_claims.json") {
		body, err := data.Files.ReadFile(name)
		if err != nil {
			return runs, err
		}
		do := st.IngestMembers
		if strings.HasSuffix(name, "recent_claims.json") {
			do = st.IngestClaims
		}
		run, err := do(ctx, tenant, body)
		if err != nil {
			return runs, err
		}
		s.ingested(tenant, run)
		runs = append(runs, run)
	}
	return runs, nil
}

func (s *Server) ingested(tenant string, run store.Run) {
	s.metrics.ingest(run)
	s.cfg.Log.Info("ingest", "tenant", tenant, "run", run.ID, "kind", run.Kind, "status", run.Status,
		"received", run.Received, "inserted", run.Inserted, "duplicates", run.Duplicates,
		"rejected", run.Rejected, "flagged", run.Flagged, "golden_changed", run.GoldenChanged)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, ses session) {
	st := s.db(w)
	if st == nil {
		return
	}
	counts, runs, err := st.Status(r.Context(), ses.Tenant)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant": ses.Tenant, "counts": counts, "runs": runs})
}

func formatPhone(d string) string {
	if len(d) != 10 {
		return d
	}
	return "(" + d[:3] + ") " + d[3:6] + "-" + d[6:]
}

func intParam(s string, def, lo, hi int) (int, bool) {
	if s == "" {
		return def, true
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= lo && n <= hi
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": kind, "message": msg}})
}
