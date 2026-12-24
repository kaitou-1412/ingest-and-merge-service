// Package merge turns source record versions and claims into golden records.
//
// Build is a pure function: it never reads the clock, and its output does not
// depend on the order or repetition of its input. Idempotent ingest rests on that.
package merge

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Record is one normalised version of a member as a source sent it.
type Record struct {
	MemberID     string
	FirstName    string
	LastName     string
	Sex          string
	BirthYear    int
	Language     string
	Phone        string // digits only
	CareManager  string
	RiskLevel    string
	OpenGaps     []string   // nil when the source did not say; empty when it said none
	LastContact  *time.Time // UTC; nil when never contacted
	LastOutcome  string
	OptOut       bool
	Enrollment   string
	SnapshotDate time.Time
	Hash         string // content hash; the final, arbitrary but fixed, tie-break
}

// Claim is one normalised claim.
type Claim struct {
	MemberID    string
	Code        string
	ServiceDate time.Time
	Note        string
}

// ClosureRule says which claims close a measure's gap. The feed has no payment
// status or blood-pressure reading, so today the only signal is the note.
type ClosureRule struct {
	Codes []string
	Notes []string
}

// Rules maps a measure to its closure rule.
type Rules map[string]ClosureRule

// DefaultRules is pending confirmation by the plan's quality team.
var DefaultRules = Rules{
	"CBP":   {Codes: []string{"CBP"}, Notes: []string{"closes_gap"}},
	"BCS-E": {Codes: []string{"BCS-E"}, Notes: []string{"closes_gap"}},
}

// Golden is the merged view of one person.
type Golden struct {
	PrimaryID    string // smallest source ID in the cluster
	SourceIDs    []string
	FirstName    string
	LastName     string
	Sex          string
	BirthYear    int
	Language     string
	Phone        string
	CareManager  string
	RiskLevel    string
	OpenGaps     []string
	ClosedGaps   []string // listed as open by the source, closed by a claim
	LastContact  *time.Time
	LastOutcome  string
	OptOut       bool
	Enrollment   string
	SnapshotDate time.Time
	Conflicts    []string // fields on which the merged source IDs disagree
}

// Review is a set of source IDs that look related but were not safe to merge.
type Review struct {
	SourceIDs []string
	Reason    string
}

// Result is the full output of Build.
type Result struct {
	Golden  []Golden
	Reviews []Review
}

// Build computes every golden record for one tenant.
func Build(records []Record, claims []Claim, rules Rules) Result {
	versions := map[string][]Record{}
	for _, r := range records {
		versions[r.MemberID] = append(versions[r.MemberID], r)
	}
	current := make([]Record, 0, len(versions))
	for _, vs := range versions {
		current = append(current, consolidate(vs))
	}
	slices.SortFunc(current, func(a, b Record) int { return cmp.Compare(a.MemberID, b.MemberID) })

	clusters, reviews := match(current)
	res := Result{Reviews: reviews}
	for _, c := range clusters {
		var all []Record
		for _, r := range c {
			all = append(all, versions[r.MemberID]...)
		}
		res.Golden = append(res.Golden, golden(c, all, claims, rules))
	}
	slices.SortFunc(res.Golden, func(a, b Golden) int { return cmp.Compare(a.PrimaryID, b.PrimaryID) })
	return res
}

// consolidate returns the most recent record with its blanks filled from older
// ones, so a blank never overwrites a value. The last outcome is not filled: it
// belongs to the last contact.
func consolidate(rs []Record) Record {
	byRecency := slices.Clone(rs)
	slices.SortFunc(byRecency, func(a, b Record) int { return compareRecency(b, a) })
	out := byRecency[0]
	for _, r := range byRecency[1:] {
		out.FirstName = cmp.Or(out.FirstName, r.FirstName)
		out.LastName = cmp.Or(out.LastName, r.LastName)
		out.Sex = cmp.Or(out.Sex, r.Sex)
		out.BirthYear = cmp.Or(out.BirthYear, r.BirthYear)
		out.Language = cmp.Or(out.Language, r.Language)
		out.Phone = cmp.Or(out.Phone, r.Phone)
		out.CareManager = cmp.Or(out.CareManager, r.CareManager)
		out.RiskLevel = cmp.Or(out.RiskLevel, r.RiskLevel)
		out.Enrollment = cmp.Or(out.Enrollment, r.Enrollment)
	}
	return out
}

// compareRecency orders by event time, then snapshot, then two fixed
// tie-breaks. A record with no contact time never beats one that has it.
func compareRecency(a, b Record) int {
	return cmp.Or(
		compareTimes(a.LastContact, b.LastContact),
		a.SnapshotDate.Compare(b.SnapshotDate),
		cmp.Compare(a.MemberID, b.MemberID),
		cmp.Compare(a.Hash, b.Hash),
	)
}

func compareTimes(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return a.Compare(*b)
}

type blockKey struct {
	last, phone string
	birthYear   int
}

// match groups records that are certainly the same person. A wrong merge is a
// PHI incident; a duplicate is an annoyance, so any doubt keeps records apart.
func match(current []Record) (clusters [][]Record, reviews []Review) {
	blocks := map[blockKey][]Record{}
	for _, r := range current {
		k := blockKey{fold(r.LastName), r.Phone, r.BirthYear}
		if k.last == "" || k.phone == "" || k.birthYear == 0 || fold(r.FirstName) == "" {
			clusters = append(clusters, []Record{r}) // blanks never count as a match
			continue
		}
		blocks[k] = append(blocks[k], r)
	}
	for _, block := range blocks {
		c, r := resolve(block)
		clusters, reviews = append(clusters, c...), append(reviews, r...)
	}
	slices.SortFunc(reviews, func(a, b Review) int {
		return cmp.Or(slices.Compare(a.SourceIDs, b.SourceIDs), cmp.Compare(a.Reason, b.Reason))
	})
	return clusters, reviews
}

