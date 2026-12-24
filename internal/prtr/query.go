package prtr

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

type datasetKind string

const (
	kindFacilities datasetKind = "facilities"
	kindEmissions  datasetKind = "emissions"
	kindWaste      datasetKind = "waste"
	kindPollutants datasetKind = "pollutants"
)

const facilitiesFile = "PRTR_Espana_MITECO_Complejos.zip"

func (k datasetKind) fileName(year int) string {
	name := "emisiones"
	if k == kindWaste {
		name = "residuos"
	}
	return fmt.Sprintf("PRTR_Espana_MITECO_%s%d.zip", name, year)
}

// latestYear remembers which file answered a query without an explicit year.
type latestYear struct {
	year    int
	warning string
	expires time.Time
}

const maxLatestProbes = 4

func madridYear(now time.Time) int {
	if loc, err := time.LoadLocation("Europe/Madrid"); err == nil {
		now = now.In(loc)
	}
	return now.Year()
}

// openYear opens the yearly file. Without an explicit year it starts at the last completed
// calendar year, because facilities report a year only after it ends, and steps back while
// the publisher answers 404. An explicit year never falls back.
func (c *Client) openYear(ctx context.Context, kind datasetKind, year int) (*archive, int, []string, error) {
	if kind == kindPollutants {
		kind = kindEmissions
	}
	if year != 0 {
		arc, err := c.fetchArchive(ctx, kind.fileName(year))
		var nf *NotFoundError
		if errors.As(err, &nf) {
			first := FirstEmissionsYear
			if kind == kindWaste {
				first = FirstWasteYear
			}
			err = &NotFoundError{StatusCode: nf.StatusCode, Message: fmt.Sprintf("no %s file is published for %d (HTTP 404); files start in %d and 'prtr datasets' lists the known years", kind, year, first)}
		}
		return arc, year, nil, err
	}

	now := c.nowFunc()
	c.latestMu.Lock()
	known, ok := c.latest[kind]
	c.latestMu.Unlock()
	if ok && now.Before(known.expires) {
		arc, err := c.fetchArchive(ctx, kind.fileName(known.year))
		return arc, known.year, warnings(known.warning), err
	}

	newest := max(madridYear(now)-1, LatestVerifiedYear)
	candidates := []int{}
	for y := newest; y > LatestVerifiedYear && len(candidates) < maxLatestProbes; y-- {
		candidates = append(candidates, y)
	}
	candidates = append(candidates, LatestVerifiedYear)
	for _, y := range candidates {
		arc, err := c.fetchArchive(ctx, kind.fileName(y))
		var nf *NotFoundError
		if errors.As(err, &nf) {
			continue
		}
		if err != nil {
			return nil, 0, nil, err
		}
		found := latestYear{year: y, expires: now.Add(c.cacheTTL)}
		if y != newest {
			found.warning = fmt.Sprintf("No year was given: using %d, the newest published file; the %d file is not published yet (HTTP 404).", y, newest)
		}
		c.latestMu.Lock()
		c.latest[kind] = found
		c.latestMu.Unlock()
		return arc, y, warnings(found.warning), nil
	}
	return nil, 0, nil, &NotFoundError{StatusCode: 404, Message: fmt.Sprintf("no recent %s file is published (tried %v)", kind, candidates)}
}

func warnings(w string) []string {
	if w == "" {
		return nil
	}
	return []string{w}
}

func (c *Client) validateYear(year int) error {
	if year == 0 {
		return nil
	}
	if last := madridYear(c.nowFunc()); year < FirstEmissionsYear || year > last {
		return &ValidationError{Message: fmt.Sprintf("year must be between %d and %d", FirstEmissionsYear, last)}
	}
	return nil
}

// stream decodes an archive. A file that turns out to be unreadable is dropped from the
// cache, so the next call downloads it again.
func (c *Client) stream(ctx context.Context, arc *archive, schema *xmlSchema, meta *Meta, fn func(record) error) error {
	records, repairs, err := arc.stream(ctx, schema, fn)
	if err != nil {
		var fe *FormatError
		if errors.As(err, &fe) {
			c.cache.evict(arc.fileName)
		}
		return err
	}
	meta.DatasetRecords = records
	if repairs > 0 {
		meta.Warnings = append(meta.Warnings, fmt.Sprintf("The published XML is malformed; unescaped '&' characters repaired in memory before strict decoding: %d.", repairs))
	}
	return nil
}

