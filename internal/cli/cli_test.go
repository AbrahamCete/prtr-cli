package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/prtr-cli/internal/prtr"
	"github.com/AbrahamCete/prtr-cli/internal/prtrtest"
)

type harness struct {
	client *prtr.Client
	hits   func() int32
}

func newHarness(t *testing.T, files map[string][]byte) *harness {
	t.Helper()
	srv, hits := prtrtest.Server(t, files)
	now := func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) }
	return &harness{client: prtr.NewClient(prtr.WithBaseURL(srv.URL), prtr.WithRetryDelay(0), prtr.WithNowFunc(now)), hits: hits.Load}
}

func (h *harness) run(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	app := &App{Version: "1.2.3", Client: h.client, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}
	code = app.Run(context.Background(), args)
	return code, out.String(), errOut.String()
}

func TestCommandsPrintJSON(t *testing.T) {
	h := newHarness(t, prtrtest.Files())
	tests := []struct {
		args  []string
		total float64
	}{
		{[]string{"facilities", "--cnae", "24"}, 2},
		{[]string{"emissions", "--year", "2024", "--pollutant=CO2"}, 2},
		{[]string{"emissions", "--year", "2024", "--pollutant=zzz"}, 0},
		{[]string{"waste", "--year", "2024", "--treatment", "R", "--limit", "1", "--offset", "1"}, 4},
		{[]string{"pollutants", "--year", "2024"}, 7},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, out, errOut := h.run(tt.args...)
			if code != ExitOK || errOut != "" {
				t.Fatalf("exit %d, stderr %s", code, errOut)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, out)
			}
			rows, ok := got["rows"].([]any)
			if !ok || got["total"] != tt.total || got["returned"] != float64(len(rows)) {
				t.Fatalf("total = %v returned = %v rows = %d", got["total"], got["returned"], len(rows))
			}
			if got["loopback_override"] != true || got["source"].(map[string]any)["attribution"] != prtr.Attribution {
				t.Fatalf("missing provenance: %s", out)
			}
		})
	}
}

