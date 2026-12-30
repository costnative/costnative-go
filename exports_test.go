package costnative_test

import (
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// exportsLock holds the names programs are written against, one a line: a release only adds to them.
const exportsLock = "testdata/exports.txt"

var (
	writeExports = flag.Bool("write-exports", false, "record the names the package gained in "+exportsLock)
	acceptLoss   = flag.Bool("accept-breaking-exports", false, "with -write-exports, record the names it lost too")
)

const writeExportsCommand = "go test . -run TestExportsLock -args -write-exports"

// TestExportsLock fails on a name a program may use that is gone, and on a new one the lock does not
// hold yet, which a later release could otherwise take away unseen.
func TestExportsLock(t *testing.T) {
	now := declared(t)
	if len(now) < 1000 {
		t.Fatalf("found %d exported names, want at least 1000: the scan no longer reads them", len(now))
	}
	raw, err := os.ReadFile(exportsLock)
	if err != nil && !*writeExports {
		t.Fatal(err)
	}
	gone, added := exportChanges(strings.Fields(string(raw)), now)
	if !*acceptLoss {
		for _, name := range gone {
			t.Errorf("breaks programs written against the released package: %s is gone", name)
		}
	}
	if *writeExports && !t.Failed() {
		if err := os.WriteFile(exportsLock, []byte(strings.Join(now, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, name := range added {
		t.Errorf("%s is not in %s: run %s", name, exportsLock, writeExportsCommand)
	}
}

func TestExportChanges(t *testing.T) {
	locked := []string{"Budget", "Budget.Amount", "Client.GetBudget"}
	for name, test := range map[string]struct{ now, gone, added []string }{
		"the same":                       {locked, nil, nil},
		"a removed method":               {locked[:2], []string{"Client.GetBudget"}, nil},
		"a renamed field":                {[]string{"Budget", "Budget.Limit", "Client.GetBudget"}, []string{"Budget.Amount"}, []string{"Budget.Limit"}},
		"a field another type still has": {[]string{"Budget", "Client.GetBudget", "Report.Amount"}, []string{"Budget.Amount"}, []string{"Report.Amount"}},
		"an added type":                  {append([]string{"Anomaly"}, locked...), nil, []string{"Anomaly"}},
	} {
		if gone, added := exportChanges(locked, test.now); !slices.Equal(gone, test.gone) || !slices.Equal(added, test.added) {
			t.Errorf("%s: gone %q and added %q, want %q and %q", name, gone, added, test.gone, test.added)
		}
	}
}

func exportChanges(locked, now []string) (gone, added []string) {
	without := func(names, others []string) (left []string) {
		held := map[string]bool{}
		for _, name := range others {
			held[name] = true
		}
		for _, name := range names {
			if !held[name] {
				left = append(left, name)
			}
		}
		return left
	}
	return without(locked, now), without(now, locked)
}

// declared is every exported function, type, constant and variable of the package's non-test files,
// and each exported method and field as Type.Name, sorted.
func declared(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	add := func(owner string, ident *ast.Ident) {
		switch {
		case !ident.IsExported():
		case owner == "":
			names = append(names, ident.Name)
		case ast.IsExported(owner):
			names = append(names, owner+"."+ident.Name)
		}
	}
	members := func(owner string, fields *ast.FieldList) {
		for _, field := range fields.List {
			for _, name := range field.Names {
				add(owner, name)
			}
			if len(field.Names) == 0 {
				add(owner, typeName(field.Type))
			}
		}
	}
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			switch d := declaration.(type) {
			case *ast.FuncDecl:
				owner := ""
				if d.Recv != nil {
					owner = typeName(d.Recv.List[0].Type).Name
				}
				add(owner, d.Name)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range s.Names {
							add("", name)
						}
					case *ast.TypeSpec:
						add("", s.Name)
						switch shape := s.Type.(type) {
						case *ast.StructType:
							members(s.Name.Name, shape.Fields)
						case *ast.InterfaceType:
							members(s.Name.Name, shape.Methods)
						}
					}
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

// typeName is the name of the type a receiver or an embedded field is written with.
func typeName(expression ast.Expr) *ast.Ident {
	switch e := expression.(type) {
	case *ast.Ident:
		return e
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.SelectorExpr:
		return e.Sel
	case *ast.IndexExpr:
		return typeName(e.X)
	case *ast.IndexListExpr:
		return typeName(e.X)
	}
	return ast.NewIdent("_")
}
