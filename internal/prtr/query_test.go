package prtr

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/prtr-cli/internal/prtrtest"
)

func fixedNow() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) }

func newTestClient(t *testing.T, files map[string][]byte, opts ...ClientOption) (*Client, func() int) {
	t.Helper()
	srv, hits := prtrtest.Server(t, files)
	opts = append([]ClientOption{WithBaseURL(srv.URL), WithRetryDelay(0), WithNowFunc(fixedNow)}, opts...)
	return NewClient(opts...), func() int { return int(hits.Load()) }
}

func hasWarning(ws []string, part string) bool {
	return strings.Contains(strings.Join(ws, "\n"), part)
}

func TestSearchFacilities(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	tests := []struct {
		name   string
		filter FacilityFilter
		want   []string
	}{
		{"no filter sorts codes numerically", FacilityFilter{}, []string{"4", "784", "1501", "3486", "5072"}},
		{"query ignores accents, case, and word order", FacilityFilter{Query: "almazan PAPELERA"}, []string{"4"}},
		{"province in natural order", FacilityFilter{Province: "a coruna"}, []string{"784"}},
		{"region alias", FacilityFilter{Region: "Asturias"}, []string{"3486"}},
		{"municipality with inverted article", FacilityFilter{Municipality: "El Ejido"}, []string{"5072"}},
		{"municipality matches whole words only", FacilityFilter{Municipality: "Madrid"}, nil},
		{"cnae division", FacilityFilter{CNAE: "24"}, []string{"784", "3486"}},
		{"cnae class without dot", FacilityFilter{CNAE: "2014"}, []string{"1501"}},
		{"filters combine", FacilityFilter{CNAE: "24.10", Province: "Asturias"}, []string{"3486"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := c.SearchFacilities(context.Background(), tt.filter)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range res.Rows {
				got = append(got, r.Code)
			}
			if !reflect.DeepEqual(got, tt.want) || res.Total != len(tt.want) || res.DatasetRecords != 5 {
				t.Fatalf("codes = %v total = %d, want %v", got, res.Total, tt.want)
			}
		})
	}
}

func TestFacilityFieldsAreCleaned(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	res, err := c.GetFacility(context.Background(), "3486")
	if err != nil {
		t.Fatal(err)
	}
	want := Facility{
		Code: "3486", Name: "ACERÍA DE AVILÉS", ParentCompany: "ACERÍA DE AVILÉS MATRIZ", Activity: "ACTIVIDAD INDUSTRIAL",
		CNAE: "24.10", Address: "CALLE MAYOR 1", PostalCode: "01234", Municipality: "Avilés", Province: "Asturias",
		Region: "Asturias (Principado de)", RiverBasin: "Ebro",
	}
	if res.Facility != want {
		t.Fatalf("facility = %+v\nwant %+v", res.Facility, want)
	}
	if res.Source.Attribution != Attribution || res.Source.LegalNoticeURL != LegalNoticeURL || res.Source.FileDate != "2026-12-24" ||
		!strings.Contains(res.Source.Coordinates, "no coordinates") || !res.LoopbackOverride {
		t.Fatalf("meta = %+v", res.Meta)
	}

	_, err = c.GetFacility(context.Background(), "9999")
	var nf *NotFoundError
	if !errors.As(err, &nf) || nf.StatusCode != 0 {
		t.Fatalf("unknown code error = %#v, want NotFoundError without an HTTP status", err)
	}
}

func TestQueryEmissions(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	tests := []struct {
		name   string
		filter EmissionFilter
		want   []string // "code quantity"
		totals []string // "pollutant=kg"
	}{
		{"symbol", EmissionFilter{Pollutant: "co2"}, []string{"3486 4780000000", "4 8240000"}, []string{"Dióxido de carbono (CO2)=4788240000"}},
		{"symbol case separates CO from Co", EmissionFilter{Pollutant: "CO"}, []string{"3486 61500000"}, []string{"Monóxido de carbono (CO)=61500000"}},
		{"exact name beats a longer name", EmissionFilter{Pollutant: "metano"}, []string{"784 0.2", "784 0.1"}, []string{"Metano (CH4)=0.3"}},
		{"word prefix", EmissionFilter{Pollutant: "fosf"}, []string{"4 5.5"}, []string{"Fósforo total=5.5"}},
		{"exact match hidden by another filter does not widen", EmissionFilter{Pollutant: "metano", Facility: "4"}, nil, nil},
		{"soil", EmissionFilter{Medium: "soil"}, []string{"784 0.1"}, nil},
		{"direct release to water", EmissionFilter{Medium: "water"}, []string{"4 7.5", "3486 0.1"}, nil},
		{"wastewater transfer", EmissionFilter{Medium: "wastewater"}, []string{"4 5.5"}, nil},
		{"province joins the register", EmissionFilter{Province: "Soria"}, []string{"4 8240000", "4 7.5", "4 5.5"}, nil},
		{"facility name", EmissionFilter{Name: "aceria", Pollutant: "CO2"}, []string{"3486 4780000000"}, []string{"Dióxido de carbono (CO2)=4780000000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.filter.Year = 2024
			res, err := c.QueryEmissions(context.Background(), tt.filter)
			if err != nil {
				t.Fatal(err)
			}
			var got, totals []string
			for _, r := range res.Rows {
				got = append(got, r.FacilityCode+" "+r.QuantityKg.String())
			}
			for _, p := range res.PollutantTotals {
				totals = append(totals, p.Name+"="+p.TotalKg.String())
			}
			if !reflect.DeepEqual(got, tt.want) || !reflect.DeepEqual(totals, tt.totals) || res.Total != len(tt.want) {
				t.Fatalf("rows = %v totals = %v\nwant %v %v", got, totals, tt.want, tt.totals)
			}
		})
	}
}

