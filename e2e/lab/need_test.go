package lab_test

// This file has no build tag, unlike the rest of the package: it only parses
// the phase files, so plain `go test ./e2e/lab/...` runs it without the lab.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNeedTargetsArePassed reads every phase<N>_*_test.go file and checks
// that each item named in a need(c, ...) call is set by some
// passed["<item>"] = true before that call in the same file. need skips its
// item when the target is not in passed, and items run in file order, so a
// target that nothing sets first skips that item on every run without
// failing anything: phase1/ui-alerts never ran for that reason until
// phase1/alertmanager-proxy recorded its pass.
//
// A string literal stands for itself and + joins its operands. Any other
// expression, such as m.Name, stands for any item id: need(c,
// m.Name+"-netboot") needs a passed key of the same shape, and need(c,
// "node1-provision") is satisfied by passed[m.Name+"-provision"]. A passed
// key with no literal part, such as passed[id], would satisfy every target,
// and a need target with no literal part cannot be checked, so both are
// errors.
func TestNeedTargetsArePassed(t *testing.T) {
	// wildcard is the pattern of an expression other than a string literal.
	const wildcard = "[a-z0-9-]+"
	names, err := filepath.Glob("phase[0-9]*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no phase<N>_*_test.go files in e2e/lab")
	}
	// idPattern returns the regexp of the item ids e can name and, when e is
	// made of string literals only, the id itself.
	var idPattern func(e ast.Expr) (re, id string, literal bool)
	idPattern = func(e ast.Expr) (string, string, bool) {
		switch e := e.(type) {
		case *ast.BasicLit:
			if s, err := strconv.Unquote(e.Value); e.Kind == token.STRING && err == nil {
				return regexp.QuoteMeta(s), s, true
			}
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				xre, xid, xlit := idPattern(e.X)
				yre, yid, ylit := idPattern(e.Y)
				return xre + yre, xid + yid, xlit && ylit
			}
		case *ast.ParenExpr:
			return idPattern(e.X)
		}
		return wildcard, "", false
	}
	// noLiteral reports whether a pattern from idPattern has no literal part.
	noLiteral := func(re string) bool { return strings.ReplaceAll(re, wildcard, "") == "" }
	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	// key is a passed key set to true: its id pattern and where it is set.
	type key struct {
		re  string
		pos token.Pos
	}
	// target is one argument of a need call after c.
	type target struct {
		e      ast.Expr
		call   token.Pos
		spread bool // the e... of need(c, e...)
	}
	targets := 0
	for _, name := range names {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		var keys []key // in file order
		var needs []target
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if n.Tok != token.ASSIGN || len(n.Lhs) != 1 || len(n.Rhs) != 1 || !isIdent(n.Rhs[0], "true") {
					break
				}
				if ix, ok := n.Lhs[0].(*ast.IndexExpr); ok && isIdent(ix.X, "passed") {
					re, _, _ := idPattern(ix.Index)
					if noLiteral(re) {
						t.Errorf("%s: passed[%s] = true: the key has no literal part, so it would satisfy every need target",
							fset.Position(ix.Index.Pos()), types.ExprString(ix.Index))
						break
					}
					keys = append(keys, key{re, n.Pos()})
				}
			case *ast.CallExpr:
				if isIdent(n.Fun, "need") && len(n.Args) > 1 {
					for i, e := range n.Args[1:] {
						needs = append(needs, target{e, n.Pos(), n.Ellipsis.IsValid() && i == len(n.Args)-2})
					}
				}
			}
			return true
		})
		for _, tg := range needs {
			targets++
			pos := fset.Position(tg.e.Pos())
			text := types.ExprString(tg.e)
			if tg.spread {
				text += "..."
			}
			re, id, literal := idPattern(tg.e)
			if noLiteral(re) {
				t.Errorf("%s: need target %s has no literal part, so no passed key can be checked against it",
					pos, text)
				continue
			}
			i := slices.IndexFunc(keys, func(k key) bool {
				return k.re == re || literal && regexp.MustCompile("^(?:"+k.re+")$").MatchString(id)
			})
			switch {
			case i < 0:
				t.Errorf("%s: need target %s: nothing in %s sets a matching passed key to true, so the item always skips",
					pos, text, name)
			case keys[i].pos > tg.call:
				t.Errorf("%s: need target %s: the first matching passed key is set to true at %s, after this need, so the item always skips",
					pos, text, fset.Position(keys[i].pos))
			}
		}
	}
	if targets == 0 {
		t.Fatal("found no need(c, ...) targets in the phase files")
	}
}
