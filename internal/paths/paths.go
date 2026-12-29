// Package paths resolves default state and configuration directories for quark-migrator.
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

const appName = "quark-migrator"

// DefaultStateDir returns the per-user directory used to store migration manifests and reports.
func DefaultStateDir() (string, error) {
	return stateDirForOS(runtime.GOOS, os.Getenv, os.UserHomeDir, os.UserConfigDir)
}

func stateDirForOS(
	goos string,
	getenv func(string) string,
	userHomeDir func() (string, error),
	userConfigDir func() (string, error),
) (string, error) {
	switch goos {
	case "darwin", "windows":
		cfg, err := userConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(cfg, appName), nil
	default:
		if xdg := getenv("XDG_STATE_HOME"); xdg != "" {
			return filepath.Join(xdg, appName), nil
		}
		home, err := userHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "state", appName), nil
	}
}

// DefaultConfigDir returns the per-user directory used to store credentials and TLS pins.
func DefaultConfigDir() (string, error) {
	cfg, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cfg, appName), nil
}
