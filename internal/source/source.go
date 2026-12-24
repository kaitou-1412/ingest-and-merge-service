// Package source parses and normalises the Quillon export format.
package source

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
)

// Member is a parsed record plus any problems that did not stop ingest.
// Issues hold codes only, never field values.
type Member struct {
	merge.Record
	Issues []string
}

// Claim is a parsed claim with its content hash.
type Claim struct {
	merge.Claim
	Hash string
}

// Rejected is a record that cannot be used. Reason carries no field values.
type Rejected struct {
	Index  int
	Reason string
	Hash   string
	Raw    json.RawMessage
}

// ErrPage means the whole page is unusable.
var ErrPage = errors.New("invalid page")

var errNoData = fmt.Errorf("%w: expected an object with a data (v1) or members (v2) array", ErrPage)

const (
	day             = "2006-01-02"
	missingMemberID = "missing_member_id"
)

// ParseMembers reads one member page of either API version. v1 pages carry no
// apiVersion; any version we do not know is refused, not guessed at.
func ParseMembers(body []byte) ([]Member, []Rejected, error) {
	var page struct {
		APIVersion   any               `json:"apiVersion"`
		SnapshotDate string            `json:"snapshot_date"`
		Data         []json.RawMessage `json:"data"`
		Members      []json.RawMessage `json:"members"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, nil, errNoData
	}
	switch {
	case page.APIVersion == "2" && page.Members != nil:
		ms, bad := parseEach(page.Members, "v2", parseMemberV2)
		return ms, bad, nil
	case page.APIVersion != nil && page.APIVersion != "2":
		return nil, nil, fmt.Errorf("%w: unsupported apiVersion", ErrPage)
	case page.APIVersion != nil || page.Data == nil:
		return nil, nil, errNoData
	}
	snapshot, err := time.Parse(day, page.SnapshotDate)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: snapshot_date must be YYYY-MM-DD", ErrPage)
	}
	ms, bad := parseEach(page.Data, page.SnapshotDate, func(f fields, hash string) (Member, string) {
		return parseMember(f, hash, snapshot)
	})
	return ms, bad, nil
}

// ParseClaims reads GET /v1/claims/recent.
func ParseClaims(body []byte) ([]Claim, []Rejected, error) {
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Data == nil {
		return nil, nil, errNoData
	}
	cs, bad := parseEach(page.Data, "", parseClaim)
	return cs, bad, nil
}

// parseEach parses records one by one, so a bad record never blocks its page.
// parse returns a reason when the record is unusable.
func parseEach[T any](data []json.RawMessage, salt string, parse func(fields, string) (T, string)) (out []T, bad []Rejected) {
	for i, raw := range data {
		f, hash := decode(raw, salt)
		if f == nil {
			bad = append(bad, Rejected{i, "not_an_object", hash, raw})
			continue
		}
		v, reason := parse(f, hash)
		if reason != "" {
			bad = append(bad, Rejected{i, reason, hash, raw})
			continue
		}
		out = append(out, v)
	}
	return out, bad
}

func parseMember(f fields, hash string, snapshot time.Time) (Member, string) {
	m := Member{Record: merge.Record{
		MemberID:     f.text("member_id"),
		FirstName:    f.text("first_name"),
		LastName:     f.text("last_name"),
		Sex:          strings.ToUpper(f.text("sex")),
		Language:     strings.ToLower(f.text("preferred_language")),
		Phone:        Phone(f.text("phone")),
		CareManager:  f.text("care_manager"),
		RiskLevel:    f.text("risk_level"),
		LastOutcome:  outcome(f.text("last_contact_outcome")),
		Enrollment:   strings.ToLower(f.text("enrollment_status")),
		SnapshotDate: snapshot,
		Hash:         hash,
	}}
	if m.MemberID == "" {
		return m, missingMemberID
	}
	var ok bool
	m.BirthYear, ok = birthYear(f.text("birth_year"))
	m.flag(ok, "invalid_birth_year")
	m.LastContact, ok = instant(f.text("last_contact_at"))
	m.flag(ok, "invalid_last_contact_at")
	m.OpenGaps, ok = gapList(f["open_gaps"])
	m.flag(ok, "invalid_open_gaps")
	m.OptOut, ok = OptOut(f.text("outreach_opt_out"))
	if f["outreach_opt_out"] == nil {
		m.OptOut, ok = true, false // blank means no preference; absent means we cannot tell
	}
	m.flag(ok, "unrecognised_opt_out")
	return m, ""
}

func (m *Member) flag(ok bool, issue string) {
	if !ok {
		m.Issues = append(m.Issues, issue)
	}
}

// outcome gives both feeds one spelling: v2 sends "wrong number".
func outcome(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), " ", "_")
}

func parseClaim(f fields, hash string) (Claim, string) {
	c := Claim{Hash: hash, Claim: merge.Claim{
		MemberID: f.text("member_id"),
		Code:     strings.ToUpper(f.text("code")),
		Note:     strings.ToLower(f.text("note")),
	}}
	service, err := time.Parse(day, f.text("service_date"))
	c.ServiceDate = service
	switch {
	case c.MemberID == "":
		return c, missingMemberID
	case c.Code == "":
		return c, "missing_code"
	case err != nil:
		return c, "invalid_service_date"
	}
	return c, ""
}

func birthYear(s string) (int, bool) {
	if s == "" {
		return 0, true
	}
	y, err := strconv.Atoi(s)
	if err != nil || y < 1900 || y > 2100 {
		return 0, false
	}
	return y, true
}

// instant needs an offset, as RFC 3339 does. Without one the moment is unknown,
// so the record keeps its data but cannot win on recency.
func instant(s string) (*time.Time, bool) {
	if s == "" {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, false
	}
	t = t.UTC()
	return &t, true
}

// gapList returns nil when the source gave no usable list, which is not the
// same as an empty list.
func gapList(v any) ([]string, bool) {
	return readGaps(v, func(gap any) (measure string, open, ok bool) {
		measure = strings.ToUpper(text(gap))
		return measure, true, measure != ""
	})
}

// readGaps returns the open measures. If an entry is unreadable the list is
// flagged, and is unknown rather than empty when nothing open could be read:
// reading it as "no gaps" would take the member off their list.
func readGaps(v any, read func(any) (measure string, open, ok bool)) ([]string, bool) {
	list, isList := v.([]any)
	if !isList {
		return nil, false
	}
	gaps, allOK := []string{}, true
	for _, item := range list {
		measure, open, ok := read(item)
		allOK = allOK && ok
		if measure != "" && open {
			gaps = append(gaps, measure)
		}
	}
	if !allOK && len(gaps) == 0 {
		return nil, false
	}
	return gaps, allOK
}

// OptOut reads the mixed opt-out coding. A blank means no preference stated.
// Any other unknown value blocks outreach until someone checks it.
func OptOut(s string) (optedOut, recognised bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "y", "yes", "true", "1":
		return true, true
	case "", "n", "no", "false", "0":
		return false, true
	}
	return true, false
}

// Phone keeps digits only and drops a US country code.
func Phone(s string) string {
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	if len(d) == 11 && d[0] == '1' {
		return d[1:]
	}
	return d
}

type fields map[string]any

func (f fields) text(name string) string { return text(f[name]) }

// decode returns nil fields unless raw is an object. The hash covers the
// canonical form (sorted keys), so a resent record hashes the same whatever its
// whitespace or key order.
func decode(raw json.RawMessage, salt string) (fields, string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var f fields
	canonical := []byte(raw)
	if dec.Decode(&f) != nil {
		f = nil
	} else if f != nil {
		canonical, _ = json.Marshal(f)
	}
	sum := sha256.Sum256(append([]byte(salt+"\n"), canonical...))
	return f, hex.EncodeToString(sum[:])
}

// text also drops NUL, which JSON allows but Postgres cannot store.
func text(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(strings.ReplaceAll(x, "\x00", ""))
	case json.Number:
		return x.String()
	case bool:
		return fmt.Sprint(x)
	}
	return ""
}
