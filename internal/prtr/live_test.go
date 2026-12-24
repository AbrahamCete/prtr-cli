package prtr

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// Live tests read the real MITECO files. Run them with PRTR_LIVE=1.
func liveClient(t *testing.T) (*Client, context.Context) {
	t.Helper()
	if os.Getenv("PRTR_LIVE") != "1" {
		t.Skip("set PRTR_LIVE=1 to query prtr-es.miteco.gob.es")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return NewClient(), ctx
}

func TestLiveFacilities(t *testing.T) {
	c, ctx := liveClient(t)
	all, err := c.SearchFacilities(ctx, FacilityFilter{Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total < 9000 {
		t.Fatalf("register has %d facilities", all.Total)
	}
	for _, f := range all.Rows {
		if provinceIndex[FoldSearch(f.Province)] == "" || regionIndex[FoldSearch(f.Region)] == "" {
			t.Errorf("facility %s has an unknown province %q or region %q", f.Code, f.Province, f.Region)
		}
	}
	one, err := c.GetFacility(ctx, "3486")
	if err != nil || one.Facility.Province != "Asturias" {
		t.Fatalf("facility 3486 = %+v, %v", one, err)
	}
	t.Logf("%d facilities, file of %s", all.Total, all.Source.FileDate)
}

func TestLiveEmissions(t *testing.T) {
	c, ctx := liveClient(t)
	res, err := c.QueryEmissions(ctx, EmissionFilter{Pollutant: "CO2", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if res.Year < LatestVerifiedYear || res.Returned != 3 || len(res.PollutantTotals) != 1 || res.ReportingBasis != BasisAll {
		t.Fatalf("result = %+v", res)
	}
	other, err := c.QueryEmissions(ctx, EmissionFilter{Year: res.Year, Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range other.Rows {
		if r.Medium == MediumOther {
			t.Errorf("unclassified medium %q", r.MediumSource)
		}
	}
	old, err := c.QueryEmissions(ctx, EmissionFilter{Year: 2001, Limit: 1})
	if err != nil || old.ReportingBasis != BasisThreshold || old.Total < 2000 {
		t.Fatalf("2001 = %+v, %v", old, err)
	}
	t.Logf("%d: %d records, top CO2 %s kg (%s)", res.Year, res.DatasetRecords, res.Rows[0].QuantityKg, res.Rows[0].FacilityName)
}

func TestLiveWaste(t *testing.T) {
	c, ctx := liveClient(t)
	res, err := c.QueryWaste(ctx, WasteFilter{Year: 2024, Limit: 1})
	if err != nil || res.Total < 50_000 {
		t.Fatalf("2024 = %+v, %v", res, err)
	}
	// The 2014 file has another layout and an unescaped ampersand.
	old, err := c.QueryWaste(ctx, WasteFilter{Year: 2014, Province: "Sevilla", Limit: 1})
	if err != nil || old.Total == 0 || !hasWarning(old.Warnings, "does not state the unit") {
		t.Fatalf("2014 = %+v, %v", old, err)
	}
	var nf *NotFoundError
	if _, err := c.QueryWaste(ctx, WasteFilter{Year: 2005}); !errors.As(err, &nf) || nf.StatusCode != 404 {
		t.Fatalf("2005 error = %v, want NotFoundError", err)
	}
	t.Logf("2024: %d records, %s t", res.Total, res.TotalTonnes)
}
