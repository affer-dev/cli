// Package paths resolves project roots and XDG config/data directories.
package paths

import (
	"net"
	"os"
	"path/filepath"
	"strings"
)

// GlobalConfigDir returns $XDG_CONFIG_HOME/affer, falling back to ~/.config/affer.
func GlobalConfigDir() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "affer")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".affer"
	}
	return filepath.Join(home, ".config", "affer")
}

// GlobalConfigPath is the global affer.json path.
func GlobalConfigPath() string { return filepath.Join(GlobalConfigDir(), "affer.json") }

// AuthPath is the auth.json path.
func AuthPath() string { return filepath.Join(GlobalConfigDir(), "auth.json") }

// ServerTokenPath is the local server bearer token path.
func ServerTokenPath() string { return filepath.Join(GlobalConfigDir(), "server-token") }

// GlobalHarnessDir returns ~/.config/affer/harness (respecting XDG_CONFIG_HOME).
func GlobalHarnessDir() string { return filepath.Join(GlobalConfigDir(), "harness") }

// ProjectHarnessDir returns <root>/.affer/harness.
func ProjectHarnessDir(root string) string {
	if strings.TrimSpace(root) == "" {
		return filepath.Join(".affer", "harness")
	}
	return filepath.Join(root, ".affer", "harness")
}

// GlobalEvalDir returns ~/.config/affer/harness/evals.
func GlobalEvalDir() string { return filepath.Join(GlobalHarnessDir(), "evals") }

// ProjectEvalDir returns <root>/.affer/harness/evals.
func ProjectEvalDir(root string) string { return filepath.Join(ProjectHarnessDir(root), "evals") }

func dataSubdirFile(dataDir, sub, filename string) string {
	if dataDir == "" {
		dataDir = DataDir()
	}
	dir := filepath.Join(dataDir, sub)
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, filename)
}

// TelemetryEventsPath returns <dataDir>/telemetry/events.jsonl, creating the parent directory.
func TelemetryEventsPath(dataDir string) string {
	return dataSubdirFile(dataDir, "telemetry", "events.jsonl")
}

// TelemetryInstallIDPath returns <dataDir>/telemetry/install-id, creating the parent directory.
func TelemetryInstallIDPath(dataDir string) string {
	return dataSubdirFile(dataDir, "telemetry", "install-id")
}

// DataDir returns the effective data directory: $AFFER_DATA_DIR wins,
// then $XDG_DATA_HOME/affer, then ~/.local/share/affer.
func DataDir() string {
	if v := os.Getenv("AFFER_DATA_DIR"); v != "" {
		return v
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "affer")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".local", "share", "affer")
	}
	return filepath.Join(home, ".local", "share", "affer")
}

// DefaultDBPath returns <dataDir>/state.db, creating the directory.
func DefaultDBPath(dataDir string) string {
	if dataDir == "" {
		dataDir = DataDir()
	}
	_ = os.MkdirAll(dataDir, 0o755)
	return filepath.Join(dataDir, "state.db")
}

// FindProjectRoot walks up from start until a .git or package.json
// marker is found; falls back to the resolved start directory.
func FindProjectRoot(start string) string {
	if start == "" {
		start = "."
	}
	orig, err := filepath.Abs(start)
	if err != nil {
		return filepath.Clean(start)
	}
	tempRoot := filepath.Clean(os.TempDir())
	dir := orig
	for {
		if dir == tempRoot && orig != tempRoot {
			return orig
		}
		for _, marker := range []string{".git", "package.json"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return orig
		}
		dir = parent
	}
}

// FindProjectConfig returns the nearest affer.json walking up from start,
// stopping at any .git/package.json project root boundary or os.TempDir(),
// or "" when none exists.
func FindProjectConfig(start string) string {
	if start == "" {
		start = "."
	}
	orig, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	tempRoot := filepath.Clean(os.TempDir())
	dir := orig
	for {
		if dir == tempRoot && orig != tempRoot {
			return ""
		}
		p := filepath.Join(dir, "affer.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		for _, marker := range []string{".git", "package.json"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return ""
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// IsLocalHost reports whether host is a local endpoint (no API key required).
func IsLocalHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if bare, _, err := net.SplitHostPort(h); err == nil {
		h = bare
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate()
	}
	return !strings.Contains(h, ".") && !strings.Contains(h, ":")
}
