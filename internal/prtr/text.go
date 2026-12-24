package prtr

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// HasControlChars reports whether s contains ASCII controls, C1 controls, BiDi overrides,
// BiDi isolates/marks, or Unicode line/paragraph separators.
func HasControlChars(s string) bool {
	for _, r := range s {
		if isControlOrFormatRune(r) {
			return true
		}
	}
	return false
}

func isControlOrFormatRune(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
		r == 0x061c || r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}

// StripControlAndBiDi removes ASCII/C1 controls, BiDi formatting runes, and line separators.
func StripControlAndBiDi(s string) string {
	if !HasControlChars(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isControlOrFormatRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

var (
	reURL        = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)
	reAuth       = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*[^\r\n,;]+`)
	reBareBearer = regexp.MustCompile(`(?i)\bbearer\s+[^\s,;]+`)
	reBearer     = regexp.MustCompile(`(?i)\b(bearer|token|apikey|api_key|password|secret)\s*[:=]\s*[^\s,;]+`)
)

// RedactSensitive strips control/BiDi runes first so injected formatting cannot split
// secret patterns, then redacts URLs, credentials, and Bearer tokens from diagnostics.
func RedactSensitive(s string) string {
	clean := StripControlAndBiDi(s)
	clean = reURL.ReplaceAllString(clean, "[redacted-url]")
	clean = reAuth.ReplaceAllString(clean, "Authorization=[redacted]")
	clean = reBareBearer.ReplaceAllString(clean, "Bearer=[redacted]")
	clean = reBearer.ReplaceAllString(clean, "$1=[redacted]")
	return strings.TrimSpace(clean)
}

// FoldSearch normalizes Spanish/Latin text for accent- and case-insensitive matching
// (for example "A Coruña" and "a coruna" fold identically). Combining marks and invisible
// format runes are dropped, so decomposed and precomposed accents fold to the same text.
func FoldSearch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.In(r, unicode.Mn, unicode.Cf) {
			continue
		}
		r = foldLatinRune(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func foldLatinRune(r rune) rune {
	switch r {
	case 'á', 'à', 'ä', 'â', 'ã', 'å':
		return 'a'
	case 'é', 'è', 'ë', 'ê':
		return 'e'
	case 'í', 'ì', 'ï', 'î':
		return 'i'
	case 'ó', 'ò', 'ö', 'ô', 'õ', 'ø':
		return 'o'
	case 'ú', 'ù', 'ü', 'û':
		return 'u'
	case 'ñ':
		return 'n'
	case 'ç':
		return 'c'
	case 'ý', 'ÿ':
		return 'y'
	default:
		return r
	}
}

// ValidateFilterText checks that an optional user filter is valid UTF-8, free of
// control/BiDi characters, bounded in length, and does not fold to an empty string.
func ValidateFilterText(name, val string) (string, error) {
	if !utf8.ValidString(val) {
		return "", &ValidationError{Message: fmt.Sprintf("%s must be valid UTF-8", name)}
	}
	if HasControlChars(val) {
		return "", &ValidationError{Message: fmt.Sprintf("%s must not contain control or formatting characters", name)}
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", &ValidationError{Message: fmt.Sprintf("%s must not be empty", name)}
	}
	if utf8.RuneCountInString(trimmed) > MaxFilterLen {
		return "", &ValidationError{Message: fmt.Sprintf("%s exceeds maximum length of %d characters", name, MaxFilterLen)}
	}
	if FoldSearch(trimmed) == "" {
		return "", &ValidationError{Message: fmt.Sprintf("%s must contain at least one letter or digit", name)}
	}
	return trimmed, nil
}

// ParseStrictBase10Int parses an unsigned ASCII base-10 integer (no sign, whitespace,
// hex, or underscores).
func ParseStrictBase10Int(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("must be a non-negative base-10 integer")
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 || v > math.MaxInt {
		return 0, errors.New("integer out of range")
	}
	return int(v), nil
}

// ParseExactJSONInt64 parses an exact JSON integer token without accepting floats,
// scientific notation, leading zeros, or leading plus signs.
func ParseExactJSONInt64(raw []byte) (int64, error) {
	b := bytes.Trim(raw, " \t\r\n")
	if len(b) == 0 {
		return 0, errors.New("empty JSON number")
	}
	i := 0
	if b[0] == '-' {
		i = 1
		if len(b) == 1 {
			return 0, errors.New("invalid JSON integer")
		}
	}
	if len(b)-i > 1 && b[i] == '0' {
		return 0, errors.New("leading zeros are not allowed")
	}
	for ; i < len(b); i++ {
		if b[i] < '0' || b[i] > '9' {
			return 0, errors.New("expected exact integer")
		}
	}
	return strconv.ParseInt(string(b), 10, 64)
}
