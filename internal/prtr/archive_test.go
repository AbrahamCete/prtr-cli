package prtr

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/AbrahamCete/prtr-cli/internal/prtrtest"
)

const testZip = "PRTR_Espana_MITECO_residuos2024.zip"

func TestOpenArchiveRejectsUnsafeZips(t *testing.T) {
	good := prtrtest.Files()[testZip]
	xmlEntry := prtrtest.Entry{Name: "PRTR_Espana_MITECO_Residuos2024.xml", Body: "<ArrayOfResiduos/>"}
	many := []prtrtest.Entry{xmlEntry}
	for i := 0; i < maxZipEntries; i++ {
		many = append(many, prtrtest.Entry{Name: fmt.Sprintf("f%d", i)})
	}
	// Overstates the uncompressed size of the FIRST directory entry, which is not the XML.
	bomb := bytes.Clone(good)
	binary.LittleEndian.PutUint32(bomb[bytes.Index(bomb, []byte("PK\x01\x02"))+24:], maxEntryBytes+1)
	encrypted := bytes.Clone(good)
	encrypted[bytes.Index(encrypted, []byte("PK\x01\x02"))+8] |= 1

	tests := []struct {
		name string
		body []byte
		want string
	}{
		{"html", []byte("<html>error</html> padded beyond the minimum"), "not a ZIP file"},
		{"empty", nil, "not a ZIP file"},
		{"truncated", good[:len(good)-30], "truncated"},
		{"trailing data", append(bytes.Clone(good), 'x'), "truncated or has trailing data"},
		{"too many entries", prtrtest.Zip(many...), "more than 16 entries"},
		{"declared size of an unused entry", bomb, "decompression cap"},
		{"encrypted", encrypted, "encrypted"},
		{"path traversal", prtrtest.Zip(xmlEntry, prtrtest.Entry{Name: "../x"}), "unsafe entry name"},
		{"absolute path", prtrtest.Zip(xmlEntry, prtrtest.Entry{Name: "/x"}), "unsafe entry name"},
		{"backslash", prtrtest.Zip(xmlEntry, prtrtest.Entry{Name: `a\x`}), "unsafe entry name"},
		{"duplicate differing in case", prtrtest.Zip(xmlEntry, prtrtest.Entry{Name: strings.ToUpper(xmlEntry.Name)}), "duplicate"},
		{"other file inside", prtrtest.Zip(prtrtest.Entry{Name: "PRTR_Espana_MITECO_Residuos2023.xml"}), "does not contain"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := openArchive(tt.body, testZip)
			var fe *FormatError
			if !errors.As(err, &fe) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want FormatError containing %q", err, tt.want)
			}
		})
	}
	if _, err := openArchive(good, testZip); err != nil {
		t.Fatalf("valid file rejected: %v", err)
	}
}

func TestStreamEnforcesCapChecksumAndContext(t *testing.T) {
	good := prtrtest.Files()[testZip]
	ignore := func(record) error { return nil }
	stream := func(body []byte, ctx context.Context, maxEntry int64) error {
		arc, err := openArchive(body, testZip)
		if err != nil {
			t.Fatal(err)
		}
		arc.maxEntry = maxEntry
		_, _, err = arc.stream(ctx, wasteSchema, ignore)
		return err
	}
	if err := stream(good, context.Background(), maxEntryBytes); err != nil {
		t.Fatal(err)
	}
	if err := stream(good, context.Background(), 500); err == nil || !strings.Contains(err.Error(), "decompression cap") {
		t.Fatalf("cap error = %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := stream(good, canceled, maxEntryBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v", err)
	}
	corrupt := bytes.Clone(good)
	dir := bytes.LastIndex(corrupt, []byte("PK\x01\x02"))
	corrupt[dir+16] ^= 0xff // CRC-32 of the XML entry
	if err := stream(corrupt, context.Background(), maxEntryBytes); err == nil {
		t.Fatal("a wrong checksum was accepted")
	}
}

