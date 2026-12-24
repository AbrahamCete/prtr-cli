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

// stripInvisible removes everything StripControlAndBiDi does, plus every other rune that
// renders as nothing: format characters (zero-width space, word joiner, soft hyphen, byte
// order mark, tags), variation selectors, and default-ignorable code points.
func stripInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		if isControlOrFormatRune(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, s)
}

// Credential patterns. Key names may have a prefix (access_token, x-api-key), a suffix
// (secret_key), and plain or JSON-escaped quotes around them.
var (
	// Any URL, whatever its scheme. The first form also covers passwords with quotes or '@'.
	reURL = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://(?:\S*@[^\s"'<>]*|[^\s"'<>]+)`)
	// user:password@host without a scheme.
	reUserinfo = regexp.MustCompile(`[^\s"'<>:/@]*:[^\s"'<>]+@[^\s"'<>]+`)
	// Authorization and Cookie values may hold commas, semicolons, and spaces, so everything
	// after them is dropped.
	reHeader = regexp.MustCompile(`(?i)([\w-]*(?:authorization|cookie))\\*["']?\s*[:=].*`)
	reSecret = regexp.MustCompile(`(?i)([\w-]*(?:bearer|token|api[_-]?key|passwd|password|pwd|secret)(?:[_-][\w-]*)?)\\*["']?\s*[:=]\s*` +
		`(?:\\+"[^"]*"?|"(?:[^"\\]|\\.)*"?|'(?:[^'\\]|\\.)*'?|(?:(?:basic|bearer|digest)\s+)?[^\s,;]+)`)
	// "Bearer X"; the space may be missing because control characters such as tabs are stripped.
	reBareBearer = regexp.MustCompile(`(?i)bearer\s*[^\s,;]+`)
)

// RedactSensitive strips invisible runes first so injected formatting cannot split secret
// patterns, then redacts URLs, credentials, cookies, and Bearer tokens from diagnostics.
func RedactSensitive(s string) string {
	clean := stripInvisible(s)
	clean = reURL.ReplaceAllString(clean, "[redacted-url]")
	clean = reHeader.ReplaceAllString(clean, "$1=[redacted]")
	clean = reSecret.ReplaceAllString(clean, "$1=[redacted]")
	clean = reUserinfo.ReplaceAllString(clean, "[redacted-userinfo]")
	clean = reBareBearer.ReplaceAllString(clean, "Bearer=[redacted]")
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
