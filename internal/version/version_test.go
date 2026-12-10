package version

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

var semverRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

func TestVersionMatchesPackageJSON(t *testing.T) {
	data, err := os.ReadFile("../../package.json")
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	var pkg struct {
		Name    string            `json:"name"`
		Version string            `json:"version"`
		Bin     map[string]string `json:"bin"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		t.Fatalf("parse package.json: %v", err)
	}
	if !semverRe.MatchString(pkg.Version) {
		t.Fatalf("package.json version %q is not valid npm semver", pkg.Version)
	}
	if pkg.Version == Version {
		return
	}
	// Allow 2-part CLI shorthand like "0.1-beta" to map to valid 3-part npm semver "0.1.0-beta.0".
	cliCore, cliPre, _ := strings.Cut(Version, "-")
	pkgCore, pkgPre, _ := strings.Cut(pkg.Version, "-")
	if strings.Count(cliCore, ".") == 1 && strings.HasPrefix(pkgCore, cliCore+".") {
		if cliPre == "" && pkgPre == "" {
			return
		}
		if cliPre != "" && (pkgPre == cliPre || strings.HasPrefix(pkgPre, cliPre+".")) {
			return
		}
	}
	t.Fatalf("package.json version %q does not align with version.Version %q", pkg.Version, Version)
}
