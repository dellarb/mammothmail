// Package notices_test pins THIRD_PARTY_NOTICES.md (shipped in the runtime
// image) to go.mod: every module the build links must have a notices heading
// naming the exact go.mod version, so a dependency bump cannot silently
// strand the licence file on the previous version. Notices may carry extra
// headings for module-graph-only dependencies (e.g. test-only yaml and the
// go-milter primitives go-msgauth's graph references); those are allowed
// because they are not linked modules this test can enumerate from go.mod.
package notices_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

var headingLine = regexp.MustCompile(`^## (\S+) (v\S+)`)

// repoFile reads a file at the repository root (tests/unit/notices -> root).
func repoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../../" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func goModModules(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	inRequire := false
	for _, line := range strings.Split(repoFile(t, "go.mod"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "require ("):
			inRequire = true
		case inRequire && line == ")":
			inRequire = false
		case inRequire && line != "":
			fields := strings.Fields(line)
			if len(fields) >= 2 && strings.HasPrefix(fields[1], "v") {
				out[fields[0]] = fields[1]
			}
		case strings.HasPrefix(line, "require "):
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no modules parsed from go.mod")
	}
	return out
}

func noticesHeadings(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(repoFile(t, "THIRD_PARTY_NOTICES.md"), "\n") {
		m := headingLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		out[m[1]] = m[2]
	}
	if len(out) == 0 {
		t.Fatal("no module headings parsed from THIRD_PARTY_NOTICES.md")
	}
	return out
}

func TestNoticesCoverEveryGoModModuleAtExactVersion(t *testing.T) {
	t.Parallel()
	modules := goModModules(t)
	headings := noticesHeadings(t)
	for mod, version := range modules {
		got, ok := headings[mod]
		if !ok {
			t.Errorf("%s %s is linked (go.mod) but has no THIRD_PARTY_NOTICES.md heading", mod, version)
			continue
		}
		if got != version {
			t.Errorf("%s: notices heading says %s, go.mod says %s (refresh THIRD_PARTY_NOTICES.md)", mod, got, version)
		}
	}
}
