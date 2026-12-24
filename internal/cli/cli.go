// Package cli implements the prtr command-line interface.
package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/AbrahamCete/prtr-cli/internal/prtr"
)

// App wires dependencies for CLI command execution.
type App struct {
	Version string
	Client  *prtr.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	RunMCP  func(ctx context.Context, client *prtr.Client, stdin io.Reader, stdout io.Writer) error
}

// command describes one subcommand: its flags, its positional arguments, and its action.
type command struct {
	usage string
	flags map[string]bool // flag name -> true when the flag is boolean
	args  string          // name of the single positional argument, or ""
	run   func(a *App, ctx context.Context, in *input) error
}

var commands map[string]command

func init() {
	list := func(names ...string) map[string]bool {
		flags := map[string]bool{"limit": false, "offset": false, "human": true}
		for _, n := range names {
			flags[n] = false
		}
		return flags
	}
	human := map[string]bool{"human": true}
	commands = map[string]command{
		"facilities": {usage: usageFacilities, flags: list("query", "province", "region", "municipality", "cnae"), run: (*App).runFacilities},
		"facility":   {usage: usageFacility, flags: human, args: "code", run: (*App).runFacility},
		"emissions":  {usage: usageEmissions, flags: list("year", "pollutant", "medium", "facility", "name", "province"), run: (*App).runEmissions},
		"waste":      {usage: usageWaste, flags: list("year", "waste-code", "treatment", "label", "facility", "name", "province"), run: (*App).runWaste},
		"pollutants": {usage: usagePollutants, flags: list("year", "query"), run: (*App).runPollutants},
		"datasets":   {usage: usageDatasets, flags: human, run: (*App).runDatasets},
		"version":    {usage: usageVersion, flags: human, run: (*App).runVersion},
		"mcp":        {usage: usageMCP, run: (*App).runMCP},
		"help":       {usage: usageHelp},
	}
}

// Run executes the CLI command and returns a stable exit code (0/1/2/3).
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Client == nil {
		a.Client = prtr.NewClient()
	}
	if a.Version == "" {
		a.Version = "dev"
	}
	human := EffectiveHumanFlag(args)
	if err := a.dispatch(ctx, args); err != nil {
		return WriteError(ctx, a.Stderr, human, err)
	}
	return ExitOK
}

func (a *App) dispatch(ctx context.Context, args []string) error {
	for _, arg := range args {
		if prtr.HasControlChars(arg) {
			return usageError("arguments must not contain control or formatting characters")
		}
	}
	if len(args) == 0 {
		return a.print(ctx, usageRoot)
	}
	name, rest := args[0], args[1:]
	switch name {
	case "-h", "--help":
		if len(rest) > 0 {
			return usageError("unexpected arguments after --help; use 'prtr help [command]'")
		}
		return a.print(ctx, usageRoot)
	case "--version":
		name = "version"
	case "help":
		return a.runHelp(ctx, rest)
	}
	cmd, ok := commands[name]
	if !ok {
		return usageError("unknown command %q; run 'prtr help' for usage", sanitizeText(name))
	}
	in, err := parseInput(rest, cmd.flags)
	if err != nil {
		return err
	}
	if in.help {
		return a.print(ctx, cmd.usage)
	}
	switch {
	case cmd.args == "" && len(in.positional) > 0:
		return usageError("%s accepts no positional arguments", name)
	case cmd.args != "" && len(in.positional) != 1:
		return usageError("%s requires exactly one argument: <%s>", name, cmd.args)
	}
	return cmd.run(a, ctx, in)
}

func usageError(format string, args ...any) error {
	return &prtr.ValidationError{Message: fmt.Sprintf(format, args...)}
}

func (a *App) print(ctx context.Context, text string) error {
	return outputError(writeContext(ctx, a.Stdout, []byte(text)))
}

func outputError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("failed writing output: %w", err)
}

// input is a parsed command line.
type input struct {
	values     map[string]string
	human      bool
	help       bool
	positional []string
}

// parseInput parses "--name value" and "--name=value". Unknown, repeated, and empty flags
// are errors.
func parseInput(args []string, flags map[string]bool) (*input, error) {
	in := &input{values: map[string]string{}}
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			in.positional = append(in.positional, args[i+1:]...)
			break
		}
		if arg == "-h" || arg == "--help" {
			in.help = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			in.positional = append(in.positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		isBool, known := flags[name]
		if !known || !strings.HasPrefix(arg, "--") {
			return nil, usageError("unknown flag %q", sanitizeText(strings.SplitN(arg, "=", 2)[0]))
		}
		if seen[name] {
			return nil, usageError("flag --%s must not be repeated", name)
		}
		seen[name] = true
		if isBool {
			on := true
			if hasValue {
				var err error
				if on, err = strconv.ParseBool(value); err != nil {
					return nil, usageError("flag --%s expects true or false", name)
				}
			}
			in.human = on // --human is the only boolean flag
			continue
		}
		if !hasValue {
			if i++; i >= len(args) {
				return nil, usageError("flag --%s requires a value", name)
			}
			value = args[i]
		}
		if strings.TrimSpace(value) == "" {
			return nil, usageError("flag --%s must not be empty", name)
		}
		in.values[name] = value
	}
	return in, nil
}

func (in *input) number(name string, fallback int) (int, error) {
	raw, ok := in.values[name]
	if !ok {
		return fallback, nil
	}
	n, err := prtr.ParseStrictBase10Int(raw)
	if err != nil {
		return 0, usageError("flag --%s must be a non-negative integer", name)
	}
	return n, nil
}

