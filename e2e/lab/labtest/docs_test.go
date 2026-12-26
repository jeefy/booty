package labtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/report"
	"github.com/jeefy/booty/e2e/lab/shadow"
)

// The docs/lab.md sections these tests read. Each holds one Markdown table.
const (
	docChecklistHeading = "## Checklist ↔ test-ID table"
	docExtraHeading     = "## Items beyond the checklist"
	docXFailHeading     = "## Expected failures (xfail)"
)

// docIDWildcard stands for the part of an item id that is only known at run
// time, such as the release in shadow/rollback-v<release>. Item ids never
// contain dots (itemIDRe).
const docIDWildcard = `[a-z0-9-]+`

var (
	docBulletRe  = regexp.MustCompile(`^[-*] (?:\[[ xX]\] )?(.*)$`)
	docSpanRe    = regexp.MustCompile("`([^`]+)`")
	docReportID  = regexp.MustCompile(`^(?:phase[0-8]|shadow)/[a-z0-9][a-z0-9-]*$`)
	docPhaseFile = regexp.MustCompile(`^phase([0-8])_[a-z0-9_]+_test\.go$`)
	docSeparator = regexp.MustCompile(`^\|(?:\s*:?-+:?\s*\|)+$`)
)

// docMachines resolves labenv.<Var>.Name in an item id.
var docMachines = map[string]labenv.Machine{
	"Node1": labenv.Node1, "Node2": labenv.Node2, "WS1": labenv.WS1, "WS2": labenv.WS2,
}

// docIDAlt is one id an Item call can register: an anchored-free regexp and
// the same id for messages, with * for the run-time part.
type docIDAlt struct{ re, text string }

// docItemCall is one l.Item or s.item call and the ids it can register.
type docItemCall struct {
	pos  string
	alts []docIDAlt
}

// docBinding is what an identifier at a call site stands for: the
// expressions it can hold, the element type when it ranges over a
// composite literal, and the scope to evaluate the expressions in.
type docBinding struct {
	exprs []ast.Expr
	typ   ast.Expr
	path  []ast.Node
}

// docScope works out item ids statically. It follows string literals, +,
// local and package-level variables, range variables over composite
// literals (struct fields by key or position) and labenv.<Machine>.Name.
// Anything else becomes docIDWildcard.
type docScope struct{ pkg map[string]ast.Expr }

func newDocScope(files []*ast.File) docScope {
	s := docScope{pkg: map[string]ast.Expr{}}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || (gd.Tok != token.VAR && gd.Tok != token.CONST) {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				if len(vs.Values) != len(vs.Names) {
					continue
				}
				for i, n := range vs.Names {
					s.pkg[n.Name] = vs.Values[i]
				}
			}
		}
	}
	return s
}

func (s docScope) eval(e ast.Expr, path []ast.Node, depth int) []docIDAlt {
	wild := []docIDAlt{{docIDWildcard, "*"}}
	if depth > 8 {
		return wild
	}
	switch e := e.(type) {
	case *ast.BasicLit:
		if v, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			return []docIDAlt{{regexp.QuoteMeta(v), v}}
		}
	case *ast.ParenExpr:
		return s.eval(e.X, path, depth+1)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return wild
		}
		var out []docIDAlt
		for _, l := range s.eval(e.X, path, depth+1) {
			for _, r := range s.eval(e.Y, path, depth+1) {
				out = append(out, docIDAlt{l.re + r.re, l.text + r.text})
			}
		}
		return out
	case *ast.Ident:
		if b, ok := s.lookup(e.Name, path); ok {
			var out []docIDAlt
			for _, x := range b.exprs {
				out = append(out, s.eval(x, b.path, depth+1)...)
			}
			return out
		}
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		if !ok {
			return wild
		}
		b, ok := s.lookup(x.Name, path)
		if !ok {
			return wild
		}
		var out []docIDAlt
		for _, el := range b.exprs {
			out = append(out, s.field(el, b, e.Sel.Name, depth+1)...)
		}
		return out
	}
	return wild
}

