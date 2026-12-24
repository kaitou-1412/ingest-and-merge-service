package merge

import "slices"

// nicknames maps a short form to the full names it can stand for. Two names
// match when they are equal, or one is a listed short form of the other, or
// both are short forms sharing a full name (Bill and Will). An unlisted
// nickname is never merged; it surfaces as a review instead.
var nicknames = map[string][]string{
	"abby": {"abigail"}, "al": {"albert", "alan", "alfred"}, "alex": {"alexander", "alexandra", "alejandro"},
	"andy": {"andrew"}, "barb": {"barbara"}, "ben": {"benjamin"}, "beth": {"elizabeth"}, "betty": {"elizabeth"},
	"bill": {"william"}, "billy": {"william"}, "bob": {"robert"}, "bobby": {"robert"}, "cathy": {"catherine"},
	"charlie": {"charles"}, "chris": {"christopher", "christine", "christina"}, "chuck": {"charles"},
	"cliff": {"clifford"}, "curt": {"curtis"}, "dan": {"daniel"}, "dave": {"david"}, "deb": {"deborah"},
	"debbie": {"deborah"}, "dee": {"dolores"}, "des": {"desmond"}, "dick": {"richard"}, "don": {"donald"},
	"dot": {"dorothy"}, "ed": {"edward", "edwin"}, "fran": {"frances", "francis"}, "frank": {"francis", "franklin"},
	"greg": {"gregory"}, "jeff": {"jeffrey"}, "jen": {"jennifer"}, "jim": {"james"}, "jimmy": {"james"},
	"joe": {"joseph"}, "jon": {"jonathan"}, "kate": {"katherine"}, "kathy": {"katherine", "kathleen"},
	"ken": {"kenneth"}, "larry": {"lawrence"}, "liz": {"elizabeth"}, "lola": {"dolores"}, "lupe": {"guadalupe"},
	"maggie": {"margaret"}, "matt": {"matthew"}, "mike": {"michael"}, "nick": {"nicholas"}, "pam": {"pamela"},
	"pat": {"patricia", "patrick"}, "patty": {"patricia"}, "peggy": {"margaret"}, "ray": {"raymond"},
	"rich": {"richard"}, "rick": {"richard"}, "rob": {"robert"}, "ron": {"ronald"}, "sam": {"samuel", "samantha"},
	"steve": {"steven", "stephen"}, "sue": {"susan"}, "tim": {"timothy"}, "tom": {"thomas"}, "tony": {"anthony"},
	"trish": {"patricia"}, "vern": {"vernon"}, "will": {"william"},
}

// sameFirstName expects two non-blank names; match never compares blanks.
func sameFirstName(a, b string) bool {
	a, b = fold(a), fold(b)
	if a == b || slices.Contains(nicknames[a], b) || slices.Contains(nicknames[b], a) {
		return true
	}
	for _, full := range nicknames[a] {
		if slices.Contains(nicknames[b], full) {
			return true
		}
	}
	return false
}
