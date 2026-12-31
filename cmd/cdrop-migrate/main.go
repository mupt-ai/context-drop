package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"contextdrop.dev/context-drop/cmd/cdrop-migrate/migration"
)

func main() {
	var options migration.Options
	file := flag.String("manifest", "", "v1 or v2 legacy JSON snapshot")
	flag.StringVar(&options.Org, "org", "", "expected server org ID")
	flag.StringVar(&options.Socket, "socket", "", "absolute local Postgres socket directory")
	flag.StringVar(&options.Database, "database", "", "target database name")
	flag.BoolVar(&options.ArchiveJournals, "archive-journals", false, "accept reviewed offline journals in v2")
	flag.BoolVar(&options.Apply, "apply", false, "commit after checking for conflicts (default read-only)")
	flag.Parse()
	if *file == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	f, err := os.Open(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot open manifest")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	result, err := migration.Run(ctx, f, options)
	stop()
	f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if json.NewEncoder(os.Stdout).Encode(result) != nil {
		os.Exit(1)
	}
}