// field is el.name for one value of a range variable.
func (s docScope) field(el ast.Expr, b docBinding, name string, depth int) []docIDAlt {
	switch el := el.(type) {
	case *ast.CompositeLit:
		st, _ := b.typ.(*ast.StructType)
		if t, ok := el.Type.(*ast.StructType); ok {
			st = t
		}
		for i, v := range el.Elts {
			if kv, ok := v.(*ast.KeyValueExpr); ok {
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == name {
					return s.eval(kv.Value, b.path, depth)
				}
				continue
			}
			if st != nil && docFieldIndex(st, name) == i {
				return s.eval(v, b.path, depth)
			}
		}
	case *ast.SelectorExpr:
		if pkg, ok := el.X.(*ast.Ident); ok && pkg.Name == "labenv" && name == "Name" {
			if m, ok := docMachines[el.Sel.Name]; ok {
				return []docIDAlt{{regexp.QuoteMeta(m.Name), m.Name}}
			}
		}
	}
	return []docIDAlt{{docIDWildcard, "*"}}
}

func docFieldIndex(st *ast.StructType, name string) int {
	i := 0
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			i++
			continue
		}
		for _, n := range f.Names {
			if n.Name == name {
				return i
			}
			i++
		}
	}
	return -1
}

// lookup finds name in the innermost enclosing range statement, block,
// function or, failing those, the package.
func (s docScope) lookup(name string, path []ast.Node) (docBinding, bool) {
	for i := len(path) - 1; i >= 0; i-- {
		switch n := path[i].(type) {
		case *ast.RangeStmt:
			if v, ok := n.Value.(*ast.Ident); ok && v.Name == name {
				return s.elems(n.X, path[:i])
			}
			if k, ok := n.Key.(*ast.Ident); ok && k.Name == name {
				return docBinding{}, false
			}
		case *ast.BlockStmt:
			var exprs []ast.Expr
			for _, st := range n.List {
				exprs = append(exprs, docAssigned(st, name)...)
			}
			if len(exprs) > 0 {
				return docBinding{exprs: exprs, path: path[:i+1]}, true
			}
		case *ast.FuncDecl:
			if docDeclares(n.Recv, name) || docDeclares(n.Type.Params, name) {
				return docBinding{}, false
			}
		case *ast.FuncLit:
			if docDeclares(n.Type.Params, name) {
				return docBinding{}, false
			}
		}
	}
	if v, ok := s.pkg[name]; ok {
		return docBinding{exprs: []ast.Expr{v}}, true
	}
	return docBinding{}, false
}

// elems is what a range variable over x takes: the elements of a composite
// literal, directly or through a variable.
func (s docScope) elems(x ast.Expr, path []ast.Node) (docBinding, bool) {
	switch x := x.(type) {
	case *ast.CompositeLit:
		var typ ast.Expr
		if at, ok := x.Type.(*ast.ArrayType); ok {
			typ = at.Elt
		}
		return docBinding{exprs: x.Elts, typ: typ, path: path}, true
	case *ast.Ident:
		if b, ok := s.lookup(x.Name, path); ok && len(b.exprs) == 1 {
			return s.elems(b.exprs[0], b.path)
		}
	}
	return docBinding{}, false
}

func docAssigned(st ast.Stmt, name string) []ast.Expr {
	switch st := st.(type) {
	case *ast.AssignStmt:
		if len(st.Lhs) != len(st.Rhs) {
			return nil
		}
		for i, l := range st.Lhs {
			if id, ok := l.(*ast.Ident); ok && id.Name == name {
				return []ast.Expr{st.Rhs[i]}
			}
		}
	case *ast.DeclStmt:
		gd, ok := st.Decl.(*ast.GenDecl)
		if !ok {
			return nil
		}
		for _, sp := range gd.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok || len(vs.Values) != len(vs.Names) {
				continue
			}
			for i, n := range vs.Names {
				if n.Name == name {
					return []ast.Expr{vs.Values[i]}
				}
			}
		}
	}
	return nil
}

func docDeclares(fl *ast.FieldList, name string) bool {
	if fl == nil {
		return false
	}
	for _, f := range fl.List {
		for _, n := range f.Names {
			if n.Name == name {
				return true
			}
		}
	}
	return false
}

// docItemCalls returns every <x>.<method>(t, id, timeout, fn) call in files
// with the ids it can register.
func docItemCalls(fset *token.FileSet, s docScope, files []*ast.File, method string) []docItemCall {
	var calls []docItemCall
	for _, f := range files {
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == method && len(call.Args) == 4 {
					calls = append(calls, docItemCall{
						pos:  fset.Position(call.Pos()).String(),
						alts: s.eval(call.Args[1], stack, 0),
					})
				}
			}
			stack = append(stack, n)
			return true
		})
	}
	return calls
}

