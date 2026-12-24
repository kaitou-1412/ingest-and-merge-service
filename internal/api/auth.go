package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

// Role decides what a caller can do.
type Role string

const (
	RoleCareManager Role = "care_manager" // reads full records
	RoleAgent       Role = "agent"        // reads minimum fields, contactable members only
	RoleReplay      Role = "replay"       // re-ingests the bundled files, nothing else
	RoleIngest      Role = "ingest"       // posts new data
)

// Key is a long-lived credential, exchanged for a short session token.
type Key struct {
	Secret string
	Tenant string
	Role   Role
}

// DemoKeys are public on purpose: they read synthetic data or replay it.
var DemoKeys = []Key{
	{"demo-lakeshore-care-manager", "lakeshore", RoleCareManager},
	{"demo-lakeshore-agent", "lakeshore", RoleAgent},
	{"demo-lakeshore-replay", "lakeshore", RoleReplay},
	{"demo-northfield-care-manager", "northfield", RoleCareManager},
}

const sessionTTL = 15 * time.Minute

type session struct {
	Tenant  string `json:"t"`
	Role    Role   `json:"r"`
	Expires int64  `json:"e"`
}

func (s *Server) sign(payload string) string {
	m := hmac.New(sha256.New, s.cfg.TokenSecret)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) issue(k Key, now time.Time) string {
	b, _ := json.Marshal(session{k.Tenant, k.Role, now.Add(sessionTTL).Unix()})
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + s.sign(p)
}

func (s *Server) verify(token string, now time.Time) (session, bool) {
	p, sig, _ := strings.Cut(token, ".")
	if !hmac.Equal([]byte(sig), []byte(s.sign(p))) {
		return session{}, false
	}
	var ses session
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(b, &ses) != nil || now.Unix() >= ses.Expires {
		return session{}, false
	}
	return ses, true
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	given := sha256.Sum256([]byte(r.Header.Get("X-API-Key")))
	for _, k := range s.cfg.Keys {
		want := sha256.Sum256([]byte(k.Secret))
		if k.Secret != "" && subtle.ConstantTimeCompare(given[:], want[:]) == 1 {
			writeJSON(w, http.StatusCreated, map[string]any{
				"token": s.issue(k, s.cfg.Now()), "token_type": "Bearer", "expires_in": int(sessionTTL.Seconds()),
				"tenant": k.Tenant, "role": k.Role,
			})
			return
		}
	}
	writeError(w, http.StatusUnauthorized, "invalid_api_key", "Send a valid key in the X-API-Key header.")
}

// call is an authenticated request with the ready store.
type call struct {
	session
	store *store.Store
}

// auth admits the listed roles. The tenant always comes from the token, never
// from the request, so a caller cannot ask for another tenant's data.
func (s *Server) auth(next func(http.ResponseWriter, *http.Request, call), roles ...Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		ses, valid := s.verify(token, s.cfg.Now())
		if !ok || !valid {
			writeError(w, http.StatusUnauthorized, "invalid_session", "Session missing or expired. Create one with POST /v1/sessions.")
			return
		}
		if rec, ok := w.(*recorder); ok {
			rec.tenant, rec.role = ses.Tenant, ses.Role
		}
		if !slices.Contains(roles, ses.Role) {
			writeError(w, http.StatusForbidden, "forbidden", "This role cannot use this endpoint.")
			return
		}
		if st := s.db(w); st != nil {
			next(w, r, call{ses, st})
		}
	}
}
