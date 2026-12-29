// Command quark-migrator moves a Google Takeout export into a Quark personal cloud.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"github.com/autobutler-org/quark-migrator/internal/add"
	"github.com/autobutler-org/quark-migrator/internal/layout"
	"github.com/autobutler-org/quark-migrator/internal/manifest"
	"github.com/autobutler-org/quark-migrator/internal/paths"
	"github.com/autobutler-org/quark-migrator/internal/quark"
	"github.com/autobutler-org/quark-migrator/internal/status"
)

type command struct {
	name    string
	summary string
	run     func(args []string, stdout, stderr io.Writer) error
}

func commands() []command {
	return []command{
		{name: "login", summary: "authenticate against a Quark and pin its TLS certificate", run: runLogin},
		{name: "add", summary: "read Takeout zip central directories into the manifest", run: runAdd},
		{name: "run", summary: "upload pending entries from the manifest into Quark", run: stubCommand("run")},
		{name: "status", summary: "show migration progress from the manifest", run: runStatus},
		{name: "verify", summary: "verify landed files in Quark and list parts safe to delete", run: stubCommand("verify")},
	}
}

func runLogin(args []string, stdout, stderr io.Writer) error {
	defaultState, err := paths.DefaultStateDir()
	if err != nil {
		return fmt.Errorf("resolve default state dir: %w", err)
	}
	defaultCfg, err := paths.DefaultConfigDir()
	if err != nil {
		return fmt.Errorf("resolve default config dir: %w", err)
	}

	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	_ = fs.String("state-dir", defaultState, "directory for the migration manifest and reports")
	configDir := fs.String("config-dir", defaultCfg, "directory for credentials and TLS pin")
	host := fs.String("host", "", "Quark base URL (e.g. https://quark.local)")
	username := fs.String("u", "", "Quark username")
	repin := fs.Bool("repin", false, "replace any previously pinned TLS certificate fingerprint")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*host) == "" {
		return errors.New("login requires --host (e.g. quark-migrator login --host https://quark.local -u alice)")
	}

	var existingPin string
	if !*repin {
		if prev, err := quark.LoadCredentials(*configDir); err == nil && strings.EqualFold(prev.Host, strings.TrimRight(*host, "/")) {
			existingPin = prev.CertSHA256
		}
	}

	user := strings.TrimSpace(*username)
	if user == "" {
		_, _ = fmt.Fprint(stderr, "Username: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read username: %w", err)
		}
		user = strings.TrimSpace(line)
	}
	if user == "" {
		return errors.New("username is required")
	}

	_, _ = fmt.Fprint(stderr, "Password: ")
	pwBytes, err := readPassword()
	_, _ = fmt.Fprintln(stderr)
	if err != nil {
		return fmt.Errorf("read password: %w", err)
	}
	password := strings.TrimRight(string(pwBytes), "\r\n")

	pinnedFP := existingPin
	client := quark.NewClient(*host, "", existingPin, func(fp string) (bool, error) {
		_, _ = fmt.Fprintf(stderr, "Server TLS SHA-256 fingerprint: %s\nTrust and pin this certificate? [y/N]: ", quark.FormatFingerprint(fp))
		ans, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans == "y" || ans == "yes" {
			pinnedFP = fp
			return true, nil
		}
		return false, nil
	})

	ctx := context.Background()
	salt, err := client.FetchSalt(ctx, user)
	if err != nil {
		return fmt.Errorf("fetch auth salt: %w", err)
	}
	authKey, err := quark.DeriveAuthKey(password, salt)
	if err != nil {
		return fmt.Errorf("derive auth key: %w", err)
	}
	token, err := client.Login(ctx, user, authKey)
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}

	creds := quark.Credentials{
		Host:       strings.TrimRight(*host, "/"),
		Username:   user,
		Token:      token,
		CertSHA256: pinnedFP,
	}
	if err := quark.SaveCredentials(*configDir, creds); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Logged in to %s as %s.\n", creds.Host, user)
	return nil
}

func runAdd(args []string, stdout, stderr io.Writer) error {
	defaultState, err := paths.DefaultStateDir()
	if err != nil {
		return fmt.Errorf("resolve default state dir: %w", err)
	}
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", defaultState, "directory for the migration manifest and reports")
	driveTo := fs.String("drive-to", layout.DefaultDriveTo, "Quark destination folder for Takeout/Drive")
	filesystem := fs.String("filesystem", "", "target drive filesystem (e.g. ext4, exfat, vfat, ntfs)")
	verbose := fs.Bool("verbose", false, "include individual file paths in summary output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	partPaths := fs.Args()
	if len(partPaths) == 0 {
		return errors.New("add requires at least one Takeout zip path (e.g. quark-migrator add takeout-*.zip)")
	}

	ctx := context.Background()
	db, err := manifest.Open(ctx, filepath.Join(*stateDir, "manifest.db"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	sum, err := add.Files(ctx, db, partPaths, add.Options{
		DriveTo:    *driveTo,
		Filesystem: *filesystem,
		Verbose:    *verbose,
	})
	if err != nil {
		return err
	}
	add.WriteSummary(stdout, sum, *verbose)
	return nil
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	defaultState, err := paths.DefaultStateDir()
	if err != nil {
		return fmt.Errorf("resolve default state dir: %w", err)
	}
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", defaultState, "directory for the migration manifest and reports")
	asJSON := fs.Bool("json", false, "emit status as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx := context.Background()
	db, err := manifest.Open(ctx, filepath.Join(*stateDir, "manifest.db"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	rep, err := status.Build(ctx, db, *stateDir)
	if err != nil {
		return err
	}
	if *asJSON {
		return status.WriteJSON(stdout, rep)
	}
	status.WriteText(stdout, rep)
	return nil
}

func readPassword() ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		return term.ReadPassword(fd)
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return []byte(line), nil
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
