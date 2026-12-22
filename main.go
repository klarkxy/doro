package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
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
		srv := mcpserver.New(mcpserver.Config{})
		if err := srv.Serve(context.Background()); err != nil {
			fmt.Fprintf(stderr, "mcp: %v\n", err)
			return 1
		}
		return 0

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
	fmt.Fprintln(w, "  doro smoke     Run the offline two-turn README example")
	fmt.Fprintln(w, "  doro version   Print version and build metadata")
	fmt.Fprintln(w, "  doro mcp       Start the MCP stdio server (planned for #43)")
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
