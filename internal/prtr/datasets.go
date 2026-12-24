package prtr

// DatasetInfo describes one bulk file family.
type DatasetInfo struct {
	ID               string   `json:"id"`
	Description      string   `json:"description"`
	Command          string   `json:"command"`
	MCPTools         []string `json:"mcp_tools"`
	URLTemplate      string   `json:"url_template"`
	FirstYear        int      `json:"first_year,omitempty"`
	LatestKnownYear  int      `json:"latest_known_year,omitempty"`
	QuantityUnit     string   `json:"quantity_unit,omitempty"`
	PublicationNotes []string `json:"notes"`
}

// DatasetsResult is the offline inventory of bulk files.
type DatasetsResult struct {
	Offline  bool          `json:"offline"`
	Datasets []DatasetInfo `json:"datasets"`
	Notes    []string      `json:"notes"`
	Source   SourceInfo    `json:"source"`
}

// Datasets returns the inventory built into this version. It performs no network I/O.
func Datasets() *DatasetsResult {
	base := DefaultBaseURL + DatasetPathPrefix
	return &DatasetsResult{
		Offline: true,
		Datasets: []DatasetInfo{
			{
				ID: "facilities", Description: "Current register of industrial facilities",
				Command: "prtr facilities", MCPTools: []string{"prtr_search_facilities", "prtr_get_facility"},
				URLTemplate:      base + facilitiesFile,
				PublicationNotes: []string{CoordinatesNote + ".", "Facilities removed from the register may still appear in past emissions and waste files."},
			},
			{
				ID: "emissions", Description: "Annual pollutant releases to air, water, and soil, and pollutant transfers in wastewater",
				Command: "prtr emissions", MCPTools: []string{"prtr_query_emissions", "prtr_list_pollutants"},
				URLTemplate: base + "PRTR_Espana_MITECO_emisiones<YYYY>.zip",
				FirstYear:   FirstEmissionsYear, LatestKnownYear: LatestVerifiedYear, QuantityUnit: "kg/year",
				PublicationNotes: []string{
					"The file has no province; the province filter uses the current facility register.",
					"Files up to 2016 hold only values above the pollutant thresholds of Royal Decree 508/2007 (Annex II).",
				},
			},
			{
				ID: "waste", Description: "Annual off-site transfers of hazardous and non-hazardous waste",
				Command: "prtr waste", MCPTools: []string{"prtr_query_waste"},
				URLTemplate: base + "PRTR_Espana_MITECO_residuos<YYYY>.zip",
				FirstYear:   FirstWasteYear, LatestKnownYear: LatestVerifiedYear, QuantityUnit: "tonnes/year",
				PublicationNotes: []string{
					"Files for 2012-2015 state neither the unit nor the province.",
					"The file marks only hazardous transfers within Spain explicitly; other rows are reported as named_recipient or unlabelled, never as non-hazardous.",
					"Royal Decree 508/2007 (art. 3.1.b) requires the recipient's name and address for cross-border movements of hazardous waste. To search all hazardous waste, include named_recipient alongside hazardous_within_spain.",
					"Files up to 2016 cover only facilities whose yearly transfers exceed 2 t of hazardous waste or 2,000 t of non-hazardous waste (Royal Decree 508/2007, art. 3.1.b); individual rows can be smaller, including 0.",
				},
			},
		},
		Notes: []string{
			"Series break: files up to 2016 are limited by the reporting thresholds of Royal Decree 508/2007, which differ for emissions and waste (see the notes of each dataset); files from 2017 on hold every validated value above zero. The two periods are not comparable.",
			"Without --year, commands try newer files first and fall back to the newest one published.",
			"MITECO may republish past years; each result shows the date of the file it used.",
		},
		Source: SourceInfo{Attribution: Attribution, URL: base, LegalNoticeURL: LegalNoticeURL, License: LicenseNote, Coordinates: CoordinatesNote},
	}
}
