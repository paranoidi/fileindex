package db_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The connection pool is private: a consumer reaches the index only through methods, so a schema
// change cannot break it at runtime. No exported declaration of db or scan may mention
// database/sql.
func TestNoSQLInExportedAPI(t *testing.T) {
	for _, dir := range []string{".", "../scan"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, leak := range exportedSQL(f) {
				t.Errorf("%s: %s exposes database/sql", filepath.Join(dir, e.Name()), leak)
			}
		}
	}
}

// The check itself must see an embedded pool, an exported field, a signature and a variable.
func TestExportedSQLFindsLeaks(t *testing.T) {
	src := `package p
import "database/sql"
type A struct{ *sql.DB }
type B struct{ Rows *sql.Rows; ok *sql.Tx }
type C struct{ ok *sql.Tx }
type D interface{ Begin() (*sql.Tx, error); hidden() *sql.Tx }
func E() sql.NullInt64 { return sql.NullInt64{} }
func (b B) F(q sql.Result) {}
func (c C) g(q sql.Result) {}
var G *sql.DB
var h *sql.DB
type I = sql.Conn
func J() {}
`
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(exportedSQL(f), " ")
	for _, want := range []string{"A", "B", "D", "E", "F", "G", "I"} {
		if !strings.Contains(" "+got+" ", " "+want+" ") {
			t.Errorf("missed the leak in %s (found: %s)", want, got)
		}
	}
	for _, not := range []string{"C", "g", "h", "J"} {
		if strings.Contains(" "+got+" ", " "+not+" ") {
			t.Errorf("%s is private or clean, found: %s", not, got)
		}
	}
}

// exportedSQL lists the exported declarations of f that mention the database/sql package.
func exportedSQL(f *ast.File) (leaks []string) {
	name := ""
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == "database/sql" {
			name = "sql"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
	}
	if name == "" {
		return nil
	}
	mentions := func(n ast.Node) (found bool) {
		ast.Inspect(n, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
					found = true
				}
			}
			return !found
		})
		return found
	}
	// exportedOnly is the part of a type another package can see: exported struct fields
	// (embedded ones by their type's name) and exported interface methods.
	exportedOnly := func(e ast.Expr) bool {
		fields := func(list *ast.FieldList) bool {
			for _, fl := range list.List {
				visible := len(fl.Names) == 0
				for _, n := range fl.Names {
					visible = visible || n.IsExported()
				}
				if len(fl.Names) == 0 { // embedded: named by its type
					t := fl.Type
					if s, ok := t.(*ast.StarExpr); ok {
						t = s.X
					}
					switch x := t.(type) {
					case *ast.SelectorExpr:
						visible = x.Sel.IsExported()
					case *ast.Ident:
						visible = x.IsExported()
					}
				}
				if visible && mentions(fl.Type) {
					return true
				}
			}
			return false
		}
		switch x := e.(type) {
		case *ast.StructType:
			return fields(x.Fields)
		case *ast.InterfaceType:
			return fields(x.Methods)
		}
		return mentions(e)
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if !d.Name.IsExported() {
				continue
			}
			if d.Recv != nil && len(d.Recv.List) == 1 {
				r := d.Recv.List[0].Type
				if s, ok := r.(*ast.StarExpr); ok {
					r = s.X
				}
				if id, ok := r.(*ast.Ident); ok && !id.IsExported() {
					continue
				}
			}
			if mentions(d.Type) {
				leaks = append(leaks, d.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.IsExported() && exportedOnly(s.Type) {
						leaks = append(leaks, s.Name.Name)
					}
				case *ast.ValueSpec:
					for _, n := range s.Names {
						if n.IsExported() && ((s.Type != nil && mentions(s.Type)) || mentions(&ast.ExprStmt{X: &ast.CompositeLit{Elts: s.Values}})) {
							leaks = append(leaks, n.Name)
						}
					}
				}
			}
		}
	}
	return leaks
}