func (in *input) page(defaultLimit int) (limit, offset int, err error) {
	if limit, err = in.number("limit", defaultLimit); err != nil {
		return 0, 0, err
	}
	offset, err = in.number("offset", 0)
	return limit, offset, err
}

// year returns 0 when --year is absent. An explicit 0 is rejected because it would
// silently mean "newest file".
func (in *input) year() (int, error) {
	y, err := in.number("year", 0)
	if err == nil && y == 0 && in.values["year"] != "" {
		err = usageError("flag --year must be a calendar year (YYYY)")
	}
	return y, err
}

func (a *App) runHelp(ctx context.Context, args []string) error {
	switch len(args) {
	case 0:
		return a.print(ctx, usageRoot)
	case 1:
		if cmd, ok := commands[args[0]]; ok {
			return a.print(ctx, cmd.usage)
		}
		return usageError("unknown help topic %q", sanitizeText(args[0]))
	}
	return usageError("help accepts at most one command name")
}

func (a *App) runVersion(ctx context.Context, in *input) error {
	if in.human {
		return a.print(ctx, "prtr "+sanitizeText(a.Version)+"\n")
	}
	return outputError(writeJSON(ctx, a.Stdout, map[string]string{"name": "prtr", "version": a.Version}))
}

func (a *App) runMCP(ctx context.Context, _ *input) error {
	if a.RunMCP == nil {
		return usageError("mcp server is not configured")
	}
	return a.RunMCP(ctx, a.Client, a.Stdin, a.Stdout)
}

func (a *App) runDatasets(ctx context.Context, in *input) error {
	res := prtr.Datasets()
	if in.human {
		return outputError(renderDatasets(ctx, a.Stdout, res))
	}
	return outputError(writeJSON(ctx, a.Stdout, res))
}

func (a *App) runFacilities(ctx context.Context, in *input) error {
	limit, offset, err := in.page(prtr.DefaultCLILimit)
	if err != nil {
		return err
	}
	res, err := a.Client.SearchFacilities(ctx, prtr.FacilityFilter{
		Query: in.values["query"], Province: in.values["province"], Region: in.values["region"],
		Municipality: in.values["municipality"], CNAE: in.values["cnae"], Limit: limit, Offset: offset,
	})
	if err != nil {
		return err
	}
	if in.human {
		return outputError(renderFacilities(ctx, a.Stdout, res))
	}
	return outputError(writeRows(ctx, a.Stdout, struct {
		prtr.Meta
		prtr.Page
	}{res.Meta, res.Page}, res.Rows))
}

func (a *App) runFacility(ctx context.Context, in *input) error {
	res, err := a.Client.GetFacility(ctx, in.positional[0])
	if err != nil {
		return err
	}
	if in.human {
		return outputError(renderFacility(ctx, a.Stdout, res))
	}
	return outputError(writeJSON(ctx, a.Stdout, res))
}

func (a *App) runEmissions(ctx context.Context, in *input) error {
	limit, offset, err := in.page(prtr.DefaultCLILimit)
	if err != nil {
		return err
	}
	year, err := in.year()
	if err != nil {
		return err
	}
	res, err := a.Client.QueryEmissions(ctx, prtr.EmissionFilter{
		Year: year, Pollutant: in.values["pollutant"], Medium: in.values["medium"],
		Facility: in.values["facility"], Name: in.values["name"], Province: in.values["province"],
		Limit: limit, Offset: offset,
	})
	if err != nil {
		return err
	}
	if in.human {
		return outputError(renderEmissions(ctx, a.Stdout, res))
	}
	return outputError(writeRows(ctx, a.Stdout, struct {
		prtr.Meta
		prtr.Page
		PollutantTotals []prtr.Pollutant `json:"pollutant_totals,omitempty"`
	}{res.Meta, res.Page, res.PollutantTotals}, res.Rows))
}

func (a *App) runWaste(ctx context.Context, in *input) error {
	limit, offset, err := in.page(prtr.DefaultCLILimit)
	if err != nil {
		return err
	}
	year, err := in.year()
	if err != nil {
		return err
	}
	res, err := a.Client.QueryWaste(ctx, prtr.WasteFilter{
		Year: year, WasteCode: in.values["waste-code"], Treatment: in.values["treatment"],
		Label: in.values["label"], Facility: in.values["facility"], Name: in.values["name"],
		Province: in.values["province"], Limit: limit, Offset: offset,
	})
	if err != nil {
		return err
	}
	if in.human {
		return outputError(renderWaste(ctx, a.Stdout, res))
	}
	return outputError(writeRows(ctx, a.Stdout, struct {
		prtr.Meta
		prtr.Page
		TotalTonnes any `json:"total_tonnes"`
	}{res.Meta, res.Page, res.TotalTonnes}, res.Rows))
}

func (a *App) runPollutants(ctx context.Context, in *input) error {
	// A file names fewer than 120 pollutants, so the whole list is the useful default.
	limit, offset, err := in.page(0)
	if err != nil {
		return err
	}
	year, err := in.year()
	if err != nil {
		return err
	}
	res, err := a.Client.ListPollutants(ctx, prtr.PollutantFilter{Year: year, Query: in.values["query"], Limit: limit, Offset: offset})
	if err != nil {
		return err
	}
	if in.human {
		return outputError(renderPollutants(ctx, a.Stdout, res))
	}
	return outputError(writeJSON(ctx, a.Stdout, res))
}
