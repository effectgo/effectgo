package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/packages"

	"github.com/effectgo/effectgo/directive"
	"github.com/effectgo/effectgo/effects"
	"github.com/effectgo/effectgo/errset"
	"github.com/effectgo/effectgo/exhaustive"
	"github.com/effectgo/effectgo/internal/cache"
	"github.com/effectgo/effectgo/internal/fastcheck"
	"github.com/effectgo/effectgo/internal/fastload"
	"github.com/effectgo/effectgo/internal/hidden"
	"github.com/effectgo/effectgo/internal/stubs"
	"github.com/effectgo/effectgo/mustuse"
	"github.com/effectgo/effectgo/schematag"
)

// The standalone run, effectgo ./... It is not the multichecker: that driver
// prints its diagnostics and exits, so it cannot print the summary line that
// follows them. This run uses the checker API that the subcommands use, prints
// the diagnostics the way the multichecker does (text on stderr, or -json on
// stdout), and ends with the summary line on stderr. The go vet invocations
// (-flags, -V, a .cfg file) and analyzer help still use the multichecker.

// standaloneAnalyzers are the analyzers of the standalone run. signature runs
// only under effectgo sig.
var standaloneAnalyzers = []*analysis.Analyzer{effects.Analyzer, errset.Analyzer, mustuse.Analyzer, exhaustive.Analyzer, schematag.Analyzer, directive.Analyzer}

var (
	includeTests bool
	jsonOut      bool
	contextLines int
	cpuProfile   string
	memProfile   string
	noCache      bool
)

// registerStandaloneFlags adds the driver's flags and the analyzers' flags to
// the global flag set, named as the multichecker names them (-test, -json, -c,
// and analyzer.flag for each analyzer flag).
func registerStandaloneFlags() {
	flag.BoolVar(&includeTests, "test", true, "analyze the test files too, as go vet does; -test=false skips them")
	flag.BoolVar(&jsonOut, "json", false, "print the diagnostics as JSON on stdout (the driver's format, not the HTTP schema)")
	flag.IntVar(&contextLines, "c", -1, "print this many lines of source context around each diagnostic")
	flag.StringVar(&cpuProfile, "cpuprofile", "", "write a CPU profile to `file`")
	flag.StringVar(&memProfile, "memprofile", "", "write a heap profile to `file` after analysis")
	flag.BoolVar(&noCache, "nocache", false, "disable reading and writing the disk cache")
	bindAnalyzerFlags(flag.CommandLine)
	flag.CommandLine.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: effectgo [flags] packages")
		fmt.Fprintln(flag.CommandLine.Output(), "For analyzer help, run: effectgo help [analyzer]")
		flag.CommandLine.PrintDefaults()
	}
}

// bindAnalyzerFlags shares the analyzers' native flags across CLI drivers.
func bindAnalyzerFlags(fs *flag.FlagSet) {
	for _, a := range standaloneAnalyzers {
		a.Flags.VisitAll(func(f *flag.Flag) {
			fs.Var(f.Value, a.Name+"."+f.Name, f.Usage)
		})
	}
}

