// Command rosetta runs the proxy and provisions camera adapters.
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
	const usage = `usage: rosetta simulate [-config FILE] [-out NEW_DIRECTORY]
       rosetta run [-config FILE] [-out NEW_DIRECTORY]
       rosetta validate [-config FILE]
       rosetta pair ADAPTER ACCOUNT

Set ROSETTA_CAM_CONFIG to the path of a YAML file for run, validate or pair.
For run, simulate and validate, -config overrides ROSETTA_CAM_CONFIG.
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
	case "pair":
		if len(args) != 3 {
			return errors.New(usage)
		}
		if path == "" {
			return fmt.Errorf("set %s to a YAML configuration file", configEnv)
		}
		plan, err := config.Load(path)
		if err != nil {
			return fmt.Errorf("%s: %w", configEnv, err)
		}
		account, ok := plan.Pairers[args[1]][args[2]]
		if !ok {
			return errors.New("unknown adapter or account")
		}
		return account.Pair(ctx, out)
	case "simulate", "run", "validate":
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprintln(out, usage); fs.PrintDefaults() }
	source := configEnv
	fs.Func("config", "path to a YAML configuration file", func(value string) error {
		if value == "" {
			return errors.New("empty configuration path")
		}
		path, configured, source = value, true, "-config"
		return nil
	})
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
		return fmt.Errorf("%s: %w", source, err)
	}
	fmt.Fprintf(out, "Validated %s (%d cameras, %d recorders)\n", path, len(plan.Config.Cameras), len(plan.Config.Recorders))
	if cmd == "validate" {
		return nil
	}
	return runPlan(ctx, out, plan, dir)
}
