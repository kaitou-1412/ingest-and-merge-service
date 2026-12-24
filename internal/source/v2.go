package source

import (
	"strings"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
)

// riskTiers assumes 4 is the highest tier, which Quillon has not confirmed.
// This is the only place that decides it.
var riskTiers = map[string]string{"1": "Low", "2": "Moderate", "3": "High", "4": "Very High"}

// parseMemberV2 maps a v2 record onto the shared record. See docs/schema_v2_mapping.md.
func parseMemberV2(f fields, hash string) (Member, string) {
	name, contact, last := f.object("name"), f.object("contact"), f.object("lastContact")
	m := Member{Record: merge.Record{
		V2:          true,
		MemberID:    f.text("memberId"),
		FirstName:   name.text("given"),
		LastName:    name.text("family"),
		Sex:         strings.ToUpper(f.text("sex")),
		Language:    strings.ToLower(f.text("language")),
		Phone:       Phone(contact.text("phone")),
		CareManager: f.text("assignedCareManager"),
		LastOutcome: outcome(last.text("outcome")),
		Enrollment:  strings.ToLower(f.object("enrollment").text("status")),
		Hash:        hash,
	}}
	if m.MemberID == "" {
		return m, missingMemberID
	}
	var ok bool
	m.BirthYear, ok = birthYear(f.text("birthYear"))
	m.flag(ok, "invalid_birth_year")
	m.LastContact, ok = instant(last.text("at"))
	m.flag(ok, "invalid_last_contact_at")
	m.OpenGaps, ok = gapStatuses(f["gaps"])
	m.flag(ok, "invalid_open_gaps")
	m.OptOut, ok = revoked(f.object("consent").text("outreach"))
	m.flag(ok, "unrecognised_opt_out")
	m.RiskLevel, ok = riskTiers[f.text("riskTier")]
	m.flag(ok, "invalid_risk_tier")
	// Without an update time the record is kept but any dated v2 record beats it.
	m.UpdatedAt, ok = instant(f.text("sourceUpdatedAt"))
	m.flag(ok && m.UpdatedAt != nil, "invalid_source_updated_at")
	if m.UpdatedAt != nil {
		m.SnapshotDate = m.UpdatedAt.Truncate(24 * time.Hour)
	}
	return m, ""
}

// object returns nil fields, which read as blank, when name is not an object.
func (f fields) object(name string) fields {
	o, _ := f[name].(map[string]any)
	return o
}

// revoked reads consent. Anything but a clear "granted" blocks outreach.
func revoked(s string) (optedOut, recognised bool) {
	switch strings.ToLower(s) {
	case "granted":
		return false, true
	case "revoked":
		return true, true
	}
	return true, false
}

// gapStatuses returns the open measures, and nil when there is no usable list.
// A gap with an unknown status stays open and is flagged.
func gapStatuses(v any) (open []string, ok bool) {
	list, isList := v.([]any)
	if !isList {
		return nil, false
	}
	open, ok = []string{}, true
	for _, item := range list {
		gap, _ := item.(map[string]any)
		measure, status := strings.ToUpper(text(gap["measure"])), strings.ToLower(text(gap["status"]))
		if measure == "" {
			ok = false
			continue
		}
		if status != "closed" {
			open = append(open, measure)
		}
		ok = ok && (status == "open" || status == "closed")
	}
	return open, ok
}
