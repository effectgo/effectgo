package exhaustive_test

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/effectgo/effectgo/exhaustive"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestExhaustive(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), exhaustive.Analyzer, "shape", "client", "enum", "enumuse", "args")
}

func TestExportSealedWithoutFiles(t *testing.T) {
	fset := token.NewFileSet()
	src := `package sample

type Expr interface{ exprNode() }
type Ident struct{}
func (*Ident) exprNode() {}
type Lit struct{}
func (Lit) exprNode() {}
`
	f, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default(), IgnoreFuncBodies: true}
	pkg, err := conf.Check("example.com/sample", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exported := map[types.Object]analysis.Fact{}
	pass := &analysis.Pass{
		Analyzer: exhaustive.Analyzer,
		Fset:     fset,
		Pkg:      pkg,
		// Intentionally empty Files and nil TypesInfo (as for export-data/signature-only packages).
		ExportObjectFact: func(obj types.Object, fact analysis.Fact) {
			exported[obj] = fact
		},
		ImportObjectFact: func(types.Object, analysis.Fact) bool { return false },
		Report:           func(analysis.Diagnostic) {},
	}
	if _, err := exhaustive.Analyzer.Run(pass); err != nil {
		t.Fatal(err)
	}
	exprObj := pkg.Scope().Lookup("Expr")
	fact, ok := exported[exprObj]
	if !ok {
		t.Fatalf("expected sealedFact exported on Expr without pass.Files; got %v", exported)
	}
	if got := fmt.Sprint(fact); got != "sealed(Ident,Lit)" {
		t.Fatalf("exported fact = %q, want sealed(Ident,Lit)", got)
	}
}
