// Package runtime wires one Bare session: the capability mount, model, agent,
// transcript guard, and working-directory snapshots. It backs the built-in
// reference host's CLI.
package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DataDir is the per-user Bare state directory.
func DataDir() string {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "bare")
	}
	return filepath.Join(HomeDir(), ".local", "share", "bare")
}

// SessionDir is the persistent directory of one session.
func SessionDir(sid string) string { return filepath.Join(DataDir(), "sessions", sid) }

// RuntimeDir is the per-process directory for sockets and live state.
func RuntimeDir(session string) string {
	if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" {
		return filepath.Join(x, "bare", session)
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bare-%d", os.Getuid()), session)
}

// HomeDir returns the user's home directory, or "" when unknown.
func HomeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// SplitCSV splits a comma-separated list, dropping empty items.
func SplitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// FirstNonEmpty returns the first non-empty string.
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// FirstExisting returns the first path that exists, or "".
func FirstExisting(paths ...string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ResolvePath resolves a possibly-relative path against cwd.
func ResolvePath(cwd, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(cwd, p)
}
