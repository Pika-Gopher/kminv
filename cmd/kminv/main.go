package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/peterh/liner"
	"github.com/Pika-Gopher/kminv/v2"
)

func parseCLI(args []string, output io.Writer) (string, []kminv.Option, error) {
	flags := flag.NewFlagSet("kminv", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Usage = func() {
		fmt.Fprintln(output, "usage: kminv [options] <database-path>")
		fmt.Fprintln(output, "Options must precede the database path:")
		flags.PrintDefaults()
	}
	enabled := flags.Bool("auto-compact", false, "enable background automatic compaction")
	var cfg kminv.AutoCompactConfig
	flags.Int64Var(&cfg.MinFileSizeBytes, "compact-min-bytes", 0, "minimum database file size in bytes (0: 4 MiB)")
	flags.Float64Var(&cfg.SoftBloatRatio, "compact-soft-bloat", 0, "bloat ratio triggering compaction when idle (0: 0.30)")
	flags.Float64Var(&cfg.HardBloatRatio, "compact-hard-bloat", 0, "bloat ratio triggering compaction even when busy (0: 0.70)")
	flags.DurationVar(&cfg.IdleWindow, "compact-idle", 0, "idle time since last mutation (0: 500ms)")
	flags.DurationVar(&cfg.CheckInterval, "compact-interval", 0, "interval between checks (0: 250ms)")
	flags.Int64Var(&cfg.MaxBytesPerSec, "compact-bytes-per-sec", 0, "snapshot copy rate in bytes per second (0: unlimited)")
	if err := flags.Parse(args); err != nil {
		return "", nil, err
	}
	if flags.NArg() != 1 {
		flags.Usage()
		return "", nil, fmt.Errorf("expected one database path")
	}
	configured := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "auto-compact" {
			configured = true
		}
	})
	if configured && !*enabled {
		return "", nil, fmt.Errorf("compaction options require -auto-compact")
	}
	if !*enabled {
		return flags.Arg(0), nil, nil
	}
	cfg.OnError = func(err error) { fmt.Fprintf(output, "kminv: automatic compaction: %v\n", err) }
	return flags.Arg(0), []kminv.Option{kminv.WithAutoCompact(cfg)}, nil
}

func main() {
	path, opts, err := parseCLI(os.Args[1:], os.Stderr)
	if err != nil {
		if err == flag.ErrHelp {
			return
		}
		fmt.Fprintf(os.Stderr, "kminv: %v\n", err)
		os.Exit(2)
	}
	db, err := kminv.Open(path, opts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kminv: open database: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintln(os.Stdout, "Welcome to kminv.")
	var replErr error
	if liner.TerminalSupported() {
		replErr = runInteractiveREPL(db, os.Stdout)
	} else {
		replErr = runREPL(db, os.Stdin, os.Stdout)
	}
	if replErr != nil {
		fmt.Fprintf(os.Stderr, "kminv: %v\n", replErr)
		os.Exit(1)
	}
}
