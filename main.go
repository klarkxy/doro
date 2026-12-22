package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

const version = "v0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}

	switch args[0] {
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "doro %s (%s, %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0

	case "smoke":
		if err := runSmoke(stdout); err != nil {
			fmt.Fprintf(stderr, "smoke failed: %v\n", err)
			return 1
		}
		return 0

	case "mcp":
		return runMCP(args[1:], stderr)

	case "help", "-h", "--help":
		printUsage(stdout)
		return 0

	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "doro - session-resident JavaScript Code Mode host (doro mode)")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  doro mcp --trust-mode [flags]   Start the MCP stdio server exposing run_code")
	fmt.Fprintln(w, "  doro smoke                      Run the offline two-turn README example")
	fmt.Fprintln(w, "  doro version                    Print version and build metadata")
}

func runMCP(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	trustMode := fs.Bool("trust-mode", false, "explicitly enable trusted in-process JS execution (required)")
	modulesDir := fs.String("modules-dir", "", "optional local directory mounted as read-only virtual CommonJS modules")
	maxSessions := fs.Int("max-sessions", mcpserver.DefaultMaxSessions, "maximum number of concurrent named sessions")
	timeout := fs.Duration("timeout", mode.DefaultTimeout, "per-call JavaScript execution timeout")
	maxResultBytes := fs.Int("max-result-bytes", mode.DefaultMaxResultBytes, "maximum serialized result/preview size in bytes")
	maxLogBytes := fs.Int("max-log-bytes", mode.DefaultMaxLogBytes, "maximum foreground and background log buffer size in bytes")

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "mcp: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	if !*trustMode {
		fmt.Fprintf(stderr, "mcp: %v\n", mcpserver.ErrTrustModeRequired)
		return 2
	}
	if *maxSessions <= 0 {
		fmt.Fprintf(stderr, "mcp: --max-sessions must be > 0 (got %d)\n", *maxSessions)
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintf(stderr, "mcp: --timeout must be > 0 (got %s)\n", *timeout)
		return 2
	}
	if *maxResultBytes <= 0 {
		fmt.Fprintf(stderr, "mcp: --max-result-bytes must be > 0 (got %d)\n", *maxResultBytes)
		return 2
	}
	if *maxLogBytes <= 0 {
		fmt.Fprintf(stderr, "mcp: --max-log-bytes must be > 0 (got %d)\n", *maxLogBytes)
		return 2
	}

	srv, err := mcpserver.New(mcpserver.Config{
		Version:        version,
		TrustMode:      *trustMode,
		ModulesDir:     *modulesDir,
		MaxSessions:    *maxSessions,
		Timeout:        *timeout,
		MaxResultBytes: *maxResultBytes,
		MaxLogBytes:    *maxLogBytes,
	})
	if err != nil {
		fmt.Fprintf(stderr, "mcp: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "mcp: %v\n", err)
		return 1
	}
	return 0
}

func runSmoke(stdout io.Writer) error {
	sess, err := mode.New(mode.Options{
		DefaultTimeout: 5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	defer sess.Close()

	ctx := context.Background()
	inputs := map[string]any{
		"rows": []map[string]any{
			{"name": "parser", "ok": false},
			{"name": "queue", "ok": true},
		},
	}

	r1, err := sess.Submit(ctx, mode.Request{
		Code:   "const failures = inputs.rows.filter(row => !row.ok)\nfailures.length",
		Inputs: inputs,
	})
	if err != nil {
		return fmt.Errorf("turn 1: %w", err)
	}

	r2, err := sess.Submit(ctx, mode.Request{
		Code: "failures.map(row => row.name)",
	})
	if err != nil {
		return fmt.Errorf("turn 2: %w", err)
	}

	payload := map[string]any{
		"turn1": map[string]any{
			"status":     r1.Status,
			"has_result": r1.HasResult,
			"result":     r1.Value,
		},
		"turn2": map[string]any{
			"status":     r2.Status,
			"has_result": r2.HasResult,
			"result":     r2.Value,
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal output: %w", err)
	}
	_, err = fmt.Fprintln(stdout, string(data))
	return err
}