func (c *Client) newMeta(kind datasetKind, arc *archive, year int, filters map[string]string) Meta {
	for k, v := range filters {
		if v == "" {
			delete(filters, k)
		}
	}
	meta := Meta{
		Dataset: string(kind), Year: year, Filters: filters,
		LoopbackOverride: c.loopbackOnly,
		Source: SourceInfo{
			Attribution: Attribution, URL: c.baseURL + DatasetPathPrefix + arc.fileName,
			LegalNoticeURL: LegalNoticeURL, License: LicenseNote,
			FileDate: arc.fileDate(), Coordinates: CoordinatesNote,
		},
	}
	if year == 0 {
		return meta
	}
	meta.ReportingBasis = BasisAll
	if year <= LastThresholdYear {
		meta.ReportingBasis = BasisThreshold
		meta.Warnings = append(meta.Warnings, thresholdWarning(kind, year))
	}
	return meta
}

// thresholdWarning explains the 2016/2017 series break for a year before it. Emission
// thresholds apply to each value; the waste ones apply to the yearly total of a facility.
func thresholdWarning(kind datasetKind, year int) string {
	if kind == kindWaste {
		return fmt.Sprintf("Not comparable with 2017 and later: the %d file covers only facilities whose yearly transfers exceed 2 t of hazardous waste or 2,000 t of non-hazardous waste (Royal Decree 508/2007, art. 3.1.b), and individual rows can be smaller, including 0; files from 2017 on hold every validated value above zero.", year)
	}
	return fmt.Sprintf("Not comparable with 2017 and later: the %d file holds only values above the reporting thresholds of Royal Decree 508/2007 (Annex II), while files from 2017 on hold every validated value above zero.", year)
}

func checkRecordYear(published string, want int) (int, error) {
	if published != strconv.Itoa(want) {
		return 0, fmt.Errorf("record for year %q inside the %d file", clip(published), want)
	}
	return want, nil
}

// --- Facilities ---

// FacilityFilter selects facilities. Empty fields do not filter.
type FacilityFilter struct {
	Query        string // words in the name, parent company, activity, address, or locality
	Province     string
	Region       string
	Municipality string
	CNAE         string
	Limit        int
	Offset       int
}

func facilityFrom(r record) (Facility, error) {
	if !reFacilityCode.MatchString(r[facCode]) {
		return Facility{}, errors.New("invalid facility code")
	}
	return Facility{
		Code: r[facCode], Name: r[facName], ParentCompany: r[facParent], Activity: r[facActivity],
		CNAE: r[facCNAE], PRTRActivity: r[facPRTR], IPPCActivity: r[facIPPC], Address: r[facAddress],
		PostalCode: r[facPostal], Locality: r[facLocality], Municipality: r[facMunicipality],
		Province: r[facProvince], Region: r[facRegion], RiverBasin: r[facBasin],
	}, nil
}

