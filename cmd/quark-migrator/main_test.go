package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestHelpListsAllCommands(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("got exit code %d, want 0 (stderr=%q)", code, stderr.String())
	}
	out := stdout.String()
	for _, name := range []string{"login", "add", "run", "status", "verify"} {
		if !strings.Contains(out, name) {
			t.Errorf("--help output missing command %q:\n%s", name, out)
		}
	}
}

func TestSubcommandsAcceptStateDirAndReturnNotImplemented(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"run", "status", "verify"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run([]string{name, "--state-dir", "/tmp/qm-test"}, &stdout, &stderr)
			if code != 1 {
				t.Fatalf("%s: got exit code %d, want 1", name, code)
			}
			want := name + ": not implemented"
			if !strings.Contains(stderr.String(), want) {
				t.Fatalf("%s: stderr %q does not contain %q", name, stderr.String(), want)
			}
		})
	}
}

func TestLoginRequiresHost(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"login", "--state-dir", "/tmp/qm-test"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("got exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "--host") {
		t.Fatalf("expected --host error, got %q", stderr.String())
	}
}

func TestAddRequiresParts(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"add", "--state-dir", "/tmp/qm-test"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("got exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "zip") {
		t.Fatalf("expected zip path error, got %q", stderr.String())
	}
}

func TestUnknownCommandReturnsExit2(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"bogus"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("got exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown command "bogus"`) {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}