// docItemPattern is one report id the e2e/lab code can register.
type docItemPattern struct {
	re   *regexp.Regexp
	id   string // with * for the run-time part
	call string // file:line:col of the call
}

// labItemPatterns parses the phase files and shadow_test.go in e2e/lab
// (whatever their build tags) and returns every report id they register:
// phase<N>/<id> for l.Item in phase<N>_*_test.go and shadow/<name> for
// s.item in shadow_test.go.
func labItemPatterns(t *testing.T, repo string) []docItemPattern {
	t.Helper()
	dir := filepath.Join(repo, "e2e", "lab")
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var all []*ast.File
	byPrefix := map[string][]*ast.File{}
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, f)
		base := filepath.Base(name)
		if m := docPhaseFile.FindStringSubmatch(base); m != nil {
			byPrefix["phase"+m[1]] = append(byPrefix["phase"+m[1]], f)
		} else if base == "shadow_test.go" {
			byPrefix["shadow"] = append(byPrefix["shadow"], f)
		}
	}
	s := newDocScope(all)
	var out []docItemPattern
	for prefix, files := range byPrefix {
		method := "Item"
		if prefix == "shadow" {
			method = "item"
		}
		for _, c := range docItemCalls(fset, s, files, method) {
			for _, a := range c.alts {
				if a.re == docIDWildcard {
					t.Errorf("%s: cannot work out the item id statically; register it with a literal or a range over a literal", c.call(repo))
					continue
				}
				out = append(out, docItemPattern{
					re:   regexp.MustCompile("^" + regexp.QuoteMeta(prefix+"/") + a.re + "$"),
					id:   prefix + "/" + a.text,
					call: c.call(repo),
				})
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("found no l.Item or s.item calls in %s", dir)
	}
	return out
}

func (c docItemCall) call(repo string) string {
	if rel, err := filepath.Rel(repo, c.pos); err == nil {
		return rel
	}
	return c.pos
}

func docMatches(ps []docItemPattern, id string) bool {
	return slices.ContainsFunc(ps, func(p docItemPattern) bool { return p.re.MatchString(id) })
}

// labDoc returns the repo root and docs/lab.md.
func labDoc(t *testing.T) (string, string) {
	t.Helper()
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repo, "docs", "lab.md"))
	if err != nil {
		t.Fatal(err)
	}
	return repo, string(data)
}

// docTable returns the data rows of the table under heading, split into
// cells with \| unescaped. A section ends at the next "## " heading.
func docTable(t *testing.T, doc, heading string) [][]string {
	t.Helper()
	lines := strings.Split(doc, "\n")
	start := slices.Index(lines, heading)
	if start < 0 {
		t.Fatalf("docs/lab.md has no %q section", heading)
	}
	var rows []string
	for _, l := range lines[start+1:] {
		if strings.HasPrefix(l, "## ") {
			break
		}
		switch {
		case docSeparator.MatchString(strings.TrimSpace(l)):
			if len(rows) > 0 {
				rows = rows[:len(rows)-1] // the header row
			}
		case strings.HasPrefix(l, "|"):
			rows = append(rows, l)
		}
	}
	if len(rows) == 0 {
		t.Fatalf("docs/lab.md: section %q has no table rows", heading)
	}
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = docCells(r)
	}
	return out
}

func docCells(row string) []string {
	row = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(row), "|"), "|")
	var cells []string
	var b strings.Builder
	for i := 0; i < len(row); i++ {
		switch {
		case row[i] == '\\' && i+1 < len(row) && row[i+1] == '|':
			b.WriteByte('|')
			i++
		case row[i] == '|':
			cells = append(cells, strings.TrimSpace(b.String()))
			b.Reset()
		default:
			b.WriteByte(row[i])
		}
	}
	return append(cells, strings.TrimSpace(b.String()))
}

// docIDs returns the code spans of cell, which must all be report ids.
func docIDs(cell string) ([]string, error) {
	var ids []string
	for _, m := range docSpanRe.FindAllStringSubmatch(cell, -1) {
		if !docReportID.MatchString(m[1]) {
			return nil, fmt.Errorf("`%s` is not a report id (phase<N>/<item> or shadow/<check>)", m[1])
		}
		ids = append(ids, m[1])
	}
	return ids, nil
}

