package merge

import (
	"cmp"
	"slices"
)

// Enrollment values that decide whether someone can be called.
const (
	Active   = "active"
	Deceased = "deceased"
)

// Reasons a person needs a human decision.
const (
	ReviewAmbiguousName    = "ambiguous_first_name"
	ReviewPossibleSame     = "same_last_name_birth_year_phone"
	ReviewIdentityMismatch = "v2_identity_mismatch"
	ReviewEnrollment       = "v2_enrollment_change"
)

// view is the set of people one choice of feeds produces.
type view struct {
	golden  []Golden
	reviews []Review
}

// newView merges the records of one or both feeds, before blocks are applied.
func newView(versions map[string][]Record, claims []Claim, rules Rules, withV2 bool) view {
	var current []Record
	var v view
	usable := map[string][]Record{}
	for id, all := range versions {
		used, held := usableRecords(all, withV2)
		if len(held) > 0 {
			v.reviews = append(v.reviews, Review{SourceIDs: []string{id}, Reason: ReviewIdentityMismatch})
		}
		if len(used) > 0 {
			usable[id] = used
			current = append(current, consolidate(used))
		}
	}
	slices.SortFunc(current, func(a, b Record) int { return cmp.Compare(a.MemberID, b.MemberID) })
	clusters, reviews := match(current)
	v.reviews = append(v.reviews, reviews...)
	for _, c := range clusters {
		var used []Record
		for _, r := range c {
			used = append(used, usable[r.MemberID]...)
		}
		v.golden = append(v.golden, golden(c, used, claims, rules))
	}
	slices.SortFunc(v.golden, func(a, b Golden) int { return cmp.Compare(a.PrimaryID, b.PrimaryID) })
	return v
}

// usableRecords holds back v2 records that describe someone other than the v1
// person with the same ID. Quillon has not ruled out reused IDs, and mixing two
// people is a PHI incident, so v1 keeps the ID.
func usableRecords(all []Record, withV2 bool) (used, held []Record) {
	var v2 []Record
	for _, r := range all {
		if r.V2 {
			v2 = append(v2, r)
		} else {
			used = append(used, r)
		}
	}
	if !withV2 {
		return used, nil
	}
	if len(used) == 0 {
		return v2, nil
	}
	known := consolidate(used)
	for _, r := range v2 {
		if sameIdentity(known, r) {
			used = append(used, r)
		} else {
			held = append(held, r)
		}
	}
	return used, held
}

// sameIdentity compares what does not normally change. A new phone or last name
// is not a new person, and a blank is not a conflict.
func sameIdentity(a, b Record) bool {
	if a.BirthYear != 0 && b.BirthYear != 0 && a.BirthYear != b.BirthYear {
		return false
	}
	if a.Sex != "" && b.Sex != "" && a.Sex != b.Sex {
		return false
	}
	return fold(a.FirstName) == "" || fold(b.FirstName) == "" || sameFirstName(a.FirstName, b.FirstName)
}

// blocks says, per source ID, why outreach is blocked whichever feed is in use.
type blocks struct {
	optOut, deceased map[string]bool
	inactive         map[string]string // the v1 enrollment status, when not active
}

// findBlocks collects every block either feed has ever stated. Held records
// count too. A block covers everyone merged with that ID in either view, so it
// survives a merge that v2 later undoes.
func findBlocks(versions map[string][]Record, v1, both view) blocks {
	b := blocks{optOut: map[string]bool{}, deceased: map[string]bool{}, inactive: map[string]string{}}
	for id, all := range versions {
		b.optOut[id] = slices.ContainsFunc(all, func(r Record) bool { return r.OptOut })
		b.deceased[id] = slices.ContainsFunc(all, func(r Record) bool { return r.Enrollment == Deceased })
	}
	spreadOptOut, spreadDeceased := spread(b.optOut, v1, both), spread(b.deceased, v1, both)
	b.optOut, b.deceased = spreadOptOut, spreadDeceased
	for _, g := range v1.golden {
		if g.Enrollment != Active {
			for _, id := range g.SourceIDs {
				b.inactive[id] = cmp.Or(g.Enrollment, "unknown")
			}
		}
	}
	return b
}

func spread(flagged map[string]bool, views ...view) map[string]bool {
	out := map[string]bool{}
	for _, v := range views {
		for _, g := range v.golden {
			if anyFlagged(g.SourceIDs, flagged) {
				for _, id := range g.SourceIDs {
					out[id] = true
				}
			}
		}
	}
	return out
}

func anyFlagged(ids []string, flagged map[string]bool) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return flagged[id] })
}

// apply blocks g. It reports whether v2 calls someone active whom v1 does not:
// a feed changing its mind is not enough to make anyone contactable.
func (b blocks) apply(g *Golden) (needsReview bool) {
	g.OptOut = anyFlagged(g.SourceIDs, b.optOut)
	if anyFlagged(g.SourceIDs, b.deceased) {
		g.Enrollment = Deceased
		return false
	}
	if g.Enrollment != Active {
		return false
	}
	for _, id := range g.SourceIDs {
		if status := b.inactive[id]; status != "" {
			g.Enrollment = status
			return true
		}
	}
	return false
}
