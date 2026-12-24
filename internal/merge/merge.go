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
	SnapshotDate time.Time  // for v2, the day of UpdatedAt
	V2           bool       `json:",omitempty"`
	UpdatedAt    *time.Time `json:",omitempty"` // when the source last changed the record; v2 only
	Hash         string     // content hash; the final, arbitrary but fixed, tie-break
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
	Stale        bool     // not refreshed by v2 yet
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

// Build computes every golden record for one tenant. With v2 off, details come
// from v1 alone, but anything v2 has blocked stays blocked.
func Build(records []Record, claims []Claim, rules Rules, v2On bool) Result {
	versions := map[string][]Record{}
	for _, r := range records {
		versions[r.MemberID] = append(versions[r.MemberID], r)
	}
	v1 := newView(versions, claims, rules, nil)
	both := newView(versions, claims, rules, &v1)
	blocked := findBlocks(versions, v1, both)

	// Reviews describe the data, not the switch, so they always cover both feeds.
	res := Result{Golden: v1.golden, Reviews: both.reviews}
	for i := range both.golden {
		if g := &both.golden[i]; blocked.apply(g) {
			res.Reviews = append(res.Reviews, Review{SourceIDs: g.SourceIDs, Reason: ReviewEnrollment})
		}
	}
	for i := range v1.golden {
		blocked.apply(&v1.golden[i])
	}
	if v2On {
		res.Golden = both.golden
	}
	slices.SortFunc(res.Reviews, func(a, b Review) int {
		return cmp.Or(slices.Compare(a.SourceIDs, b.SourceIDs), cmp.Compare(a.Reason, b.Reason))
	})
	return res
}

// consolidate returns the current record with its blanks filled from older
// ones, so a blank never overwrites a value. Two things have their own rule:
// the last contact is an event, so the newest one wins from either feed; and
// risk stays as v1 stated it, so call order does not shift at cutover.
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
		if compareTimes(r.LastContact, out.LastContact) > 0 {
			out.LastContact, out.LastOutcome = r.LastContact, r.LastOutcome
		}
	}
	for _, r := range byRecency {
		if !r.V2 && r.RiskLevel != "" {
			out.RiskLevel = r.RiskLevel
			break
		}
	}
	return out
}

// compareRecency orders by version, then by last contact and two fixed
// tie-breaks. Contact time only separates v1 records of the same snapshot,
// which carry nothing better.
func compareRecency(a, b Record) int {
	return cmp.Or(
		compareVersion(a, b),
		compareTimes(a.LastContact, b.LastContact),
		cmp.Compare(a.MemberID, b.MemberID),
		cmp.Compare(a.Hash, b.Hash),
	)
}