// checklistBullets maps each bullet line of the checklist (1-based) to its
// text after "- [ ] ".
func checklistBullets(t *testing.T, repo string) map[int]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, "docs", "verification-checklist.md"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	for i, l := range strings.Split(string(data), "\n") {
		if m := docBulletRe.FindStringSubmatch(l); m != nil {
			out[i+1] = m[1]
		}
	}
	return out
}

func TestDocItemCallsResolveIDs(t *testing.T) {
	const src = `package x

var nodes = []labenv.Machine{labenv.Node1, labenv.WS2}

func f(t *testing.T, l *labtest.Lab, v string) {
	l.Item(t, "plain", 0, nil)
	for _, m := range nodes {
		l.Item(t, m.Name+"-boot", 0, nil)
	}
	for _, it := range []struct {
		id string
		n  int
	}{{"a", 1}, {n: 2, id: "b"}} {
		l.Item(t, it.id, 0, nil)
	}
	name := "r-v" + strings.ToLower(v)
	l.Item(t, name+"-x", 0, nil)
	l.Item(t, v, 0, nil)
	l.Other(t, "not-an-item", 0, nil)
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{f}
	var got [][]string
	for _, c := range docItemCalls(fset, newDocScope(files), files, "Item") {
		var ids []string
		for _, a := range c.alts {
			ids = append(ids, a.text)
		}
		got = append(got, ids)
	}
	want := [][]string{{"plain"}, {"node1-boot", "ws2-boot"}, {"a", "b"}, {"r-v*-x"}, {"*"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
}

func TestLabItemPatternsReadTheSuite(t *testing.T) {
	repo, err := labenv.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	ps := labItemPatterns(t, repo)
	for _, id := range []string{"phase0/node1-netboot", "phase0/node2-hardware", "phase2/auth-none-warning",
		"phase3/tpm2-tang", "phase8/restore", "shadow/memory", "shadow/rollback-v110-denies", "shadow/rollback-v111"} {
		if !docMatches(ps, id) {
			t.Errorf("no item registers %s", id)
		}
	}
	for _, id := range []string{"phase0/ws1-netboot", "phase9/ci", "shadow/up", "phase2/missing"} {
		if docMatches(ps, id) {
			t.Errorf("%s matches an item, but the suite has no such item", id)
		}
	}
}

// TestLabDocChecklistTable checks that docs/lab.md maps every bullet of
// docs/verification-checklist.md, by line and text, to report ids the suite
// registers or to "manual: <reason>".
func TestLabDocChecklistTable(t *testing.T) {
	repo, doc := labDoc(t)
	ps := labItemPatterns(t, repo)
	bullets := checklistBullets(t, repo)
	seen := map[int]bool{}
	for _, row := range docTable(t, doc, docChecklistHeading) {
		if len(row) != 4 {
			t.Errorf("checklist row %q: want 4 cells (line, item, report ids, notes), got %d", row, len(row))
			continue
		}
		line, err := strconv.Atoi(row[0])
		text, ok := bullets[line]
		switch {
		case err != nil || !ok:
			t.Errorf("checklist row %q: %q is not the line number of a checklist bullet", row[1], row[0])
			continue
		case seen[line]:
			t.Errorf("checklist line %d has two rows", line)
		case row[1] != text:
			t.Errorf("checklist line %d reads\n\t%s\nbut docs/lab.md has\n\t%s", line, text, row[1])
		}
		seen[line] = true
		ids, err := docIDs(row[2])
		if err != nil {
			t.Errorf("checklist line %d: %v", line, err)
		}
		_, reason, manual := strings.Cut(row[2], "manual:")
		reason = strings.TrimSpace(reason)
		if manual && reason == "" {
			t.Errorf("checklist line %d: manual: needs a reason", line)
		}
		if len(ids) == 0 && !manual {
			t.Errorf("checklist line %d maps to no report id and is not manual: <reason>", line)
		}
		for _, id := range ids {
			if !docMatches(ps, id) {
				t.Errorf("checklist line %d: no item in e2e/lab registers %s", line, id)
			}
		}
	}
	var missing []int
	for line := range bullets {
		if !seen[line] {
			missing = append(missing, line)
		}
	}
	slices.Sort(missing)
	for _, line := range missing {
		t.Errorf("docs/verification-checklist.md:%d is not in the %q table: %s", line, docChecklistHeading, bullets[line])
	}
}

// TestLabDocCoversEveryItem checks that every item the suite registers is
// in the checklist table or in the items-beyond-the-checklist table.
func TestLabDocCoversEveryItem(t *testing.T) {
	repo, doc := labDoc(t)
	ps := labItemPatterns(t, repo)
	var documented []string
	for _, row := range docTable(t, doc, docChecklistHeading) {
		if len(row) == 4 {
			ids, _ := docIDs(row[2])
			documented = append(documented, ids...)
		}
	}
	for _, row := range docTable(t, doc, docExtraHeading) {
		if len(row) != 2 || strings.TrimSpace(row[1]) == "" {
			t.Errorf("row %q of %q: want a report id and why it is not on the checklist", row, docExtraHeading)
			continue
		}
		ids, err := docIDs(row[0])
		if err != nil || len(ids) != 1 {
			t.Errorf("row %q of %q: want exactly one report id (%v)", row, docExtraHeading, err)
			continue
		}
		if !docMatches(ps, ids[0]) {
			t.Errorf("%q lists %s, which no item in e2e/lab registers", docExtraHeading, ids[0])
		}
		documented = append(documented, ids...)
	}
	for _, p := range ps {
		if !slices.ContainsFunc(documented, p.re.MatchString) {
			t.Errorf("%s (registered at %s) is in neither the checklist table nor %q of docs/lab.md", p.id, p.call, docExtraHeading)
		}
	}
}

// TestLabDocXFailTable checks that the xfail table in docs/lab.md lists
// exactly the entries of e2e/lab/xfail.yaml with their defects, and that
// every entry names an item the suite registers.
func TestLabDocXFailTable(t *testing.T) {
	repo, doc := labDoc(t)
	ps := labItemPatterns(t, repo)
	xf, err := report.LoadXFail(filepath.Join(repo, "e2e", "lab", "xfail.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	inDoc := map[string]string{}
	for _, row := range docTable(t, doc, docXFailHeading) {
		if len(row) != 3 {
			t.Errorf("xfail row %q: want 3 cells (report id, defect, reason), got %d", row, len(row))
			continue
		}
		ids, err := docIDs(row[0])
		if err != nil || len(ids) != 1 {
			t.Errorf("xfail row %q: want exactly one report id (%v)", row, err)
			continue
		}
		if _, dup := inDoc[ids[0]]; dup {
			t.Errorf("xfail table lists %s twice", ids[0])
		}
		inDoc[ids[0]] = row[1]
	}
	for id, x := range xf {
		defect, ok := inDoc[id]
		switch {
		case !ok:
			t.Errorf("e2e/lab/xfail.yaml has %s (defect %s), but the docs/lab.md xfail table does not", id, x.Defect)
		case defect != x.Defect:
			t.Errorf("%s: docs/lab.md says defect %s, e2e/lab/xfail.yaml says %s", id, defect, x.Defect)
		}
		if !docMatches(ps, id) {
			t.Errorf("e2e/lab/xfail.yaml has %s, which no item in e2e/lab registers", id)
		}
	}
	for id := range inDoc {
		if _, ok := xf[id]; !ok {
			t.Errorf("the docs/lab.md xfail table lists %s, which is not in e2e/lab/xfail.yaml", id)
		}
	}
}

// TestLabDocShadowFetch checks that docs/lab.md names the variables shadow
// fetch reads and shows its three read commands as the prompt prints them
// (shadow.ProdTarget.Confirm), with docs/lab.md's placeholders for the host,
// the data dir and the copy.
func TestLabDocShadowFetch(t *testing.T) {
	_, doc := labDoc(t)
	p := shadow.ProdTarget{Host: "<prod-host>", Data: "<prod-data>"}
	for _, want := range []string{
		"`" + shadow.EnvProdHost + "`",
		"`" + shadow.EnvProdData + "`",
		"`" + strings.Join(p.DuArgs(), " ") + "`",
		"`" + labenv.ShellQuote(p.RsyncArgs("<copy>.partial")...) + "`",
		"`" + strings.Join(p.KubectlArgs(), " ") + "`",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/lab.md does not show %s", want)
		}
	}
}