// resolve splits records sharing last name, birth year and phone into people.
// Every pair in a person must match; if only some do (Pat with both Patricia
// and Patrick), nobody in that group merges and it is flagged.
func resolve(block []Record) (clusters [][]Record, reviews []Review) {
	groups := components(block)
	for _, group := range groups {
		if allPairsMatch(group) {
			clusters = append(clusters, group)
			continue
		}
		for _, r := range group {
			clusters = append(clusters, []Record{r})
		}
		reviews = append(reviews, Review{SourceIDs: ids(group), Reason: "ambiguous_first_name"})
	}
	if len(groups) > 1 {
		reviews = append(reviews, Review{SourceIDs: ids(block), Reason: "same_last_name_birth_year_phone"})
	}
	return clusters, reviews
}

func samePerson(a, b Record) bool {
	if a.Sex != "" && b.Sex != "" && a.Sex != b.Sex {
		return false
	}
	return sameFirstName(a.FirstName, b.FirstName)
}

// components groups records linked directly or through others by samePerson.
func components(rs []Record) [][]Record {
	var groups [][]Record
	for _, r := range rs {
		joined := []Record{r}
		var apart [][]Record
		for _, g := range groups {
			if slices.ContainsFunc(g, func(o Record) bool { return samePerson(r, o) }) {
				joined = append(joined, g...)
			} else {
				apart = append(apart, g)
			}
		}
		groups = append(apart, joined)
	}
	return groups
}

func allPairsMatch(rs []Record) bool {
	for i := range rs {
		for j := i + 1; j < len(rs); j++ {
			if !samePerson(rs[i], rs[j]) {
				return false
			}
		}
	}
	return true
}

// golden merges one person. current holds the latest version per source ID;
// all holds every version ever received, which is what makes opt-out sticky.
func golden(current, all []Record, claims []Claim, rules Rules) Golden {
	top := consolidate(current)
	g := Golden{
		SourceIDs: ids(current), FirstName: top.FirstName, LastName: top.LastName, Sex: top.Sex,
		BirthYear: top.BirthYear, Language: top.Language, Phone: top.Phone, CareManager: top.CareManager,
		RiskLevel: top.RiskLevel, LastContact: top.LastContact, LastOutcome: top.LastOutcome, Enrollment: top.Enrollment,
	}
	g.PrimaryID = g.SourceIDs[0]
	for _, r := range all {
		g.OptOut = g.OptOut || r.OptOut
		if r.SnapshotDate.After(g.SnapshotDate) {
			g.SnapshotDate = r.SnapshotDate
		}
	}
	g.OpenGaps, g.ClosedGaps = gaps(g.SourceIDs, all, claims, rules)
	g.Conflicts = conflicts(current)
	return g
}

// gaps uses its own clock: the source states gaps as of the snapshot date, not
// the last contact. Disagreement within one snapshot leaves the gap open, since
// a missed call costs more than an extra one. Claims in the snapshot's measure
// year then close gaps, whichever of the person's IDs they arrived under.
func gaps(sourceIDs []string, all []Record, claims []Claim, rules Rules) (open, closed []string) {
	listed, snapshot := newestGaps(all)
	for _, m := range listed {
		if closedByClaim(m, sourceIDs, snapshot.Year(), claims, rules) {
			closed = append(closed, m)
		} else {
			open = append(open, m)
		}
	}
	return open, closed
}

// newestGaps returns every gap listed in the newest snapshot that has a gap
// list. A missing list means unknown, so the previous one still stands.
func newestGaps(all []Record) (listed []string, snapshot time.Time) {
	for _, r := range all {
		if r.OpenGaps == nil || r.SnapshotDate.Before(snapshot) {
			continue
		}
		if r.SnapshotDate.After(snapshot) {
			listed, snapshot = nil, r.SnapshotDate
		}
		listed = append(listed, r.OpenGaps...)
	}
	slices.Sort(listed)
	return slices.Compact(listed), snapshot
}

func closedByClaim(measure string, sourceIDs []string, year int, claims []Claim, rules Rules) bool {
	rule, ok := rules[measure]
	return ok && slices.ContainsFunc(claims, func(c Claim) bool {
		return c.ServiceDate.Year() == year &&
			slices.Contains(sourceIDs, c.MemberID) &&
			slices.Contains(rule.Codes, c.Code) &&
			slices.Contains(rule.Notes, c.Note)
	})
}

func conflicts(rs []Record) []string {
	fields := []struct {
		name string
		get  func(Record) string
	}{
		{"first_name", func(r Record) string { return fold(r.FirstName) }},
		{"care_manager", func(r Record) string { return r.CareManager }},
		{"preferred_language", func(r Record) string { return r.Language }},
		{"risk_level", func(r Record) string { return r.RiskLevel }},
		{"enrollment_status", func(r Record) string { return r.Enrollment }},
		{"open_gaps", func(r Record) string {
			s := slices.Clone(r.OpenGaps)
			slices.Sort(s)
			return strings.Join(s, ",")
		}},
	}
	var out []string
	for _, f := range fields {
		for _, r := range rs[1:] {
			if f.get(r) != f.get(rs[0]) {
				out = append(out, f.name)
				break
			}
		}
	}
	return out
}

func ids(rs []Record) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.MemberID
	}
	slices.Sort(out)
	return out
}

func fold(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
