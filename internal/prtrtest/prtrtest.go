// Package prtrtest builds small PRTR-España ZIP fixtures for tests. The XML keeps the
// element names, nesting, and quirks of the published files.
package prtrtest

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// PathPrefix is the directory that serves the files.
const PathPrefix = "/informes/descargas/"

// FacilitiesFile is the name of the register ZIP.
const FacilitiesFile = "PRTR_Espana_MITECO_Complejos.zip"

// EmissionsFile and WasteFile name the yearly ZIP files.
func EmissionsFile(year int) string { return fmt.Sprintf("PRTR_Espana_MITECO_emisiones%d.zip", year) }
func WasteFile(year int) string     { return fmt.Sprintf("PRTR_Espana_MITECO_residuos%d.zip", year) }

const header = `<?xml version='1.0' encoding='UTF-8'?><!--Toda la información ambiental de carácter público. Cite la fuente.--> `

// Entry is one ZIP entry.
type Entry struct{ Name, Body string }

// Zip packs entries with deflate.
func Zip(entries ...Entry) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		f, err := w.CreateHeader(&zip.FileHeader{Name: e.Name, Method: zip.Deflate, Modified: time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)})
		if err == nil {
			_, err = f.Write([]byte(e.Body))
		}
		if err != nil {
			panic(err)
		}
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// Pack wraps an XML document like the publisher does, with a [Content_Types].xml entry.
func Pack(xmlName, body string) []byte {
	return Zip(Entry{"[Content_Types].xml", `<?xml version="1.0"?><Types/>`}, Entry{xmlName, body})
}

func element(name, value string) string { return "<" + name + ">" + value + "</" + name + ">" }

// Facility builds one register record.
func Facility(code, name, cnae, municipality, province, region string) string {
	return "<Complejo>" + element("CodigoPRTR", code) + element("NombreDelComplejo", name) +
		element("EmpresaMatriz", name+" MATRIZ") + element("ActividadEconomica", "ACTIVIDAD\n\tINDUSTRIAL") +
		element("CNAE-2009", cnae) + element("CodPRTRDEI", "%%CodPRTRDEI%%") + "<CodIPPC></CodIPPC>" +
		element("Direccion", "CALLE MAYOR 1") + element("CodPostal", "01234") + "<Poblacion/>" +
		element("Municipio", municipality) + element("Provincia", province) + element("CCAA", region+" ") +
		element("DemarcacionHidrografica", "Ebro") + "</Complejo>"
}

// Facilities packs register records.
func Facilities(records ...string) []byte {
	return Pack("PRTR_Espana_MITECO_Complejos.xml", header+"<ArrayOfComplejo>"+strings.Join(records, "")+"</ArrayOfComplejo>")
}

// Emission builds one emission record.
func Emission(year int, code, name, pollutant, kg, medium string) string {
	return "<Emision>" + element("CodigoPRTR", code) + element("NombreDelComplejo", name) +
		element("AnyoReferencia", fmt.Sprint(year)) + element("Contaminante", pollutant) +
		element("CantidadTotalkgporaño", kg) + element("MedioReceptor", medium) + element("Metodo", "C") +
		"<Metodo_MCE><TipologiaMetodo>OTH</TipologiaMetodo><Calculado><Fuentes><Fuente><Nombre>Guía</Nombre></Fuente></Fuentes>" +
		"<OtrasFuentes><![CDATA[I+D & cálculo <propio>]]></OtrasFuentes></Calculado></Metodo_MCE></Emision>"
}

// Emissions packs emission records.
func Emissions(year int, records ...string) []byte {
	return Pack(fmt.Sprintf("PRTR_Espana_MITECO_Emisiones%d.xml", year), header+"<ArrayOfEmisiones>"+strings.Join(records, "")+"</ArrayOfEmisiones>")
}

// Waste builds one waste record. An empty province produces the 2012-2015 layout, which
// has no province and no unit in the quantity element.
func Waste(year int, code, name, province, waste, tonnes, treatment, entity string) string {
	quantity := "CantidadTransferidatoneladasporaño"
	if province == "" {
		quantity = "CantidadTransferida"
	} else {
		province = element("Provincia", province)
	}
	return "<Residuo>" + element("CodigoPRTR", code) + element("NombreDelComplejo", name) + province +
		element("AnyoReferencia", fmt.Sprint(year)) + element("Residuo", waste) + element(quantity, tonnes) +
		element("OperacionTratamiento", treatment) + element("Metodo", "M") +
		"<Metodo_MC><MetodoCalculo>Peso</MetodoCalculo><TipologiaMetodo>PER</TipologiaMetodo></Metodo_MC>" +
		element("EntidadResponsable", entity) + "</Residuo>"
}

