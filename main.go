package main

import (
	"io"
	"os"

	"github.com/klarkxy/doro/internal/cli"
)

const version = cli.DefaultVersion

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	app := cli.NewApp(version, os.Stdin, stdout, stderr)
	return app.Run(args)
}
