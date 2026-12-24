package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/AbrahamCete/prtr-cli/internal/cli"
	"github.com/AbrahamCete/prtr-cli/internal/mcp"
	"github.com/AbrahamCete/prtr-cli/internal/prtr"
)

var version = ""

func resolveVersion() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
		var rev, ts string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.time":
				ts = s.Value
			}
		}
		if len(rev) >= 12 {
			if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
				return fmt.Sprintf("v0.0.0-%s-%s", parsed.UTC().Format("20060102150405"), rev[:12])
			}
			return rev[:12]
		}
	}
	return "dev"
}

func main() {
	ignoreSigpipe()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var opts []prtr.ClientOption
	// Use LookupEnv so an explicitly set blank/whitespace PRTR_BASE_URL fails closed (exit 2)
	// even when the early error must be written through context-aware stderr output.
	if envURL, envSet := os.LookupEnv("PRTR_BASE_URL"); envSet {
		validated, err := prtr.ValidateLoopbackBaseURL(envURL)
		if err != nil {
			os.Exit(cli.WriteError(ctx, os.Stderr, cli.EffectiveHumanFlag(os.Args[1:]), err))
		}
		opts = append(opts, prtr.WithBaseURL(validated))
	}

	ver := resolveVersion()
	app := &cli.App{
		Version: ver,
		Client:  prtr.NewClient(opts...),
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		RunMCP: func(ctx context.Context, c *prtr.Client, in io.Reader, out io.Writer) error {
			return mcp.ServeStdio(ctx, c, ver, in, out)
		},
	}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
