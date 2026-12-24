package prtr

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	maxZipEntries        = 16
	maxZipDirectoryBytes = 64 << 10
	maxEntryBytes        = 96 << 20 // residuos2024.xml is 53 MB
	eocdLen              = 22
)

// archive is a validated ZIP file with exactly one PRTR XML document.
type archive struct {
	fileName string
	entry    *zip.File
	maxEntry int64
}

// openArchive checks the ZIP directory before anything is decompressed: entry count,
// declared sizes, names, and compression methods of ALL entries, not just the one used.
func openArchive(body []byte, fileName string) (*archive, error) {
	bad := func(format string, args ...any) error {
		return &FormatError{Message: fileName + ": " + fmt.Sprintf(format, args...)}
	}
	if err := checkEndOfCentralDirectory(body); err != nil {
		return nil, bad("%v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, bad("invalid ZIP file")
	}
	if len(zr.File) > maxZipEntries {
		return nil, bad("ZIP file has more than %d entries", maxZipEntries)
	}
	want := strings.TrimSuffix(fileName, ".zip") + ".xml"
	seen := make(map[string]bool, len(zr.File))
	var entry *zip.File
	for _, f := range zr.File {
		if !isSafeEntryName(f.Name) {
			return nil, bad("ZIP file has an unsafe entry name")
		}
		key := strings.ToLower(f.Name)
		if seen[key] {
			return nil, bad("ZIP file has duplicate entries")
		}
		seen[key] = true
		if f.UncompressedSize64 > maxEntryBytes || f.CompressedSize64 > maxBodyBytes {
			return nil, bad("ZIP entry exceeds the %d-byte decompression cap", maxEntryBytes)
		}
		if f.Flags&0x1 != 0 || (f.Method != zip.Deflate && f.Method != zip.Store) {
			return nil, bad("ZIP entry is encrypted or uses an unsupported compression method")
		}
		// The XML entry spells "Emisiones" with a capital E, unlike the ZIP file name.
		if strings.EqualFold(f.Name, want) {
			entry = f
		}
	}
	if entry == nil {
		return nil, bad("ZIP file does not contain %s", want)
	}
	return &archive{fileName: fileName, entry: entry, maxEntry: maxEntryBytes}, nil
}

// checkEndOfCentralDirectory bounds the ZIP directory before archive/zip allocates one
// header per entry. PRTR files have no comment, no ZIP64 records, and no trailing bytes.
func checkEndOfCentralDirectory(body []byte) error {
	if len(body) < eocdLen || !bytes.HasPrefix(body, []byte("PK\x03\x04")) {
		return errors.New("response is not a ZIP file")
	}
	end := body[len(body)-eocdLen:]
	if !bytes.HasPrefix(end, []byte("PK\x05\x06")) {
		return errors.New("ZIP file is truncated or has trailing data")
	}
	entries := binary.LittleEndian.Uint16(end[10:])
	size := binary.LittleEndian.Uint32(end[12:])
	offset := binary.LittleEndian.Uint32(end[16:])
	if entries > maxZipEntries {
		return fmt.Errorf("ZIP file has more than %d entries", maxZipEntries)
	}
	if size > maxZipDirectoryBytes || uint64(size)+uint64(offset) != uint64(len(body)-eocdLen) {
		return errors.New("ZIP central directory is inconsistent")
	}
	return nil
}

func isSafeEntryName(name string) bool {
	if name == "" || HasControlChars(name) || strings.ContainsAny(name, "\\:") || strings.HasPrefix(name, "/") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// fileDate returns the modification date that the publisher stored in the ZIP entry.
func (a *archive) fileDate() string {
	if a.entry.Modified.IsZero() {
		return ""
	}
	return a.entry.Modified.Format("2006-01-02")
}

// stream decodes the XML document record by record without buffering it. It returns the
// number of records and of unescaped ampersands that had to be repaired.
func (a *archive) stream(ctx context.Context, schema *xmlSchema, fn func(record) error) (records, repairs int, err error) {
	rc, err := a.entry.Open()
	if err != nil {
		return 0, 0, &FormatError{Message: a.fileName + ": cannot open ZIP entry"}
	}
	defer rc.Close()

	counter := &countingReader{ctx: ctx, r: io.LimitReader(rc, a.maxEntry+1)}
	amp := &ampersandRepairer{br: bufio.NewReaderSize(counter, 64<<10)}
	records, err = decodeRecords(amp, schema, fn)
	switch {
	case ctx.Err() != nil:
		return 0, 0, ctx.Err()
	case counter.n > a.maxEntry:
		return 0, 0, &FormatError{Message: fmt.Sprintf("%s: XML exceeds the %d-byte decompression cap", a.fileName, a.maxEntry)}
	case errors.Is(err, errNeedsRegister):
		return 0, 0, err
	case err != nil:
		return 0, 0, &FormatError{Message: fmt.Sprintf("%s: %s", a.fileName, RedactSensitive(err.Error()))}
	}
	return records, amp.repairs, nil
}

// countingReader counts decompressed bytes and stops when the context ends.
type countingReader struct {
	ctx context.Context
	r   io.Reader
	n   int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

const (
	maxAmpersandRepairs = 100
	entityLookahead     = 16
)

// ampersandRepairer escapes a bare '&' that does not start an entity reference. MITECO's
// residuos2014.xml contains one ("GmbH&Co. OHG"), which makes the whole file malformed.
// Anything that looks like a reference is left alone, so the strict decoder still rejects
// undefined entities. CDATA sections and comments may contain '&' and pass unchanged.
type ampersandRepairer struct {
	br      *bufio.Reader
	pending []byte
	until   []byte // terminator of the CDATA section or comment being copied
	repairs int
}

func (a *ampersandRepairer) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(a.pending) > 0 {
		n := copy(p, a.pending)
		a.pending = a.pending[n:]
		return n, nil
	}
	// entityLookahead bytes are enough to recognize every marker at the current position.
	look, err := a.br.Peek(entityLookahead)
	if len(look) == 0 {
		return 0, err
	}
	buf, _ := a.br.Peek(a.br.Buffered())

	if a.until != nil {
		if bytes.HasPrefix(buf, a.until) {
			return a.copyOut(p, buf[:len(a.until)], func() { a.until = nil })
		}
		return a.copyOut(p, buf[:nextMarker(buf, a.until[0])], nil)
	}
	switch {
	case bytes.HasPrefix(buf, cdataOpen):
		return a.copyOut(p, cdataOpen, func() { a.until = cdataClose })
	case bytes.HasPrefix(buf, commentOpen):
		return a.copyOut(p, commentOpen, func() { a.until = commentClose })
	case buf[0] == '&':
		if !startsWithReference(look) {
			if a.repairs++; a.repairs > maxAmpersandRepairs {
				return 0, errors.New("too many unescaped ampersands")
			}
			a.pending = []byte("amp;")
		}
		return a.copyOut(p, buf[:1], nil)
	}
	end := nextMarker(buf, '&')
	if i := bytes.Index(buf[1:], []byte("<!")); i >= 0 {
		end = min(end, i+1)
	} else if buf[len(buf)-1] == '<' && len(buf) > 1 {
		end = min(end, len(buf)-1) // "<!" may continue in the next chunk
	}
	return a.copyOut(p, buf[:end], nil)
}

var (
	cdataOpen    = []byte("<![CDATA[")
	cdataClose   = []byte("]]>")
	commentOpen  = []byte("<!--")
	commentClose = []byte("-->")
)

// nextMarker returns the distance to the next c after the first byte, or the whole length.
func nextMarker(buf []byte, c byte) int {
	if i := bytes.IndexByte(buf[1:], c); i >= 0 {
		return i + 1
	}
	return len(buf)
}

// copyOut hands out chunk and consumes it. done runs once the whole chunk was delivered.
// A caller buffer too small for a marker receives the rest from pending.
func (a *ampersandRepairer) copyOut(p, chunk []byte, done func()) (int, error) {
	n := copy(p, chunk)
	if done != nil {
		a.pending = append([]byte(nil), chunk[n:]...)
		_, _ = a.br.Discard(len(chunk))
		done()
		return n, nil
	}
	_, _ = a.br.Discard(n)
	return n, nil
}

// startsWithReference reports whether b begins with "&name;" or "&#number;".
func startsWithReference(b []byte) bool {
	end := bytes.IndexByte(b, ';')
	if end < 2 {
		return false
	}
	name := bytes.TrimPrefix(b[1:end], []byte("#"))
	if len(name) == 0 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}