func TestEmissionsWarnings(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	ctx := context.Background()

	recent, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024})
	if err != nil || recent.ReportingBasis != BasisAll || len(recent.Warnings) != 0 {
		t.Fatalf("2024: %v %+v", err, recent)
	}
	old, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2016, Province: "Soria"})
	if err != nil || old.ReportingBasis != BasisThreshold || !hasWarning(old.Warnings, "Not comparable with 2017") {
		t.Fatalf("2016: %v %+v", err, old)
	}
	if old.Total != 1 || !hasWarning(old.Warnings, "province is unknown: 1") {
		t.Fatalf("unregistered facility was not reported: %+v", old)
	}
	ambiguous, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024, Pollutant: "co"})
	if err != nil || len(ambiguous.PollutantTotals) != 2 || !hasWarning(ambiguous.Warnings, "2 different pollutants") {
		t.Fatalf("ambiguous: %v %+v", err, ambiguous)
	}
	none, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024, Pollutant: "zzz"})
	if err != nil || none.Total != 0 || none.Rows == nil || !hasWarning(none.Warnings, "No pollutant in the 2024 file") {
		t.Fatalf("none: %v %+v", err, none)
	}
}

func TestQueryWaste(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	tests := []struct {
		name   string
		filter WasteFilter
		want   []string
		total  string
	}{
		{"largest first", WasteFilter{}, []string{"03 03 07", "10 02 07", "13 02 05", "16 01 04 20", "03 01 05"}, "2402.158"},
		{"code prefix without spaces", WasteFilter{WasteCode: "0303"}, []string{"03 03 07"}, "2390.24"},
		{"chapter", WasteFilter{WasteCode: "03"}, []string{"03 03 07", "03 01 05"}, "2390.26"},
		{"R1 excludes R12, R13, and R1301", WasteFilter{Treatment: "R1"}, []string{"10 02 07"}, "9.98"},
		{"R13 includes detailed codes", WasteFilter{Treatment: "r13"}, []string{"13 02 05", "03 01 05"}, "1.8"},
		{"detailed code", WasteFilter{Treatment: "R1301"}, []string{"13 02 05"}, "1.78"},
		{"disposal", WasteFilter{Treatment: "D"}, []string{"03 03 07"}, "2390.24"},
		{"hazardous label", WasteFilter{Label: LabelHazardousSpain}, []string{"13 02 05"}, "1.78"},
		{"named recipient", WasteFilter{Label: LabelNamedRecipient}, []string{"10 02 07"}, "9.98"},
		{"unlabelled includes N/A", WasteFilter{Label: LabelUnlabelled, Facility: "784"}, []string{"16 01 04 20", "03 01 05"}, "0.158"},
		{"province from the file", WasteFilter{Province: "La Coruña"}, []string{"16 01 04 20", "03 01 05"}, "0.158"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.filter.Year = 2024
			res, err := c.QueryWaste(context.Background(), tt.filter)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range res.Rows {
				got = append(got, r.WasteCode)
			}
			if !reflect.DeepEqual(got, tt.want) || res.TotalTonnes.String() != tt.total {
				t.Fatalf("codes = %v total = %s, want %v %s", got, res.TotalTonnes, tt.want, tt.total)
			}
		})
	}
}

