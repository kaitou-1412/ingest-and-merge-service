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
	ReviewIdentityMismatch = "identity_mismatch"
	ReviewEnrollment       = "v2_enrollment_change"
)

// view is the set of people one choice of feeds produces.
type view struct {
	golden  []Golden
	reviews []Review
	current []Record // one consolidated record per source ID
	held    []Record // records that describe someone else than their ID's owner
}

// newView merges the records of one or both feeds, before blocks are applied.
// It reads v1 alone when v1 is nil, and otherwise adds v2 to that view.
func newView(versions map[string][]Record, claims []Claim, rules Rules, v1 *view) view {
	var v view
	usable := map[string][]Record{}
	for id, all := range versions {
		used, held := usableRecords(all, v1 != nil)
		if len(held) > 0 {
			v.held = append(v.held, held...)
			v.reviews = append(v.reviews, Review{SourceIDs: []string{id}, Reason: ReviewIdentityMismatch})
		}
		if len(used) > 0 {
			usable[id] = used
			v.current = append(v.current, consolidate(used))
		}
	}
	slices.SortFunc(v.current, func(a, b Record) int { return cmp.Compare(a.MemberID, b.MemberID) })
	clusters, reviews := match(units(v.current, v1))
	v.reviews = append(v.reviews, reviews...)
	for _, c := range clusters {
		slices.SortFunc(c, func(a, b Record) int { return cmp.Compare(a.MemberID, b.MemberID) })
		var used []Record
		for _, r := range c {
			used = append(used, usable[r.MemberID]...)
		}
		v.golden = append(v.golden, golden(c, used, claims, rules))
	}
	slices.SortFunc(v.golden, func(a, b Golden) int { return cmp.Compare(a.PrimaryID, b.PrimaryID) })
	return v
}

// units keeps people merged in v1 together, because v2 may refresh their IDs at
// different times and a new phone is no reason to split them. Only a real
// identity conflict undoes the merge.
func units(current []Record, v1 *view) (out [][]Record) {
	apart := map[string]Record{}
	for _, r := range current {
		apart[r.MemberID] = r
	}
	if v1 != nil {
		for _, g := range v1.golden {
			person := pick(apart, g.SourceIDs)
			if allPairs(person, sameIdentity) {
				out = append(out, person)
				for _, id := range g.SourceIDs {
					delete(apart, id)
				}
			}
		}
	}
	for _, r := range apart {
		out = append(out, []Record{r})
	}
	return out
}

func pick(from map[string]Record, ids []string) []Record {
	out := make([]Record, len(ids))
	for i, id := range ids {
		out[i] = from[id]
	}
	return out
}

// usableRecords holds back records that describe someone other than the ID's
// owner. The owner is the v1 person if there is one, since Quillon has not ruled
// out reused IDs and mixing two people is a PHI incident. Within one feed it is
// the newest person.
func usableRecords(all []Record, withV2 bool) (used, held []Record) {
	var v1, v2 []Record
	for _, r := range all {
		if r.V2 {
			v2 = append(v2, r)
		} else {
			v1 = append(v1, r)
		}
	}
	if len(v1) == 0 {
		if !withV2 {
			return nil, nil
		}
		return matching(slices.MaxFunc(v2, compareRecency), v2)
	}
	used, held = matching(slices.MaxFunc(v1, compareRecency), v1)
	if withV2 {
		same, other := matching(consolidate(used), v2)
		used, held = append(used, same...), append(held, other...)
	}
	return used, held
}

func matching(owner Record, rs []Record) (same, other []Record) {
	for _, r := range rs {
		if sameIdentity(owner, r) {
			same = append(same, r)
		} else {
			other = append(other, r)
		}
	}
	return same, other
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

// findBlocks collects every block either feed has ever stated. A held record
// blocks both its ID and the person it describes. A block covers everyone merged with that ID in either view, so it
// survives a merge that v2 later undoes.
func findBlocks(versions map[string][]Record, v1, both view) blocks {
	b := blocks{optOut: map[string]bool{}, deceased: map[string]bool{}, inactive: map[string]string{}}
	for id, all := range versions {
		b.optOut[id] = slices.ContainsFunc(all, func(r Record) bool { return r.OptOut })
		b.deceased[id] = slices.ContainsFunc(all, func(r Record) bool { return r.Enrollment == Deceased })
	}
	for _, h := range both.held {
		for _, id := range idsOf(h, v1, both) {
			b.optOut[id] = b.optOut[id] || h.OptOut
			b.deceased[id] = b.deceased[id] || h.Enrollment == Deceased
		}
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

// idsOf finds the person a held record really describes, under any other ID.
func idsOf(held Record, views ...view) (out []string) {
	key, ok := keyOf(held)
	if !ok {
		return nil
	}
	for _, v := range views {
		for _, r := range v.current {
			if k, ok := keyOf(r); ok && k == key && samePerson(r, held) {
				out = append(out, r.MemberID)
			}
		}
	}
	return out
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
