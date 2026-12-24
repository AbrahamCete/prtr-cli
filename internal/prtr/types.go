// Package prtr implements a strictly read-only client, streaming decoder, and query layer
// for the bulk ZIP files of PRTR-España, the Spanish pollutant release and transfer
// register published by MITECO.
package prtr

import "encoding/json"

const (
	// DefaultBaseURL is the production PRTR-España origin.
	DefaultBaseURL = "https://prtr-es.miteco.gob.es"
	// DatasetPathPrefix is the public directory that hosts the bulk ZIP files.
	DatasetPathPrefix = "/informes/descargas/"
	// LegalNoticeURL is the reuse notice that asks for the source to be cited.
	LegalNoticeURL = DefaultBaseURL + "/pie/Aviso-Legal-637102007.html"
	// Attribution is the source citation required by the legal notice.
	Attribution = "PRTR-España, Registro Estatal de Emisiones y Fuentes Contaminantes (MITECO)"
	// LicenseNote summarizes the reuse terms; the publisher names no standard license.
	LicenseNote = "Reuse in whole or in part is allowed if the source is cited (no named license)"
	// CoordinatesNote states a gap that users of the bulk files commonly hit.
	CoordinatesNote = "The bulk ZIP files contain no coordinates; facilities are located by address only"

	// FirstEmissionsYear is the first published emissions file.
	FirstEmissionsYear = 2001
	// FirstWasteYear is the first published waste file.
	FirstWasteYear = 2007
	// LatestVerifiedYear is the newest file known to exist when this version was built.
	LatestVerifiedYear = 2024
	// LastThresholdYear is the last year limited to values above the reporting thresholds.
	LastThresholdYear = 2016

	// MaxFilterLen bounds user-supplied text filters in Unicode code points.
	MaxFilterLen = 120
	// MaxLimit bounds the page size accepted by queries.
	MaxLimit = 1_000_000
	// MaxOffset bounds pagination offsets.
	MaxOffset = 1_000_000
	// DefaultCLILimit is the default page size of CLI commands; 0 returns all rows.
	DefaultCLILimit = 100
	// DefaultMCPLimit is the default page size of MCP tool calls.
	DefaultMCPLimit = 50
	// MaxMCPLimit is the largest page size accepted by MCP tool calls.
	MaxMCPLimit = 500
)

// Error types. Each maps to a stable CLI exit code and MCP tool error code.
type (
	// ValidationError reports invalid user input or configuration (exit 2).
	ValidationError struct{ Message string }
	// NotFoundError reports an unpublished file or unknown facility (exit 3). StatusCode is
	// zero when the answer did not come from HTTP.
	NotFoundError struct {
		StatusCode int
		Message    string
	}
	// FormatError reports an unexpected ZIP or XML layout (exit 1).
	FormatError struct{ Message string }
	// UpstreamError reports HTTP, TLS, network, or size-cap failures (exit 1).
	UpstreamError struct {
		StatusCode int
		RetryAfter string
		Blocked    bool
		Message    string
	}
)

func (e *ValidationError) Error() string { return e.Message }
func (e *NotFoundError) Error() string   { return e.Message }
func (e *FormatError) Error() string     { return e.Message }
func (e *UpstreamError) Error() string   { return e.Message }

// SourceInfo records provenance and attribution.
type SourceInfo struct {
	Attribution    string `json:"attribution"`
	URL            string `json:"url"`
	LegalNoticeURL string `json:"legal_notice_url"`
	License        string `json:"license"`
	FileDate       string `json:"file_date,omitempty"`
	Coordinates    string `json:"coordinates"`
}

// Page describes the slice of matching rows that was returned.
type Page struct {
	Total     int  `json:"total"`
	Returned  int  `json:"returned"`
	Offset    int  `json:"offset"`
	Limit     int  `json:"limit"`
	Truncated bool `json:"truncated"`
}

