package prtr

import (
	"bufio"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	maxXMLDepth      = 16
	maxXMLTokens     = 20_000_000
	maxXMLRecords    = 1_000_000
	maxXMLTokenBytes = 256 << 10 // bounds what the decoder may buffer for one token
	maxFieldBytes    = 16 << 10
)

// record holds the direct child fields of one record element by schema index.
type record []string

// xmlSchema names the root, the record element, and the fields to keep. Several element
// names may share one index when the publisher renamed a field between years.
type xmlSchema struct {
	root     string
	record   string
	fields   map[string]int
	size     int
	required []int
}

const (
	facCode = iota
	facName
	facParent
	facActivity
	facCNAE
	facPRTR
	facIPPC
	facAddress
	facPostal
	facLocality
	facMunicipality
	facProvince
	facRegion
	facBasin
	facSize
)

var facilitySchema = &xmlSchema{
	root: "ArrayOfComplejo", record: "Complejo", size: facSize,
	fields: map[string]int{
		"CodigoPRTR": facCode, "NombreDelComplejo": facName, "EmpresaMatriz": facParent,
		"ActividadEconomica": facActivity, "CNAE-2009": facCNAE, "CodPRTRDEI": facPRTR,
		"CodIPPC": facIPPC, "Direccion": facAddress, "CodPostal": facPostal,
		"Poblacion": facLocality, "Municipio": facMunicipality, "Provincia": facProvince,
		"CCAA": facRegion, "DemarcacionHidrografica": facBasin,
	},
	required: []int{facCode, facName, facProvince},
}

const (
	emCode = iota
	emName
	emYear
	emPollutant
	emQuantity
	emMedium
	emMethod
	emSize
)

var emissionSchema = &xmlSchema{
	root: "ArrayOfEmisiones", record: "Emision", size: emSize,
	fields: map[string]int{
		"CodigoPRTR": emCode, "NombreDelComplejo": emName, "AnyoReferencia": emYear,
		"Contaminante": emPollutant, "CantidadTotalkgporaño": emQuantity,
		"MedioReceptor": emMedium, "Metodo": emMethod,
	},
	required: []int{emCode, emName, emYear, emPollutant, emQuantity, emMedium},
}

const (
	waCode = iota
	waName
	waProvince
	waYear
	waWaste
	waQuantity
	waTreatment
	waMethod
	waEntity
	waEntityAddress
	waTransferAddress
	waUnitlessQuantity
	waSize
)

// wasteSchema: <Residuo> is both the record element and, one level below, the waste field.
// Files for 2012-2015 name the quantity <CantidadTransferida> and omit <Provincia>.
var wasteSchema = &xmlSchema{
	root: "ArrayOfResiduos", record: "Residuo", size: waSize,
	fields: map[string]int{
		"CodigoPRTR": waCode, "NombreDelComplejo": waName, "Provincia": waProvince,
		"AnyoReferencia": waYear, "Residuo": waWaste,
		"CantidadTransferidatoneladasporaño": waQuantity, "CantidadTransferida": waUnitlessQuantity,
		"OperacionTratamiento": waTreatment, "Metodo": waMethod, "EntidadResponsable": waEntity,
		"DireccionEntidad": waEntityAddress, "DireccionLugarTransferencia": waTransferAddress,
	},
	required: []int{waCode, waName, waYear, waWaste},
}

// tokenBudget fails when a single XML token makes the decoder read too many bytes, so a
// giant text node or attribute is never buffered in memory.
type tokenBudget struct {
	br *bufio.Reader
	n  int
}

var errTokenTooLarge = errors.New("XML token exceeds the size limit")

func (t *tokenBudget) ReadByte() (byte, error) {
	if t.n++; t.n > maxXMLTokenBytes {
		return 0, errTokenTooLarge
	}
	return t.br.ReadByte()
}

func (t *tokenBudget) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b, err := t.ReadByte()
	if err != nil {
		return 0, err
	}
	p[0] = b
	return 1, nil
}

// decodeRecords walks the document with a strict decoder, calls fn once per record, and
// reads to the end of the input. The record slice is reused between calls.
func decodeRecords(r io.Reader, schema *xmlSchema, fn func(record) error) (int, error) {
	in := &tokenBudget{br: bufio.NewReaderSize(r, 64<<10)}
	dec := xml.NewDecoder(in)
	dec.Strict = true
	dec.Entity = map[string]string{}

	var (
		rec       = make(record, schema.size)
		seen      = make([]bool, schema.size)
		text      []byte
		field     = -1
		depth     int
		records   int
		rootEnded bool
	)
	for tokens := 0; ; tokens++ {
		if tokens > maxXMLTokens {
			return 0, errors.New("XML token limit exceeded")
		}
		in.n = 0
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if !rootEnded {
				return 0, errors.New("XML document is empty or truncated")
			}
			if records == 0 {
				return 0, errors.New("XML document contains no records")
			}
			return records, nil
		}
		if err != nil {
			return 0, err
		}
		switch t := tok.(type) {
		case xml.Directive:
			return 0, errors.New("XML document type declarations are not allowed")
		case xml.StartElement:
			depth++
			switch {
			case depth > maxXMLDepth:
				return 0, errors.New("XML nesting is too deep")
			case depth == 1:
				if rootEnded || t.Name.Local != schema.root {
					return 0, fmt.Errorf("unexpected XML root element %q", clip(t.Name.Local))
				}
			case depth == 2:
				if t.Name.Local != schema.record {
					return 0, fmt.Errorf("unexpected XML record element %q", clip(t.Name.Local))
				}
				if records++; records > maxXMLRecords {
					return 0, errors.New("XML record limit exceeded")
				}
				clear(rec)
				clear(seen)
			case depth == 3:
				idx, known := schema.fields[t.Name.Local]
				if !known {
					continue
				}
				if seen[idx] {
					return 0, fmt.Errorf("record %d repeats element %q", records, clip(t.Name.Local))
				}
				seen[idx] = true
				field = idx
				text = text[:0]
			case field >= 0:
				return 0, fmt.Errorf("record %d has unexpected nested element %q", records, clip(t.Name.Local))
			}
		case xml.CharData:
			if field >= 0 {
				if len(text)+len(t) > maxFieldBytes {
					return 0, fmt.Errorf("record %d has an oversized field", records)
				}
				text = append(text, t...)
			} else if depth < 3 && len(strings.TrimSpace(string(t))) > 0 {
				return 0, errors.New("unexpected text between XML elements")
			}
		case xml.EndElement:
			switch depth {
			case 3:
				if field >= 0 {
					rec[field] = cleanField(string(text))
					field = -1
				}
			case 2:
				for _, idx := range schema.required {
					if rec[idx] == "" {
						return 0, fmt.Errorf("record %d lacks a required field", records)
					}
				}
				if err := fn(rec); err != nil {
					return 0, err
				}
			case 1:
				rootEnded = true
			}
			depth--
		}
	}
}

// cleanField collapses whitespace (the source has trailing spaces, tabs, and line breaks)
// and blanks unresolved export placeholders such as "%%CodPRTRDEI%%".
func cleanField(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 4 && strings.HasPrefix(s, "%%") && strings.HasSuffix(s, "%%") {
		return ""
	}
	return s
}

func clip(s string) string {
	if utf8.RuneCountInString(s) > 40 {
		return string([]rune(s)[:40]) + "..."
	}
	return s
}