// compareVersion says which record states newer facts. v1 has no update time,
// so any v2 record beats it, however late the v1 record arrives.
func compareVersion(a, b Record) int {
	if a.V2 != b.V2 {
		if a.V2 {
			return 1
		}
		return -1
	}
	return cmp.Or(compareTimes(a.UpdatedAt, b.UpdatedAt), a.SnapshotDate.Compare(b.SnapshotDate))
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

// keyOf returns what two records must share before their names are compared.
// Blanks never count as a match.
func keyOf(r Record) (k blockKey, ok bool) {
	k = blockKey{fold(r.LastName), r.Phone, r.BirthYear}
	return k, k.last != "" && k.phone != "" && k.birthYear != 0 && fold(r.FirstName) != ""
}

// match groups units that are certainly the same person, where a unit is one
// record or records already known to belong together. A wrong merge is a PHI
// incident; a duplicate is an annoyance, so any doubt keeps units apart.
func match(units [][]Record) (clusters [][]Record, reviews []Review) {
	blocks := map[blockKey][][]Record{}
	for _, u := range units {
		k, ok := keyOf(consolidate(u))
		if !ok {
			clusters = append(clusters, u)
			continue
		}
		blocks[k] = append(blocks[k], u)
	}
	for _, block := range blocks {
		c, r := resolve(block)
		clusters, reviews = append(clusters, c...), append(reviews, r...)
	}
	return clusters, reviews
}

// resolve splits units sharing last name, birth year and phone into people.
// Every pair in a person must match; if only some do (Pat with both Patricia
// and Patrick), nothing in that group merges and it is flagged.
func resolve(block [][]Record) (clusters [][]Record, reviews []Review) {
	groups := components(block)
	for _, group := range groups {
		if person := slices.Concat(group...); allPairs(person, samePerson) {
			clusters = append(clusters, person)
			continue
		}
		clusters = append(clusters, group...)
		reviews = append(reviews, Review{SourceIDs: ids(slices.Concat(group...)), Reason: ReviewAmbiguousName})
	}
	if len(groups) > 1 {
		reviews = append(reviews, Review{SourceIDs: ids(slices.Concat(block...)), Reason: ReviewPossibleSame})
	}
	return clusters, reviews
}

func samePerson(a, b Record) bool {
	if a.Sex != "" && b.Sex != "" && a.Sex != b.Sex {
		return false
	}
	return sameFirstName(a.FirstName, b.FirstName)
}

// components groups units linked directly or through others by samePerson.
func components(units [][]Record) [][][]Record {
	var groups [][][]Record
	for _, u := range units {
		joined := [][]Record{u}
		var apart [][][]Record
		for _, g := range groups {
			if slices.ContainsFunc(g, func(o []Record) bool { return linked(u, o) }) {
				joined = append(joined, g...)
			} else {
				apart = append(apart, g)
			}
		}
		groups = append(apart, joined)
	}
	return groups
}

func linked(a, b []Record) bool {
	return slices.ContainsFunc(a, func(x Record) bool {
		return slices.ContainsFunc(b, func(y Record) bool { return samePerson(x, y) })
	})
}

func allPairs(rs []Record, same func(a, b Record) bool) bool {
	for i := range rs {
		for j := i + 1; j < len(rs); j++ {
			if !same(rs[i], rs[j]) {
				return false
			}
		}
	}
	return true
}

// golden merges one person. current holds one record per source ID; used holds
// every version that may supply details.
func golden(current, used []Record, claims []Claim, rules Rules) Golden {
	top := consolidate(used)
	g := Golden{
		SourceIDs: ids(current), FirstName: top.FirstName, LastName: top.LastName, Sex: top.Sex,
		BirthYear: top.BirthYear, Language: top.Language, Phone: top.Phone, CareManager: top.CareManager,
		RiskLevel: top.RiskLevel, LastContact: top.LastContact, LastOutcome: top.LastOutcome, Enrollment: top.Enrollment,
		SnapshotDate: top.SnapshotDate, Stale: !top.V2, Conflicts: conflicts(current),
	}
	g.PrimaryID = g.SourceIDs[0]
	g.OpenGaps, g.ClosedGaps = gaps(g.SourceIDs, used, claims, rules)
	return g
}

// gaps takes the newest stated list: by update time in v2, by snapshot in v1.
// Lists of equal age that disagree leave the gap open, since a missed call
// costs more than an extra one. Claims in the list's measure year then close
// gaps, whichever of the person's IDs they arrived under.
func gaps(sourceIDs []string, used []Record, claims []Claim, rules Rules) (open, closed []string) {
	listed, year := newestGaps(used)
	for _, m := range listed {
		if closedByClaim(m, sourceIDs, year, claims, rules) {
			closed = append(closed, m)
		} else {
			open = append(open, m)
		}
	}
	return open, closed
}

// newestGaps skips records without a gap list. A missing list means unknown, so
// the previous one still stands.
func newestGaps(used []Record) (listed []string, year int) {
	var newest *Record
	for _, r := range used {
		if r.OpenGaps == nil {
			continue
		}
		age := 1
		if newest != nil {
			age = compareVersion(r, *newest)
		}
		if age > 0 {
			listed, newest, year = nil, &r, r.SnapshotDate.Year()
		}
		if age >= 0 {
			listed = append(listed, r.OpenGaps...)
		}
	}
	slices.Sort(listed)
	return slices.Compact(listed), year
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
