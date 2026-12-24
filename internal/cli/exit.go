package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/AbrahamCete/prtr-cli/internal/prtr"
)

// Stable process exit codes.
const (
	ExitOK         = 0
	ExitRuntime    = 1
	ExitValidation = 2
	ExitNotFound   = 3
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	StatusCode int    `json:"status_code,omitempty"`
	RetryAfter string `json:"retry_after,omitempty"`
}

// ClassifyError maps an error to (exitCode, machineCode, statusCode, retryAfter, safeMessage).
func ClassifyError(err error) (exitCode int, code string, statusCode int, retryAfter string, message string) {
	if err == nil {
		return ExitOK, "", 0, "", ""
	}
	var ve *prtr.ValidationError
	if errors.As(err, &ve) {
		return ExitValidation, "validation_error", 0, "", prtr.RedactSensitive(ve.Message)
	}
	var nf *prtr.NotFoundError
	if errors.As(err, &nf) {
		return ExitNotFound, "not_found", nf.StatusCode, "", prtr.RedactSensitive(nf.Message)
	}
	var fe *prtr.FormatError
	if errors.As(err, &fe) {
		return ExitRuntime, "data_format_error", 0, "", prtr.RedactSensitive(fe.Message)
	}
	var ue *prtr.UpstreamError
	if errors.As(err, &ue) {
		c := "upstream_error"
		if ue.Blocked {
			c = "upstream_blocked"
		}
		return ExitRuntime, c, ue.StatusCode, prtr.RedactSensitive(ue.RetryAfter), prtr.RedactSensitive(ue.Message)
	}
	if errors.Is(err, context.Canceled) {
		return ExitRuntime, "canceled", 0, "", "operation canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ExitRuntime, "timeout", 0, "", "request timed out"
	}
	return ExitRuntime, "internal_error", 0, "", prtr.RedactSensitive(err.Error())
}

// EffectiveHumanFlag inspects CLI arguments before full command parsing to determine
// whether early startup errors (such as PRTR_BASE_URL validation) should render as human text.
func EffectiveHumanFlag(args []string) bool {
	human := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--human" {
			human = true
			continue
		}
		if strings.HasPrefix(a, "--human=") {
			if b, err := strconv.ParseBool(strings.TrimPrefix(a, "--human=")); err == nil {
				human = b
			}
		}
	}
	return human
}

// WriteError writes a structured JSON (or sanitized human) error message to w
// respecting ctx cancellation, and returns the stable process exit code.
func WriteError(ctx context.Context, w io.Writer, human bool, err error) int {
	exitCode, code, status, retryAfter, msg := ClassifyError(err)
	if w == nil {
		return exitCode
	}
	if human {
		var buf bytes.Buffer
		fmt.Fprintf(&buf, "Error [%s]: %s\n", sanitizeText(code), sanitizeText(msg))
		if retryAfter != "" {
			fmt.Fprintf(&buf, "Retry-After: %s\n", sanitizeText(retryAfter))
		}
		_ = writeContext(ctx, w, buf.Bytes())
		return exitCode
	}
	env := errorEnvelope{
		Error: errorBody{
			Code:       code,
			Message:    msg,
			StatusCode: status,
			RetryAfter: retryAfter,
		},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if encErr := enc.Encode(env); encErr == nil {
		_ = writeContext(ctx, w, escapeJSONDisplayControls(buf.Bytes()))
	}
	return exitCode
}

func escapeJSONDisplayControls(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.Write(raw[i : i+size])
		}
		i += size
	}
	return out.Bytes()
}

func shouldEscapeDisplayRune(r rune) bool {
	return r == 0x7f ||
		(r >= 0x80 && r <= 0x9f) ||
		r == 0x061c ||
		r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}