// runStandalone runs the standalone analysis over the patterns in args (os.Args)
// and returns the exit code: 0 for no findings, 1 for a load or analysis error,
// 3 when diagnostics were reported (see docs/reference/cli.md).
func runStandalone(args []string) (exit int) {
	registerStandaloneFlags()
	if err := flag.CommandLine.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if err := checkFlagOrder("", flag.CommandLine, args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "effectgo: creating CPU profile: %v\n", err)
			return 1
		}
		// StopCPUProfile cannot report write errors; the buffer retains them
		// until Flush, after the profile writer has stopped.
		w := bufio.NewWriter(f)
		if err := pprof.StartCPUProfile(w); err != nil {
			fmt.Fprintf(os.Stderr, "effectgo: starting CPU profile: %v\n", errors.Join(err, f.Close()))
			return 1
		}
		defer func() {
			pprof.StopCPUProfile()
			if err := errors.Join(w.Flush(), f.Close()); err != nil {
				fmt.Fprintf(os.Stderr, "effectgo: writing CPU profile: %v\n", err)
				exit = 1
			}
		}()
	}
	if memProfile != "" {
		f, err := os.Create(memProfile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "effectgo: creating heap profile: %v\n", err)
			return 1
		}
		defer func() {
			runtime.GC()
			if err := errors.Join(pprof.WriteHeapProfile(f), f.Close()); err != nil {
				fmt.Fprintf(os.Stderr, "effectgo: writing heap profile: %v\n", err)
				exit = 1
			}
		}()
	}
	// After the flag check: a flag written after the patterns would otherwise
	// be read as a pattern, and its value as a stub or a directory.
	if err := checkStubs(args); err != nil {
		fmt.Fprintf(os.Stderr, "effectgo: %v\n", err)
		return 1
	}
	patterns := flag.Args()
	if len(patterns) == 0 {
		fmt.Fprintln(os.Stderr, "usage: effectgo [flags] packages   (see effectgo -help)")
		return 1
	}

	// Standalone never runs adapters/gin, so skip per-expression SSA DebugRef
	// and Flow table construction.
	prevFlows := errset.BuildFlows()
	errset.SetBuildFlows(false)
	defer errset.SetBuildFlows(prevFlows)

	// Bypass cache reads/writes when -nocache is set or when profiling is active
	// so CPU/heap profiles measure real loading and analysis work.
	cacheDisabled := noCache || cpuProfile != "" || memProfile != ""
	store := cache.Open(cacheDisabled)
	toolID := cache.ToolID(store)
	envID := cache.EnvID()
	cwd, _ := os.Getwd()

	// Layer 3: whole-run fast-path cache before invoking go list.
	var runKey string
	if store.Enabled() && cwd != "" {
		if _, stubDig, err := stubs.RulesAndDigestFor(cwd); err == nil {
			runKey = standaloneRunKey(toolID, envID, cwd, stubDig, patterns)
			if hit, ok := cache.VerifyRun(store, runKey); ok {
				if len(hit.Stdout) > 0 {
					_, _ = os.Stdout.Write(hit.Stdout)
				}
				if len(hit.Stderr) > 0 {
					_, _ = os.Stderr.Write(hit.Stderr)
				}
				return hit.ExitCode
			}
		}
	}

	// Layer 1 + Layer 2: selective package loader + incremental per-package cache.
	runStartedAtNs := time.Now().UnixNano()
	pl, err := fastcheck.NewPlanner(standaloneAnalyzers, fastcheck.Options{
		Store:       store,
		ToolID:      toolID,
		EnvID:       envID,
		NeedResults: false,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	loaded, err := fastload.Load(fastload.Options{
		Tests:         includeTests,
		Store:         store,
		EnvID:         envID,
		SkipBody:      pl.SkipBody,
		AllowRootSkip: true,
	}, patterns...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "effectgo: %v\n", err)
		return 1
	}
	initial := loaded.Initial
	if len(initial) == 0 {
		fmt.Fprintf(os.Stderr, "effectgo: %v matched no packages\n", patterns)
		return 1
	}
	loadErrs := packages.PrintErrors(initial)
	if loadErrs > 0 {
		exit = 1 // reported, but the analysis still runs, as in the multichecker
	}
	roots := analysed(initial)
	graph, err := pl.Analyze(roots, loaded.Meta)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	var outBuf, errBuf bytes.Buffer
	outW := io.MultiWriter(os.Stdout, &outBuf)
	errW := io.MultiWriter(os.Stderr, &errBuf)
	var printErr error
	if jsonOut {
		printErr = graph.PrintJSON(outW)
	} else {
		printErr = graph.PrintText(errW, contextLines)
	}
	if printErr != nil {
		return 1
	}

	numErrors, findings := graph.CountFindings()
	pkgTypes := collectPkgTypes(roots)
	nHidden := hidden.Total("effects", pkgTypes) + hidden.Total("errset", pkgTypes)
	fmt.Fprintln(errW, summaryLine(initial, findings, nHidden, includeTests))

	switch {
	case numErrors > 0:
		exit = 1
	case !jsonOut && findings > 0:
		exit = 3
	}

	if store.Enabled() && runKey != "" && loadErrs == 0 && numErrors == 0 {
		if manifest, ok := buildStandaloneManifest(cwd, patterns, runStartedAtNs, loaded, outBuf.Bytes(), errBuf.Bytes(), exit); ok {
			cache.SaveRun(store, runKey, manifest)
		}
	}
	return exit
}

// analysed returns the packages that the run analyzes as roots: the packages
// of the patterns and their test variants, without the generated test main
// packages (import path "<pkg>.test"), which contain no source of their own.
func analysed(initial []*packages.Package) []*packages.Package {
	var out []*packages.Package
	for _, p := range initial {
		if isTestMain(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// isTestMain reports whether p is a generated test main package.
func isTestMain(p *packages.Package) bool {
	return strings.HasSuffix(p.ID, ".test") && p.ForTest == ""
}

// summaryLine is the last line of a standalone run, for example
// "effectgo: 6 packages analysed (2 test variants), 0 findings". It starts with
// "effectgo: " and has no "path:line:col:" prefix, so a parser of the
// diagnostics does not take it for one. The duplicates clause appears only when
// some violations were hidden (see docs/reference/analyzers.md).
func summaryLine(initial []*packages.Package, findings, nHidden int, tests bool) string {
	var pkgs, variants int
	for _, p := range analysed(initial) {
		if p.ForTest != "" {
			variants++
		} else {
			pkgs++
		}
	}
	s := fmt.Sprintf("effectgo: %d %s analysed", pkgs, plural(pkgs, "package", "packages"))
	if tests {
		s += fmt.Sprintf(" (%d test %s)", variants, plural(variants, "variant", "variants"))
	}
	s += fmt.Sprintf(", %d %s", findings, plural(findings, "finding", "findings"))
	if nHidden > 0 {
		s += fmt.Sprintf(", %d %s hidden (-effects.all or -errset.all to show them)", nHidden, plural(nHidden, "duplicate", "duplicates"))
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
