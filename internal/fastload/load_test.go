package fastload

import (
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/directive"
	"github.com/effectgo/effectgo/effects"
	"github.com/effectgo/effectgo/errset"
	"github.com/effectgo/effectgo/exhaustive"
	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/goroot"
	"github.com/effectgo/effectgo/mustuse"
	"github.com/effectgo/effectgo/schematag"
)

func TestFastLoadStdlibExportCacheAndGorootLayout(t *testing.T) {
	store := cache.OpenDir(t.TempDir())
	opts := Options{
		Dir:   "../../examples/layers",
		Tests: false,
		Store: store,
	}

	// Run 1: cold export cache (signature-only stdlib + writes gcexportdata).
	res1, err := Load(opts, "./...")
	if err != nil {
		t.Fatalf("cold Load: %v", err)
	}
	if len(res1.Initial) == 0 {
		t.Fatal("expected initial packages")
	}

	// Verify stdlib deps were loaded export-only and layout-detected as stdlib.
	foundStd := 0
	for p, m := range res1.Meta {
		if !m.IsStd || m.IsRoot || p.PkgPath == "unsafe" {
			continue
		}
		foundStd++
		if !m.ExportOnly {
			t.Errorf("stdlib %s was not ExportOnly", p.PkgPath)
		}
		if len(p.Syntax) != 0 || p.TypesInfo != nil {
			t.Errorf("stdlib %s retained Syntax (%d) or TypesInfo", p.PkgPath, len(p.Syntax))
		}
		if p.Types == nil || !p.Types.Complete() {
			t.Errorf("stdlib %s Types incomplete", p.PkgPath)
		}
		if p.Types.Scope().Len() > 0 && !goroot.PkgIsStd(res1.Fset, p.Types) {
			t.Errorf("stdlib %s failed layout goroot.PkgIsStd on cold load", p.PkgPath)
		}
	}
	if foundStd == 0 {
		t.Fatal("expected at least one stdlib dependency")
	}

	// Run 2: warm export cache (reads stdlib from gcexportdata).
	res2, err := Load(opts, "./...")
	if err != nil {
		t.Fatalf("warm Load: %v", err)
	}
	for p, m := range res2.Meta {
		if !m.IsStd || m.IsRoot || p.PkgPath == "unsafe" {
			continue
		}
		if p.Types == nil || !p.Types.Complete() {
			t.Errorf("warm stdlib %s Types incomplete", p.PkgPath)
		}
		if p.Types.Scope().Len() > 0 && !goroot.PkgIsStd(res2.Fset, p.Types) {
			t.Errorf("stdlib %s failed layout goroot.PkgIsStd after gcexportdata.Read", p.PkgPath)
		}
	}

	// Run all 6 analyzers on both cold and warm fastload results and assert
	// identical diagnostics to packages.LoadAllSyntax.
	analyzers := []*analysis.Analyzer{
		effects.Analyzer, errset.Analyzer, mustuse.Analyzer,
		exhaustive.Analyzer, schematag.Analyzer, directive.Analyzer,
	}
	basePkgs, err := packages.Load(&packages.Config{
		Mode: packages.LoadAllSyntax | packages.NeedModule,
		Dir:  "../../examples/layers",
	}, "./...")
	if err != nil {
		t.Fatalf("baseline Load: %v", err)
	}
	wantDiags := collectDiagStrings(t, analyzers, basePkgs)
	gotCold := collectDiagStrings(t, analyzers, res1.Initial)
	gotWarm := collectDiagStrings(t, analyzers, res2.Initial)
	if len(wantDiags) == 0 {
		t.Fatal("expected diagnostics on examples/layers")
	}
	if gotCold != wantDiags {
		t.Fatalf("cold fastload diagnostics differ:\nwant:\n%s\ngot:\n%s", wantDiags, gotCold)
	}
	if gotWarm != wantDiags {
		t.Fatalf("warm fastload diagnostics differ:\nwant:\n%s\ngot:\n%s", wantDiags, gotWarm)
	}
}

func collectDiagStrings(t *testing.T, analyzers []*analysis.Analyzer, pkgs []*packages.Package) string {
	t.Helper()
	g, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		t.Fatalf("checker.Analyze: %v", err)
	}
	var out string
	for _, act := range g.Roots {
		if act.Err != nil {
			t.Fatalf("%s: %v", act, act.Err)
		}
		for _, d := range act.Diagnostics {
			out += act.Package.Fset.Position(d.Pos).String() + ": " + d.Message + "\n"
		}
	}
	return out
}