// Large results are written row by row; the bytes must equal the plain encoding.
func TestStreamedRowsMatchPlainEncoding(t *testing.T) {
	h := newHarness(t, prtrtest.Files())
	for _, pollutant := range []string{"", "CO2", "zzz"} {
		res, err := h.client.QueryEmissions(context.Background(), prtr.EmissionFilter{Year: 2024, Pollutant: pollutant, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		if err := writeJSON(context.Background(), &want, res); err != nil {
			t.Fatal(err)
		}
		args := []string{"emissions", "--year", "2024"}
		if pollutant != "" {
			args = append(args, "--pollutant", pollutant)
		}
		if _, out, _ := h.run(args...); out != want.String() {
			t.Fatalf("pollutant %q: streamed output differs:\n%s\nwant:\n%s", pollutant, out, want.String())
		}
	}
	res, err := h.client.QueryWaste(context.Background(), prtr.WasteFilter{Year: 2024, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := writeJSON(context.Background(), &want, res); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := h.run("waste", "--year", "2024"); out != want.String() {
		t.Fatalf("waste output differs:\n%s\nwant:\n%s", out, want.String())
	}
}

func TestHumanOutput(t *testing.T) {
	files := prtrtest.Files()
	files[prtrtest.FacilitiesFile] = prtrtest.Facilities(prtrtest.Facility("4", "EVIL \u009b31m\u202eNAME", "17.12", "Almazán", "Soria", "Castilla y León"))
	h := newHarness(t, files)
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"facilities"}, []string{"4 | EVIL 31mNAME | Almazán, Soria", "Showing 1 of 1"}},
		{[]string{"facility", "4"}, []string{"Municipality:   Almazán", "Locality:       -"}},
		{[]string{"emissions", "--pollutant", "co2"}, []string{"4780000000 kg", "Total Dióxido de carbono (CO2): 4788240000 kg in 2 rows", "Warning: No year was given: using 2024"}},
		{[]string{"emissions", "--year", "2016"}, []string{"Warning: Not comparable with 2017"}},
		{[]string{"waste", "--year", "2024"}, []string{"Total of all matching rows: 2402.158 t", "| hazardous_within_spain"}},
		{[]string{"pollutants", "--year", "2024"}, []string{"Metano (CH4) | 0.3 kg | 2 rows, 1 facilities | air, soil"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, out, errOut := h.run(append(tt.args, "--human")...)
			if code != ExitOK {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			for _, want := range append(tt.want, "Source: PRTR-España", "Aviso-Legal-637102007.html", "no coordinates", "PRTR_BASE_URL points to this computer") {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}
			if strings.ContainsAny(out, "\x1b\u009b\u202e") {
				t.Errorf("unsafe runes in %q", out)
			}
		})
	}
}

func TestExitCodes(t *testing.T) {
	files := prtrtest.Files()
	files[prtrtest.WasteFile(2020)] = []byte("broken")
	h := newHarness(t, files)
	tests := []struct {
		args []string
		exit int
		code string
	}{
		{[]string{"emissions", "--year", "2025"}, ExitNotFound, "not_found"},
		{[]string{"waste", "--year", "2005"}, ExitNotFound, "not_found"},
		{[]string{"facility", "9999"}, ExitNotFound, "not_found"},
		{[]string{"waste", "--year", "2020"}, ExitRuntime, "data_format_error"},
		{[]string{"emissions", "--year", "1999"}, ExitValidation, "validation_error"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			code, out, errOut := h.run(tt.args...)
			var env errorEnvelope
			if err := json.Unmarshal([]byte(errOut), &env); err != nil {
				t.Fatalf("stderr is not JSON: %s", errOut)
			}
			if code != tt.exit || env.Error.Code != tt.code || out != "" {
				t.Fatalf("exit = %d code = %s stdout = %q", code, env.Error.Code, out)
			}
		})
	}
}

func TestUsageErrorsHappenBeforeIO(t *testing.T) {
	h := newHarness(t, prtrtest.Files())
	tests := map[string][]string{
		"unknown command":     {"nope"},
		"unknown flag":        {"emissions", "--bogus", "1"},
		"single dash flag":    {"emissions", "-year", "2024"},
		"flag of another cmd": {"facilities", "--year", "2024"},
		"repeated scalar":     {"emissions", "--year", "2024", "--year=2023"},
		"repeated boolean":    {"datasets", "--human", "--human"},
		"bad boolean":         {"datasets", "--human=maybe"},
		"missing value":       {"emissions", "--year"},
		"blank value":         {"emissions", "--pollutant", "  "},
		"empty folding":       {"emissions", "--pollutant", "()"},
		"bidi":                {"emissions", "--pollutant", "CO\u202e2"},
		"control":             {"facilities", "--query", "a\x1b[31m"},
		"signed year":         {"emissions", "--year", "+2024"},
		"year zero":           {"emissions", "--year", "0"},
		"negative limit":      {"emissions", "--limit", "-1"},
		"huge offset":         {"emissions", "--offset", "99999999999999999999"},
		"extra argument":      {"emissions", "CO2"},
		"no facility code":    {"facility"},
		"two facility codes":  {"facility", "4", "784"},
		"bad facility code":   {"facility", "abc"},
		"mcp argument":        {"mcp", "x"},
		"mcp flag":            {"mcp", "--human"},
		"help topic":          {"help", "nope"},
		"help topics":         {"help", "waste", "emissions"},
		"arguments to --help": {"--help", "waste"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := h.run(args...)
			if code != ExitValidation || out != "" || errOut == "" {
				t.Fatalf("exit = %d stdout = %q stderr = %q", code, out, errOut)
			}
		})
	}
	if h.hits() != 0 {
		t.Fatalf("usage errors caused %d requests", h.hits())
	}
	if _, _, errOut := h.run("emissions", "--year", "x", "--human"); !strings.HasPrefix(errOut, "Error [validation_error]: ") {
		t.Fatalf("human error = %q", errOut)
	}
}

