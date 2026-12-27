// Command timings measures a local doro mcp executable without model access.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"github.com/klarkxy/doro/verify/timings"
)

func main() {
	bin := flag.String("doro", "", "path to the local doro binary")
	n := flag.Int("n", 10, "repetitions of each task and phase")
	rows := flag.Int("rows", 1, "JSONL rows per shard (4 shards, max 25000 each)")
	paired := flag.Bool("paired", false, "also run with recording enabled (requires -tags debug)")
	prepare := flag.String("prepare-host", "", "create a new fixture directory and emit a JSONL host plan")
	host := flag.String("host", "", "compare measured host JSON to the matched stdio subset")
	flag.Parse()
	if flag.NArg() != 0 || (*prepare == "" && *bin == "") || (*prepare != "" && (*host != "" || *bin != "" || *paired)) {
		flag.Usage()
		os.Exit(2)
	}
	if *prepare != "" {
		if err := timings.PrepareHost(*prepare, *n, *rows, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	r, err := timings.Run(ctx, *bin, *n, *rows, *paired)
	stop()
	if err == nil && *host != "" {
		var f *os.File
		f, err = os.Open(*host)
		if err == nil {
			err = r.CompareHost(f)
			_ = f.Close()
		}
	}
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(r)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
