// Command quark-migrator moves a Google Takeout export into a Quark personal cloud.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/autobutler-org/quark-migrator/internal/paths"
)

type command struct {
	name    string
	summary string
	run     func(args []string, stdout, stderr io.Writer) error
}

func commands() []command {
	return []command{
		{name: "login", summary: "authenticate against a Quark and pin its TLS certificate", run: stubCommand("login")},
		{name: "add", summary: "read Takeout zip central directories into the manifest", run: stubCommand("add")},
		{name: "run", summary: "upload pending entries from the manifest into Quark", run: stubCommand("run")},
		{name: "status", summary: "show migration progress from the manifest", run: stubCommand("status")},
		{name: "verify", summary: "verify landed files in Quark and list parts safe to delete", run: stubCommand("verify")},
	}
}

func stubCommand(name string) func(args []string, stdout, stderr io.Writer) error {
	return func(args []string, _, stderr io.Writer) error {
		defaultState, err := paths.DefaultStateDir()
		if err != nil {
			return fmt.Errorf("resolve default state dir: %w", err)
		}
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(stderr)
		_ = fs.String("state-dir", defaultState, "directory for the migration manifest and reports")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return fmt.Errorf("%s: not implemented", name)
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: quark-migrator <command> [flags]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Move a Google Takeout export into a Quark personal cloud.")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Commands:")
	for _, cmd := range commands() {
		_, _ = fmt.Fprintf(w, "  %-8s %s\n", cmd.name, cmd.summary)
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Run 'quark-migrator <command> -h' for command flags.")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return 0
	}

	for _, cmd := range commands() {
		if cmd.name == args[0] {
			err := cmd.run(args[1:], stdout, stderr)
			if err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				_, _ = fmt.Fprintf(stderr, "quark-migrator: %v\n", err)
				return 1
			}
			return 0
		}
	}

	_, _ = fmt.Fprintf(stderr, "quark-migrator: unknown command %q\n\n", args[0])
	printUsage(stderr)
	return 2
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