// SearchFacilities searches the current facility register.
func (c *Client) SearchFacilities(ctx context.Context, f FacilityFilter) (*FacilitiesResult, error) {
	page, err := newPageRequest(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	query, err := newTextFilter("query", f.Query)
	if err != nil {
		return nil, err
	}
	municipality, err := newTextFilter("municipality", f.Municipality)
	if err != nil {
		return nil, err
	}
	province, err := resolveOptional("province", provinceIndex, provinces, f.Province)
	if err != nil {
		return nil, err
	}
	region, err := resolveOptional("region", regionIndex, regions, f.Region)
	if err != nil {
		return nil, err
	}
	if f.CNAE != "" && !reCNAE.MatchString(f.CNAE) {
		return nil, &ValidationError{Message: "cnae must be a CNAE-2009 division, group, or class such as 20, 20.1, or 20.14"}
	}

	arc, err := c.fetchArchive(ctx, facilitiesFile)
	if err != nil {
		return nil, err
	}
	meta := c.newMeta(kindFacilities, arc, 0, map[string]string{
		"query": f.Query, "province": province, "region": region, "municipality": f.Municipality, "cnae": f.CNAE,
	})
	rows := newCollector(page, func(a, b *Facility) bool { return lessCode(a.Code, b.Code) })
	err = c.stream(ctx, arc, facilitySchema, &meta, func(r record) error {
		fac, err := facilityFrom(r)
		if err != nil {
			return err
		}
		if province != "" && !samePlace(provinceIndex, fac.Province, province) ||
			region != "" && !samePlace(regionIndex, fac.Region, region) ||
			f.CNAE != "" && !strings.HasPrefix(cnaeDigits(fac.CNAE), cnaeDigits(f.CNAE)) ||
			municipality != nil && !municipality.matchWords(FoldSearch(fac.Municipality)) ||
			query != nil && !query.match(FoldSearch(strings.Join([]string{fac.Name, fac.ParentCompany, fac.Activity, fac.Address, fac.Locality, fac.Municipality}, " "))) {
			return nil
		}
		rows.add(fac)
		return nil
	})
	if err != nil {
		return nil, err
	}
	res := &FacilitiesResult{Meta: meta}
	res.Rows, res.Page = rows.page(page)
	return res, nil
}

func resolveOptional(kind string, index map[string]string, places []place, text string) (string, error) {
	if text == "" {
		return "", nil
	}
	clean, err := ValidateFilterText(kind, text)
	if err != nil {
		return "", err
	}
	return resolvePlace(kind, index, places, clean)
}

// GetFacility returns one facility of the current register by its PRTR code.
func (c *Client) GetFacility(ctx context.Context, code string) (*FacilityResult, error) {
	code, err := ValidateFacilityCode(code)
	if err != nil {
		return nil, err
	}
	arc, err := c.fetchArchive(ctx, facilitiesFile)
	if err != nil {
		return nil, err
	}
	res := &FacilityResult{Meta: c.newMeta(kindFacilities, arc, 0, nil)}
	matches := 0
	err = c.stream(ctx, arc, facilitySchema, &res.Meta, func(r record) error {
		if r[facCode] != code {
			return nil
		}
		matches++
		res.Facility, err = facilityFrom(r)
		return err
	})
	if err != nil {
		return nil, err
	}
	if matches == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("facility %s is not in the current register; facilities removed from it may still appear in the emissions and waste files of past years", code)}
	}
	if matches > 1 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("The register lists code %s %d times; the last entry is shown.", code, matches))
	}
	return res, nil
}

// facilityProvinces maps every registered facility code to its province.
func (c *Client) facilityProvinces(ctx context.Context) (map[string]string, error) {
	arc, err := c.fetchArchive(ctx, facilitiesFile)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, 10_000)
	var meta Meta
	err = c.stream(ctx, arc, facilitySchema, &meta, func(r record) error {
		out[r[facCode]] = r[facProvince]
		return nil
	})
	return out, err
}

// --- Emissions ---

// EmissionFilter selects emission records. Year 0 selects the newest published file.
type EmissionFilter struct {
	Year      int
	Pollutant string // symbol (CO2), full name, or word prefixes
	Medium    string // one of Media
	Facility  string // facility code
	Name      string // words in the facility name
	Province  string
	Limit     int
	Offset    int
}

func lessEmission(a, b *Emission) bool {
	if c := compareDecimals(a.QuantityKg, b.QuantityKg); c != 0 {
		return c > 0
	}
	if a.FacilityCode != b.FacilityCode {
		return lessCode(a.FacilityCode, b.FacilityCode)
	}
	if a.Pollutant != b.Pollutant {
		return a.Pollutant < b.Pollutant
	}
	if a.MediumSource != b.MediumSource {
		return a.MediumSource < b.MediumSource
	}
	return a.Method < b.Method
}

// pollutantTotals adds quantities per pollutant.
type pollutantTotals map[string]*pollutantTotal

type pollutantTotal struct {
	records    int
	sum        decimalSum
	facilities map[string]struct{}
	media      map[string]struct{}
}

func (p pollutantTotals) add(e *Emission) {
	t := p[e.Pollutant]
	if t == nil {
		t = &pollutantTotal{facilities: map[string]struct{}{}, media: map[string]struct{}{}}
		p[e.Pollutant] = t
	}
	t.records++
	t.sum.add(e.QuantityKg)
	t.facilities[e.FacilityCode] = struct{}{}
	t.media[e.Medium] = struct{}{}
}

func (p pollutantTotals) list() []Pollutant {
	out := make([]Pollutant, 0, len(p))
	for name, t := range p {
		media := make([]string, 0, len(t.media))
		for m := range t.media {
			media = append(media, m)
		}
		sort.Strings(media)
		out = append(out, Pollutant{Name: name, Records: t.records, Facilities: len(t.facilities), TotalKg: t.sum.number(), Media: media})
	}
	sort.Slice(out, func(i, j int) bool { return lessPollutant(&out[i], &out[j]) })
	return out
}

