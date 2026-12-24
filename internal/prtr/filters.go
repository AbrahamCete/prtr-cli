package prtr

import (
	"fmt"
	"regexp"
	"strings"
)

// textFilter matches when every folded word of the query occurs in the folded text.
type textFilter []string

func newTextFilter(name, text string) (textFilter, error) {
	if text == "" {
		return nil, nil
	}
	clean, err := ValidateFilterText(name, text)
	if err != nil {
		return nil, err
	}
	return strings.Fields(FoldSearch(clean)), nil
}

func (f textFilter) match(foldedText string) bool {
	for _, word := range f {
		if !strings.Contains(foldedText, word) {
			return false
		}
	}
	return true
}

// matchWords is stricter: every query word must be a whole word of the text, in any order,
// so "Madrid" does not match "Madridejos" while "El Ejido" matches "Ejido, El".
func (f textFilter) matchWords(foldedText string) bool {
	padded := " " + foldedText + " "
	for _, word := range f {
		if !strings.Contains(padded, " "+word+" ") {
			return false
		}
	}
	return true
}

// matchPrefixes requires every query word to start some word of the text.
func (f textFilter) matchPrefixes(foldedText string) bool {
	padded := " " + foldedText
	for _, word := range f {
		if !strings.Contains(padded, " "+word) {
			return false
		}
	}
	return true
}

var (
	reFacilityCode = regexp.MustCompile(`^[1-9][0-9]{0,7}$`)
	reCNAE         = regexp.MustCompile(`^[0-9]{2}(\.?[0-9]{1,2})?$`)
	reWasteCode    = regexp.MustCompile(`^[0-9]{2}( ?[0-9]{2}){0,3}\*?$`)
	reWasteText    = regexp.MustCompile(`^((?:[0-9]{2} ){2,3}[0-9]{2})\*? (.+)$`)
	reTreatment    = regexp.MustCompile(`^([RD])([0-9]{0,4})$`)
)

// ValidateFacilityCode checks a CodigoPRTR value.
func ValidateFacilityCode(code string) (string, error) {
	if !reFacilityCode.MatchString(code) {
		return "", &ValidationError{Message: "facility code must be a number of 1 to 8 digits without leading zeros"}
	}
	return code, nil
}

func optionalFacilityCode(code string) (string, error) {
	if code == "" {
		return "", nil
	}
	return ValidateFacilityCode(code)
}

