package lab_test

// This file has no build tag, unlike the phase files: it only parses them,
// so plain `go test ./e2e/lab/...` runs it without the lab.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/jeefy/booty/pkg/platform"
)

// TestZFSK0sMatchesPlatform pins zfsK0s, the kubectl that phases 3-5 run on
// node1 through a shell, to the k0s that `bootyctl up` installs on the lab's
// Bluefin Server nodes: /usr is read-only there, so it is pkg/platform's
// VarLib layout, as labenv's remoteK0s is. zfsK0s lives in a lab-tagged
// file, so this test reads its value from the source.
func TestZFSK0sMatchesPlatform(t *testing.T) {
	const file, name = "phase3_zfs_test.go", "zfsK0s"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			for i, id := range vs.Names {
				if id.Name != name {
					continue
				}
				var lit *ast.BasicLit
				if i < len(vs.Values) {
					lit, _ = vs.Values[i].(*ast.BasicLit)
				}
				if lit == nil || lit.Kind != token.STRING {
					t.Fatalf("%s: %s is not a string literal", fset.Position(id.Pos()), name)
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("%s: %s: %v", fset.Position(id.Pos()), name, err)
				}
				got = append(got, v)
			}
		}
	}
	if len(got) != 1 {
		t.Fatalf("%s declares const %s %d times, want once", file, name, len(got))
	}
	if want := platform.VarLib.K0sBin() + " kubectl"; got[0] != want {
		t.Errorf("%s = %q, want %q (platform.VarLib.K0sBin() kubectl)", name, got[0], want)
	}
}