// Meta is the metadata block shared by every result.
type Meta struct {
	Dataset          string            `json:"dataset"`
	Year             int               `json:"year,omitempty"`
	ReportingBasis   string            `json:"reporting_basis,omitempty"`
	Filters          map[string]string `json:"filters,omitempty"`
	DatasetRecords   int               `json:"dataset_records"`
	Warnings         []string          `json:"warnings,omitempty"`
	Source           SourceInfo        `json:"source"`
	LoopbackOverride bool              `json:"loopback_override,omitempty"`
}

// Values of Meta.ReportingBasis.
const (
	BasisThreshold = "above_reporting_thresholds_only"
	BasisAll       = "all_validated_values_above_zero"
)

// Facility is one record of the facility register.
type Facility struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	ParentCompany string `json:"parent_company,omitempty"`
	Activity      string `json:"economic_activity,omitempty"`
	CNAE          string `json:"cnae_2009,omitempty"`
	PRTRActivity  string `json:"prtr_activity_code,omitempty"`
	IPPCActivity  string `json:"ippc_activity_code,omitempty"`
	Address       string `json:"address,omitempty"`
	PostalCode    string `json:"postal_code,omitempty"`
	Locality      string `json:"locality,omitempty"`
	Municipality  string `json:"municipality,omitempty"`
	Province      string `json:"province,omitempty"`
	Region        string `json:"region,omitempty"`
	RiverBasin    string `json:"river_basin_district,omitempty"`
}

// Emission is one pollutant release of one facility in one year.
type Emission struct {
	FacilityCode string      `json:"facility_code"`
	FacilityName string      `json:"facility_name"`
	Province     string      `json:"province,omitempty"`
	Year         int         `json:"year"`
	Pollutant    string      `json:"pollutant"`
	QuantityKg   json.Number `json:"quantity_kg"`
	Medium       string      `json:"medium"`
	MediumSource string      `json:"medium_source"`
	Method       string      `json:"method"`
}

// WasteTransfer is one off-site waste transfer of one facility in one year.
type WasteTransfer struct {
	FacilityCode      string      `json:"facility_code"`
	FacilityName      string      `json:"facility_name"`
	Province          string      `json:"province,omitempty"`
	Year              int         `json:"year"`
	WasteCode         string      `json:"waste_code"`
	WasteDescription  string      `json:"waste_description"`
	QuantityTonnes    json.Number `json:"quantity_tonnes"`
	TreatmentCode     string      `json:"treatment_code"`
	TreatmentGroup    string      `json:"treatment_group"`
	Treatment         string      `json:"treatment_description"`
	Method            string      `json:"method"`
	Label             string      `json:"label"`
	ResponsibleEntity string      `json:"responsible_entity,omitempty"`
	EntityAddress     string      `json:"entity_address,omitempty"`
	TransferAddress   string      `json:"transfer_address,omitempty"`
}

// Pollutant summarizes one pollutant within one emissions file.
type Pollutant struct {
	Name       string      `json:"name"`
	Records    int         `json:"records"`
	Facilities int         `json:"facilities,omitempty"`
	TotalKg    json.Number `json:"total_kg"`
	Media      []string    `json:"media,omitempty"`
}

// FacilitiesResult is the response of a facility search.
type FacilitiesResult struct {
	Meta
	Page
	Rows []Facility `json:"rows"`
}

// FacilityResult is the response of a single facility lookup.
type FacilityResult struct {
	Meta
	Facility Facility `json:"facility"`
}

// EmissionsResult is the response of an emissions query.
type EmissionsResult struct {
	Meta
	Page
	// PollutantTotals covers every matching row, not only the returned page. It is present
	// when a pollutant filter was given, because kilograms of different pollutants must
	// not be added together.
	PollutantTotals []Pollutant `json:"pollutant_totals,omitempty"`
	Rows            []Emission  `json:"rows"`
}

// WasteResult is the response of a waste query.
type WasteResult struct {
	Meta
	Page
	TotalTonnes json.Number     `json:"total_tonnes"`
	Rows        []WasteTransfer `json:"rows"`
}

// PollutantsResult is the response of a pollutant listing.
type PollutantsResult struct {
	Meta
	Page
	Rows []Pollutant `json:"rows"`
}
