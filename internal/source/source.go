// Package source parses and normalises the Quillon export format.
package source

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	Received *time.Time
	Hash     string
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

const day = "2006-01-02"

// ParseMembers reads one page of GET /v1/members.
func ParseMembers(body []byte) ([]Member, []Rejected, error) {
	var page struct {
		SnapshotDate string            `json:"snapshot_date"`
		Data         []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Data == nil {
		return nil, nil, fmt.Errorf("%w: expected an object with a data array", ErrPage)
	}
	snap, err := time.Parse(day, page.SnapshotDate)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: snapshot_date must be YYYY-MM-DD", ErrPage)
	}
	var out []Member
	var bad []Rejected
	for i, raw := range page.Data {
		f, hash, ok := fields(raw, page.SnapshotDate)
		if !ok {
			bad = append(bad, Rejected{i, "not_an_object", hash, raw})
			continue
		}
		id := text(f["member_id"])
		if id == "" {
			bad = append(bad, Rejected{i, "missing_member_id", hash, raw})
			continue
		}
		m := Member{Record: merge.Record{
			MemberID:     id,
			FirstName:    text(f["first_name"]),
			LastName:     text(f["last_name"]),
			Sex:          strings.ToUpper(text(f["sex"])),
			Language:     strings.ToLower(text(f["preferred_language"])),
			Phone:        Phone(text(f["phone"])),
			CareManager:  text(f["care_manager"]),
			RiskLevel:    text(f["risk_level"]),
			LastOutcome:  strings.ToLower(text(f["last_contact_outcome"])),
			Enrollment:   strings.ToLower(text(f["enrollment_status"])),
			SnapshotDate: snap,
			Hash:         hash,
		}}
		if y := text(f["birth_year"]); y != "" {
			if _, err := fmt.Sscanf(y, "%4d", &m.BirthYear); err != nil || len(y) != 4 {
				m.BirthYear = 0
				m.Issues = append(m.Issues, "invalid_birth_year")
			}
		}
		if s := text(f["last_contact_at"]); s != "" {
			// RFC 3339 requires an offset. Without one the instant is unknown,
			// so the record keeps its data but cannot win on recency.
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				u := t.UTC()
				m.LastContact = &u
			} else {
				m.Issues = append(m.Issues, "invalid_last_contact_at")
			}
		}
		if list, ok := f["open_gaps"].([]any); ok {
			for _, g := range list {
				if s := strings.ToUpper(text(g)); s != "" {
					m.OpenGaps = append(m.OpenGaps, s)
				}
			}
		} else if f["open_gaps"] != nil {
			m.Issues = append(m.Issues, "invalid_open_gaps")
		}
		var known bool
		if m.OptOut, known = OptOut(text(f["outreach_opt_out"])); !known {
			m.Issues = append(m.Issues, "unrecognised_opt_out")
		}
		out = append(out, m)
	}
	return out, bad, nil
}

// ParseClaims reads GET /v1/claims/recent.
func ParseClaims(body []byte) ([]Claim, []Rejected, error) {
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Data == nil {
		return nil, nil, fmt.Errorf("%w: expected an object with a data array", ErrPage)
	}
	var out []Claim
	var bad []Rejected
	for i, raw := range page.Data {
		f, hash, ok := fields(raw, "")
		if !ok {
			bad = append(bad, Rejected{i, "not_an_object", hash, raw})
			continue
		}
		c := Claim{Hash: hash, Claim: merge.Claim{
			MemberID: text(f["member_id"]),
			Code:     strings.ToUpper(text(f["code"])),
			Note:     strings.ToLower(text(f["note"])),
		}}
		service, err := time.Parse(day, text(f["service_date"]))
		switch {
		case c.MemberID == "":
			bad = append(bad, Rejected{i, "missing_member_id", hash, raw})
			continue
		case c.Code == "":
			bad = append(bad, Rejected{i, "missing_code", hash, raw})
			continue
		case err != nil:
			bad = append(bad, Rejected{i, "invalid_service_date", hash, raw})
			continue
		}
		c.ServiceDate = service
		if t, err := time.Parse(day, text(f["received_date"])); err == nil {
			c.Received = &t
		}
		out = append(out, c)
	}
	return out, bad, nil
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

// fields decodes one record and hashes its canonical form (sorted keys), so a
// resent record hashes the same whatever its whitespace or key order.
func fields(raw json.RawMessage, salt string) (map[string]any, string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var f map[string]any
	err := dec.Decode(&f)
	canon := []byte(raw)
	if err == nil && f != nil {
		canon, _ = json.Marshal(f)
	}
	sum := sha256.Sum256(append([]byte(salt+"\n"), canon...))
	return f, hex.EncodeToString(sum[:]), err == nil && f != nil
}

func text(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case bool:
		return fmt.Sprint(x)
	}
	return ""
}
