package paths

import (
	"path/filepath"
	"testing"
)

func TestStateDirForOS(t *testing.T) {
	t.Parallel()

	home := func() (string, error) { return "/home/alice", nil }
	cfgDarwin := func() (string, error) { return "/Users/alice/Library/Application Support", nil }
	cfgWin := func() (string, error) { return `C:\Users\alice\AppData\Roaming`, nil }

	cases := []struct {
		name string
		goos string
		xdg  string
		cfg  func() (string, error)
		want string
	}{
		{
			name: "linux default",
			goos: "linux",
			cfg:  cfgDarwin,
			want: filepath.Join("/home/alice", ".local", "state", "quark-migrator"),
		},
		{
			name: "linux XDG_STATE_HOME",
			goos: "linux",
			xdg:  "/var/state",
			cfg:  cfgDarwin,
			want: filepath.Join("/var/state", "quark-migrator"),
		},
		{
			name: "darwin",
			goos: "darwin",
			cfg:  cfgDarwin,
			want: filepath.Join("/Users/alice/Library/Application Support", "quark-migrator"),
		},
		{
			name: "windows",
			goos: "windows",
			cfg:  cfgWin,
			want: filepath.Join(`C:\Users\alice\AppData\Roaming`, "quark-migrator"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := stateDirForOS(tc.goos, func(string) string { return tc.xdg }, home, tc.cfg)
			if err != nil {
				t.Fatalf("stateDirForOS returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
