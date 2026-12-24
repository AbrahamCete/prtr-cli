package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/AbrahamCete/prtr-cli/internal/prtr"
)

// sanitizeText removes ANSI escape sequences (CSI/OSC/ESC), ASCII/C1 control chars,
// Unicode BiDi overrides/isolates/marks, and Unicode line/paragraph separators.
func sanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 < len(runes) {
				next := runes[i+1]
				if next == '[' {
					i += 2
					for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
						i++
					}
					continue
				}
				if next == ']' {
					i += 2
					for i < len(runes) {
						if runes[i] == 0x07 {
							break
						}
						if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
							i++
							break
						}
						i++
					}
					continue
				}
				i++
			}
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x2069) ||
			r == 0x2028 || r == 0x2029 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// writeContext writes data to w while honoring ctx cancellation so a CLI command
// blocked on an unread stdout/stderr pipe terminates promptly on SIGTERM/SIGINT.
func writeContext(ctx context.Context, w io.Writer, data []byte) error {
	if ctx == nil || ctx.Done() == nil {
		_, err := w.Write(data)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := w.Write(data)
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// streamFlushBytes is the pending output size that triggers a write.
const streamFlushBytes = 64 << 10

// streamWriter writes large outputs in chunks so that memory use does not grow with the
// number of rows. The first error is kept and returned by flush.
type streamWriter struct {
	ctx context.Context
	w   io.Writer
	buf []byte
	err error
}

func newStreamWriter(ctx context.Context, w io.Writer) *streamWriter {
	return &streamWriter{ctx: ctx, w: w}
}

func (sw *streamWriter) Write(p []byte) (int, error) {
	if sw.err != nil {
		return 0, sw.err
	}
	sw.buf = append(sw.buf, p...)
	if len(sw.buf) >= streamFlushBytes {
		if err := sw.flush(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (sw *streamWriter) flush() error {
	if sw.err == nil && len(sw.buf) > 0 {
		sw.err = writeContext(sw.ctx, sw.w, sw.buf)
		sw.buf = sw.buf[:0]
	}
	return sw.err
}

// writeRows writes meta plus a "rows" array one row at a time. Its output is identical to
// writeJSON applied to a struct whose last field is rows.
func writeRows[T any](ctx context.Context, w io.Writer, meta any, rows []T) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(meta); err != nil {
		return err
	}
	out := newStreamWriter(ctx, w)
	_, _ = out.Write(escapeJSONDisplayControls(bytes.TrimSuffix(buf.Bytes(), []byte("\n}\n"))))
	_, _ = io.WriteString(out, ",\n  \"rows\": [")
	enc.SetIndent("    ", "  ")
	for i := range rows {
		sep := ",\n    "
		if i == 0 {
			sep = "\n    "
		}
		buf.Reset()
		if err := enc.Encode(&rows[i]); err != nil {
			return err
		}
		_, _ = io.WriteString(out, sep)
		if _, err := out.Write(escapeJSONDisplayControls(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))); err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		_, _ = io.WriteString(out, "\n  ")
	}
	_, _ = io.WriteString(out, "]\n}\n")
	return out.flush()
}

func writeJSON(ctx context.Context, w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeContext(ctx, w, escapeJSONDisplayControls(buf.Bytes()))
}

// text prepares a published value for the terminal.
func text(s string) string {
	if s = strings.TrimSpace(sanitizeText(s)); s == "" {
		return "-"
	}
	return s
}

const rule = "------------------------------------------------------------------------"

func writeHeader(w io.Writer, title string, meta *prtr.Meta, page *prtr.Page) {
	if meta.Year > 0 {
		title += " - " + strconv.Itoa(meta.Year)
	}
	fmt.Fprintln(w, title)
	limit := "all"
	if page.Limit > 0 {
		limit = strconv.Itoa(page.Limit)
	}
	fmt.Fprintf(w, "Showing %d of %d matching rows (offset %d, limit %s; %d records in the file)\n",
		page.Returned, page.Total, page.Offset, limit, meta.DatasetRecords)
	fmt.Fprintln(w, rule)
}

func writeFooter(w io.Writer, meta *prtr.Meta) {
	fmt.Fprintln(w, rule)
	for _, warning := range meta.Warnings {
		fmt.Fprintf(w, "Warning: %s\n", text(warning))
	}
	if meta.LoopbackOverride {
		fmt.Fprintln(w, "Note: PRTR_BASE_URL points to this computer; the data does not come from MITECO.")
	}
	writeSource(w, &meta.Source)
}

func writeSource(w io.Writer, src *prtr.SourceInfo) {
	fmt.Fprintf(w, "Note: %s.\n", text(src.Coordinates))
	fmt.Fprintf(w, "Terms: %s - %s\n", text(src.License), text(src.LegalNoticeURL))
	date := ""
	if src.FileDate != "" {
		date = " (file of " + text(src.FileDate) + ")"
	}
	fmt.Fprintf(w, "Source: %s - %s%s\n", text(src.Attribution), text(src.URL), date)
}

func renderFacilities(ctx context.Context, w io.Writer, res *prtr.FacilitiesResult) error {
	out := newStreamWriter(ctx, w)
	writeHeader(out, "PRTR-España facilities", &res.Meta, &res.Page)
	for _, r := range res.Rows {
		fmt.Fprintf(out, "%s | %s | %s, %s | CNAE %s | %s\n", text(r.Code), text(r.Name), text(r.Municipality), text(r.Province), text(r.CNAE), text(r.Activity))
	}
	writeFooter(out, &res.Meta)
	return out.flush()
}

func renderFacility(ctx context.Context, w io.Writer, res *prtr.FacilityResult) error {
	out := newStreamWriter(ctx, w)
	f := &res.Facility
	fmt.Fprintf(out, "PRTR-España facility %s\n%s\n", text(f.Code), rule)
	for _, line := range [][2]string{
		{"Name", f.Name}, {"Parent company", f.ParentCompany}, {"Activity", f.Activity}, {"CNAE-2009", f.CNAE},
		{"PRTR activity", f.PRTRActivity}, {"IPPC activity", f.IPPCActivity}, {"Address", f.Address},
		{"Postal code", f.PostalCode}, {"Locality", f.Locality}, {"Municipality", f.Municipality},
		{"Province", f.Province}, {"Region", f.Region}, {"River basin", f.RiverBasin},
	} {
		fmt.Fprintf(out, "%-15s %s\n", line[0]+":", text(line[1]))
	}
	writeFooter(out, &res.Meta)
	return out.flush()
}

func renderEmissions(ctx context.Context, w io.Writer, res *prtr.EmissionsResult) error {
	out := newStreamWriter(ctx, w)
	writeHeader(out, "PRTR-España emissions", &res.Meta, &res.Page)
	for _, r := range res.Rows {
		fmt.Fprintf(out, "%s kg | %s | %s (%s) | %s (%s) | %s\n", text(r.QuantityKg.String()), text(r.Pollutant),
			text(r.Medium), text(r.MediumSource), text(r.FacilityName), text(r.FacilityCode), text(r.Method))
	}
	for i, t := range res.PollutantTotals {
		if i == 0 {
			fmt.Fprintln(out, rule)
		}
		fmt.Fprintf(out, "Total %s: %s kg in %d rows\n", text(t.Name), text(t.TotalKg.String()), t.Records)
	}
	writeFooter(out, &res.Meta)
	return out.flush()
}

func renderWaste(ctx context.Context, w io.Writer, res *prtr.WasteResult) error {
	out := newStreamWriter(ctx, w)
	writeHeader(out, "PRTR-España waste transfers", &res.Meta, &res.Page)
	for _, r := range res.Rows {
		fmt.Fprintf(out, "%s t | %s %s | %s %s | %s (%s), %s | %s\n", text(r.QuantityTonnes.String()), text(r.WasteCode), text(r.WasteDescription),
			text(r.TreatmentCode), text(r.Treatment), text(r.FacilityName), text(r.FacilityCode), text(r.Province), text(r.Label))
	}
	fmt.Fprintf(out, "%s\nTotal of all matching rows: %s t\n", rule, text(res.TotalTonnes.String()))
	writeFooter(out, &res.Meta)
	return out.flush()
}

func renderPollutants(ctx context.Context, w io.Writer, res *prtr.PollutantsResult) error {
	out := newStreamWriter(ctx, w)
	writeHeader(out, "PRTR-España pollutants", &res.Meta, &res.Page)
	for _, r := range res.Rows {
		fmt.Fprintf(out, "%s | %s kg | %d rows, %d facilities | %s\n", text(r.Name), text(r.TotalKg.String()), r.Records, r.Facilities, text(strings.Join(r.Media, ", ")))
	}
	writeFooter(out, &res.Meta)
	return out.flush()
}

func renderDatasets(ctx context.Context, w io.Writer, res *prtr.DatasetsResult) error {
	out := newStreamWriter(ctx, w)
	fmt.Fprintln(out, "PRTR-España bulk files (offline list)")
	for _, d := range res.Datasets {
		years := "current register"
		if d.FirstYear > 0 {
			years = fmt.Sprintf("%d-%d, %s", d.FirstYear, d.LatestKnownYear, d.QuantityUnit)
		}
		fmt.Fprintf(out, "%s\n%s (%s)\n  %s\n  Command: %s\n  %s\n", rule, d.ID, years, d.Description, d.Command, d.URLTemplate)
		for _, n := range d.PublicationNotes {
			fmt.Fprintf(out, "  Note: %s\n", n)
		}
	}
	fmt.Fprintln(out, rule)
	for _, n := range res.Notes {
		fmt.Fprintf(out, "Note: %s\n", n)
	}
	writeSource(out, &res.Source)
	return out.flush()
}