func TestWaste2014LayoutAndRepair(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	res, err := c.QueryWaste(context.Background(), WasteFilter{Year: 2014})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 3 || res.Rows[2].ResponsibleEntity != "Rockwool GmbH&Co. OHG" || res.TotalTonnes != "366.5" {
		t.Fatalf("result = %+v", res)
	}
	for _, part := range []string{"unescaped '&'", "does not state the unit", "Not comparable with 2017"} {
		if !hasWarning(res.Warnings, part) {
			t.Errorf("missing warning %q in %q", part, res.Warnings)
		}
	}

	joined, err := c.QueryWaste(context.Background(), WasteFilter{Year: 2014, Province: "Soria"})
	if err != nil {
		t.Fatal(err)
	}
	if joined.Total != 1 || joined.Rows[0].Province != "Soria" || !hasWarning(joined.Warnings, "Provinces come from the current facility register") ||
		!hasWarning(joined.Warnings, "province is unknown: 1") {
		t.Fatalf("joined = %+v", joined)
	}
}

func TestListPollutants(t *testing.T) {
	c, _ := newTestClient(t, prtrtest.Files())
	res, err := c.ListPollutants(context.Background(), PollutantFilter{Year: 2024, Query: "metano"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 2 || res.Rows[1].Name != "Metano (CH4)" || res.Rows[1].Records != 2 || res.Rows[1].Facilities != 1 ||
		res.Rows[1].TotalKg != "0.3" || !reflect.DeepEqual(res.Rows[1].Media, []string{"air", "soil"}) {
		t.Fatalf("rows = %+v", res.Rows)
	}
}

func TestPaginationIsStableAndComplete(t *testing.T) {
	var records []string
	for i := 1; i <= 60; i++ {
		records = append(records, prtrtest.Emission(2024, fmt.Sprint(i), "F", "Metano (CH4)", fmt.Sprint(i%7), "Aire"))
	}
	c, _ := newTestClient(t, map[string][]byte{prtrtest.EmissionsFile(2024): prtrtest.Emissions(2024, records...)})
	ctx := context.Background()
	all, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024})
	if err != nil || len(all.Rows) != 60 || all.Truncated {
		t.Fatalf("all = %v %+v", err, all.Page)
	}
	var paged []Emission
	for offset := 0; ; offset += 17 {
		res, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024, Limit: 17, Offset: offset})
		if err != nil {
			t.Fatal(err)
		}
		if res.Total != 60 || res.Truncated != (offset+17 < 60) {
			t.Fatalf("page = %+v", res.Page)
		}
		paged = append(paged, res.Rows...)
		if !res.Truncated {
			break
		}
	}
	if !reflect.DeepEqual(paged, all.Rows) {
		t.Fatal("pages do not add up to the full sorted list")
	}
	past, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2024, Limit: 5, Offset: 100})
	if err != nil || past.Returned != 0 || past.Truncated || past.Rows == nil {
		t.Fatalf("page past the end = %v %+v", err, past)
	}
}

func TestDefaultYear(t *testing.T) {
	c, hits := newTestClient(t, prtrtest.Files())
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		res, err := c.QueryEmissions(ctx, EmissionFilter{})
		if err != nil || res.Year != 2024 || !hasWarning(res.Warnings, "using 2024") || !hasWarning(res.Warnings, "2025 file is not published") {
			t.Fatalf("default year = %v %+v", err, res)
		}
	}
	if hits() != 2 {
		t.Fatalf("requests = %d, want one 404 and one download shared by both calls", hits())
	}

	_, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2025})
	var nf *NotFoundError
	if !errors.As(err, &nf) || nf.StatusCode != 404 {
		t.Fatalf("explicit missing year = %#v, want NotFoundError", err)
	}

	files := prtrtest.Files()
	files[prtrtest.EmissionsFile(2025)] = prtrtest.Emissions(2025, prtrtest.Emission(2025, "4", "F", "Metano (CH4)", "1", "Aire"))
	newer, _ := newTestClient(t, files)
	res, err := newer.QueryEmissions(ctx, EmissionFilter{})
	if err != nil || res.Year != 2025 || len(res.Warnings) != 0 {
		t.Fatalf("a newly published year must be used without a warning: %v %+v", err, res)
	}

	empty, _ := newTestClient(t, nil)
	if _, err := empty.QueryWaste(ctx, WasteFilter{}); !errors.As(err, &nf) {
		t.Fatalf("no published year = %v, want NotFoundError", err)
	}
}

func TestDefaultYearDoesNotHideOtherErrors(t *testing.T) {
	files := prtrtest.Files()
	files[prtrtest.EmissionsFile(2025)] = []byte("<html>maintenance</html>")
	c, _ := newTestClient(t, files)
	_, err := c.QueryEmissions(context.Background(), EmissionFilter{})
	var fe *FormatError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want FormatError instead of a silent fallback", err)
	}
}

