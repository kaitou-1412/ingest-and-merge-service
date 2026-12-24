package api

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/merge"
	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

const (
	recentlyReached = 7 * 24 * time.Hour
)

var riskRank = map[string]int{"very high": 4, "high": 3, "moderate": 2, "low": 1}

// blockedReason says why a member must not be contacted, or "".
func blockedReason(m store.Member) string {
	switch {
	case m.OptOut:
		return "opted_out"
	case m.Enrollment == merge.Deceased:
		return "deceased"
	case m.Enrollment != merge.Active:
		return "enrollment_not_active"
	}
	return ""
}

type entry struct {
	member  store.Member
	tier    int // 0 call now, 1 fix the phone first, 2 reached recently
	reasons []string
}

// rank orders a care manager's members by who to call next: risk, then open
// gaps, then longest since contact. Members a call cannot help yet go last.
// Nobody is dropped silently; excluded counts each reason.
func rank(ms []store.Member, now time.Time) (list []entry, excluded map[string]int) {
	excluded = map[string]int{}
	for _, m := range ms {
		if why := blockedReason(m); why != "" {
			excluded[why]++
			continue
		}
		if len(m.OpenGaps) == 0 {
			excluded["no_open_gaps"]++
			continue
		}
		e := entry{member: m, reasons: []string{
			"risk: " + strings.ToLower(m.RiskLevel), "open gaps: " + strings.Join(m.OpenGaps, ", ")}}
		switch {
		case m.LastContact == nil:
			e.reasons = append(e.reasons, "never contacted")
		case m.LastOutcome == "reached" && now.Sub(*m.LastContact) < recentlyReached:
			e.tier = 2
			e.reasons = append(e.reasons, "moved down: reached in the last 7 days")
		}
		if m.LastOutcome == "wrong_number" || m.Phone == "" {
			e.tier = 1
			e.reasons = append(e.reasons, "moved down: needs a correct phone number")
		}
		list = append(list, e)
	}
	slices.SortFunc(list, func(a, b entry) int {
		return cmp.Or(
			cmp.Compare(a.tier, b.tier),
			cmp.Compare(riskRank[strings.ToLower(b.member.RiskLevel)], riskRank[strings.ToLower(a.member.RiskLevel)]),
			cmp.Compare(len(b.member.OpenGaps), len(a.member.OpenGaps)),
			contactTime(a.member).Compare(contactTime(b.member)),
			cmp.Compare(a.member.PrimaryID, b.member.PrimaryID),
		)
	})
	return list, excluded
}

func contactTime(m store.Member) time.Time {
	if m.LastContact == nil {
		return time.Time{}
	}
	return *m.LastContact
}
