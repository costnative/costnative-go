package costnative_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// readmeName is a Go name the README gives the reader: a backticked method, type or field, `Name`,
// `Type.Field` or `Name(err)`, or a name a code block takes from the package or the client.
var readmeName = regexp.MustCompile("`(?:\\[\\])?([A-Z][A-Za-z0-9]*[a-z][A-Za-z0-9]*(?:\\.[A-Z][A-Za-z0-9]*)?)(?:\\([^`]*\\))?`|\\b(?:costnative|client)\\.([A-Z][A-Za-z0-9]*)")

// TestReadmeNamesOnlyWhatThePackageExports fails when the README names a method, type or field the
// costnative package does not declare, so it cannot promise what the SDK lacks.
func TestReadmeNamesOnlyWhatThePackageExports(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}

	exported := exportedNames(t)
	functions := declared(t)
	names := readmeName.FindAllStringSubmatch(string(readme), -1)
	if len(names) < 50 {
		t.Fatalf("found %d names in the README, want at least 50: the scan no longer reads them", len(names))
	}
	for _, match := range names {
		// A method called with the error alone does not compile, and its name is exported all the same.
		if strings.HasSuffix(match[0], "(err)`") && !slices.Contains(functions, match[1]) {
			t.Errorf("README.md calls %s, which is no function of the costnative package", match[0])
		}
		for part := range strings.SplitSeq(match[1]+match[2], ".") {
			if !exported[part] {
				t.Errorf("README.md names %s, which the costnative package does not declare", match[0])
			}
		}
	}
}

// exportedNames is every name in [declared], a type's members apart from it.
func exportedNames(t *testing.T) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, name := range declared(t) {
		for part := range strings.SplitSeq(name, ".") {
			names[part] = true
		}
	}
	return names
}
