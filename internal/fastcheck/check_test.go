package fastcheck

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/directive"
	"github.com/effectgo/effectgo/effects"
	"github.com/effectgo/effectgo/errset"
	"github.com/effectgo/effectgo/exhaustive"
	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/fastload"
	"github.com/effectgo/effectgo/mustuse"
	"github.com/effectgo/effectgo/schematag"
)

func allAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		effects.Analyzer,
		errset.Analyzer,
		mustuse.Analyzer,
		exhaustive.Analyzer,
		schematag.Analyzer,
		directive.Analyzer,
	}
}

func TestFastCheckMatchesCheckerAndHitsCache(t *testing.T) {
	store := cache.OpenDir(t.TempDir())
	analyzers := allAnalyzers()
	dir := "../../examples/layers"

	// Baseline via standard packages.LoadAllSyntax + checker.Analyze.
	basePkgs, err := packages.Load(&packages.Config{
		Mode: packages.LoadAllSyntax | packages.NeedModule,
		Dir:  dir,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	baseGraph, err := checker.Analyze(analyzers, basePkgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wantText, wantJSON bytes.Buffer
	if err := baseGraph.PrintText(&wantText, -1); err != nil {
		t.Fatal(err)
	}
	if err := baseGraph.PrintJSON(&wantJSON); err != nil {
		t.Fatal(err)
	}

	// Run 1: cold cache.
	pl1, err := NewPlanner(analyzers, Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	ld1, err := fastload.Load(fastload.Options{
		Dir:           dir,
		Store:         store,
		SkipBody:      pl1.SkipBody,
		AllowRootSkip: true,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	g1, err := pl1.Analyze(ld1.Initial, ld1.Meta)
	if err != nil {
		t.Fatal(err)
	}
	var coldText, coldJSON bytes.Buffer
	if err := g1.PrintText(&coldText, -1); err != nil {
		t.Fatal(err)
	}
	if err := g1.PrintJSON(&coldJSON); err != nil {
		t.Fatal(err)
	}
	if coldText.String() != wantText.String() {
		t.Fatalf("cold text differs:\n--- want ---\n%s\n--- got ---\n%s", wantText.String(), coldText.String())
	}
	if coldJSON.String() != wantJSON.String() {
		t.Fatalf("cold JSON differs:\n--- want ---\n%s\n--- got ---\n%s", wantJSON.String(), coldJSON.String())
	}

	// Run 2: warm cache (every root action should be a CacheHit and ExportOnly).
	pl2, err := NewPlanner(analyzers, Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	ld2, err := fastload.Load(fastload.Options{
		Dir:           dir,
		Store:         store,
		SkipBody:      pl2.SkipBody,
		AllowRootSkip: true,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	g2, err := pl2.Analyze(ld2.Initial, ld2.Meta)
	if err != nil {
		t.Fatal(err)
	}
	hits := 0
	for _, act := range g2.Roots {
		if act.CacheHit {
			hits++
		}
	}
	if hits != len(g2.Roots) {
		t.Fatalf("warm cache hits = %d/%d, want all roots cached", hits, len(g2.Roots))
	}
	var warmText, warmJSON bytes.Buffer
	if err := g2.PrintText(&warmText, -1); err != nil {
		t.Fatal(err)
	}
	if err := g2.PrintJSON(&warmJSON); err != nil {
		t.Fatal(err)
	}
	if warmText.String() != wantText.String() {
		t.Fatalf("warm text differs:\n--- want ---\n%s\n--- got ---\n%s", wantText.String(), warmText.String())
	}
	if warmJSON.String() != wantJSON.String() {
		t.Fatalf("warm JSON differs:\n--- want ---\n%s\n--- got ---\n%s", wantJSON.String(), warmJSON.String())
	}
}

func TestFastCheckIncrementalInvalidationOnEdit(t *testing.T) {
	store := cache.OpenDir(t.TempDir())
	mod := t.TempDir()
	write := func(rel, body string) {
		full := filepath.Join(mod, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/inc\n\ngo 1.26.0\n")
	write("leaf/leaf.go", "package leaf\nfunc Helper() int { return 1 }\n")
	write("app/app.go", "package app\nimport \"example.com/inc/leaf\"\n//effectgo:pure\nfunc Run() int { return leaf.Helper() }\n")

	run := func() (string, int, int) {
		pl, err := NewPlanner(allAnalyzers(), Options{Store: store})
		if err != nil {
			t.Fatal(err)
		}
		ld, err := fastload.Load(fastload.Options{
			Dir:           mod,
			Store:         store,
			SkipBody:      pl.SkipBody,
			AllowRootSkip: true,
		}, "./...")
		if err != nil {
			t.Fatal(err)
		}
		g, err := pl.Analyze(ld.Initial, ld.Meta)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := g.PrintText(&out, -1); err != nil {
			t.Fatal(err)
		}
		var hits, misses int
		for _, act := range g.Roots {
			if act.CacheHit {
				hits++
			} else {
				misses++
			}
		}
		return out.String(), hits, misses
	}

	// Clean run: 0 findings.
	out1, _, _ := run()
	if out1 != "" {
		t.Fatalf("expected clean run, got:\n%s", out1)
	}

	// Edit leaf to introduce a time effect: both leaf and app (importer) must
	// invalidate and report the pure violation!
	write("leaf/leaf.go", "package leaf\nimport \"time\"\nfunc Helper() int { return time.Now().Second() }\n")
	out2, _, misses := run()
	if !strings.Contains(out2, "Run is declared //effectgo:pure but has effect time") {
		t.Fatalf("expected transitive pure violation after editing leaf, got:\n%s", out2)
	}
	if misses == 0 {
		t.Fatal("expected cache misses after editing leaf")
	}

	// Now edit only app (adding a comment): leaf must stay cached while app re-runs.
	write("app/app.go", "package app\n// edited\nimport \"example.com/inc/leaf\"\n//effectgo:pure\nfunc Run() int { return leaf.Helper() }\n")
	out3, hits3, misses3 := run()
	if !strings.Contains(out3, "Run is declared //effectgo:pure but has effect time") {
		t.Fatalf("expected violation after editing app, got:\n%s", out3)
	}
	if hits3 == 0 || misses3 == 0 {
		t.Fatalf("expected partial cache hits (leaf cached, app re-analyzed), got hits=%d misses=%d", hits3, misses3)
	}
}

func TestFastCheckCorruptActionCacheDoesNotDropDiagnostics(t *testing.T) {
	cacheDir := t.TempDir()
	store := cache.OpenDir(cacheDir)
	dir := "../../examples/layers"
	analyzers := allAnalyzers()

	runOnce := func() string {
		pl, err := NewPlanner(analyzers, Options{Store: store})
		if err != nil {
			t.Fatal(err)
		}
		ld, err := fastload.Load(fastload.Options{
			Dir:           dir,
			Store:         store,
			SkipBody:      pl.SkipBody,
			AllowRootSkip: true,
		}, "./...")
		if err != nil {
			t.Fatal(err)
		}
		g, err := pl.Analyze(ld.Initial, ld.Meta)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := g.PrintText(&out, -1); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	want := runOnce()
	if want == "" {
		t.Fatal("expected diagnostics on examples/layers")
	}

	// Corrupt every cached action file on disk with truncated garbage.
	actionsRoot := filepath.Join(cacheDir, actionNamespace)
	corrupted := 0
	err := filepath.Walk(actionsRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if err := os.WriteFile(path, []byte("corrupt-gob"), 0o644); err != nil {
			return err
		}
		corrupted++
		return nil
	})
	if err != nil || corrupted == 0 {
		t.Fatalf("expected action cache files to corrupt, corrupted=%d err=%v", corrupted, err)
	}

	// Next run MUST NOT drop diagnostics, and subsequent run MUST NOT serve poisoned cache.
	gotAfterCorrupt := runOnce()
	if gotAfterCorrupt != want {
		t.Fatalf("corrupt cache dropped/changed diagnostics:\nwant:\n%s\ngot:\n%s", want, gotAfterCorrupt)
	}
	gotAfterHeal := runOnce()
	if gotAfterHeal != want {
		t.Fatalf("healed cache run changed diagnostics:\nwant:\n%s\ngot:\n%s", want, gotAfterHeal)
	}
}