func TestInvalidInputIsRejectedBeforeIO(t *testing.T) {
	c, hits := newTestClient(t, prtrtest.Files())
	ctx := context.Background()
	facilities := func(f FacilityFilter) func() error {
		return func() error { _, err := c.SearchFacilities(ctx, f); return err }
	}
	emissions := func(f EmissionFilter) func() error {
		return func() error { _, err := c.QueryEmissions(ctx, f); return err }
	}
	waste := func(f WasteFilter) func() error {
		return func() error { _, err := c.QueryWaste(ctx, f); return err }
	}
	tests := map[string]func() error{
		"negative limit":       facilities(FacilityFilter{Limit: -1}),
		"huge offset":          facilities(FacilityFilter{Offset: MaxOffset + 1}),
		"empty folding query":  facilities(FacilityFilter{Query: "---"}),
		"bidi in municipality": facilities(FacilityFilter{Municipality: "a\u202eb"}),
		"unknown province":     facilities(FacilityFilter{Province: "Atlantis"}),
		"unknown region":       facilities(FacilityFilter{Region: "Soria"}),
		"bad cnae":             facilities(FacilityFilter{CNAE: "2"}),
		"bad code":             func() error { _, err := c.GetFacility(ctx, "007"); return err },
		"year too old":         emissions(EmissionFilter{Year: 2000}),
		"future year":          emissions(EmissionFilter{Year: 2027}),
		"unknown medium":       emissions(EmissionFilter{Medium: "aire"}),
		"emission facility":    emissions(EmissionFilter{Facility: "x"}),
		"long pollutant":       emissions(EmissionFilter{Pollutant: strings.Repeat("a", MaxFilterLen+1)}),
		"waste code":           waste(WasteFilter{WasteCode: "3"}),
		"treatment":            waste(WasteFilter{Treatment: "R130"}),
		"treatment zero":       waste(WasteFilter{Treatment: "R0"}),
		"label":                waste(WasteFilter{Label: "hazardous"}),
		"pollutant query":      func() error { _, err := c.ListPollutants(ctx, PollutantFilter{Query: "()"}); return err },
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			var ve *ValidationError
			if err := call(); !errors.As(err, &ve) {
				t.Fatalf("err = %v, want ValidationError", err)
			}
		})
	}
	if hits() != 0 {
		t.Fatalf("invalid input caused %d requests", hits())
	}
}

func TestPlacesCoverEveryPublishedSpelling(t *testing.T) {
	if len(provinces) != 52 || len(regions) != 19 {
		t.Fatalf("places = %d provinces, %d regions", len(provinces), len(regions))
	}
	for input, want := range map[string]string{
		"alicante": "Alicante/Alacant", "Alacant": "Alicante/Alacant", "Illes Balears": "Balears (Illes)", "bizkaia": "Vizcaya",
		"Las Palmas": "Palmas (Las)", "LA RIOJA": "Rioja (La)", "lérida": "Lleida", "Araba": "Alava", "valència": "Valencia/València",
	} {
		if got, err := resolvePlace("province", provinceIndex, provinces, input); err != nil || got != want {
			t.Errorf("province %q = %q, %v; want %q", input, got, err, want)
		}
	}
	for input, want := range map[string]string{
		"Comunidad de Madrid": "Madrid (Comunidad de)", "catalunya": "Cataluña", "Región de Murcia": "Murcia (Región de)", "Euskadi": "País Vasco",
	} {
		if got, err := resolvePlace("region", regionIndex, regions, input); err != nil || got != want {
			t.Errorf("region %q = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestDecimals(t *testing.T) {
	for in, want := range map[string]string{"218.00000000000000": "218", "0.00300000000000": "0.003", "0": "0", "000.0": "0", "8190000000.5": "8190000000.5"} {
		if got, err := parseDecimal(in); err != nil || got.String() != want {
			t.Errorf("parseDecimal(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", ".5", "1.", "-1", "1,5", "1e3", "NaN", "1.2.3", " 1", strings.Repeat("9", 19), "0." + strings.Repeat("1", 21)} {
		if got, err := parseDecimal(in); err == nil {
			t.Errorf("parseDecimal(%q) = %q, want an error", in, got)
		}
	}
	if compareDecimals("9", "10") >= 0 || compareDecimals("0.5", "0.49") <= 0 || compareDecimals("1.1", "1.1") != 0 || compareDecimals("2", "2.01") >= 0 {
		t.Error("decimals are not ordered by value")
	}
	var sum decimalSum
	if sum.number() != "0" {
		t.Errorf("empty sum = %s", sum.number())
	}
	sum.add("0.1")
	sum.add("0.2")
	sum.add("8190000000")
	if sum.number() != "8190000000.3" {
		t.Errorf("sum = %s", sum.number())
	}
}