func TestHelpDocumentsEveryCommandAndFlag(t *testing.T) {
	h := newHarness(t, nil)
	_, root, _ := h.run()
	for name, cmd := range commands {
		if !strings.Contains(root, "\n  "+name+" ") {
			t.Errorf("root help lacks %q", name)
		}
		_, viaHelp, _ := h.run("help", name)
		if viaHelp != cmd.usage || !strings.HasPrefix(viaHelp, "Usage: prtr "+name) {
			t.Errorf("help %s = %q", name, viaHelp)
		}
		if name != "help" {
			if code, viaFlag, _ := h.run(name, "--help"); code != ExitOK || viaFlag != viaHelp {
				t.Errorf("%s --help differs from help %s", name, name)
			}
		}
		for flag := range cmd.flags {
			if !strings.Contains(cmd.usage, "--"+flag) {
				t.Errorf("help of %s lacks --%s", name, flag)
			}
		}
	}
}

func TestOfflineCommands(t *testing.T) {
	h := newHarness(t, nil)
	if _, out, _ := h.run("version"); out != "{\n  \"name\": \"prtr\",\n  \"version\": \"1.2.3\"\n}\n" {
		t.Fatalf("version = %q", out)
	}
	if _, out, _ := h.run("--version", "--human"); out != "prtr 1.2.3\n" {
		t.Fatalf("human version = %q", out)
	}
	_, out, _ := h.run("datasets")
	var res prtr.DatasetsResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Datasets) != 3 || !res.Offline {
		t.Fatalf("datasets = %v %s", err, out)
	}
	if _, human, _ := h.run("datasets", "--human"); !strings.Contains(human, "emissions (2001-2024, kg/year)") || !strings.Contains(human, "Series break") {
		t.Fatalf("human datasets = %s", human)
	}
	if h.hits() != 0 {
		t.Fatalf("offline commands caused %d requests", h.hits())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputFailuresAndCancellation(t *testing.T) {
	h := newHarness(t, prtrtest.Files())
	for _, args := range [][]string{{}, {"version"}, {"facilities"}, {"facilities", "--human"}, {"datasets"}} {
		var errOut bytes.Buffer
		app := &App{Client: h.client, Stdout: failingWriter{}, Stderr: &errOut}
		if code := app.Run(context.Background(), args); code != ExitRuntime || !strings.Contains(errOut.String(), "failed writing output") {
			t.Errorf("%v: exit = %d stderr = %s", args, code, errOut.String())
		}
	}

	r, w := io.Pipe() // nobody reads, so the write blocks
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := writeContext(ctx, w, []byte("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked write = %v", err)
	}
}

func TestSanitizeText(t *testing.T) {
	for in, want := range map[string]string{
		"plain ñ": "plain ñ", "\x1b[31mred\x1b[0m": "red", "\x1b]0;title\x07x": "x", "a\u009bb\u202ec\u2028d": "abcd", "a\tb\nc": "a b c",
	} {
		if got := sanitizeText(in); got != want {
			t.Errorf("sanitizeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWriteErrorAfterCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, human := range []bool{false, true} {
		var errOut bytes.Buffer
		if code := WriteError(canceled, &errOut, human, context.Canceled); code != ExitRuntime || !strings.Contains(errOut.String(), "operation canceled") {
			t.Errorf("human=%v: exit = %d stderr = %q", human, code, errOut.String())
		}
	}

	for name, delay := range map[string]time.Duration{"canceled before the write": 0, "canceled during the write": 50 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			r, w := io.Pipe() // nobody reads, so the write blocks
			defer r.Close()
			ctx, cancel := context.WithTimeout(context.Background(), delay)
			defer cancel()
			done := make(chan int, 1)
			go func() { done <- WriteError(ctx, w, false, context.Canceled) }()
			select {
			case code := <-done:
				if code != ExitRuntime {
					t.Fatalf("exit = %d", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("a blocked stderr hangs the final error")
			}
		})
	}
}
