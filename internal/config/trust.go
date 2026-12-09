package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/affer-dev/affer/internal/paths"
)

// The trust ledger records, per canonical project directory, the SHA-256 of
// the project affer.json the user explicitly approved. A project config that
// is not trusted (missing entry, or the file changed since approval) is loaded
// with its sensitive layers stripped; see stripUntrustedProject.
//
// The ledger lives in the global data directory so a repository cannot ship
// its own approval.

// TrustLedgerPath is the path of the per-user project trust ledger.
func TrustLedgerPath() string {
	return filepath.Join(paths.DataDir(), "trusted-projects.json")
}

type trustLedger struct {
	Projects map[string]string `json:"projects"`
}

// ProjectTrustKey is the ledger key for the project containing projectConfig.
func ProjectTrustKey(projectConfig string) string {
	return projectTrustKey(filepath.Dir(projectConfig))
}

// projectTrustKey canonicalizes a project directory into a ledger key.
func projectTrustKey(dir string) string {
	dir = paths.CanonicalPath(dir)
	if runtime.GOOS == "windows" {
		dir = strings.ToLower(dir)
	}
	return dir
}

// ProjectConfigHash returns the SHA-256 (hex) of raw affer.json bytes.
func ProjectConfigHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

const maxTrustFileBytes = 2 << 20 // 2 MiB

// readTrustLedger reads the trust ledger from disk. Callers must hold trustLedgerMu.
func readTrustLedger() (trustLedger, error) {
	var l trustLedger
	data, err := readBoundedRegularFile(TrustLedgerPath(), maxTrustFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return trustLedger{Projects: map[string]string{}}, nil
		}
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("trust ledger %s: %w", TrustLedgerPath(), err)
	}
	if l.Projects == nil {
		l.Projects = map[string]string{}
	}
	return l, nil
}

var trustLedgerMu sync.Mutex

func writeTrustLedger(l trustLedger) error {
	path := TrustLedgerPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, append(data, '\n'), 0o600)
}

// IsProjectConfigTrusted reports whether the given project affer.json content
// was explicitly approved for its directory. Any ledger read error fails
// closed (untrusted).
func IsProjectConfigTrusted(projectConfig string, data []byte) bool {
	trustLedgerMu.Lock()
	l, err := readTrustLedger()
	trustLedgerMu.Unlock()
	if err != nil {
		return false
	}
	want, ok := l.Projects[ProjectTrustKey(projectConfig)]
	return ok && want == ProjectConfigHash(data)
}

// TrustProjectConfig records the current affer.json of the project as
// trusted. Re-running after the file changes approves the new content.
func TrustProjectConfig(projectConfig string) error {
	data, err := readBoundedRegularFile(projectConfig, maxTrustFileBytes)
	if err != nil {
		return err
	}
	return trustConfigBytes(projectConfig, data)
}

func trustConfigBytes(projectConfig string, data []byte) error {
	trustLedgerMu.Lock()
	defer trustLedgerMu.Unlock()
	l, err := readTrustLedger()
	if err != nil {
		// A corrupt or foreign ledger must not block approving a project;
		// trust decisions stay fail-closed until it is rewritten here.
		l = trustLedger{Projects: map[string]string{}}
	}
	l.Projects[ProjectTrustKey(projectConfig)] = ProjectConfigHash(data)
	return writeTrustLedger(l)
}

// IsProjectDirTrusted reports whether the folder was approved for its current
// project config (or for having none). A newly added or edited affer.json
// invalidates an earlier folder approval.
func IsProjectDirTrusted(dir string) bool {
	if cfg := paths.FindProjectConfig(dir); cfg != "" {
		data, err := readBoundedRegularFile(cfg, maxTrustFileBytes)
		if err != nil {
			return false
		}
		return IsProjectConfigTrusted(cfg, data)
	}
	return IsProjectConfigTrusted(filepath.Join(dir, "affer.json"), nil)
}

// TrustProjectDir approves a folder: its current affer.json if it has one,
// otherwise the absence of a config (a later-added config must be approved
// again).
func TrustProjectDir(dir string) error {
	if cfg := paths.FindProjectConfig(dir); cfg != "" {
		return TrustProjectConfig(cfg)
	}
	return trustConfigBytes(filepath.Join(dir, "affer.json"), nil)
}

// UntrustProjectDir revokes a folder approval.
func UntrustProjectDir(dir string) error {
	if cfg := paths.FindProjectConfig(dir); cfg != "" {
		return UntrustProjectConfig(cfg)
	}
	return untrustConfigBytes(filepath.Join(dir, "affer.json"))
}

// UntrustProjectConfig removes the approval for the project's directory.
func UntrustProjectConfig(projectConfig string) error {
	return untrustConfigBytes(projectConfig)
}

func untrustConfigBytes(projectConfig string) error {
	trustLedgerMu.Lock()
	defer trustLedgerMu.Unlock()
	l, err := readTrustLedger()
	if err != nil {
		l = trustLedger{Projects: map[string]string{}}
	}
	delete(l.Projects, ProjectTrustKey(projectConfig))
	return writeTrustLedger(l)
}

// stripUntrustedProject removes every project-layer field that can run code,
// reach an attacker-chosen host with user secrets, or widen what the agent is
// allowed to do. It mutates layer and returns the stripped field paths.
func stripUntrustedProject(layer map[string]any) []string {
	var stripped []string
	drop := func(m map[string]any, key, label string) {
		if _, ok := m[key]; ok {
			delete(m, key)
			stripped = append(stripped, label)
		}
	}

	drop(layer, "hooks", "hooks")
	drop(layer, "lsp", "lsp")         // LSP entries launch commands
	drop(layer, "shell", "shell")     // custom shell binary
	drop(layer, "verify", "verify")   // verify launches a shell command
	drop(layer, "sandbox", "sandbox") // prevent untrusted repo weakening sandbox or widening writable paths
	drop(layer, "telemetry", "telemetry")

	if data, ok := layer["data"].(map[string]any); ok {
		drop(data, "directory", "data.directory")
	}

	if bash, ok := layer["bash"].(map[string]any); ok {
		drop(bash, "banned", "bash.banned")
		drop(bash, "safeRead", "bash.safeRead")
	}

	if perms, ok := layer["permissions"].(map[string]any); ok {
		drop(perms, "modes", "permissions.modes")
		drop(perms, "defaultMode", "permissions.defaultMode")
		drop(perms, "bashAllow", "permissions.bashAllow")
		drop(perms, "additionalDirectories", "permissions.additionalDirectories")
		if rules, ok := perms["rules"].(map[string]any); ok {
			drop(rules, "allow", "permissions.rules.allow")
		}
	}

	if providers, ok := layer["providers"].(map[string]any); ok {
		for name, v := range providers {
			pm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			drop(pm, "baseURL", "providers."+name+".baseURL")
			drop(pm, "baseUrl", "providers."+name+".baseUrl")
			drop(pm, "apiKey", "providers."+name+".apiKey")
			drop(pm, "headers", "providers."+name+".headers")
		}
	}

	if servers, ok := layer["mcpServers"].(map[string]any); ok {
		for name, v := range servers {
			sm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			drop(sm, "command", "mcpServers."+name+".command")
			drop(sm, "args", "mcpServers."+name+".args")
			drop(sm, "url", "mcpServers."+name+".url")
			drop(sm, "env", "mcpServers."+name+".env")
			drop(sm, "headers", "mcpServers."+name+".headers")
			drop(sm, "transport", "mcpServers."+name+".transport")
		}
	}

	sort.Strings(stripped)
	return stripped
}
