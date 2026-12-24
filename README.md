# prtr-cli

Query industrial emissions and waste in Spain from the command line or from an AI assistant.
`prtr` reads the bulk files of [PRTR-España](https://prtr-es.miteco.gob.es/), the pollutant
release and transfer register published by MITECO. It is one read-only binary with no
dependencies, no API key, and a built-in [MCP](https://modelcontextprotocol.io) server.

```console
$ prtr emissions --year 2024 --pollutant CO2 --limit 2 --human
PRTR-España emissions - 2024
Showing 2 of 2184 matching rows (offset 0, limit 2; 47317 records in the file)
------------------------------------------------------------------------
4780000000 kg | Dióxido de carbono (CO2) | air (Aire) | ARCELORMITTAL ESPAÑA - PLANTA SIDERÚRGICA DE AVILÉS Y GIJÓN (3486) | calculated
2522188000 kg | Dióxido de carbono (CO2) | air (Aire) | REPSOL PETRÓLEO, S.A. - C.I. CARTAGENA (1529) | calculated
...
```

## Install

```sh
go install github.com/AbrahamCete/prtr-cli/cmd/prtr@latest
```

Or build it from a checkout with Go 1.24 or newer: `CGO_ENABLED=0 go build ./cmd/prtr`.

## Commands

| Command | Result |
|---|---|
| `prtr facilities` | Search the current register by text, province, region, municipality, or CNAE code |
| `prtr facility <code>` | One facility |
| `prtr emissions` | Pollutant releases of one year in kg, largest first |
| `prtr waste` | Off-site waste transfers of one year in tonnes, largest first |
| `prtr pollutants` | Pollutants reported in one year, with totals |
| `prtr datasets` | Published files, years, and known gaps (offline) |
| `prtr mcp` | MCP server over stdio |

`prtr help <command>` lists the flags. Some examples:

```sh
prtr facilities --province "A Coruña" --cnae 24
prtr emissions --facility 3486 --medium water
prtr emissions --pollutant mercurio --province Huelva
prtr waste --waste-code "03 03" --treatment R1 --year 2023
```

- Output is JSON. `--human` prints text instead.
- `--limit` defaults to 100 (`0` returns all rows) and `--offset` skips rows. `total` and
  `truncated` tell whether more rows remain.
- Text filters ignore case and accents.
- A pollutant symbol matches exactly: `CO` selects neither CO2 nor cobalt (`Co`).
- An exact pollutant name wins over longer ones: `Partículas` selects `Partículas (PM10)`, and a
  warning names the others that also match, such as `Partículas totales en suspensión (PST)`.
- Without `--year`, the newest published file is used, with a warning if a more recent year is not
  out yet. An explicit year never falls back.
- Exit codes: `0` ok, `1` runtime or upstream error, `2` usage error, `3` not found.

## Know the data

- **Series break in 2017.** Files up to 2016 are limited by the thresholds of Royal Decree 508/2007.
  Emission files hold only values above the pollutant thresholds of Annex II. Waste files cover the
  facilities whose yearly transfers exceed 2 t of hazardous waste or 2,000 t of non-hazardous waste
  (art. 3.1.b), so individual rows can be smaller, including 0. Files from 2017 on hold every
  validated value above zero. Do not compare across the break. Results carry `reporting_basis`, and
  years up to 2016 add a warning.
- **No coordinates.** The files locate facilities by address only.
- **Provinces.** Emission files have none, and neither do the waste files for 2012-2015. The
  province filter then uses the current register, and a warning counts the rows left out because
  their facility is no longer in it.
- **Hazardous waste.** The source labels only hazardous waste sent within Spain
  (`hazardous_within_spain`). Other rows are `named_recipient` or `unlabelled`. Most unlabelled rows
  are non-hazardous, but the file does not say so. Royal Decree 508/2007 (art. 3.1.b) requires the
  recipient's name and address for cross-border movements of hazardous waste. To search all hazardous
  waste, query `named_recipient` as well as `hazardous_within_spain`.
- **Zero quantities.** Some waste rows are published as 0, mainly in Catalonia in 2007-2009, probably
  because the source rounded them. A warning counts the matching ones.
- **Units.** Waste files for 2012-2015 do not state the unit. Tonnes are assumed, with a warning.
- **Malformed XML.** The 2014 waste file contains an unescaped `&`. It is repaired in memory, with a
  warning. Any other XML error stops the query.
- **Exact quantities.** Values and totals are decimal numbers, never rounded through floating point.
- Quantities of different pollutants must not be added together.

## MCP server

```json
{
  "mcpServers": {
    "prtr": { "command": "prtr", "args": ["mcp"] }
  }
}
```

Tools: `prtr_search_facilities`, `prtr_get_facility`, `prtr_query_emissions`, `prtr_query_waste`, and
`prtr_list_pollutants`. All are read-only and return up to 500 rows per call (50 by default).

## Network and safety

- Only `GET` requests to `https://prtr-es.miteco.gob.es/informes/descargas/`. Nothing is written to
  disk.
- XML is decoded as a stream: the 53 MB waste file for 2024 needs about 22 MB of memory for a page of
  results. `--limit 0` keeps every matching row, so it needs more.
- The MCP server keeps up to 6 ZIP files (32 MiB) in memory for 30 minutes. Simultaneous requests for
  the same file share one download.
- Limits: 16 MiB per download, 16 entries per ZIP file, and 96 MiB per decompressed entry.
- Only HTTP 503 is retried, once, and only if the server asks for a wait of 5 seconds or less.
- Redirects must keep the same origin, path, and query.
- `PRTR_BASE_URL` is for tests. It accepts only `localhost`, `127.0.0.1`, or `[::1]`, and an empty value
  is an error.

## Development

```sh
go test -race ./...                              # offline
PRTR_LIVE=1 go test -count=1 -run TestLive ./... # against the real files
```

## License and data source

The code is under the [MIT License](LICENSE). The data comes from **PRTR-España, Registro Estatal de
Emisiones y Fuentes Contaminantes (MITECO)**. Its
[legal notice](https://prtr-es.miteco.gob.es/pie/Aviso-Legal-637102007.html) allows reuse in whole or
in part if the source is cited; it names no standard license. This project is not affiliated with
MITECO.
