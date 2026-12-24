package cli

const usageRoot = `prtr - industrial emissions and waste in Spain (PRTR-España, read-only)

Usage:
  prtr <command> [flags]

Commands:
  facilities       Search the current register of industrial facilities
  facility <code>  Show one facility by its PRTR code
  emissions        Pollutant releases of one year, largest first
  waste            Off-site waste transfers of one year, largest first
  pollutants       Pollutants reported in one year, with totals
  datasets         Published files, years, and known gaps (offline)
  mcp              Read-only MCP server over stdio
  version          Print the version
  help [command]   Show help for a command

Notes:
  - Output is JSON; --human prints text instead.
  - Without --year, the newest published file is used.
  - Files up to 2016 are limited by reporting thresholds: per value for emissions, per
    facility and year for waste. Files from 2017 on hold every value above zero. Do not
    compare across that break.
  - Source: PRTR-España (MITECO). Reuse requires citing the source:
    https://prtr-es.miteco.gob.es/pie/Aviso-Legal-637102007.html
  - The files contain no coordinates.
  - Exit codes: 0 ok, 1 runtime or upstream error, 2 usage error, 3 not found.
  - Nothing is written to disk.
`

const usagePage = `  --limit N            Rows to return (default 100; 0 = all)
  --offset N           Rows to skip (default 0)
  --human              Print text instead of JSON
`

const usageFacilities = `Usage: prtr facilities [flags]

Search the current facility register. Text ignores case and accents. Rows are sorted by
facility code.

Flags:
  --query TEXT         Words in the name, parent company, activity, or address
  --province NAME      Province, in Spanish or its co-official name (e.g. "A Coruña")
  --region NAME        Autonomous community (e.g. "Cataluña")
  --municipality NAME  Whole words of the municipality name (e.g. "El Ejido")
  --cnae CODE          CNAE-2009 code or prefix (e.g. 20 or 20.14)
` + usagePage

const usageFacility = `Usage: prtr facility <code> [--human]

Show one facility of the current register by its PRTR code (the "code" of
'prtr facilities'). Use --facility <code> with 'emissions' or 'waste' for its reports.
Exit code 3 means that the code is not in the register.
`

const usageEmissions = `Usage: prtr emissions [flags]

List pollutant releases of one year in kg, largest first.

Flags:
  --year YYYY          Year from 2001 (default: newest published file)
  --pollutant TEXT     Symbol (CO2, NOx, PM10), full name, or the start of its words.
                       An exact name wins; a warning lists others that also match
  --medium MEDIUM      air, water, soil, or wastewater (sent to an external treatment plant)
  --facility CODE      PRTR facility code
  --name TEXT          Words in the facility name
  --province NAME      Province of the facility, taken from the current register
` + usagePage + `
With --pollutant, "pollutant_totals" adds up every matching row, not only the page shown.
`

const usageWaste = `Usage: prtr waste [flags]

List off-site waste transfers of one year in tonnes, largest first.

Flags:
  --year YYYY          Year from 2007 (default: newest published file)
  --waste-code CODE    List of Waste code or prefix (03, 0303, "03 03 07")
  --treatment CODE     R (recovery), D (disposal), or an operation such as R13 or R1301
  --label LABEL        hazardous_within_spain, named_recipient, or unlabelled
  --facility CODE      PRTR facility code
  --name TEXT          Words in the facility name
  --province NAME      Province of the facility
` + usagePage + `
The source labels only hazardous waste sent within Spain. "unlabelled" rows are mostly
non-hazardous, but the file does not say so. Recipients must be named for cross-border
movements of hazardous waste, so to find all hazardous waste query "named_recipient" as well
as "hazardous_within_spain".
`

const usagePollutants = `Usage: prtr pollutants [flags]

List the pollutants reported in one year, by name, with records and total kg.

Flags:
  --year YYYY          Year from 2001 (default: newest published file)
  --query TEXT         Words in the pollutant name
  --limit N            Rows to return (default 0 = all)
  --offset N           Rows to skip (default 0)
  --human              Print text instead of JSON
`

const usageDatasets = `Usage: prtr datasets [--human]

Describe the published files, their years, and their known gaps. Works offline.
`

const usageMCP = `Usage: prtr mcp

Run a read-only MCP server over stdio (one JSON-RPC 2.0 message per line).
Tools: prtr_search_facilities, prtr_get_facility, prtr_query_emissions, prtr_query_waste,
prtr_list_pollutants. Client configuration: {"command": "prtr", "args": ["mcp"]}
`

const usageVersion = `Usage: prtr version [--human]

Print the version.
`

const usageHelp = `Usage: prtr help [command]

Show general help, or help for one command.
`