func TestDecodeRecordsIsStrict(t *testing.T) {
	rec := prtrtest.Waste(2024, "4", "F", "Soria", "03 03 07 Papel", "1", "D5 Vertido", "")
	wrap := func(s string) string { return "<ArrayOfResiduos>" + s + "</ArrayOfResiduos>" }
	tests := []struct {
		name, xml, want string
	}{
		{"empty", "", "empty or truncated"},
		{"no records", wrap(""), "no records"},
		{"truncated", "<ArrayOfResiduos>" + rec, "unexpected EOF"},
		{"wrong root", "<ArrayOfEmisiones></ArrayOfEmisiones>", "unexpected XML root"},
		{"second root", wrap(rec) + wrap(rec), "unexpected XML root"},
		{"trailing text", wrap(rec) + "x", "unexpected text"},
		{"wrong record", wrap("<Emision/>"), "unexpected XML record element"},
		{"text between records", wrap(rec + "x"), "unexpected text"},
		{"doctype", "<!DOCTYPE x>" + wrap(rec), "document type"},
		{"undefined entity", wrap(strings.Replace(rec, "Papel", "&eacute;", 1)), "invalid character entity"},
		{"repeated field", wrap(strings.Replace(rec, "<Metodo>", "<CodigoPRTR>5</CodigoPRTR><Metodo>", 1)), "repeats element"},
		{"nested field", wrap(strings.Replace(rec, "Papel", "<b>Papel</b>", 1)), "unexpected nested element"},
		{"missing field", wrap("<Residuo><CodigoPRTR>4</CodigoPRTR></Residuo>"), "lacks a required field"},
		{"mismatched tag", wrap("<Residuo></Emision>"), "closed by"},
		{"deep nesting", wrap("<Residuo>" + strings.Repeat("<a>", maxXMLDepth)), "too deep"},
		{"oversized field", wrap(strings.Replace(rec, "Papel", strings.Repeat("a", maxFieldBytes+1), 1)), "oversized field"},
		{"oversized token", wrap(rec + "<!--" + strings.Repeat("a", maxXMLTokenBytes) + "-->"), "size limit"},
		{"invalid utf-8", wrap(strings.Replace(rec, "Papel", "\xff", 1)), "invalid UTF-8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeRecords(strings.NewReader(tt.xml), wasteSchema, func(record) error { return nil })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}

	var got record
	n, err := decodeRecords(strings.NewReader(wrap(rec)), wasteSchema, func(r record) error { got = append(record(nil), r...); return nil })
	if err != nil || n != 1 || got[waWaste] != "03 03 07 Papel" || got[waQuantity] != "1" || got[waProvince] != "Soria" {
		t.Fatalf("nested <Residuo> = %q (%d records, %v)", got, n, err)
	}
}

func TestAmpersandRepairer(t *testing.T) {
	filler := strings.Repeat("x", 40)
	tests := []struct {
		name, in, want string
		repairs        int
	}{
		{"nothing to do", "<a>b</a>", "<a>b</a>", 0},
		{"company name", "<a>GmbH&Co. OHG</a>", "<a>GmbH&amp;Co. OHG</a>", 1},
		{"valid references stay", "<a>&amp;&lt;&#233;&#xE9;</a>", "<a>&amp;&lt;&#233;&#xE9;</a>", 0},
		{"undefined entity stays for the strict decoder", "<a>&foo;</a>", "<a>&foo;</a>", 0},
		{"cdata is untouched", "<a><![CDATA[I+D & x]] ]]>&</a>", "<a><![CDATA[I+D & x]] ]]>&amp;</a>", 1},
		{"comment is untouched", "<!-- a & b - -->&", "<!-- a & b - -->&amp;", 1},
		{"at the end", filler + "&", filler + "&amp;", 1},
	}
	readers := map[string]func(io.Reader) io.Reader{
		"whole":    func(r io.Reader) io.Reader { return r },
		"one byte": iotest.OneByteReader, // splits every marker across reads
	}
	for _, tt := range tests {
		for name, wrap := range readers {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				a := &ampersandRepairer{br: bufio.NewReaderSize(wrap(strings.NewReader(tt.in)), 16)}
				got, err := io.ReadAll(wrap(a))
				if err != nil || string(got) != tt.want || a.repairs != tt.repairs {
					t.Fatalf("got %q (%d repairs, %v), want %q (%d)", got, a.repairs, err, tt.want, tt.repairs)
				}
			})
		}
	}
	flood := &ampersandRepairer{br: bufio.NewReader(strings.NewReader(strings.Repeat("& ", maxAmpersandRepairs+1)))}
	if _, err := io.ReadAll(flood); err == nil {
		t.Fatal("unlimited repairs were accepted")
	}
}

// A page of a large file must not hold the file in memory.
func TestStreamingKeepsMemoryLow(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes about 8 MB of XML")
	}
	var records strings.Builder
	padding := strings.Repeat("Vertido en lugares especialmente diseñados. ", 8)
	for i := 1; i <= 10_000; i++ {
		records.WriteString(prtrtest.Waste(2024, fmt.Sprint(i), "FACILITY", "Soria", "03 03 07 Papel", fmt.Sprint(i), "D5 "+padding, ""))
	}
	size := records.Len()
	arc, err := openArchive(prtrtest.WasteZip(2024, records.String()), testZip)
	records.Reset()
	if err != nil {
		t.Fatal(err)
	}
	var before, during runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var peak uint64
	rows := newCollector(pageRequest{limit: 10}, lessWaste)
	seen := 0
	_, _, err = arc.stream(context.Background(), wasteSchema, func(r record) error {
		row, err := wasteFrom(r, 2024)
		if err != nil {
			return err
		}
		rows.add(row)
		if seen++; seen%2500 == 0 {
			runtime.GC()
			runtime.ReadMemStats(&during)
			peak = max(peak, during.HeapAlloc)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.rows) != 10 || rows.total != 10_000 {
		t.Fatalf("retained %d of %d rows", len(rows.rows), rows.total)
	}
	if grown := int64(peak) - int64(before.HeapAlloc); grown > 2<<20 {
		t.Fatalf("live heap grew by %d bytes while streaming %d bytes of XML", grown, size)
	}
}
