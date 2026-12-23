package main

import (
	"io"
	"os"

	"github.com/klarkxy/doro/internal/cli"
)

// Build metadata injected via -ldflags at release build time.
var (
	version   = cli.DefaultVersion
	commit    = cli.DefaultCommit
	buildDate = cli.DefaultBuildDate
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	app := cli.NewApp(version, os.Stdin, stdout, stderr)
	app.Commit = commit
	app.BuildDate = buildDate
	return app.Run(args)
}
