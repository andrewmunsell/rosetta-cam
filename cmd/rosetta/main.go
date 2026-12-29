// Command rosetta exercises the proxy with simulated cameras and recorders.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"rosettacam/config"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "rosetta:", err)
		os.Exit(1)
	}
}

const configEnv = "ROSETTA_CAM_CONFIG"

func run(ctx context.Context, args []string, out io.Writer) error {
	const usage = `usage: rosetta simulate [-out NEW_DIRECTORY]
       rosetta run [-out NEW_DIRECTORY]
       rosetta validate

Set ROSETTA_CAM_CONFIG to the path of a YAML file for run or validate.
simulate uses this file when set, otherwise it runs the built-in demo.`
	path, configured := os.LookupEnv(configEnv)
	if len(args) == 0 {
		if !configured {
			return errors.New(usage)
		}
		args = []string{"run"}
	}
	cmd := args[0]
	switch cmd {
	case "-h", "--help":
		fmt.Fprintln(out, usage)
		return nil
	case "simulate", "run", "validate":
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprintln(out, usage); fs.PrintDefaults() }
	var dir string
	if cmd != "validate" {
		fs.StringVar(&dir, "out", "", "save MJPEG video and JSONL timelines in a new directory")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}
	if !configured && cmd == "simulate" {
		return simulate(ctx, out, dir)
	}
	if path == "" {
		return fmt.Errorf("set %s to a YAML configuration file", configEnv)
	}
	plan, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("%s: %w", configEnv, err)
	}
	fmt.Fprintf(out, "Validated %s (%d cameras, %d recorders)\n", path, len(plan.Config.Cameras), len(plan.Config.Recorders))
	if cmd == "validate" {
		return nil
	}
	return runPlan(ctx, out, plan, dir)
}