// WasteZip packs waste records.
func WasteZip(year int, records ...string) []byte {
	return Pack(fmt.Sprintf("PRTR_Espana_MITECO_Residuos%d.xml", year), header+"<ArrayOfResiduos>"+strings.Join(records, "")+"</ArrayOfResiduos>")
}

// Files returns a small coherent set: register, emissions for 2024 and 2016, and waste for
// 2024 and 2014 (the malformed one).
func Files() map[string][]byte {
	const (
		co2 = "Dióxido de carbono (CO2)"
		sea = "Litoral"
	)
	return map[string][]byte{
		FacilitiesFile: Facilities(
			Facility("3486", "ACERÍA DE AVILÉS", "24.10", "Avilés", "Asturias", "Asturias (Principado de)"),
			Facility("4", "PAPELERA DE ALMAZÁN, S.L.U.", "17.12", "Almazán", "Soria", "Castilla y León"),
			Facility("5072", "VERTEDERO DE MATAGORDA", "38.22", "Ejido, El", "Almería", "Andalucía"),
			Facility("784", "MEGASA", "24.10", "Narón", "Coruña (A)", "Galicia"),
			Facility("1501", "QUÍMICA", "20.14", "Madridejos", "Toledo", "Castilla-La Mancha"),
		),
		EmissionsFile(2024): Emissions(2024,
			Emission(2024, "4", "PAPELERA DE ALMAZÁN, S.L.U.", co2, "8240000.00000000000000", "Aire"),
			Emission(2024, "3486", "ACERÍA DE AVILÉS", co2, "4780000000.00000000000000", "Aire"),
			Emission(2024, "3486", "ACERÍA DE AVILÉS", "Monóxido de carbono (CO)", "61500000.00000000000000", "Aire"),
			Emission(2024, "3486", "ACERÍA DE AVILÉS", "Cobalto y sus compuestos, expresados en cobalto (Co)", "0.10000000000000", sea),
			Emission(2024, "784", "MEGASA", "Metano (CH4)", "0.20000000000000", "Aire"),
			Emission(2024, "784", "MEGASA", "Metano (CH4)", "0.10000000000000", "Suelo"),
			Emission(2024, "784", "MEGASA", "Compuestos orgánicos volátiles distintos del metano (COVNM)", "9.00000000000000", "Aire"),
			Emission(2024, "4", "PAPELERA DE ALMAZÁN, S.L.U.", "Fósforo total", "5.50000000000000", "EDAR de titularidad pública (municipal o autonómica)"),
			Emission(2024, "4", "PAPELERA DE ALMAZÁN, S.L.U.", "Nitrógeno total", "7.50000000000000", "Cuenca intercomunitaria de titularidad estatal"),
		),
		EmissionsFile(2016): Emissions(2016,
			Emission(2016, "4", "PAPELERA DE ALMAZÁN, S.L.U.", co2, "100000000.00000000000000", "Aire"),
			Emission(2016, "9999", "CERRADA", co2, "200000000.00000000000000", "Aire"),
		),
		WasteFile(2024): WasteZip(2024,
			Waste(2024, "4", "PAPELERA DE ALMAZÁN, S.L.U.", "Soria", "03 03 07 Desechos de papel y cartón", "2390.24000000000000", "D5 Vertido.", ""),
			Waste(2024, "4", "PAPELERA DE ALMAZÁN, S.L.U.", "Soria", "13 02 05 Aceites minerales", "1.78000000000000", "R1301 Acumulación detallada.", "Residuos peligrosos dentro de España"),
			Waste(2024, "3486", "ACERÍA DE AVILÉS", "Asturias", "10 02 07 Residuos sólidos", "9.98000000000000", "R0102 Valorización energética.", "GIV LEIPZIG GMBH"),
			Waste(2024, "784", "MEGASA", "Coruña (A)", "16 01 04 20 Vehículos al final de su vida útil", "0.13800000000000", "R12 Intercambio.", "N/A"),
			Waste(2024, "784", "MEGASA", "Coruña (A)", "03 01 05 Serrín", "0.02000000000000", "R13 Acumulación.", ""),
		),
		WasteFile(2014): WasteZip(2014,
			Waste(2014, "4", "PAPELERA DE ALMAZÁN, S.L.U.", "", "03 03 07 Desechos", "355.00000000000000", "D1 Depósito.", ""),
			Waste(2014, "784", "MEGASA", "", "10 02 07 Residuos sólidos", "2.50000000000000", "R4 Reciclado.", "Rockwool GmbH&Co. OHG"),
			Waste(2014, "9999", "CERRADA", "", "03 03 07 Desechos", "9.00000000000000", "D1 Depósito.", ""),
		),
	}
}

// Server serves files by name, answers 404 otherwise, and counts requests.
func Server(t testing.TB, files map[string][]byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, ok := files[strings.TrimPrefix(r.URL.Path, PathPrefix)]
		if !ok || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-zip-compressed")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}