func lessPollutant(a, b *Pollutant) bool {
	if fa, fb := FoldSearch(a.Name), FoldSearch(b.Name); fa != fb {
		return fa < fb
	}
	return a.Name < b.Name
}

func emissionFrom(r record, year int) (Emission, error) {
	y, err := checkRecordYear(r[emYear], year)
	if err != nil {
		return Emission{}, err
	}
	if !reFacilityCode.MatchString(r[emCode]) {
		return Emission{}, errors.New("invalid facility code")
	}
	kg, err := parseDecimal(r[emQuantity])
	if err != nil {
		return Emission{}, err
	}
	return Emission{
		FacilityCode: r[emCode], FacilityName: r[emName], Year: y, Pollutant: r[emPollutant],
		QuantityKg: kg, Medium: classifyMedium(r[emMedium]), MediumSource: r[emMedium], Method: methodName(r[emMethod]),
	}, nil
}

// methodName expands the published method letter: measured, calculated, or estimated.
func methodName(letter string) string {
	switch letter {
	case "M":
		return "measured"
	case "C":
		return "calculated"
	case "E":
		return "estimated"
	}
	return letter
}

// QueryEmissions returns emissions of one year, largest first.
func (c *Client) QueryEmissions(ctx context.Context, f EmissionFilter) (*EmissionsResult, error) {
	page, err := newPageRequest(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	if err := c.validateYear(f.Year); err != nil {
		return nil, err
	}
	pollutant, err := newPollutantFilter(f.Pollutant)
	if err != nil {
		return nil, err
	}
	if err := validateEnum("medium", f.Medium, Media); err != nil {
		return nil, err
	}
	code, err := optionalFacilityCode(f.Facility)
	if err != nil {
		return nil, err
	}
	name, err := newTextFilter("name", f.Name)
	if err != nil {
		return nil, err
	}
	province, err := resolveOptional("province", provinceIndex, provinces, f.Province)
	if err != nil {
		return nil, err
	}

	arc, year, warn, err := c.openYear(ctx, kindEmissions, f.Year)
	if err != nil {
		return nil, err
	}
	var byCode map[string]string
	if province != "" {
		if byCode, err = c.facilityProvinces(ctx); err != nil {
			return nil, err
		}
	}
	meta := c.newMeta(kindEmissions, arc, year, map[string]string{
		"pollutant": f.Pollutant, "medium": f.Medium, "facility": code, "name": f.Name, "province": province,
	})
	meta.Warnings = append(warn, meta.Warnings...)

	type tier struct {
		rows   *collector[Emission]
		totals pollutantTotals
	}
	tiers := map[matchKind]tier{}
	for _, kind := range []matchKind{matchPrefix, matchExact, matchSymbol} {
		tiers[kind] = tier{newCollector(page, lessEmission), pollutantTotals{}}
	}
	best := matchNone // best pollutant match in the file, regardless of the other filters
	unregistered := 0
	err = c.stream(ctx, arc, emissionSchema, &meta, func(r record) error {
		row, err := emissionFrom(r, year)
		if err != nil {
			return err
		}
		kind := matchSymbol
		if pollutant != nil {
			if kind = pollutant.match(row.Pollutant); kind == matchNone {
				return nil
			}
		}
		best = max(best, kind)
		if f.Medium != "" && row.Medium != f.Medium || code != "" && row.FacilityCode != code ||
			name != nil && !name.match(FoldSearch(row.FacilityName)) {
			return nil
		}
		if province != "" {
			registered, ok := byCode[row.FacilityCode]
			if !ok {
				unregistered++
				return nil
			}
			if !samePlace(provinceIndex, registered, province) {
				return nil
			}
			row.Province = registered
		}
		tiers[kind].rows.add(row)
		if pollutant != nil {
			tiers[kind].totals.add(&row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if best == matchNone {
		best = matchPrefix
		meta.Warnings = append(meta.Warnings, fmt.Sprintf("No pollutant in the %d file matches the filter; 'prtr pollutants --year %d' lists the names in use.", year, year))
	}
	meta.Warnings = append(meta.Warnings, unregisteredWarning(unregistered)...)
	res := &EmissionsResult{Meta: meta}
	res.Rows, res.Page = tiers[best].rows.page(page)
	if pollutant != nil {
		res.PollutantTotals = tiers[best].totals.list()
		if len(res.PollutantTotals) > 1 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("The pollutant filter matches %d different pollutants; their quantities must not be added together.", len(res.PollutantTotals)))
		}
		if hidden := tiers[matchPrefix].totals.list(); best == matchExact && len(hidden) > 0 && pollutant.selectedByName() {
			names := make([]string, len(hidden))
			for i, p := range hidden {
				names[i] = p.Name
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("The pollutant filter is the exact name of a pollutant, so only that one was selected. Others also match by the start of their words and were left out: %s. Filter by a longer name to query them.", strings.Join(names, "; ")))
		}
	}
	return res, nil
}

func unregisteredWarning(n int) []string {
	if n == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Records left out because their facilities are no longer in the current register, so their province is unknown: %d.", n)}
}

// --- Pollutants ---

// PollutantFilter selects pollutant names within one emissions file.
type PollutantFilter struct {
	Year   int
	Query  string
	Limit  int
	Offset int
}

// ListPollutants lists the pollutants that occur in one emissions file, by name.
func (c *Client) ListPollutants(ctx context.Context, f PollutantFilter) (*PollutantsResult, error) {
	page, err := newPageRequest(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	if err := c.validateYear(f.Year); err != nil {
		return nil, err
	}
	query, err := newTextFilter("query", f.Query)
	if err != nil {
		return nil, err
	}
	arc, year, warn, err := c.openYear(ctx, kindPollutants, f.Year)
	if err != nil {
		return nil, err
	}
	meta := c.newMeta(kindPollutants, arc, year, map[string]string{"query": f.Query})
	meta.Warnings = append(warn, meta.Warnings...)
	totals := pollutantTotals{}
	err = c.stream(ctx, arc, emissionSchema, &meta, func(r record) error {
		row, err := emissionFrom(r, year)
		if err != nil {
			return err
		}
		totals.add(&row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	rows := newCollector(page, lessPollutant)
	for _, p := range totals.list() {
		if query.match(FoldSearch(p.Name)) {
			rows.add(p)
		}
	}
	res := &PollutantsResult{Meta: meta}
	res.Rows, res.Page = rows.page(page)
	return res, nil
}

// --- Waste ---

// WasteFilter selects waste transfers. Year 0 selects the newest published file.
type WasteFilter struct {
	Year      int
	WasteCode string // European List of Waste code or prefix: 03, 0303, "03 03 07"
	Treatment string // R, D, R13, or R1301
	Label     string // one of WasteLabels
	Facility  string
	Name      string
	Province  string
	Limit     int
	Offset    int
}

// errNeedsRegister restarts a waste query with the facility register, because the file has
// no province of its own.
var errNeedsRegister = errors.New("facility register required")

func lessWaste(a, b *WasteTransfer) bool {
	if c := compareDecimals(a.QuantityTonnes, b.QuantityTonnes); c != 0 {
		return c > 0
	}
	if a.FacilityCode != b.FacilityCode {
		return lessCode(a.FacilityCode, b.FacilityCode)
	}
	for _, pair := range [][2]string{
		{a.WasteCode, b.WasteCode}, {a.WasteDescription, b.WasteDescription},
		{a.TreatmentCode, b.TreatmentCode}, {a.Treatment, b.Treatment},
		{a.ResponsibleEntity, b.ResponsibleEntity}, {a.EntityAddress, b.EntityAddress},
		{a.TransferAddress, b.TransferAddress}, {a.Method, b.Method},
	} {
		if pair[0] != pair[1] {
			return pair[0] < pair[1]
		}
	}
	return false
}

func wasteFrom(r record, year int) (WasteTransfer, error) {
	y, err := checkRecordYear(r[waYear], year)
	if err != nil {
		return WasteTransfer{}, err
	}
	if !reFacilityCode.MatchString(r[waCode]) {
		return WasteTransfer{}, errors.New("invalid facility code")
	}
	quantity := r[waQuantity]
	if quantity == "" {
		quantity = r[waUnitlessQuantity]
	}
	tonnes, err := parseDecimal(quantity)
	if err != nil {
		return WasteTransfer{}, err
	}
	waste := reWasteText.FindStringSubmatch(r[waWaste])
	if waste == nil {
		return WasteTransfer{}, errors.New("waste field does not start with a waste code")
	}
	operation, description, _ := strings.Cut(r[waTreatment], " ")
	row := WasteTransfer{
		FacilityCode: r[waCode], FacilityName: r[waName], Province: r[waProvince], Year: y,
		WasteCode: waste[1], WasteDescription: waste[2], QuantityTonnes: tonnes,
		TreatmentCode: operation, Treatment: description, Method: methodName(r[waMethod]),
		Label: classifyEntity(r[waEntity]), ResponsibleEntity: r[waEntity],
		EntityAddress: r[waEntityAddress], TransferAddress: r[waTransferAddress],
	}
	if t, ok := parseTreatment(operation); ok && t.main != "" {
		row.TreatmentGroup = t.group()
	}
	return row, nil
}

// QueryWaste returns off-site waste transfers of one year, largest first.
func (c *Client) QueryWaste(ctx context.Context, f WasteFilter) (*WasteResult, error) {
	page, err := newPageRequest(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}
	if err := c.validateYear(f.Year); err != nil {
		return nil, err
	}
	if f.WasteCode != "" && !reWasteCode.MatchString(f.WasteCode) {
		return nil, &ValidationError{Message: "waste code must be a List of Waste code or prefix such as 03, 0303, or \"03 03 07\""}
	}
	operation := treatment{}
	if f.Treatment != "" {
		var ok bool
		if operation, ok = parseTreatment(f.Treatment); !ok {
			return nil, &ValidationError{Message: "treatment must be R (recovery), D (disposal), or an operation such as R13, D5, or R1301"}
		}
	}
	if err := validateEnum("label", f.Label, WasteLabels); err != nil {
		return nil, err
	}
	code, err := optionalFacilityCode(f.Facility)
	if err != nil {
		return nil, err
	}
	name, err := newTextFilter("name", f.Name)
	if err != nil {
		return nil, err
	}
	province, err := resolveOptional("province", provinceIndex, provinces, f.Province)
	if err != nil {
		return nil, err
	}

	arc, year, warn, err := c.openYear(ctx, kindWaste, f.Year)
	if err != nil {
		return nil, err
	}
	run := func(byCode map[string]string) (*WasteResult, error) {
		meta := c.newMeta(kindWaste, arc, year, map[string]string{
			"waste_code": f.WasteCode, "treatment": strings.ToUpper(f.Treatment), "label": f.Label,
			"facility": code, "name": f.Name, "province": province,
		})
		meta.Warnings = append(append([]string(nil), warn...), meta.Warnings...)
		rows := newCollector(page, lessWaste)
		var sum decimalSum
		unitless, unregistered, zeros := false, 0, 0
		err := c.stream(ctx, arc, wasteSchema, &meta, func(r record) error {
			row, err := wasteFrom(r, year)
			if err != nil {
				return err
			}
			unitless = unitless || r[waQuantity] == ""
			if f.WasteCode != "" && !strings.HasPrefix(wasteDigits(row.WasteCode), wasteDigits(f.WasteCode)) ||
				f.Label != "" && row.Label != f.Label || code != "" && row.FacilityCode != code ||
				name != nil && !name.match(FoldSearch(row.FacilityName)) {
				return nil
			}
			if f.Treatment != "" {
				if published, ok := parseTreatment(row.TreatmentCode); !ok || !operation.covers(published) {
					return nil
				}
			}
			if province != "" {
				if row.Province == "" {
					if byCode == nil {
						return errNeedsRegister
					}
					if row.Province = byCode[row.FacilityCode]; row.Province == "" {
						unregistered++
						return nil
					}
				}
				if !samePlace(provinceIndex, row.Province, province) {
					return nil
				}
			}
			rows.add(row)
			sum.add(row.QuantityTonnes)
			if row.QuantityTonnes == "0" {
				zeros++
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if unitless {
			meta.Warnings = append(meta.Warnings, fmt.Sprintf("The %d file does not state the unit of waste quantities or the province; tonnes are assumed, as in every other year.", year))
		}
		if zeros > 0 {
			meta.Warnings = append(meta.Warnings, fmt.Sprintf("Matching rows with a published quantity of 0: %d. The source probably rounded small quantities down, so totals may be slightly low.", zeros))
		}
		if byCode != nil {
			meta.Warnings = append(meta.Warnings, "Provinces come from the current facility register, not from the waste file.")
		}
		meta.Warnings = append(meta.Warnings, unregisteredWarning(unregistered)...)
		res := &WasteResult{Meta: meta, TotalTonnes: sum.number()}
		res.Rows, res.Page = rows.page(page)
		return res, nil
	}
	res, err := run(nil)
	if errors.Is(err, errNeedsRegister) {
		byCode, rerr := c.facilityProvinces(ctx)
		if rerr != nil {
			return nil, rerr
		}
		return run(byCode)
	}
	return res, err
}