// lessCode orders numeric codes numerically without converting them.
func lessCode(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// pollutantFilter ranks matches: a symbol in parentheses with the same letter case (CO, not
// Co), then a full name or symbol in any case, then a match by word prefix. A query uses
// only the best rank present in the file, so "CO" selects neither CO2 nor cobalt, and
// "metano" does not select the compounds "distintos del metano".
type pollutantFilter struct {
	text   string
	folded string
	words  textFilter
	cache  map[string]matchKind
}

type matchKind int

const (
	matchNone matchKind = iota
	matchPrefix
	matchExact
	matchSymbol
)

func newPollutantFilter(text string) (*pollutantFilter, error) {
	words, err := newTextFilter("pollutant", text)
	if err != nil || words == nil {
		return nil, err
	}
	return &pollutantFilter{text: strings.TrimSpace(text), folded: strings.Join(words, " "), words: words, cache: map[string]matchKind{}}, nil
}

func (f *pollutantFilter) match(name string) matchKind {
	kind, ok := f.cache[name]
	if !ok {
		kind = f.classify(name)
		f.cache[name] = kind
	}
	return kind
}

// matchesName reports whether the query is a pollutant's full name, or its name without the
// part in parentheses, rather than its symbol.
func (f *pollutantFilter) matchesName(name string) bool {
	base, _, _ := strings.Cut(name, "(")
	return FoldSearch(name) == f.folded || FoldSearch(base) == f.folded
}

// selectedByName reports whether some pollutant seen so far matched exactly by its name.
func (f *pollutantFilter) selectedByName() bool {
	for name, kind := range f.cache {
		if kind == matchExact && f.matchesName(name) {
			return true
		}
	}
	return false
}

func (f *pollutantFilter) classify(name string) matchKind {
	if FoldSearch(name) == f.folded {
		return matchExact
	}
	_, rest, _ := strings.Cut(name, "(")
	best := matchNone
	if f.matchesName(name) {
		best = matchExact
	}
	for _, group := range strings.Split(rest, "(") {
		inner, _, _ := strings.Cut(group, ")")
		for _, symbol := range append(strings.Split(inner, "/"), inner) {
			if symbol == f.text {
				return matchSymbol
			}
			if FoldSearch(symbol) == f.folded {
				best = matchExact
			}
		}
	}
	if best != matchNone {
		return best
	}
	if f.words.matchPrefixes(FoldSearch(name)) {
		return matchPrefix
	}
	return matchNone
}

// Emission media.
const (
	MediumAir        = "air"
	MediumWater      = "water"
	MediumWastewater = "wastewater"
	MediumSoil       = "soil"
	MediumOther      = "other"
)

// Media lists the accepted medium filter values.
var Media = []string{MediumAir, MediumWater, MediumWastewater, MediumSoil}

// classifyMedium maps the published receiving medium to one of four groups. "wastewater"
// is a transfer to an off-site treatment plant or sewer, not a direct release to water.
func classifyMedium(published string) string {
	folded := FoldSearch(published)
	switch {
	case folded == "aire":
		return MediumAir
	case folded == "suelo":
		return MediumSoil
	case strings.Contains(folded, "edar"), strings.Contains(folded, "depuradora"), strings.Contains(folded, "alcantarillado"):
		return MediumWastewater
	case folded == "litoral", strings.Contains(folded, "cuenca"):
		return MediumWater
	}
	return MediumOther
}

// Waste transfer labels, derived only from <EntidadResponsable>.
const (
	LabelHazardousSpain = "hazardous_within_spain"
	LabelNamedRecipient = "named_recipient"
	LabelUnlabelled     = "unlabelled"
)

// WasteLabels lists the accepted label filter values.
var WasteLabels = []string{LabelHazardousSpain, LabelNamedRecipient, LabelUnlabelled}

func classifyEntity(entity string) string {
	switch FoldSearch(entity) {
	case "", "n a":
		return LabelUnlabelled
	case "residuos peligrosos dentro de espana":
		return LabelHazardousSpain
	}
	return LabelNamedRecipient
}

func validateEnum(name, value string, allowed []string) error {
	if value == "" {
		return nil
	}
	for _, a := range allowed {
		if value == a {
			return nil
		}
	}
	return &ValidationError{Message: fmt.Sprintf("%s must be one of: %s", name, strings.Join(allowed, ", "))}
}

func cnaeDigits(s string) string { return strings.ReplaceAll(s, ".", "") }

func wasteDigits(s string) string {
	return strings.TrimSuffix(strings.ReplaceAll(s, " ", ""), "*")
}

// treatment is a parsed recovery (R) or disposal (D) operation. Recent files mix the basic
// codes (R13) with detailed ones, where two digits name the operation and two the detail
// (R1301, R0102).
type treatment struct {
	kind   string // "R" or "D"
	main   string // "13", "1", or "" in filters
	detail string // "" or two digits
}

func parseTreatment(code string) (treatment, bool) {
	m := reTreatment.FindStringSubmatch(strings.ToUpper(code))
	if m == nil || len(m[2]) == 3 {
		return treatment{}, false
	}
	t := treatment{kind: m[1], main: m[2]}
	if len(t.main) == 4 {
		t.main, t.detail = t.main[:2], t.main[2:]
	}
	if t.main != "" {
		if t.main = strings.TrimLeft(t.main, "0"); t.main == "" {
			return treatment{}, false
		}
	}
	return t, true
}

func (t treatment) group() string { return t.kind + t.main }

// covers reports whether the filter t selects the published operation o.
func (t treatment) covers(o treatment) bool {
	return t.kind == o.kind && (t.main == "" || t.main == o.main) && (t.detail == "" || t.detail == o.detail)
}
