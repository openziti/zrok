package portalscenario

// the migration the scenario applies: testdata/v2.0.12.Caddyfile is a share owner's portal as it worked with zrok
// v2.0.12, and testdata/migrated.Caddyfile is that file after the upgrade steps in etc/caddy/README.md. the scenario
// runs the first on the release binary and the second on the candidate. TestMigrationFollowsTheGuidance holds the
// migrated file to the published guidance, so that the scenario cannot pass on a change the guidance does not make:
// read as directives, without comments or blank lines, the migrated file keeps every directive of the former in order,
// contains the sample authentication_portal.Caddyfile in order, and adds nothing but the sample's directives and the
// README's line for the former session cookie, which stands right after each 'import zrok_https'.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	formerFile   = "testdata/v2.0.12.Caddyfile"
	migratedFile = "testdata/migrated.Caddyfile"
	sampleFile   = "../../etc/caddy/authentication_portal.Caddyfile"
	readmeFile   = "../../etc/caddy/README.md"

	// the sample's stand-ins, which the scenario replaces in both files
	sampleHost     = "share.example.com"
	sampleUpstream = "127.0.0.1:3000"
)

// portalVariables are the environment variables the scenario sets for each share worker, and the Caddyfiles read
var portalVariables = []string{
	"ZROK_PORTAL_KEY", "ZROK_PORTAL_USERS", "ZROK_PORTAL_PASSWORD", "ZROK_PORTAL_GUEST_PASSWORD",
	"ZROK_PORTAL_OIDC_ISSUER", "ZROK_PORTAL_OIDC_CLIENT_ID", "ZROK_PORTAL_OIDC_CLIENT_SECRET", "ZROK_PORTAL_OIDC_PERMITTED",
	"ZROK_PORTAL_SAML_METADATA", "ZROK_PORTAL_SAML_CERT", "ZROK_PORTAL_SAML_LOGIN_URL", "ZROK_PORTAL_SAML_PERMITTED",
}

// directives returns the lines of a Caddyfile that are neither blank nor comments, trimmed
func directives(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// subsequence reports the first line of want that does not appear in have, in order, or "" when all do
func subsequence(want, have []string) string {
	i := 0
	for _, w := range want {
		for i < len(have) && have[i] != w {
			i++
		}
		if i == len(have) {
			return w
		}
		i++
	}
	return ""
}

// formerCookieLine returns the line the README's upgrade notes give for the former session cookie
func formerCookieLine(t *testing.T) string {
	t.Helper()
	f, err := os.Open(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var found []string
	inBlock := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "```") {
			inBlock = !inBlock
			continue
		}
		if inBlock && strings.HasPrefix(line, "request_header Cookie ") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("'%v' gives %d lines for the former session cookie, not 1", readmeFile, len(found))
	}
	return found[0]
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestMigrationFollowsTheGuidance(t *testing.T) {
	former, migrated, sample := directives(read(t, formerFile)), directives(read(t, migratedFile)), directives(read(t, sampleFile))
	cookie := formerCookieLine(t)

	if missing := subsequence(former, migrated); missing != "" {
		t.Errorf("the migration drops or moves the former directive '%v'", missing)
	}
	if missing := subsequence(sample, migrated); missing != "" {
		t.Errorf("the migrated file does not follow the sample: '%v' is missing or out of order", missing)
	}
	for _, line := range migrated {
		if !slices.Contains(former, line) && !slices.Contains(sample, line) && line != cookie {
			t.Errorf("the migration adds '%v', which neither the sample nor the README's upgrade notes give", line)
		}
	}
	// the README: "Add this line beside the zrok_https directives in both places"
	var beside int
	for i, line := range migrated {
		if line == cookie {
			if i == 0 || migrated[i-1] != "import zrok_https" {
				t.Errorf("the line for the former session cookie does not follow 'import zrok_https'")
			}
			beside++
		}
	}
	if imports := strings.Count(strings.Join(migrated, "\n"), "import zrok_https"); beside != 2 || imports != 2 {
		t.Errorf("the migrated file imports zrok_https %d times, with the line for the former cookie beside it %d times, not twice each", imports, beside)
	}

	// the former file is from before the guidance: it has none of what the upgrade adds
	for _, added := range []string{"import zrok_https", "import zrok_visitor_address", cookie} {
		if slices.Contains(former, added) {
			t.Errorf("the former file already has '%v'", added)
		}
	}
	for _, line := range former {
		if strings.HasPrefix(line, "trust login redirect uri") || strings.HasPrefix(line, "vars trusted_proxy") {
			t.Errorf("the former file already has '%v', which caddy-security v1.1.31 does not need", line)
		}
	}
	// the scenario's substitutions find their stand-ins in both files
	for _, path := range []string{formerFile, migratedFile} {
		text := read(t, path)
		if !strings.Contains(text, sampleUpstream) || !strings.Contains(text, "acs_url https://"+sampleHost+"/") {
			t.Errorf("'%v' has no '%v' or no acs_url on '%v' for the scenario to replace", path, sampleUpstream, sampleHost)
		}
	}
}

// render makes a Caddyfile of the scenario's from one of the testdata files: the sample's host becomes the share's
// host as visitors reach it, port included, and its upstream the scenario's service
func render(text, visitorHost, upstream string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, sampleHost, visitorHost), sampleUpstream, upstream)
}

func TestRenderReplacesOnlyTheStandIns(t *testing.T) {
	text := render(read(t, migratedFile), "portal1.zrok.example.test:8443", "127.0.0.1:45678")
	for _, want := range []string{
		"trust login redirect uri domain exact portal1.zrok.example.test:8443 path prefix /",
		"acs_url https://portal1.zrok.example.test:8443/auth/saml/corporate",
		"reverse_proxy 127.0.0.1:45678",
		"bind {{ .ZrokBindAddress }}",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the rendered file has no '%v'", want)
		}
	}
	if strings.Contains(text, sampleHost) || strings.Contains(text, sampleUpstream) {
		t.Error("the rendered file still has a stand-in")
	}
	// every variable the files read is one the scenario sets for the share
	for _, path := range []string{formerFile, migratedFile} {
		for _, m := range regexp.MustCompile(`\{\$([A-Z0-9_]+)\}`).FindAllStringSubmatch(read(t, path), -1) {
			if !slices.Contains(portalVariables, m[1]) {
				t.Errorf("'%v' reads '%v', which the scenario does not set", filepath.Base(path), m[1])
			}
		}
	}
}

// diffLines is a line diff of two texts, for the report: '-' for a line only in a, '+' for one only in b, by longest
// common subsequence
func diffLines(a, b string) []string {
	x, y := strings.Split(strings.TrimRight(a, "\n"), "\n"), strings.Split(strings.TrimRight(b, "\n"), "\n")
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			i, j = i+1, j+1
		case j < len(y) && (i == len(x) || lcs[i][j+1] >= lcs[i+1][j]):
			out = append(out, fmt.Sprintf("+ %s", y[j]))
			j++
		default:
			out = append(out, fmt.Sprintf("- %s", x[i]))
			i++
		}
	}
	return out
}
